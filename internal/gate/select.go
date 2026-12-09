package gate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// walkSkipDirs are directories never descended into when listing every
// project file outside a git repository (in.All without git).
var walkSkipDirs = map[string]bool{
	".git": true, ".agy-x": true, ".hg": true, ".svn": true,
	"node_modules": true, "vendor": true, "target": true,
	"__pycache__": true, ".venv": true, "venv": true, ".tox": true,
	".mypy_cache": true, ".ruff_cache": true, ".pytest_cache": true,
}

// maxWalkFiles bounds the file list of an in.All run outside git.
const maxWalkFiles = 100000

// resolveScope returns the root-relative, sorted, de-duplicated files the run
// is scoped to. in.All lists every project file (git ls-files when Root is in
// a git work tree, else a directory walk); otherwise in.Changed is used, or
// git's changed files when it is nil.
func resolveScope(ctx context.Context, root string, in Input) ([]string, error) {
	var raw []string
	switch {
	case in.All:
		files, err := listAllFiles(ctx, root)
		if err != nil {
			return nil, err
		}
		raw = files
	case in.Changed != nil:
		raw = in.Changed
	default:
		files, err := gitChangedFiles(ctx, root)
		if err != nil {
			return nil, err
		}
		raw = files
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		rel, ok := cleanRel(root, p)
		if !ok || seen[rel] {
			continue
		}
		seen[rel] = true
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

// gitChangedFiles returns git's changed files (tracked changes vs HEAD and
// untracked non-ignored files) relative to root. Git reports paths relative
// to the work-tree top, which is an ancestor of root when the workspace is a
// subdirectory of a repository; files outside root are dropped.
func gitChangedFiles(ctx context.Context, root string) ([]string, error) {
	g, err := vcs.FindGit()
	if err != nil {
		return nil, fmt.Errorf("gate: changed files: %w", err)
	}
	files, err := g.ChangedFiles(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("gate: changed files: %w", err)
	}
	top, err := g.Toplevel(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("gate: changed files: %w", err)
	}
	if t, err := canonicalExisting(top); err == nil {
		top = t
	}
	prefix, ok := relTo(top, root)
	if !ok {
		return nil, fmt.Errorf("gate: changed files: %s is not inside work tree %s", root, top)
	}
	prefix = filepath.ToSlash(prefix)
	var out []string
	for _, f := range files {
		switch {
		case prefix == ".":
			out = append(out, f)
		case strings.HasPrefix(f, prefix+"/"):
			out = append(out, strings.TrimPrefix(f, prefix+"/"))
		}
	}
	return out, nil
}

// listAllFiles lists the existing project files under root: tracked and
// untracked non-ignored files when root is inside a git work tree, otherwise
// a walk that skips VCS, dependency and cache directories.
func listAllFiles(ctx context.Context, root string) ([]string, error) {
	if g, err := vcs.FindGit(); err == nil {
		// ls-files prints paths relative to its working directory and lists
		// only files beneath it.
		out, err := g.Run(ctx, root, "-c", "core.quotepath=false", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
		if err == nil {
			var files []string
			for _, rec := range bytes.Split(out, []byte{0}) {
				if len(rec) == 0 {
					continue
				}
				f := string(rec)
				// --cached lists tracked files deleted from the work tree.
				if relIsFile(root, f) {
					files = append(files, f)
				}
			}
			return files, nil
		}
		if !errors.Is(err, vcs.ErrNotRepository) && !isNotRepo(err) {
			return nil, fmt.Errorf("gate: list files: %w", err)
		}
	}
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != root && walkSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		if len(files) > maxWalkFiles {
			return fmt.Errorf("gate: more than %d files under %s; run the gate on changed files instead", maxWalkFiles, root)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// isNotRepo recognises git's "not a git repository" failure from a raw Run.
func isNotRepo(err error) bool {
	var ge *vcs.GitError
	if errors.As(err, &ge) {
		return strings.Contains(strings.ToLower(ge.Stderr), "not a git repository")
	}
	return false
}

// plannedCheck is one configured check chosen for this run.
type plannedCheck struct {
	check config.GateCheck
	files []string // scope files matching the check's globs
	// skip, when set, is why the check does not run (it is reported as
	// skipped without starting a process).
	skip string
	// invalid, when set, is a configuration problem reported as an error.
	invalid string
}

// selectChecks picks the checks for a run, in configuration order. A check
// is selected when it is enabled, allowed for profile, and at least one scope
// file matches its globs; a selected check whose require_file is missing is
// reported as skipped. Checks named in only are reported (as skipped, with
// the reason) even when disabled, excluded by profile or unmatched, so an
// explicit request never disappears silently. An unknown name in only is an
// error.
func selectChecks(checks []config.GateCheck, profile, root string, files []string, only []string) ([]plannedCheck, error) {
	named := map[string]bool{}
	if len(only) > 0 {
		known := map[string]bool{}
		for _, c := range checks {
			known[c.Name] = true
		}
		var unknown []string
		for _, n := range only {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			if !known[n] {
				unknown = append(unknown, n)
			}
			named[n] = true
		}
		if len(unknown) > 0 {
			names := make([]string, 0, len(checks))
			for _, c := range checks {
				names = append(names, c.Name)
			}
			return nil, fmt.Errorf("gate: unknown check(s) %s (configured: %s)", strings.Join(unknown, ", "), strings.Join(names, ", "))
		}
	}
	var out []plannedCheck
	for _, c := range checks {
		explicit := named[c.Name]
		if len(named) > 0 && !explicit {
			continue
		}
		if c.Disabled {
			if explicit {
				out = append(out, plannedCheck{check: c, skip: "disabled in configuration"})
			}
			continue
		}
		if len(c.Profiles) > 0 && !contains(c.Profiles, profile) {
			if explicit {
				out = append(out, plannedCheck{check: c, skip: fmt.Sprintf("not enabled for profile %q (profiles: %s)", profile, strings.Join(c.Profiles, ", "))})
			}
			continue
		}
		matched, err := matchFiles(c.Match, files)
		if err != nil {
			out = append(out, plannedCheck{check: c, invalid: err.Error()})
			continue
		}
		if len(matched) == 0 {
			if explicit {
				out = append(out, plannedCheck{check: c, skip: fmt.Sprintf("no files in scope match %s", strings.Join(c.Match, " "))})
			}
			continue
		}
		p := plannedCheck{check: c, files: matched}
		if rf := strings.TrimSpace(c.RequireFile); rf != "" {
			rel, ok := cleanRel(root, rf)
			if !ok || !relExists(root, rel) {
				p.skip = fmt.Sprintf("require_file %s not found at the root", rf)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// matchFiles returns the files matching any of the doublestar patterns.
// Patterns are matched against root-relative slash paths; "**/" matches zero
// or more directories, so "**/*.go" also matches "main.go".
func matchFiles(patterns []string, files []string) ([]string, error) {
	var valid []string
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		p = strings.TrimPrefix(p, "./")
		if !doublestar.ValidatePattern(p) {
			return nil, fmt.Errorf("invalid match pattern %q", p)
		}
		valid = append(valid, p)
	}
	var out []string
	for _, f := range files {
		for _, p := range valid {
			if ok, _ := doublestar.Match(p, f); ok {
				out = append(out, f)
				break
			}
		}
	}
	return out, nil
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// dirExists reports whether dir exists and is a directory.
func dirExists(dir string) bool {
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}
