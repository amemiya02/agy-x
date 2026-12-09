package codeintel

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestURIUnix(t *testing.T) {
	cases := []struct{ path, uri string }{
		{"/", "file:///"},
		{"/home/u/proj/main.go", "file:///home/u/proj/main.go"},
		{"/a b/c#d?e%f.go", "file:///a%20b/c%23d%3Fe%25f.go"},
		{"/tmp/日本/ü.ts", "file:///tmp/%E6%97%A5%E6%9C%AC/%C3%BC.ts"},
		{"/x/[y]/@z+w=v;k,l'm(n)!$&.rs", "file:///x/%5By%5D/%40z%2Bw%3Dv%3Bk%2Cl%27m%28n%29%21%24%26.rs"},
		{"/keep/-._~/A1", "file:///keep/-._~/A1"},
	}
	for _, tc := range cases {
		if got := pathToURI(tc.path, false); got != tc.uri {
			t.Errorf("pathToURI(%q) = %q, want %q", tc.path, got, tc.uri)
		}
		back, err := uriToPath(tc.uri, false)
		if err != nil || back != tc.path {
			t.Errorf("uriToPath(%q) = %q, %v; want %q", tc.uri, back, err, tc.path)
		}
	}
	// Spellings produced by other clients/servers.
	alt := map[string]string{
		"file://localhost/etc/hosts":  "/etc/hosts",
		"FILE:///a/b/../c":            "/a/c",
		"file:///a//b/./c/":           "/a/b/c",
		"file:///a%2Fb":               "/a/b",
		"file:///with%20space?query#": "/with space",
		"file://":                     "/",
	}
	for u, want := range alt {
		got, err := uriToPath(u, false)
		if err != nil || got != want {
			t.Errorf("uriToPath(%q) = %q, %v; want %q", u, got, err, want)
		}
	}
	for _, bad := range []string{"http://x/y", "untitled:Untitled-1", "file://remote/share/x", "file:///a%00b", "file:///bad%zz", "file"} {
		if p, err := uriToPath(bad, false); err == nil {
			t.Errorf("uriToPath(%q) = %q, want error", bad, p)
		}
	}
}

func TestURIWindows(t *testing.T) {
	cases := []struct{ path, uri string }{
		{`C:\`, "file:///C:/"},
		{`C:\Users\me\proj\main.go`, "file:///C:/Users/me/proj/main.go"},
		{`D:\a b\c#d%e.ts`, "file:///D:/a%20b/c%23d%25e.ts"},
		{`E:\日本\x.py`, "file:///E:/%E6%97%A5%E6%9C%AC/x.py"},
		{`\\server\share\dir\f.rs`, "file://server/share/dir/f.rs"},
		{`\\my server\share\x`, "file://my%20server/share/x"},
	}
	for _, tc := range cases {
		if got := pathToURI(tc.path, true); got != tc.uri {
			t.Errorf("pathToURI(%q) = %q, want %q", tc.path, got, tc.uri)
		}
		back, err := uriToPath(tc.uri, true)
		if err != nil || back != tc.path {
			t.Errorf("uriToPath(%q) = %q, %v; want %q", tc.uri, back, err, tc.path)
		}
	}
	// Lower-case drives are normalised to upper case (so URIs compare equal).
	if got := pathToURI(`c:\x\y.go`, true); got != "file:///C:/x/y.go" {
		t.Errorf("lower-case drive: %q", got)
	}
	// Spellings language servers send back.
	alt := map[string]string{
		"file:///c%3A/Users/me/x.go":     `C:\Users\me\x.go`,
		"file:///c:/Users/me/x.go":       `C:\Users\me\x.go`,
		"file:///C|/legacy/x.go":         `C:\legacy\x.go`,
		"file:///C%3a/a/../b/./c.go":     `C:\b\c.go`,
		"file://localhost/C:/x":          `C:\x`,
		"file:///C:":                     `C:\`,
		"file://server/share/a%20b/c.go": `\\server\share\a b\c.go`,
		"file:///z:/sp%C3%A9cial/%23.ts": `Z:\spécial\#.ts`,
	}
	for u, want := range alt {
		got, err := uriToPath(u, true)
		if err != nil || got != want {
			t.Errorf("uriToPath(%q) = %q, %v; want %q", u, got, err, want)
		}
	}
	for _, bad := range []string{"file:///no/drive", "file:///", "file:///C:/a%00"} {
		if p, err := uriToPath(bad, true); err == nil {
			t.Errorf("uriToPath(%q) = %q, want error", bad, p)
		}
	}
}

// TestURIHostRoundTrip exercises the exported functions with real temp paths
// of the running platform (including characters that need escaping).
func TestURIHostRoundTrip(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"plain.go", "with space.ts", "hash#and%percent.py", "ünï😀.rs"} {
		p := filepath.Join(dir, "sub dir", name)
		u := PathToURI(p)
		if !strings.HasPrefix(u, "file:///") || strings.ContainsAny(u[len("file://"):], " #") {
			t.Errorf("PathToURI(%q) = %q is not escaped", p, u)
		}
		back, err := URIToPath(u)
		if err != nil || back != p {
			t.Errorf("URIToPath(PathToURI(%q)) = %q, %v", p, back, err)
		}
	}
	if runtime.GOOS == "windows" {
		if _, err := URIToPath("file:///etc/passwd"); err == nil {
			t.Error("drive-less URI accepted on Windows")
		}
	}
}
