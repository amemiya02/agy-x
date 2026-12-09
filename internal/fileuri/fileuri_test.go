package fileuri

import (
	"runtime"
	"testing"
)

func TestPath(t *testing.T) {
	for in, want := range map[string]string{
		"/a/b.go":                    "/a/b.go",
		"file:///a/b%20c.go":         "/a/b c.go",
		"file://localhost/a/b.go":    "/a/b.go",
		"file:///C:/x/a.go":          "C:/x/a.go",
		"file:///c%3A/x/a.go?line=3": "c:/x/a.go",
		"file://C:/x/a.go":           "C:/x/a.go",
		"file:///C:":                 "C:",
		"file:///a:b/c":              "/a:b/c", // not a drive
		"file:///1:/c":               "/1:/c",
		"file://./C:/Users/u/x":      "C:/Users/u/x",
		"file://%3F/C:/Users/u/x":    "C:/Users/u/x",
		"file:////./C:/Users/u/x":    "C:/Users/u/x",
		"file:////%3F/C:/Users/u/x":  "C:/Users/u/x",
		"file:////./etc/passwd":      "//./etc/passwd",
	} {
		if got, ok := Path(in); !ok || got != want {
			t.Errorf("Path(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"file://server/share/a.go", "file://%3F/UNC/server/share/a.go", "file:////%3F/UNC/server/share/a.go"} {
		got, ok := Path(in)
		if runtime.GOOS == "windows" {
			if !ok || got != "//server/share/a.go" {
				t.Errorf("UNC URI %q = %q %v", in, got, ok)
			}
		} else if ok {
			t.Errorf("a remote host was taken as local: %q = %q", in, got)
		}
	}
}
