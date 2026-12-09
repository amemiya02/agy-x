//go:build windows

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/amemiya02/agy-x/internal/paths"
)

// CreateRestrictedToken flags and token information classes missing from
// golang.org/x/sys/windows.
const (
	tokenDisableMaxPrivilege = 0x1
	tokenWriteRestricted     = 0x8
	tokenIsAppContainer      = 29
	// securityMandatoryMediumRID is the medium integrity level.
	securityMandatoryMediumRID = 0x2000
)

var (
	modAdvapi32               = windows.NewLazySystemDLL("advapi32.dll")
	procCreateRestrictedToken = modAdvapi32.NewProc("CreateRestrictedToken")
)

func applyFailurePrefix() string { return "" }

// networkIsolatedHere: a write-restricted token does not restrict sockets.
func networkIsolatedHere() bool { return false }

// nestedNow: Windows detects host sandboxes in Probe (token inspection), not
// from launcher output.
func nestedNow() bool { return false }

// winIdentity are the SIDs the sandbox token and ACEs are built from.
type winIdentity struct {
	user       *windows.SID
	logon      *windows.SID // nil when the token has no logon SID
	capability *windows.SID
	restricted *windows.SID
	system     *windows.SID
}

func currentIdentity() (*winIdentity, error) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return nil, fmt.Errorf("OpenProcessToken: %w", err)
	}
	defer tok.Close()
	tu, err := tok.GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("token user: %w", err)
	}
	id := &winIdentity{}
	if id.user, err = tu.User.Sid.Copy(); err != nil {
		return nil, err
	}
	if groups, err := tok.GetTokenGroups(); err == nil {
		for _, g := range groups.AllGroups() {
			if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
				if id.logon, err = g.Sid.Copy(); err != nil {
					return nil, err
				}
				break
			}
		}
	}
	if id.capability, err = windows.StringToSid(capabilitySIDString(id.user.String())); err != nil {
		return nil, fmt.Errorf("capability SID: %w", err)
	}
	if id.restricted, err = windows.CreateWellKnownSid(windows.WinRestrictedCodeSid); err != nil {
		return nil, err
	}
	if id.system, err = windows.CreateWellKnownSid(windows.WinLocalSystemSid); err != nil {
		return nil, err
	}
	return id, nil
}

// hostSandboxEvidence reports signs that this process already runs in a
// sandbox: a restricted token, an AppContainer, or low integrity.
func hostSandboxEvidence() string {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return ""
	}
	defer tok.Close()
	var ev []string
	if r, err := tok.IsRestricted(); err == nil && r {
		ev = append(ev, "restricted token")
	}
	var ac uint32
	var n uint32
	if err := windows.GetTokenInformation(tok, tokenIsAppContainer, (*byte)(unsafe.Pointer(&ac)), uint32(unsafe.Sizeof(ac)), &n); err == nil && ac != 0 {
		ev = append(ev, "AppContainer")
	}
	if rid, ok := integrityRID(tok); ok && rid < securityMandatoryMediumRID {
		ev = append(ev, "low integrity level")
	}
	return strings.Join(ev, ", ")
}

func integrityRID(tok windows.Token) (uint32, bool) {
	var n uint32
	_ = windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, nil, 0, &n)
	if n == 0 {
		return 0, false
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, &buf[0], n, &n); err != nil {
		return 0, false
	}
	tml := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	sid := tml.Label.Sid
	cnt := sid.SubAuthorityCount()
	if cnt == 0 {
		return 0, false
	}
	return sid.SubAuthority(uint32(cnt - 1)), true
}

// createSandboxToken derives a primary token from the process token that
// keeps the user's identity for reads but, for any write, additionally
// requires one of the restricting SIDs to be granted access: agy-x's
// capability SID (writable roots), the logon SID (the session's window
// station and desktop) or RESTRICTED. All privileges but
// SeChangeNotifyPrivilege are removed.
func createSandboxToken(id *winIdentity) (windows.Token, error) {
	var self windows.Token
	access := uint32(windows.TOKEN_DUPLICATE | windows.TOKEN_ASSIGN_PRIMARY | windows.TOKEN_QUERY | windows.TOKEN_ADJUST_DEFAULT)
	if err := windows.OpenProcessToken(windows.CurrentProcess(), access, &self); err != nil {
		return 0, fmt.Errorf("OpenProcessToken: %w", err)
	}
	defer self.Close()

	var pin runtime.Pinner
	defer pin.Unpin()
	sids := []windows.SIDAndAttributes{{Sid: id.capability}, {Sid: id.restricted}}
	if id.logon != nil {
		sids = append(sids, windows.SIDAndAttributes{Sid: id.logon})
	}
	for _, s := range sids {
		pin.Pin(s.Sid)
	}
	var nt windows.Token
	r, _, e := procCreateRestrictedToken.Call(
		uintptr(self),
		tokenDisableMaxPrivilege|tokenWriteRestricted,
		0, 0, // SidsToDisable
		0, 0, // PrivilegesToDelete (DISABLE_MAX_PRIVILEGE covers them)
		uintptr(len(sids)), uintptr(unsafe.Pointer(&sids[0])),
		uintptr(unsafe.Pointer(&nt)),
	)
	if r == 0 {
		return 0, fmt.Errorf("CreateRestrictedToken: %w", e)
	}
	if err := setDefaultDACL(nt, id); err != nil {
		nt.Close()
		return 0, err
	}
	return nt, nil
}

type tokenDefaultDACL struct {
	DefaultDacl *windows.ACL
}

// setDefaultDACL makes objects the sandboxed process creates without an
// inheritable DACL (its own process, threads, pipes) accessible to the
// restricting SIDs as well as to the user, so the process can use them and
// agy-x (unrestricted, same user) can still manage the process.
func setDefaultDACL(tok windows.Token, id *winIdentity) error {
	var pin runtime.Pinner
	defer pin.Unpin()
	var entries []windows.EXPLICIT_ACCESS
	for _, sid := range []*windows.SID{id.user, id.system, id.capability, id.restricted, id.logon} {
		if sid == nil {
			continue
		}
		pin.Pin(sid)
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       windows.NO_INHERITANCE,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return fmt.Errorf("default DACL: %w", err)
	}
	pin.Pin(acl)
	v := tokenDefaultDACL{DefaultDacl: acl}
	if err := windows.SetTokenInformation(tok, windows.TokenDefaultDacl, (*byte)(unsafe.Pointer(&v)), uint32(unsafe.Sizeof(v))); err != nil {
		return fmt.Errorf("SetTokenInformation(TokenDefaultDacl): %w", err)
	}
	return nil
}

// winACLOps reads and merges file-system ACEs for the capability SID.
type winACLOps struct{ sid *windows.SID }

func (o winACLOps) aceShape(w aclWant) (mask uint32, aceType, flags uint8) {
	mask, deny := w.mask()
	aceType = windows.ACCESS_ALLOWED_ACE_TYPE
	if deny {
		aceType = windows.ACCESS_DENIED_ACE_TYPE
	}
	if w.inherit() {
		flags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	}
	return mask, aceType, flags
}

func (o winACLOps) Has(w aclWant, _ string) (bool, error) {
	sd, err := windows.GetNamedSecurityInfo(w.Path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false, err
	}
	mask, aceType, flags := o.aceShape(w)
	const flagMask = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE | windows.INHERIT_ONLY_ACE | windows.INHERITED_ACE
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, err
		}
		if ace.Header.AceType != aceType || ace.Header.AceFlags&flagMask != flags {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if sid.Equals(o.sid) && uint32(ace.Mask)&mask == mask {
			runtime.KeepAlive(sd)
			return true, nil
		}
	}
	runtime.KeepAlive(sd)
	return false, nil
}

func (o winACLOps) Apply(w aclWant, _ string) error {
	sd, err := windows.GetNamedSecurityInfo(w.Path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if dacl == nil {
		return errors.New("the object has a NULL DACL (full access for everyone); refusing to replace it")
	}
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	mask, deny := w.mask()
	mode := windows.ACCESS_MODE(windows.GRANT_ACCESS)
	if deny {
		mode = windows.DENY_ACCESS
	}
	inherit := uint32(windows.NO_INHERITANCE)
	if w.inherit() {
		inherit = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	var pin runtime.Pinner
	defer pin.Unpin()
	pin.Pin(o.sid)
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.ACCESS_MASK(mask),
		AccessMode:        mode,
		Inheritance:       inherit,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(o.sid),
		},
	}}, dacl)
	if err != nil {
		return err
	}
	// Keep the object's inheritance state exactly as it was.
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if control&windows.SE_DACL_PROTECTED != 0 {
		info |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	} else {
		info |= windows.UNPROTECTED_DACL_SECURITY_INFORMATION
	}
	return windows.SetNamedSecurityInfo(w.Path, windows.SE_FILE_OBJECT, info, nil, nil, acl, nil)
}

func aclCachePath() string {
	l, err := paths.Resolve()
	if err != nil {
		return ""
	}
	return filepath.Join(l.State, "acl-cache.json")
}

func probePlatform() Capabilities {
	c := Capabilities{Platform: "windows", Mechanism: MechRestrictedToken}
	evidence := hostSandboxEvidence()
	c.Nested = evidence != ""
	suffix := ""
	if evidence != "" {
		suffix = "; host sandbox detected (" + evidence + ")"
	}
	id, err := currentIdentity()
	if err != nil {
		c.Detail = "cannot read the process token: " + err.Error() + suffix
		return c
	}
	if err := runTokenProbe(id); err != nil {
		c.Detail = "restricted-token probe failed: " + err.Error() + suffix
		return c
	}
	c.Available = true
	c.WriteDeny = true
	c.Detail = fmt.Sprintf("write-restricted token (capability %s) in a kill-on-close Job Object; network and reads are not restricted", id.capability.String()) + suffix
	return c
}

// runTokenProbe runs cmd.exe under a sandbox token and checks that it can
// write where the capability SID was granted access and cannot write next
// to it.
func runTokenProbe(id *winIdentity) error {
	dir, err := os.MkdirTemp("", "agy-x-token-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	allowed := filepath.Join(dir, "allowed")
	denied := filepath.Join(dir, "denied")
	for _, d := range []string{allowed, denied} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return err
		}
	}
	if err := (winACLOps{sid: id.capability}).Apply(aclWant{Path: allowed, Kind: aclAllowWrite, Dir: true}, ""); err != nil {
		return fmt.Errorf("grant probe directory: %w", err)
	}
	tok, err := createSandboxToken(id)
	if err != nil {
		return err
	}
	defer tok.Close()
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	cmdExe := filepath.Join(sys, "cmd.exe")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cmdExe)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Token:      syscall.Token(tok),
		HideWindow: true,
		CmdLine:    `"` + cmdExe + `" /d /s /c "type nul > allowed\ok.txt & type nul > denied\escape.txt"`,
	}
	out, runErr := cmd.CombinedOutput()
	if _, err := os.Stat(filepath.Join(denied, "escape.txt")); err == nil {
		return errors.New("a write outside the granted directory succeeded (write restriction not enforced)")
	}
	if _, err := os.Stat(filepath.Join(allowed, "ok.txt")); err != nil {
		return fmt.Errorf("the sandboxed process could not write inside a granted directory (%v: %s)", runErr, oneLine(string(out), 200))
	}
	return nil
}

func platformCommand(ctx context.Context, spec Spec, argv []string) (*exec.Cmd, func(), error) {
	c := Probe()
	if !c.Available {
		if c.Nested {
			return nil, nil, fmt.Errorf("%w: %s", ErrNestedSandbox, c.Detail)
		}
		return nil, nil, fmt.Errorf("%w: %s", ErrUnavailable, c.Detail)
	}
	id, err := currentIdentity()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	ensureWorkspaceStateDirs(spec)
	wants := aclWants(spec, pinTargets(spec), nil)
	if err := ensureACLs(aclCachePath(), id.capability.String(), wants, winACLOps{sid: id.capability}, nil); err != nil {
		return nil, nil, fmt.Errorf("%w: cannot protect read-only paths: %v", ErrUnavailable, err)
	}
	tok, err := createSandboxToken(id)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(tok)}
	var once sync.Once
	cleanup := func() { once.Do(func() { tok.Close() }) }
	return cmd, cleanup, nil
}
