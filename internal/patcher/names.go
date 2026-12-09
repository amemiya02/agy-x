package patcher

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// checkRawPath validates a path exactly as written in the patch. windows
// selects the Windows naming rules (a parameter so they are testable on
// every platform).
func checkRawPath(p string, windows bool) error {
	if p == "" {
		return fmt.Errorf("empty path")
	}
	if strings.IndexByte(p, 0) >= 0 {
		return fmt.Errorf("path contains a NUL byte")
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f {
			return fmt.Errorf("path contains control character %#02x", c)
		}
	}
	if !utf8.ValidString(p) && windows {
		return fmt.Errorf("path is not valid UTF-8")
	}
	last := p[len(p)-1]
	if last == '/' || (windows && last == '\\') {
		return fmt.Errorf("path ends with a separator (expected a file)")
	}
	if !windows {
		return nil
	}
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) || strings.HasPrefix(p, `//?/`) || strings.HasPrefix(p, `//./`) {
		return fmt.Errorf("device or extended-length path prefixes are not allowed")
	}
	vol := windowsVolume(p)
	rest := p[len(vol):]
	if vol != "" && len(vol) == 2 && vol[1] == ':' && (rest == "" || (rest[0] != '\\' && rest[0] != '/')) {
		return fmt.Errorf("drive-relative path %q is ambiguous", p)
	}
	if vol == "" && (strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/")) {
		return fmt.Errorf("root-relative path %q is ambiguous (no drive letter)", p)
	}
	for _, c := range strings.FieldsFunc(rest, func(r rune) bool { return r == '\\' || r == '/' }) {
		if err := checkWindowsComponent(c); err != nil {
			return err
		}
	}
	return nil
}

// windowsVolume returns the volume prefix of a Windows path ("C:" or
// "\\server\share"), independent of the host OS.
func windowsVolume(p string) string {
	if len(p) >= 2 && p[1] == ':' && isASCIILetter(p[0]) {
		return p[:2]
	}
	if len(p) >= 2 && isSlash(p[0]) && isSlash(p[1]) {
		// \\server\share
		i := 2
		for i < len(p) && !isSlash(p[i]) {
			i++
		}
		if i < len(p) {
			i++
			for i < len(p) && !isSlash(p[i]) {
				i++
			}
		}
		return p[:i]
	}
	return ""
}

func isSlash(c byte) bool       { return c == '\\' || c == '/' }
func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

var windowsReserved = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true, "CLOCK$": true,
}

func checkWindowsComponent(c string) error {
	if c == "." || c == ".." {
		return nil
	}
	if strings.ContainsAny(c, `<>:"|?*`) {
		if strings.Contains(c, ":") {
			return fmt.Errorf("path component %q contains ':' (alternate data streams are not allowed)", c)
		}
		return fmt.Errorf("path component %q contains a character that is invalid on Windows", c)
	}
	if strings.HasSuffix(c, ".") || strings.HasSuffix(c, " ") {
		return fmt.Errorf("path component %q ends with '.' or ' ' (Windows would silently strip it)", c)
	}
	base := c
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.ToUpper(strings.TrimRight(base, " "))
	if windowsReserved[base] {
		return fmt.Errorf("path component %q is a reserved Windows device name", c)
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9' {
		return fmt.Errorf("path component %q is a reserved Windows device name", c)
	}
	// COM and LPT followed by a superscript digit 1-3 are reserved as well.
	if r := []rune(base); len(r) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && (r[3] == '\u00B9' || r[3] == '\u00B2' || r[3] == '\u00B3') {
		return fmt.Errorf("path component %q is a reserved Windows device name", c)
	}
	return nil
}

// hasGitComponent reports whether a slash-separated relative path has a
// ".git" component (case-insensitive: ".GIT" is the same directory on
// case-insensitive file systems).
func hasGitComponent(rel string) bool {
	for _, c := range strings.Split(rel, "/") {
		if strings.EqualFold(c, ".git") {
			return true
		}
	}
	return false
}

// relSlash returns target relative to root in slash form, or ok=false when
// target is not inside root.
func relSlash(root, target string) (string, bool) {
	if !within(root, target) {
		return "", false
	}
	r, err := filepath.Rel(root, target)
	if err != nil {
		return "", false
	}
	if r == "." {
		r = ""
	}
	return filepath.ToSlash(r), true
}
