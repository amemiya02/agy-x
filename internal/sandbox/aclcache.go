package sandbox

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
)

// Windows file access rights used by the sandbox ACEs (winnt.h).
const (
	winFileReadData       = 0x0001
	winFileWriteData      = 0x0002
	winFileAppendData     = 0x0004
	winFileReadEA         = 0x0008
	winFileWriteEA        = 0x0010
	winFileExecute        = 0x0020
	winFileDeleteChild    = 0x0040
	winFileReadAttributes = 0x0080
	winFileWriteAttribs   = 0x0100
	winDelete             = 0x00010000
	winReadControl        = 0x00020000
	winWriteDAC           = 0x00040000
	winWriteOwner         = 0x00080000
	winSynchronize        = 0x00100000

	// aclAllowMask lets the capability SID read, write, execute and delete
	// beneath a writable root. FILE_DELETE_CHILD, WRITE_DAC and WRITE_OWNER
	// are withheld: deleting needs DELETE on the object itself, so explicit
	// deny-DELETE ACEs (pins) cannot be bypassed through the parent.
	aclAllowMask = winFileReadData | winFileWriteData | winFileAppendData | winFileReadEA |
		winFileWriteEA | winFileExecute | winFileReadAttributes | winFileWriteAttribs |
		winDelete | winReadControl | winSynchronize
	// aclDenyWriteMask is every right that modifies an object or its
	// children (SYNCHRONIZE and READ_CONTROL stay allowed so reads work).
	aclDenyWriteMask = winFileWriteData | winFileAppendData | winFileWriteEA | winFileWriteAttribs |
		winFileDeleteChild | winDelete | winWriteDAC | winWriteOwner
	aclDenyDeleteMask = winDelete
)

// aclKind names the ACE agy-x maintains on a path for its capability SID.
type aclKind string

const (
	// aclAllowWrite: inheritable allow on a writable root.
	aclAllowWrite aclKind = "allow-write"
	// aclDenyWrite: inheritable deny on a ReadOnly subpath.
	aclDenyWrite aclKind = "deny-write"
	// aclDenyDelete: deny DELETE on a pinned ancestor of a ReadOnly subpath
	// (this object only), so it cannot be renamed away.
	aclDenyDelete aclKind = "deny-delete"
)

// aclWant is one ACE a command needs.
type aclWant struct {
	Path string
	Kind aclKind
	Dir  bool
}

// mask returns the access mask and whether the ACE is a deny ACE.
func (w aclWant) mask() (mask uint32, deny bool) {
	switch w.Kind {
	case aclDenyWrite:
		return aclDenyWriteMask, true
	case aclDenyDelete:
		return aclDenyDeleteMask, true
	default:
		return aclAllowMask, false
	}
}

// inherit reports whether the ACE is inherited by children (object and
// container inherit).
func (w aclWant) inherit() bool { return w.Dir && w.Kind != aclDenyDelete }

// aclWants lists the ACEs spec needs: allow on each existing writable root,
// deny-write on each existing ReadOnly subpath, deny-delete on each pin.
func aclWants(spec Spec, pins []string, stat statFunc) []aclWant {
	if stat == nil {
		stat = osStat
	}
	var out []aclWant
	if spec.Mode == config.SandboxReadOnly {
		return out
	}
	for _, r := range spec.WritableRoots {
		if ok, dir := stat(r); ok {
			out = append(out, aclWant{Path: r, Kind: aclAllowWrite, Dir: dir})
		}
	}
	for _, p := range spec.ReadOnly {
		if ok, dir := stat(p); ok {
			out = append(out, aclWant{Path: p, Kind: aclDenyWrite, Dir: dir})
		}
	}
	for _, p := range pins {
		if ok, dir := stat(p); ok && dir {
			out = append(out, aclWant{Path: p, Kind: aclDenyDelete, Dir: true})
		}
	}
	return out
}

// aclOps reads and changes DACLs (Windows) or fakes them (tests).
type aclOps interface {
	// Has reports whether path's DACL holds the explicit ACE w for sid.
	Has(w aclWant, sid string) (bool, error)
	// Apply merges the ACE w for sid into path's DACL.
	Apply(w aclWant, sid string) error
}

// aclEntry records an ACE agy-x placed (for auditing and removal).
type aclEntry struct {
	Path    string    `json:"path"`
	Kind    aclKind   `json:"kind"`
	SID     string    `json:"sid"`
	Applied time.Time `json:"applied"`
}

type aclCacheFile struct {
	Version int        `json:"version"`
	Entries []aclEntry `json:"entries"`
}

const aclCacheVersion = 1

func aclKey(path string, kind aclKind, sid string) string {
	return strings.ToLower(path) + "\x00" + string(kind) + "\x00" + sid
}

func loadACLCache(path string) map[string]aclEntry {
	out := map[string]aclEntry{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	var f aclCacheFile
	if json.Unmarshal(b, &f) != nil || f.Version != aclCacheVersion {
		return out
	}
	for _, e := range f.Entries {
		if e.Path == "" || e.SID == "" {
			continue
		}
		out[aclKey(e.Path, e.Kind, e.SID)] = e
	}
	return out
}

// saveACLCache writes the cache atomically (temp file + rename), so readers
// never see a partial file; concurrent writers resolve to the last rename.
func saveACLCache(path string, entries map[string]aclEntry) error {
	f := aclCacheFile{Version: aclCacheVersion}
	for _, e := range entries {
		f.Entries = append(f.Entries, e)
	}
	sort.Slice(f.Entries, func(i, j int) bool {
		a, b := f.Entries[i], f.Entries[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.SID < b.SID
	})
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".acl-cache-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(append(b, '\n'))
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// ensureACLs makes every wanted ACE present for sid, verifying the DACL each
// time (a cached entry is never trusted on its own: a user or tool may have
// reset the DACL) and re-applying missing ACEs. Failing to grant write
// access only makes the sandbox stricter and is tolerated; failing to place
// a deny ACE would leave a protected path writable and is an error. The
// cache file records every ACE agy-x maintains; failing to save it does not
// fail the command.
func ensureACLs(cachePath, sid string, wants []aclWant, ops aclOps, now func() time.Time) error {
	if now == nil {
		now = time.Now
	}
	cache := loadACLCache(cachePath)
	changed := false
	var errs []error
	for _, w := range wants {
		key := aclKey(w.Path, w.Kind, sid)
		_, cached := cache[key]
		present, herr := ops.Has(w, sid)
		if herr == nil && present {
			if !cached {
				cache[key] = aclEntry{Path: w.Path, Kind: w.Kind, SID: sid, Applied: now()}
				changed = true
			}
			continue
		}
		if err := ops.Apply(w, sid); err != nil {
			if _, deny := w.mask(); deny {
				errs = append(errs, fmt.Errorf("protect %s (%s): %w", w.Path, w.Kind, err))
			}
			continue
		}
		cache[key] = aclEntry{Path: w.Path, Kind: w.Kind, SID: sid, Applied: now()}
		changed = true
	}
	if changed && cachePath != "" {
		_ = saveACLCache(cachePath, cache)
	}
	return errors.Join(errs...)
}

// capabilitySIDString derives agy-x's per-user capability SID from the
// user's SID string: a synthetic SID shaped like a domain account's
// (S-1-5-21-<4 sub-authorities>) that names no real account. It never
// appears in a normal token, so only processes holding the sandbox token
// match ACEs granted to it. It is not an AppContainer capability SID
// (S-1-15-3-…): CreateRestrictedToken refuses those as restricting SIDs
// with ERROR_INVALID_PARAMETER.
func capabilitySIDString(userSID string) string {
	h := sha256.Sum256([]byte("agy-x sandbox capability\x00" + strings.ToUpper(userSID)))
	var b strings.Builder
	b.WriteString("S-1-5-21")
	for i := 0; i < 4; i++ {
		b.WriteByte('-')
		b.WriteString(strconv.FormatUint(uint64(binary.LittleEndian.Uint32(h[i*4:])), 10))
	}
	return b.String()
}
