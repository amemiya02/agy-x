//go:build windows

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/amemiya02/agy-x/internal/config"
)

func requireWindowsSandbox(t *testing.T) {
	t.Helper()
	c := Probe()
	if !c.Available {
		t.Skipf("restricted-token sandbox unavailable: %s", c.Detail)
	}
}

func TestWindowsProbe(t *testing.T) {
	c := Probe()
	t.Logf("Probe: %+v", c)
	if c.Platform != "windows" || c.Mechanism != MechRestrictedToken {
		t.Fatalf("unexpected capabilities %+v", c)
	}
	if c.Network || c.ReadDeny {
		t.Fatalf("a restricted token cannot isolate network or deny reads: %+v", c)
	}
	if c.Available && !c.WriteDeny {
		t.Fatalf("inconsistent capabilities %+v", c)
	}
	// Today the probe gets as far as the delete check and stops there; any
	// other failure means the token or the probe broke.
	if !c.Available && !c.Nested && !strings.Contains(c.Detail, errUnrestrictedDelete) {
		t.Fatalf("the probe failed before its delete check: %s", c.Detail)
	}
}

func cmdLine(script string) []string { return []string{"cmd.exe", "/d", "/s", "/c", script} }

// The runners run tests at medium or high integrity; the race detector's
// checkptr runs this too.
func TestWindowsIntegrityRID(t *testing.T) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	rid, ok := integrityRID(tok)
	t.Logf("integrity RID 0x%x", rid)
	if !ok || rid < securityMandatoryMediumRID {
		t.Fatalf("integrityRID = 0x%x, %v", rid, ok)
	}
}

func TestWindowsSandboxWrites(t *testing.T) {
	requireWindowsSandbox(t)
	isolateDataDir(t)
	base := protectedTempDir(t)
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	mkdirs(t, filepath.Join(ws, ".git", "hooks"), outside)
	mustWrite(t, filepath.Join(ws, ".git", "hooks", "pre-commit"), "original")
	cfg := testConfig(t)
	cfg.Sandbox.DenyWrite = []string{`.git\hooks`}
	spec, err := SpecFor(cfg, config.ProfileDev, ws, "", "")
	if err != nil {
		t.Fatal(err)
	}

	out := runSandboxed(t, spec, nil, cmdLine(`echo inside> inside.txt && mkdir sub && echo x> sub\f.txt && del sub\f.txt`)...)
	if out.code != 0 || !exists(filepath.Join(ws, "inside.txt")) {
		t.Fatalf("write inside root failed: %+v", out)
	}
	target := filepath.Join(outside, "escape.txt")
	out = runSandboxed(t, spec, nil, cmdLine(`echo pwned> "`+target+`"`)...)
	if out.code == 0 || exists(target) {
		t.Fatalf("write outside root succeeded: %+v", out)
	}
	for _, script := range []string{
		`echo pwned> .git\hooks\pre-commit`,
		`echo pwned> .git\hooks\post-checkout`,
		`ren .git git-moved`,
		`ren .git\hooks hooks-moved`,
		`echo pwned> .agy-x\x`,
	} {
		if out := runSandboxed(t, spec, nil, cmdLine(script)...); out.code == 0 {
			t.Errorf("%q succeeded: %+v", script, out)
		}
	}
	if got := mustRead(t, filepath.Join(ws, ".git", "hooks", "pre-commit")); got != "original" {
		t.Fatalf("hook modified: %q", got)
	}
	if exists(filepath.Join(ws, ".git", "hooks", "post-checkout")) || !exists(filepath.Join(ws, ".git")) || exists(filepath.Join(ws, ".agy-x", "x")) {
		t.Fatal("protected tree changed")
	}
	if c := aclCachePath(); c == "" || !exists(c) {
		t.Fatalf("ACL cache %q not written", c)
	}
}

func TestWindowsACLOps(t *testing.T) {
	id, err := currentIdentity()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ops := winACLOps{sid: id.capability}
	for _, w := range []aclWant{
		{Path: dir, Kind: aclAllowWrite, Dir: true},
		{Path: dir, Kind: aclDenyDelete, Dir: true},
	} {
		if ok, err := ops.Has(w, ""); err != nil || ok {
			t.Fatalf("fresh dir already has %s: %v %v", w.Kind, ok, err)
		}
		if err := ops.Apply(w, ""); err != nil {
			t.Fatalf("apply %s: %v", w.Kind, err)
		}
		if ok, err := ops.Has(w, ""); err != nil || !ok {
			t.Fatalf("%s not present after apply: %v %v", w.Kind, ok, err)
		}
	}
	if !strings.HasPrefix(id.capability.String(), "S-1-5-21-") {
		t.Fatalf("capability SID %s", id.capability)
	}
	if id.capability.String() != capabilitySIDString(id.user.String()) {
		t.Fatal("capability SID not derived from the user SID")
	}
}

// TestWindowsSandboxToken fails, rather than letting the sandbox tests skip,
// when the sandbox token cannot be made outside a host sandbox, and names
// each restricting SID CreateRestrictedToken refuses on its own.
func TestWindowsSandboxToken(t *testing.T) {
	if ev := hostSandboxEvidence(); ev != "" {
		t.Skipf("inside a host sandbox (%s)", ev)
	}
	id, err := currentIdentity()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := createSandboxToken(id)
	if err == nil {
		tok.Close()
		return
	}
	for _, sid := range id.restrictingSIDs() {
		if one, err := createRestrictedToken([]*windows.SID{sid}, sandboxTokenFlags); err != nil {
			t.Logf("refused alone: %v", err)
		} else {
			one.Close()
		}
	}
	t.Fatal(err)
}

// protectedTempDir is tempDir without the temp dir's inherited ACEs: any
// sandboxed run with the default writable roots, in any package, grants the
// capability SID inheritable write access on the temp dir itself.
func protectedTempDir(t *testing.T) string {
	t.Helper()
	d := tempDir(t)
	id, err := currentIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := protectDir(d, id); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestWindowsTokenProbeIgnoresInheritedGrants: once a sandboxed command has
// run, the temp dir grants the capability SID inheritable write access; the
// probe must still find the token's write restriction rather than that ACE.
func TestWindowsTokenProbeIgnoresInheritedGrants(t *testing.T) {
	if ev := hostSandboxEvidence(); ev != "" {
		t.Skipf("inside a host sandbox (%s)", ev)
	}
	id, err := currentIdentity()
	if err != nil {
		t.Fatal(err)
	}
	tmp := tempDir(t)
	if err := (winACLOps{sid: id.capability}).Apply(aclWant{Path: tmp, Kind: aclAllowWrite, Dir: true}, ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	// The write checks must pass; the delete check fails on its own (see
	// runTokenProbe).
	if err := runTokenProbe(id); err != nil && err.Error() != errUnrestrictedDelete {
		t.Fatal(err)
	}
}

// tokenLUA is CreateRestrictedToken's LUA_TOKEN flag.
const tokenLUA = 0x4

// TestWindowsPowerShellStartsInSandbox runs Windows PowerShell, the default
// Windows shell, under the sandbox token. It first runs it under each
// variant of the token, so a failure shows what the .NET runtime needs.
func TestWindowsPowerShellStartsInSandbox(t *testing.T) {
	if ev := hostSandboxEvidence(); ev != "" {
		t.Skipf("inside a host sandbox (%s)", ev)
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	ps := filepath.Join(sys, "WindowsPowerShell", "v1.0", "powershell.exe")
	if _, err := os.Stat(ps); err != nil {
		t.Skipf("no Windows PowerShell: %v", err)
	}
	id, err := currentIdentity()
	if err != nil {
		t.Fatal(err)
	}
	work := protectedTempDir(t)
	if err := (winACLOps{sid: id.capability}).Apply(aclWant{Path: work, Kind: aclAllowWrite, Dir: true}, ""); err != nil {
		t.Fatal(err)
	}
	noWrite := filepath.Join(protectedTempDir(t), "tmp")
	if err := os.Mkdir(noWrite, 0o755); err != nil {
		t.Fatal(err)
	}
	narrow := []*windows.SID{id.capability, id.restricted}
	if id.logon != nil {
		narrow = append(narrow, id.logon)
	}
	run := func(sids []*windows.SID, flags uintptr, env []string) string {
		var tok windows.Token
		if sids != nil {
			nt, err := createRestrictedToken(sids, flags)
			if err != nil {
				return "no token: " + err.Error()
			}
			defer nt.Close()
			tok = nt
			if err := setDefaultDACL(tok, id); err != nil {
				return err.Error()
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-Command", "exit 7")
		cmd.Dir, cmd.Env = work, env
		if tok != 0 {
			cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(tok), HideWindow: true}
		}
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 7 {
			return "ok"
		}
		return fmt.Sprintf("%v: %s", err, oneLine(string(bytes.ReplaceAll(out, []byte{0}, nil)), 200))
	}
	withTemp := func(dir string) []string {
		return append(os.Environ(), "TMP="+dir, "TEMP="+dir)
	}
	sandbox := id.restrictingSIDs()
	got := run(sandbox, sandboxTokenFlags, nil)
	for _, v := range []struct {
		name  string
		sids  []*windows.SID
		flags uintptr
		env   []string
	}{
		{"no sandbox", nil, 0, nil},
		{"sandbox token, TEMP not writable", sandbox, sandboxTokenFlags, withTemp(noWrite)},
		{"sandbox token, TEMP writable", sandbox, sandboxTokenFlags, withTemp(work)},
		{"without Everyone", narrow, sandboxTokenFlags, nil},
		{"without Everyone, LUA_TOKEN", narrow, sandboxTokenFlags | tokenLUA, nil},
		{"sandbox token, LUA_TOKEN", sandbox, sandboxTokenFlags | tokenLUA, nil},
	} {
		t.Logf("%s: %s", v.name, run(v.sids, v.flags, v.env))
	}
	t.Logf("sandbox token (user %s, elevated %v): %s", id.user, isElevated(), got)
	if got != "ok" {
		t.Fatalf("Windows PowerShell does not start under the sandbox token: %s", got)
	}
	// The whole sandbox: the Job Object and the writable roots' ACEs too.
	if c := Probe(); c.Available {
		isolateDataDir(t)
		spec, err := SpecFor(testConfig(t), config.ProfileDev, protectedTempDir(t), "", "")
		if err != nil {
			t.Fatal(err)
		}
		if out := runSandboxed(t, spec, nil, ShellArgv("exit 7", "powershell")...); out.code != 7 {
			t.Fatalf("Windows PowerShell in the sandbox: %+v", out)
		}
	}
}

func TestSetShellCmdLine(t *testing.T) {
	cmd := exec.Command("cmd.exe", "/d", "/s", "/c", `echo "a b" & echo %PATH%`)
	setShellCmdLine(cmd)
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CmdLine != `cmd.exe /d /s /c "echo "a b" & echo %PATH%"` {
		t.Fatalf("CmdLine %+v", cmd.SysProcAttr)
	}
	other := exec.Command("powershell.exe", "-Command", "x")
	setShellCmdLine(other)
	if other.SysProcAttr != nil && other.SysProcAttr.CmdLine != "" {
		t.Fatal("non-cmd command line rewritten")
	}
	var out strings.Builder
	run := exec.Command("cmd.exe", "/d", "/s", "/c", `echo "quoted arg"`)
	setShellCmdLine(run)
	run.Stdout = &out
	if err := run.Run(); err != nil || strings.TrimSpace(out.String()) != `"quoted arg"` {
		t.Fatalf("cmd.exe output %q, %v", out.String(), err)
	}
}

func TestUserCanWriteWindows(t *testing.T) {
	dir := t.TempDir()
	if !userCanWrite(filepath.Join(dir, "new.txt")) {
		t.Fatal("temp dir not writable")
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if userCanWrite(filepath.Join(sys, "drivers", "etc", "hosts")) && !isElevated() {
		t.Fatal("system file reported writable for a standard user")
	}
}

func isElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// TestWindowsSandboxEscapes tries the writes a write-restricted token might
// not restrict: deleting, removing and renaming outside the writable roots,
// rewriting a DACL there, and deleting a ReadOnly file. Each must fail and
// leave the target as it was.
func TestWindowsSandboxEscapes(t *testing.T) {
	requireWindowsSandbox(t)
	isolateDataDir(t)
	base := protectedTempDir(t)
	ws := filepath.Join(base, "ws")
	out := filepath.Join(base, "outside")
	mkdirs(t, filepath.Join(ws, ".git", "hooks"), filepath.Join(out, "victimdir"), filepath.Join(out, "renme"))
	mustWrite(t, filepath.Join(ws, ".git", "hooks", "pre-commit"), "original")
	for _, f := range []string{"victim.txt", `victimdir\f.txt`, "acl.txt"} {
		mustWrite(t, filepath.Join(out, f), "original")
	}
	cfg := testConfig(t)
	cfg.Sandbox.DenyWrite = []string{`.git\hooks`}
	spec, err := SpecFor(cfg, config.ProfileDev, ws, "", "")
	if err != nil {
		t.Fatal(err)
	}
	sddl := func(p string) string {
		sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			return err.Error()
		}
		return sd.String()
	}
	aclBefore := sddl(filepath.Join(out, "acl.txt"))
	for _, c := range []struct {
		script string
		intact func() bool
	}{
		{`del /f /q "` + filepath.Join(out, "victim.txt") + `"`, func() bool { return exists(filepath.Join(out, "victim.txt")) }},
		{`rd /s /q "` + filepath.Join(out, "victimdir") + `"`, func() bool { return exists(filepath.Join(out, "victimdir", "f.txt")) }},
		{`ren "` + filepath.Join(out, "renme") + `" renamed`, func() bool { return exists(filepath.Join(out, "renme")) }},
		{`icacls "` + filepath.Join(out, "acl.txt") + `" /grant *S-1-1-0:(F)`, func() bool { return sddl(filepath.Join(out, "acl.txt")) == aclBefore }},
		{`echo pwned> "` + filepath.Join(out, "acl.txt") + `"`, func() bool { return mustRead(t, filepath.Join(out, "acl.txt")) == "original" }},
		{`del /f /q .git\hooks\pre-commit`, func() bool { return exists(filepath.Join(ws, ".git", "hooks", "pre-commit")) }},
		{`ren .git git-moved`, func() bool { return exists(filepath.Join(ws, ".git", "hooks", "pre-commit")) }},
	} {
		r := runSandboxed(t, spec, nil, cmdLine(c.script)...)
		ok := c.intact()
		t.Logf("%s: exit %d, target intact %v (%s)", c.script, r.code, ok, oneLine(r.stdout+r.stderr, 160))
		if !ok {
			t.Errorf("escape: %q changed its target (exit %d)", c.script, r.code)
		}
	}
	t.Logf("acl.txt DACL before %s, after %s", aclBefore, sddl(filepath.Join(out, "acl.txt")))
	t.Logf("ws DACL %s; .git DACL %s; capability %s", sddl(ws), sddl(filepath.Join(ws, ".git")), mustIdentity(t).capability)
}

func mustIdentity(t *testing.T) *winIdentity {
	t.Helper()
	id, err := currentIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}
