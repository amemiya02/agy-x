package codeintel

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
)

// PathToURI converts an absolute file path to a file:// URI for the current
// platform. Every path segment is percent-encoded except RFC 3986 unreserved
// characters; on Windows the drive letter is kept as "C:" and UNC paths
// (\\host\share\...) become file://host/share/....
func PathToURI(p string) string { return pathToURI(p, runtime.GOOS == "windows") }

// URIToPath converts a file:// URI to a cleaned absolute path for the current
// platform. It accepts the spellings language servers use in practice:
// "file:///C:/x", "file:///c%3A/x", "file:///C|/x", "file://host/share/x"
// (UNC) and "file://localhost/...".
func URIToPath(u string) (string, error) { return uriToPath(u, runtime.GOOS == "windows") }

func pathToURI(p string, windows bool) string {
	if windows {
		p = strings.ReplaceAll(p, `\`, "/")
		host := ""
		if strings.HasPrefix(p, "//") {
			// UNC: //host/share/rest
			rest := p[2:]
			if i := strings.IndexByte(rest, '/'); i >= 0 {
				host, p = rest[:i], rest[i:]
			} else {
				host, p = rest, "/"
			}
		} else if len(p) >= 2 && p[1] == ':' && isASCIILetter(p[0]) {
			p = "/" + strings.ToUpper(p[:1]) + p[1:]
		}
		return "file://" + escapeURIPath(host, false) + escapeURIPathKeepDrive(p)
	}
	return "file://" + escapeURIPath(filepath.ToSlash(p), true)
}

// escapeURIPathKeepDrive escapes p but leaves the ':' of a leading "/C:"
// drive segment intact.
func escapeURIPathKeepDrive(p string) string {
	if len(p) >= 3 && p[0] == '/' && isASCIILetter(p[1]) && p[2] == ':' {
		return p[:3] + escapeURIPath(p[3:], true)
	}
	return escapeURIPath(p, true)
}

func escapeURIPath(s string, keepSlash bool) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case isASCIILetter(c), c >= '0' && c <= '9', c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		case c == '/' && keepSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0xf])
		}
	}
	return b.String()
}

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

var errNotFileURI = errors.New("codeintel: not a file:// URI")

func uriToPath(u string, windows bool) (string, error) {
	if len(u) < 7 || !strings.EqualFold(u[:7], "file://") {
		return "", fmt.Errorf("%w: %q", errNotFileURI, u)
	}
	rest := u[7:]
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	host, p := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		host, p = rest[:i], rest[i:]
	}
	var err error
	if host, err = url.PathUnescape(host); err != nil {
		return "", fmt.Errorf("codeintel: bad URI host %q: %w", u, err)
	}
	if p, err = url.PathUnescape(p); err != nil {
		return "", fmt.Errorf("codeintel: bad URI path %q: %w", u, err)
	}
	if strings.ContainsRune(p, 0) || strings.ContainsRune(host, 0) {
		return "", fmt.Errorf("codeintel: NUL in URI %q", u)
	}
	if strings.EqualFold(host, "localhost") {
		host = ""
	}
	if !windows {
		if host != "" {
			return "", fmt.Errorf("codeintel: URI %q names remote host %q", u, host)
		}
		if p == "" {
			p = "/"
		}
		return filepathClean(p, false), nil
	}
	// Windows: "/C:/x" or "/C|/x" (legacy) → "C:\x"; host → UNC.
	if len(p) >= 3 && p[0] == '/' && isASCIILetter(p[1]) && (p[2] == ':' || p[2] == '|') {
		p = strings.ToUpper(p[1:2]) + ":" + p[3:]
		if len(p) == 2 {
			p += `\`
		}
		return filepathClean(p, true), nil
	}
	if host != "" {
		return filepathClean(`\\`+host+strings.ReplaceAll(p, "/", `\`), true), nil
	}
	return "", fmt.Errorf("codeintel: URI %q has no drive letter or host", u)
}

// filepathClean cleans p with the separator rules of the target platform,
// independently of the platform this code runs on (so tests can exercise the
// Windows rules everywhere).
func filepathClean(p string, windows bool) string {
	if !windows {
		return cleanSlash(p)
	}
	p = strings.ReplaceAll(p, "/", `\`)
	prefix := ""
	switch {
	case strings.HasPrefix(p, `\\`):
		// \\host\share is the volume; keep it verbatim.
		rest := p[2:]
		parts := strings.SplitN(rest, `\`, 3)
		if len(parts) >= 2 {
			prefix = `\\` + parts[0] + `\` + parts[1]
			if len(parts) == 3 {
				p = `\` + parts[2]
			} else {
				p = `\`
			}
		} else {
			return p
		}
	case len(p) >= 2 && p[1] == ':':
		prefix, p = p[:2], p[2:]
	}
	cleaned := strings.ReplaceAll(cleanSlash(strings.ReplaceAll(p, `\`, "/")), "/", `\`)
	return prefix + cleaned
}

// cleanSlash is path.Clean that preserves a leading slash.
func cleanSlash(p string) string {
	if p == "" {
		return "."
	}
	rooted := p[0] == '/'
	parts := strings.Split(p, "/")
	out := make([]string, 0, len(parts))
	for _, s := range parts {
		switch s {
		case "", ".":
		case "..":
			if len(out) > 0 && out[len(out)-1] != ".." {
				out = out[:len(out)-1]
			} else if !rooted {
				out = append(out, "..")
			}
		default:
			out = append(out, s)
		}
	}
	res := strings.Join(out, "/")
	if rooted {
		return "/" + res
	}
	if res == "" {
		return "."
	}
	return res
}
