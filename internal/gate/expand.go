package gate

import (
	"errors"
	"fmt"
	"go/build"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Placeholders a check command may reference.
const (
	phFiles    = "{files}"
	phDirs     = "{dirs}"
	phPackages = "{packages}"
	phRoot     = "{root}"
)

// invocation is one process a check starts.
type invocation struct {
	dir     string // root-relative slash directory the command runs in ("." = root)
	cmdline string // expanded command line passed to the shell
	display string // the command as shown to the model: cmdline, prefixed by a cd when dir != "."
}

// expansion is the result of expanding a check's command template.
type expansion struct {
	invocations []invocation
	// skip, when set, means there is nothing for the check to run on.
	skip string
	// notes explain files left out of {packages} (shown in the report).
	notes []string
}

// expandCheck expands the check's template for its matched files.
//
// {files} are the matched files that still exist, root-relative; {dirs} the
// unique existing directories of the matched files ("." for the root);
// {root} the absolute root. Every item is quoted for dialect and the items
// are space-separated.
//
// {packages} lists exact Go package patterns, one per touched package
// directory ("." for a module root, "./dir" otherwise) rather than "./dir/...",
// so only the packages the turn touched are vetted and tested. A change to
// go.mod, go.sum, go.work or go.work.sum stands for the whole module ("./...").
// Patterns are grouped by module: the module rooted at root runs in root, and
// each nested module (a directory with its own go.mod) gets its own
// invocation in that directory, where its {files} and {dirs} are relative to
// the module directory too. A directory still contributes its package when
// the changed file was deleted, as long as it has buildable Go files left.
// Files the go tool ignores (paths through testdata, vendor, or a directory
// whose name starts with "." or "_"), files outside any module under root,
// directories that cannot be import paths (see validImportDir) and
// directories whose files are all excluded by build constraints are left out
// with a note, so a pattern the go tool rejects is never produced.
func expandCheck(template, root, dialect string, files []string) (expansion, error) {
	uses := func(ph string) bool { return strings.Contains(template, ph) }
	if !uses(phPackages) {
		inv, skip, err := expandOne(template, root, ".", dialect, files, nil)
		if err != nil {
			return expansion{}, err
		}
		if skip != "" {
			return expansion{skip: skip}, nil
		}
		return expansion{invocations: []invocation{inv}}, nil
	}
	mods, notes := goPackages(root, files)
	if len(mods) == 0 {
		skip := "no Go packages to check"
		if len(notes) > 0 {
			skip += ": " + strings.Join(notes, "; ")
		}
		return expansion{skip: skip, notes: notes}, nil
	}
	var exp expansion
	exp.notes = notes
	var skips []string
	for _, m := range mods {
		inv, skip, err := expandOne(template, root, m.dir, dialect, m.files, m.patterns)
		if err != nil {
			return expansion{}, err
		}
		if skip != "" {
			skips = append(skips, skip)
			continue
		}
		exp.invocations = append(exp.invocations, inv)
	}
	if len(exp.invocations) == 0 {
		exp.skip = strings.Join(skips, "; ")
	}
	return exp, nil
}

// expandOne expands template for one working directory. files are
// root-relative; in {files} and {dirs} they are made relative to dir.
func expandOne(template, root, dir, dialect string, files, packages []string) (invocation, string, error) {
	var existing, dirs []string
	seenDir := map[string]bool{}
	for _, f := range files {
		if relIsFile(root, f) {
			existing = append(existing, relToDir(dir, f))
		}
		d := path.Dir(f)
		if !seenDir[d] && relIsDir(root, d) {
			seenDir[d] = true
			dirs = append(dirs, relToDir(dir, d))
		}
	}
	sort.Strings(dirs)
	uses := func(ph string) bool { return strings.Contains(template, ph) }
	if uses(phFiles) && len(existing) == 0 {
		return invocation{}, "every matched file was deleted; nothing to check", nil
	}
	if uses(phDirs) && len(dirs) == 0 {
		return invocation{}, "no directory of the matched files exists any more", nil
	}
	var pairs []string
	add := func(ph string, items []string) error {
		if !uses(ph) {
			return nil
		}
		q, err := quoteList(dialect, items)
		if err != nil {
			return err
		}
		pairs = append(pairs, ph, q)
		return nil
	}
	if err := add(phFiles, existing); err != nil {
		return invocation{}, "", err
	}
	if err := add(phDirs, dirs); err != nil {
		return invocation{}, "", err
	}
	if err := add(phPackages, packages); err != nil {
		return invocation{}, "", err
	}
	if err := add(phRoot, []string{root}); err != nil {
		return invocation{}, "", err
	}
	// One pass: text inserted for one placeholder is never re-scanned, so a
	// file literally named "{root}" stays a file name.
	cmdline := strings.NewReplacer(pairs...).Replace(template)
	return invocation{dir: dir, cmdline: cmdline, display: displayInDir(dialect, dir, cmdline)}, "", nil
}

// relToDir makes the root-relative slash path p relative to the root-relative
// directory dir (p must be dir or beneath it).
func relToDir(dir, p string) string {
	if dir == "." {
		return p
	}
	if p == dir {
		return "."
	}
	return strings.TrimPrefix(p, dir+"/")
}

// goModule is one Go module touched by the matched files.
type goModule struct {
	dir      string   // root-relative module directory ("." = root)
	patterns []string // package patterns relative to dir
	files    []string // matched files inside the module (root-relative)
}

// goModFiles stand for the whole module when changed.
var goModFiles = map[string]bool{"go.mod": true, "go.sum": true, "go.work": true, "go.work.sum": true}

// goPackages groups the matched files into modules and package patterns. The
// module rooted at root (if any) comes first, then nested modules by path.
func goPackages(root string, files []string) ([]goModule, []string) {
	modOf := map[string]string{} // directory -> module dir ("" = none)
	var findMod func(dir string) string
	findMod = func(dir string) string {
		if m, ok := modOf[dir]; ok {
			return m
		}
		m := ""
		if relIsFile(root, path.Join(dir, "go.mod")) {
			m = dir
		} else if dir != "." {
			m = findMod(path.Dir(dir))
		}
		modOf[dir] = m
		return m
	}
	byMod := map[string]*goModule{}
	pkgSeen := map[string]map[string]bool{}
	var notes []string
	for _, f := range files {
		dir := path.Dir(f)
		if ignoredByGo(f) {
			notes = append(notes, f+": ignored by the go tool (testdata, vendor, or a directory starting with . or _)")
			continue
		}
		mod := findMod(dir)
		if mod == "" {
			notes = append(notes, f+": not inside a Go module under the root")
			continue
		}
		m := byMod[mod]
		if m == nil {
			m = &goModule{dir: mod}
			byMod[mod] = m
			pkgSeen[mod] = map[string]bool{}
		}
		m.files = append(m.files, f)
		var pattern string
		if goModFiles[path.Base(f)] && dir == mod {
			pattern = "./..."
		} else {
			rel := relToDir(mod, dir)
			if !validImportDir(rel) {
				notes = append(notes, f+": directory is not a valid Go import path")
				continue
			}
			if why := buildableGoDir(root, dir); why != "" {
				notes = append(notes, f+": "+why)
				continue
			}
			pattern = "./" + rel
			if pattern == "./." {
				pattern = "."
			}
		}
		if !pkgSeen[mod][pattern] {
			pkgSeen[mod][pattern] = true
			m.patterns = append(m.patterns, pattern)
		}
	}
	var out []goModule
	for _, m := range byMod {
		if len(m.patterns) == 0 {
			continue
		}
		if pkgSeen[m.dir]["./..."] {
			m.patterns = []string{"./..."}
		}
		sort.Strings(m.patterns)
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].dir == ".") != (out[j].dir == ".") {
			return out[i].dir == "."
		}
		return out[i].dir < out[j].dir
	})
	return out, notes
}

// ignoredByGo reports whether the go tool ignores the root-relative file f
// in package patterns: a path element "testdata" or "vendor", or a directory
// whose name starts with "." or "_".
func ignoredByGo(f string) bool {
	parts := strings.Split(f, "/")
	for _, el := range parts[:len(parts)-1] {
		if el == "testdata" || el == "vendor" || strings.HasPrefix(el, ".") || strings.HasPrefix(el, "_") {
			return true
		}
	}
	return false
}

// validImportDir reports whether the module-relative slash directory rel can
// be part of a Go import path. The go tool rejects package directories with
// other characters (a space, for instance) even inside "./...", so they are
// never passed to it. The rule is golang.org/x/mod/module's for import paths:
// ASCII letters, digits and "-._~+", and no element ending in ".".
func validImportDir(rel string) bool {
	if rel == "." {
		return true
	}
	for _, el := range strings.Split(rel, "/") {
		if el == "" || strings.HasSuffix(el, ".") {
			return false
		}
		for _, r := range el {
			ok := r == '-' || r == '.' || r == '_' || r == '~' || r == '+' ||
				(r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')
			if !ok {
				return false
			}
		}
	}
	return true
}

// buildableGoDir returns "" when the root-relative directory dir holds Go
// files the go tool would build for this platform, and otherwise why not.
// Other import problems (syntax errors, mixed package names) are left for the
// go tool to report as real failures.
func buildableGoDir(root, dir string) string {
	abs := filepath.Join(root, filepath.FromSlash(dir))
	if !dirExists(abs) {
		return "directory no longer exists"
	}
	_, err := build.Default.ImportDir(abs, 0)
	var noGo *build.NoGoError
	if errors.As(err, &noGo) {
		return fmt.Sprintf("no buildable Go files in %s for %s/%s", dir, build.Default.GOOS, build.Default.GOARCH)
	}
	return ""
}
