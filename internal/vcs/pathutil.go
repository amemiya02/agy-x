package vcs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	"github.com/amemiya02/agy-x/internal/paths"
)

const isWindows = runtime.GOOS == "windows"

func isHexOID(s string) bool {
	if len(s) != 40 {
		return false
	}
	return isHex(s)
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return s != ""
}

// validTreePath rejects repository paths that must never be written into the
// workspace: absolute or non-canonical paths, ".." components, anything named
// .git (including HFS/NTFS aliases) and the .agy-x state directory.
func validTreePath(p string) error { return validatePath(p, isWindows) }

func validatePath(p string, win bool) error {
	if p == "" {
		return errors.New("empty path")
	}
	if strings.ContainsRune(p, 0) {
		return errors.New("path contains NUL")
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return errors.New("path is not relative")
	}
	for i, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." {
			return fmt.Errorf("path component %q not allowed", c)
		}
		if isDotGit(c, win) {
			return errors.New("path contains a .git component")
		}
		if i == 0 && isStateDir(c, win) {
			return errors.New("path is inside the .agy-x state directory")
		}
		if win {
			if err := windowsComponent(c); err != nil {
				return err
			}
		}
	}
	return nil
}

// hfsIgnorable reports code points HFS+ drops when comparing names.
func hfsIgnorable(r rune) bool {
	return r >= 0x200c && r <= 0x200f || r >= 0x202a && r <= 0x202e ||
		r >= 0x206a && r <= 0x206f || r == 0xfeff
}

func foldName(c string, win bool) string {
	c = strings.Map(func(r rune) rune {
		if hfsIgnorable(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, c)
	if win {
		c = strings.TrimRight(c, ". ")
	}
	return c
}

func isDotGit(c string, win bool) bool {
	f := foldName(c, win)
	return f == ".git" || (win && f == "git~1")
}

func isStateDir(c string, win bool) bool {
	return foldName(c, win) == strings.ToLower(paths.WorkspaceDirName)
}

var windowsReserved = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true, "conin$": true, "conout$": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

func windowsComponent(c string) error {
	for _, r := range c {
		if r < 0x20 || strings.ContainsRune(`<>:"|?*\`, r) {
			return fmt.Errorf("path component %q is not valid on Windows", c)
		}
	}
	if strings.HasSuffix(c, ".") || strings.HasSuffix(c, " ") {
		return fmt.Errorf("path component %q is not valid on Windows", c)
	}
	base, _, _ := strings.Cut(strings.ToLower(c), ".")
	if windowsReserved[strings.TrimRight(base, " ")] {
		return fmt.Errorf("path component %q is a reserved device name", c)
	}
	return nil
}

// matchFilter reports whether rel equals one of the filters or lies below one.
func matchFilter(rel string, filter []string) bool {
	if len(filter) == 0 {
		return true
	}
	for _, f := range filter {
		if rel == f || strings.HasPrefix(rel, f+"/") {
			return true
		}
	}
	return false
}

// evalExisting resolves symlinks in the longest existing prefix of p and
// appends the remaining (non-existent) components.
func evalExisting(p string) (string, error) {
	p = filepath.Clean(p)
	rest := ""
	cur := p
	for {
		if _, err := os.Lstat(cur); err == nil {
			r, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			if rest == "" {
				return r, nil
			}
			return filepath.Join(r, rest), nil
		} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) && !isNotDirErr(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p, nil
		}
		if rest == "" {
			rest = filepath.Base(cur)
		} else {
			rest = filepath.Join(filepath.Base(cur), rest)
		}
		cur = parent
	}
}

func isNotDirErr(err error) bool {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return strings.Contains(strings.ToLower(pe.Err.Error()), "not a directory")
	}
	return false
}

// relInput maps a caller-supplied path (absolute, or relative to the
// workspace) to a workspace-relative slash path. The parent directory is
// resolved through symlinks so a path that only lexically lies inside the
// workspace but escapes through a symlinked directory is rejected. The last
// component is never resolved: a symlink there is the object of interest.
func (s *Shadow) relInput(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("vcs: empty path")
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		if isWindows && (filepath.VolumeName(p) != "" || strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/")) {
			return "", fmt.Errorf("%w: %s", ErrOutsideWorkspace, p)
		}
		abs = filepath.Join(s.ws, p)
	}
	if abs == s.ws {
		return "", fmt.Errorf("vcs: %s is the workspace root", p)
	}
	parent, err := evalExisting(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("vcs: resolve %s: %w", p, err)
	}
	if !paths.IsWithin(s.ws, parent) {
		return "", fmt.Errorf("%w: %s", ErrOutsideWorkspace, p)
	}
	full := filepath.Join(parent, filepath.Base(abs))
	rel, err := filepath.Rel(s.ws, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s", ErrOutsideWorkspace, p)
	}
	rel = filepath.ToSlash(rel)
	if err := validTreePath(rel); err != nil {
		return "", fmt.Errorf("vcs: %s: %v", p, err)
	}
	return rel, nil
}

// normalizeFilter converts RewindOpts.Paths / Diff paths to workspace-relative
// slash paths. Unlike relInput the paths need not exist and are not resolved.
func (s *Shadow) normalizeFilter(in []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, p := range in {
		if strings.TrimSpace(p) == "" {
			continue
		}
		var rel string
		if filepath.IsAbs(p) {
			c := filepath.Clean(p)
			if !paths.IsWithin(s.ws, c) {
				// Accept a non-canonical alias of the workspace (e.g. /var vs /private/var).
				r, err := evalExisting(c)
				if err != nil || !paths.IsWithin(s.ws, r) {
					return nil, fmt.Errorf("%w: %s", ErrOutsideWorkspace, p)
				}
				c = r
			}
			r, err := filepath.Rel(s.ws, c)
			if err != nil {
				return nil, fmt.Errorf("%w: %s", ErrOutsideWorkspace, p)
			}
			rel = filepath.ToSlash(r)
		} else {
			rel = path.Clean(filepath.ToSlash(p))
		}
		rel = strings.TrimPrefix(rel, "./")
		if rel == "." || rel == "" {
			return nil, nil // the whole workspace
		}
		if rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
			return nil, fmt.Errorf("%w: %s", ErrOutsideWorkspace, p)
		}
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	return out, nil
}

// literalPathspecs turns workspace-relative paths into pathspecs that match
// literally from the top of the work tree.
func literalPathspecs(rel []string) []string {
	out := make([]string, len(rel))
	for i, r := range rel {
		out[i] = ":(top,literal)" + r
	}
	return out
}

// absPath maps a validated slash path to its location in the workspace.
func (s *Shadow) absPath(rel string) string {
	return filepath.Join(s.ws, filepath.FromSlash(rel))
}

// ancestors returns the strict ancestors of rel, outermost first.
func ancestors(rel string) []string {
	var out []string
	for i := 0; i < len(rel); i++ {
		if rel[i] == '/' {
			out = append(out, rel[:i])
		}
	}
	return out
}
