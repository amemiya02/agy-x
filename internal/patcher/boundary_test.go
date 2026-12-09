package patcher

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCheckRawPath(t *testing.T) {
	cases := []struct {
		path    string
		windows bool
		bad     string // substring of the error; "" = valid
	}{
		{"a/b.txt", false, ""},
		{"/abs/x", false, ""},
		{"with space/ü.txt", false, ""},
		{"a\x00b", false, "NUL"},
		{"a\nb", false, "control character"},
		{"a\x1b[31m", false, "control character"},
		{"dir/", false, "ends with a separator"},
		{`dir\`, true, "ends with a separator"},
		{"", false, "empty"},
		{`C:\repo\file.txt`, true, ""},
		{`src\main.go`, true, ""},
		{`\\server\share\x.txt`, true, ""},
		{`C:file.txt`, true, "drive-relative"},
		{`\file.txt`, true, "root-relative"},
		{`\\?\C:\x`, true, "device"},
		{`\\.\PhysicalDrive0`, true, "device"},
		{`file.txt:stream`, true, "alternate data streams"},
		{`.git::$INDEX_ALLOCATION\hooks\x`, true, "alternate data streams"},
		{`dir\CON`, true, "reserved"},
		{`nul.txt`, true, "reserved"},
		{`Com1.log`, true, "reserved"},
		{"LPT\u00B9", true, "reserved"},
		{`conin$`, true, "reserved"},
		{`console.txt`, true, ""},
		{`.git.\config`, true, "ends with '.'"},
		{`dir \x`, true, "ends with '.' or ' '"},
		{`a<b`, true, "invalid on Windows"},
		{`a|b`, true, "invalid on Windows"},
		{"CON", false, ""},
		{"a:b", false, ""},
	}
	for _, tc := range cases {
		err := checkRawPath(tc.path, tc.windows)
		switch {
		case tc.bad == "" && err != nil:
			t.Errorf("checkRawPath(%q, %v) = %v, want ok", tc.path, tc.windows, err)
		case tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)):
			t.Errorf("checkRawPath(%q, %v) = %v, want error containing %q", tc.path, tc.windows, err, tc.bad)
		}
	}
}

func TestMatchDeny(t *testing.T) {
	cases := []struct {
		pat, path string
		want      bool
	}{
		{"agy-x.toml", "agy-x.toml", true},
		{"agy-x.toml", "sub/agy-x.toml", false},
		{"**/agy-x.toml", "sub/agy-x.toml", true},
		{".agy-x/shadow", ".agy-x/shadow/objects/ab", true},
		{".agy-x/shadow/**", ".agy-x/shadow/x", true},
		{".agy-x/shadow/**", ".agy-x/shadowx", false},
		{".git/hooks", ".git/hooks/pre-commit", true},
		{"*.pem", "certs/key.pem", false},
		{"**/*.pem", "certs/key.pem", true},
		{"/etc/**", "/etc/passwd", true},
		{"/home/u/.ssh", "/home/u/.ssh/id_ed25519", true},
		{"/home/u/.ssh", "/home/u/.sshx", false},
	}
	for _, tc := range cases {
		if got := matchDeny(tc.pat, tc.path); got != tc.want {
			t.Errorf("matchDeny(%q, %q) = %v", tc.pat, tc.path, got)
		}
	}
}

func TestCompileDeny(t *testing.T) {
	pats, err := compileDeny("  ./.Agy-X/Shadow/ ")
	if err != nil || len(pats) != 1 || pats[0].pat != ".agy-x/shadow" || pats[0].abs {
		t.Fatalf("got %+v %v", pats, err)
	}
	if pats, err := compileDeny(""); err != nil || pats != nil {
		t.Fatalf("empty pattern: %+v %v", pats, err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	pats, err = compileDeny("~/.ssh")
	if err != nil || len(pats) == 0 || !pats[0].abs || !strings.HasSuffix(pats[0].pat, "/.ssh") || !strings.HasPrefix(pats[0].pat, strings.ToLower(filepath.ToSlash(home))) {
		t.Fatalf("home pattern: %+v %v", pats, err)
	}
}

func TestDenyIsCaseInsensitive(t *testing.T) {
	root := workspace(t)
	for _, p := range []string{"AGY-X.TOML", ".Agy-X/shadow/x", ".GIT/config", "sub/.Git/hooks/x"} {
		_, err := verifyText(t, "*** Begin Patch\n*** Add File: "+p+"\n+x\n*** End Patch", Options{Root: root, DenyWrite: []string{"agy-x.toml", ".agy-x/shadow"}})
		if !errors.Is(err, ErrDenied) {
			t.Errorf("%s: got %v", p, err)
		}
	}
}

func TestDenyAbsoluteAndPerWritableRoot(t *testing.T) {
	root := workspace(t)
	other := workspace(t)
	opts := Options{Root: root, WritableRoots: []string{root, other}, DenyWrite: []string{filepath.Join(other, "locked"), "secret.txt"}}
	for _, p := range []string{filepath.Join(other, "locked", "f"), filepath.Join(other, "secret.txt"), "secret.txt"} {
		_, err := verifyText(t, "*** Begin Patch\n*** Add File: "+filepath.ToSlash(p)+"\n+x\n*** End Patch", opts)
		if !errors.Is(err, ErrDenied) {
			t.Errorf("%s: got %v", p, err)
		}
	}
	mustVerify(t, "*** Begin Patch\n*** Add File: "+filepath.ToSlash(filepath.Join(other, "free.txt"))+"\n+x\n*** End Patch", opts)
}

func TestWithin(t *testing.T) {
	sep := string(filepath.Separator)
	root := filepath.Join(sep+"r", "repo")
	if runtime.GOOS == "windows" {
		root = `C:\r\repo`
	}
	if !within(root, root) || !within(root, filepath.Join(root, "a", "b")) {
		t.Fatal("inside not within")
	}
	if within(root, root+"2") || within(root, filepath.Dir(root)) {
		t.Fatal("outside within")
	}
	if runtime.GOOS == "windows" && within(`C:\r\repo`, `C:\r\REPO\x`) {
		t.Fatal("case-only match accepted on Windows")
	}
}

func TestSymlinkRules(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	root := workspace(t)
	outside := workspace(t)
	writeFile(t, root, "real/f.txt", "f\n", 0o644)
	writeFile(t, outside, "o.txt", "o\n", 0o644)
	if err := os.Symlink("real", filepath.Join(root, "inlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real/f.txt", filepath.Join(root, "filelink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "outlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	opts := Options{Root: root}
	// A symlinked parent that stays inside the root is resolved.
	plan := mustVerify(t, "*** Begin Patch\n*** Update File: inlink/f.txt\n-f\n+g\n*** End Patch", opts)
	if plan.Files[0].Path != filepath.Join(root, "real", "f.txt") {
		t.Fatalf("resolved to %s", plan.Files[0].Path)
	}
	cases := map[string]error{
		"*** Update File: filelink\n-f\n+g":      ErrDenied,
		"*** Delete File: filelink":              ErrDenied,
		"*** Add File: dangling\n+x":             ErrDenied,
		"*** Add File: dangling/x\n+x":           ErrDenied,
		"*** Update File: outlink/o.txt\n-o\n+p": ErrOutsideRoot,
		"*** Add File: outlink/new.txt\n+x":      ErrOutsideRoot,
	}
	for body, want := range cases {
		_, err := verifyText(t, "*** Begin Patch\n"+body+"\n*** End Patch", opts)
		if !errors.Is(err, want) {
			t.Errorf("%q: got %v, want %v", body, err, want)
		}
	}
	if readFile(t, outside, "o.txt") != "o\n" {
		t.Fatal("outside file changed")
	}
}

func TestApplyRefusesSymlinkSwappedInAfterVerify(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	root := workspace(t)
	outside := workspace(t)
	writeFile(t, outside, "target.txt", "secret\n", 0o644)
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	opts := Options{Root: root}
	plan := mustVerify(t, "*** Begin Patch\n*** Add File: dir/target.txt\n+pwned\n*** End Patch", opts)
	// Replace the directory with a symlink to the outside directory.
	if err := os.Remove(filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	_, err := Apply(plan, opts, Hooks{})
	if err == nil {
		t.Fatal("Apply wrote through a swapped-in symlink")
	}
	if !errors.Is(err, ErrStale) && !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("got %v", err)
	}
	if readFile(t, outside, "target.txt") != "secret\n" {
		t.Fatal("outside file modified")
	}
}

func TestOpenDirChainRejectsLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	root := workspace(t)
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(root, "l")); err != nil {
		t.Fatal(err)
	}
	if _, err := openDirChain(root, []string{"l", "b"}, "", nil); !errors.Is(err, errLinkInPath) {
		t.Fatalf("symlink component: %v", err)
	}
	var made []string
	d, err := openDirChain(root, []string{"a", "x", "y"}, "apply", &made)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	if len(made) != 2 || made[0] != filepath.Join(root, "a", "x") || made[1] != filepath.Join(root, "a", "x", "y") {
		t.Fatalf("made = %v", made)
	}
}
