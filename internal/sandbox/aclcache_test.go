package sandbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
)

// fakeACLs is an in-memory DACL store.
type fakeACLs struct {
	aces    map[string]bool // path|kind|sid
	applied []string
	fail    map[string]bool // paths whose DACL cannot be changed
}

func newFakeACLs() *fakeACLs { return &fakeACLs{aces: map[string]bool{}, fail: map[string]bool{}} }

func (f *fakeACLs) key(w aclWant, sid string) string {
	return w.Path + "|" + string(w.Kind) + "|" + sid
}

func (f *fakeACLs) Has(w aclWant, sid string) (bool, error) { return f.aces[f.key(w, sid)], nil }

func (f *fakeACLs) Apply(w aclWant, sid string) error {
	if f.fail[w.Path] {
		return errors.New("access denied")
	}
	f.aces[f.key(w, sid)] = true
	f.applied = append(f.applied, f.key(w, sid))
	return nil
}

func readACLCache(t *testing.T, p string) aclCacheFile {
	t.Helper()
	var c aclCacheFile
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEnsureACLs(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "state", "acl-cache.json")
	sid := "S-1-15-3-1024-1-2-3-4-5-6-7-8"
	wants := []aclWant{
		{Path: `C:\ws`, Kind: aclAllowWrite, Dir: true},
		{Path: `C:\ws\.git\hooks`, Kind: aclDenyWrite, Dir: true},
		{Path: `C:\ws\.git`, Kind: aclDenyDelete, Dir: true},
	}
	ops := newFakeACLs()
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return clock }

	if err := ensureACLs(cache, sid, wants, ops, now); err != nil {
		t.Fatal(err)
	}
	if len(ops.applied) != 3 {
		t.Fatalf("applied %q", ops.applied)
	}
	c := readACLCache(t, cache)
	if c.Version != aclCacheVersion || len(c.Entries) != 3 {
		t.Fatalf("cache %+v", c)
	}
	for i := 1; i < len(c.Entries); i++ {
		if c.Entries[i-1].Path > c.Entries[i].Path {
			t.Fatal("cache entries not sorted")
		}
	}
	for _, e := range c.Entries {
		if e.SID != sid || !e.Applied.Equal(clock) {
			t.Fatalf("entry %+v", e)
		}
	}
	info, _ := os.Stat(cache)

	// Present ACEs are verified, not re-applied, and the cache is untouched.
	ops.applied = nil
	clock = clock.Add(time.Hour)
	if err := ensureACLs(cache, sid, wants, ops, now); err != nil {
		t.Fatal(err)
	}
	if len(ops.applied) != 0 {
		t.Fatalf("re-applied present ACEs: %q", ops.applied)
	}
	if info2, _ := os.Stat(cache); !info2.ModTime().Equal(info.ModTime()) {
		t.Fatal("cache rewritten without changes")
	}

	// A DACL reset outside agy-x is detected even though the cache says the
	// ACE was applied.
	delete(ops.aces, ops.key(wants[1], sid))
	if err := ensureACLs(cache, sid, wants, ops, now); err != nil {
		t.Fatal(err)
	}
	if len(ops.applied) != 1 || !strings.Contains(ops.applied[0], `hooks|deny-write`) {
		t.Fatalf("reset ACE not re-applied: %q", ops.applied)
	}
	for _, e := range readACLCache(t, cache).Entries {
		if e.Kind == aclDenyWrite && !e.Applied.Equal(clock) {
			t.Fatalf("re-application not recorded: %+v", e)
		}
	}

	// Failing to grant write access is tolerated (the sandbox is only
	// stricter); failing to protect a path is an error.
	ops2 := newFakeACLs()
	ops2.fail[`C:\ws`] = true
	if err := ensureACLs(cache, sid, wants[:1], ops2, now); err != nil {
		t.Fatalf("allow failure must be tolerated: %v", err)
	}
	ops2.fail[`C:\ws\.git\hooks`] = true
	if err := ensureACLs(cache, sid, wants, ops2, now); err == nil || !strings.Contains(err.Error(), "hooks") {
		t.Fatalf("deny failure must fail: %v", err)
	}
}

func TestACLCacheCorruptAndUnwritable(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "acl-cache.json")
	mustWrite(t, cache, "{not json")
	ops := newFakeACLs()
	w := []aclWant{{Path: "/ws", Kind: aclAllowWrite, Dir: true}}
	if err := ensureACLs(cache, "S-1", w, ops, nil); err != nil {
		t.Fatal(err)
	}
	if c := readACLCache(t, cache); len(c.Entries) != 1 {
		t.Fatalf("corrupt cache not replaced: %+v", c)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".acl-cache-") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
	// An unusable cache location does not fail the command.
	blocker := filepath.Join(dir, "file")
	mustWrite(t, blocker, "x")
	if err := ensureACLs(filepath.Join(blocker, "acl-cache.json"), "S-1", w, newFakeACLs(), nil); err != nil {
		t.Fatalf("cache write failure must not fail: %v", err)
	}
	if err := ensureACLs("", "S-1", w, newFakeACLs(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestACLWants(t *testing.T) {
	fs := fakeFS{"/ws": true, "/ws/.git": true, "/ws/.git/hooks": true, "/ws/agy-x.toml": false, "/cache": true}
	spec := Spec{
		Mode:          config.SandboxWorkspaceWrite,
		WritableRoots: []string{"/ws", "/cache", "/missing"},
		ReadOnly:      []string{"/ws/.git/hooks", "/ws/agy-x.toml", "/ws/.agy-x"},
	}
	got := aclWants(spec, []string{"/ws/.git", "/ws/agy-x.toml"}, fs.stat)
	want := []aclWant{
		{"/ws", aclAllowWrite, true},
		{"/cache", aclAllowWrite, true},
		{"/ws/.git/hooks", aclDenyWrite, true},
		{"/ws/agy-x.toml", aclDenyWrite, false},
		{"/ws/.git", aclDenyDelete, true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("want[%d] = %+v, got %+v", i, want[i], got[i])
		}
	}
	spec.Mode = config.SandboxReadOnly
	if got := aclWants(spec, nil, fs.stat); len(got) != 0 {
		t.Fatalf("read-only mode wants ACEs: %+v", got)
	}

	if m, deny := (aclWant{Kind: aclAllowWrite}).mask(); deny || m&winFileDeleteChild != 0 || m&winWriteDAC != 0 || m&winFileWriteData == 0 || m&winDelete == 0 {
		t.Errorf("allow mask %#x", m)
	}
	if m, deny := (aclWant{Kind: aclDenyWrite}).mask(); !deny || m&winSynchronize != 0 || m&winReadControl != 0 || m&winWriteDAC == 0 || m&winFileDeleteChild == 0 {
		t.Errorf("deny-write mask %#x", m)
	}
	if !(aclWant{Kind: aclAllowWrite, Dir: true}).inherit() || (aclWant{Kind: aclDenyDelete, Dir: true}).inherit() || (aclWant{Kind: aclDenyWrite}).inherit() {
		t.Error("inheritance flags")
	}
}

func TestCapabilitySID(t *testing.T) {
	re := regexp.MustCompile(`^S-1-15-3-1024(-[0-9]+){8}$`)
	a := capabilitySIDString("S-1-5-21-1-2-3-1001")
	if !re.MatchString(a) {
		t.Fatalf("malformed SID %s", a)
	}
	for _, part := range strings.Split(a, "-")[5:] {
		if v, err := strconv.ParseUint(part, 10, 32); err != nil || strconv.FormatUint(v, 10) != part {
			t.Fatalf("sub-authority %q out of range", part)
		}
	}
	if a != capabilitySIDString("s-1-5-21-1-2-3-1001") {
		t.Error("SID string case must not matter")
	}
	if a == capabilitySIDString("S-1-5-21-1-2-3-1002") {
		t.Error("different users share a capability SID")
	}
}
