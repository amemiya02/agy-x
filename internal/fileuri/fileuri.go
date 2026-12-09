// Package fileuri turns the file:// URIs that hosts and tools send into local
// paths, the same way for every package that reads them.
package fileuri

import (
	"net/url"
	"runtime"
	"strings"
)

// Path returns the path a file:// URI names, percent-decoded, with any query
// or fragment dropped: hosts on Windows send file:///C:/x and
// file:///c%3A/x (VS Code), both C:/x here, and file://host/share/x, a UNC
// path there. file://C:/x, a drive spelled as the host (naive "file://" +
// path), is C:/x too. Any other value is returned as it is. ok is false for
// a URI that names another host on a platform without UNC paths.
func Path(p string) (string, bool) {
	if len(p) < 7 || !strings.EqualFold(p[:7], "file://") {
		return p, true
	}
	rest := p[7:]
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	if u, err := url.PathUnescape(rest); err == nil {
		rest = u
	}
	if len(rest) >= 10 && strings.EqualFold(rest[:10], "localhost/") {
		rest = rest[9:]
	}
	// The Win32 device namespaces as hosts (file://./C:/x, file://?/C:/x,
	// file://?/UNC/host/share/x) or as a path with an empty host
	// (file:////./C:/x) name the files the plain spellings do.
	dev := rest
	if len(dev) > 4 && dev[:2] == "//" && (dev[2] == '.' || dev[2] == '?') && dev[3] == '/' {
		dev = dev[2:]
	}
	if len(dev) > 2 && (dev[0] == '.' || dev[0] == '?') && dev[1] == '/' {
		if d := dev[2:]; isDrive(d) {
			return d, true
		} else if len(d) > 4 && strings.EqualFold(d[:4], "UNC/") {
			rest = d[4:]
		}
	}
	switch {
	case len(rest) > 2 && rest[0] == '/' && isDrive(rest[1:]):
		return rest[1:], true
	case isDrive(rest):
		return rest, true
	case rest == "" || rest[0] == '/':
		return rest, true
	case runtime.GOOS == "windows":
		return "//" + rest, true
	}
	return p, false
}

// isDrive reports whether s starts with a drive, "C:" alone or followed by
// a slash.
func isDrive(s string) bool {
	return len(s) > 1 && s[1] == ':' && isLetter(s[0]) && (len(s) == 2 || s[2] == '/')
}

func isLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }
