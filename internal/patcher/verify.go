package patcher

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// unit is one planned file: possibly several FileChanges of the patch merged
// (repeated updates of one file, or delete followed by add).
type unit struct {
	index    int // position of the first FileChange in the patch
	op       Op
	path     string // as written (for problems)
	src, dst *target
	base     *string  // starting content for add / replacement
	stages   [][]Hunk // hunk lists applied in order
	delHunks []Hunk   // unified delete: expected content
	replaced bool     // delete + add of the same path
}

// pathKey identifies a file for collision detection; case-folded where the
// default file systems are case-insensitive.
func pathKey(p string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(p)
	}
	return p
}

// Verify resolves every path, enforces boundaries (EvalSymlinks on deepest
// existing ancestor; reject outside WritableRoots, DenyWrite, .git internals,
// paths through symlinks that leave the root, NUL bytes, device files),
// checks existence (add must not exist, update/delete must exist and be a
// regular file), applies all hunks in memory (seek: exact → trailing-whitespace
// → whitespace-insensitive → unicode-punctuation-normalised; ambiguous matches
// are an error), and returns a complete Plan or a *VerifyError listing every
// failing file/hunk with the nearest matching context. Nothing is written.
func Verify(p *Patch, opts Options) (*Plan, error) {
	if p == nil || len(p.Files) == 0 {
		return nil, errors.New("patcher: patch contains no file changes")
	}
	unified := false
	switch p.Format {
	case FormatUnified:
		unified = true
	case FormatApplyPatch, "":
	default:
		return nil, fmt.Errorf("patcher: unknown patch format %q", p.Format)
	}
	e, err := newEnv(opts)
	if err != nil {
		return nil, err
	}
	type indexed struct {
		index int
		p     Problem
	}
	var probs []indexed
	var cur int
	report := func(pr *Problem) { probs = append(probs, indexed{cur, *pr}) }

	var units []*unit
	type owner struct {
		u     *unit
		final bool // the unit leaves a file at this key
	}
	byKey := map[string]owner{}
	for i := range p.Files {
		cur = i
		fc := &p.Files[i]
		switch fc.Op {
		case OpAdd, OpDelete, OpUpdate:
		default:
			report(problem(fc.Path, ErrInvalidPatch, "unknown operation %q", fc.Op))
			continue
		}
		if fc.MoveTo != "" && fc.Op != OpUpdate {
			report(problem(fc.Path, ErrInvalidPatch, "MoveTo is only valid for updates"))
			continue
		}
		if fc.Op == OpUpdate && len(fc.Hunks) == 0 && fc.MoveTo == "" {
			report(problem(fc.Path, ErrInvalidPatch, "update without hunks"))
			continue
		}
		src, pr := e.resolve(fc.Path)
		if pr != nil {
			report(pr)
			continue
		}
		var dst *target
		if fc.MoveTo != "" {
			if dst, pr = e.resolve(fc.MoveTo); pr != nil {
				pr.Path = fc.Path
				pr.Reason = "move target " + pr.Reason
				report(pr)
				continue
			}
			if dst.real == src.real {
				dst = nil
			}
		}
		k := pathKey(src.real)
		if o, ok := byKey[k]; ok {
			u := o.u
			switch {
			case fc.Op == OpUpdate && dst == nil && o.final && u.op != OpDelete:
				u.stages = append(u.stages, fc.Hunks)
			case fc.Op == OpAdd && u.op == OpDelete && !u.replaced && len(u.stages) == 0:
				u.op, u.replaced = OpUpdate, true
				content := fc.Content
				u.base = &content
				byKey[k] = owner{u: u, final: true}
			default:
				report(problem(fc.Path, ErrConflict, "%s is changed by more than one operation in this patch", src.real))
			}
			continue
		}
		u := &unit{index: i, op: fc.Op, path: fc.Path, src: src, dst: dst}
		switch fc.Op {
		case OpAdd:
			content := fc.Content
			u.base = &content
		case OpUpdate:
			u.stages = append(u.stages, fc.Hunks)
		case OpDelete:
			u.delHunks = fc.Hunks
		}
		byKey[k] = owner{u: u, final: fc.Op != OpDelete && dst == nil}
		if dst != nil {
			dk := pathKey(dst.real)
			if _, taken := byKey[dk]; taken {
				report(problem(fc.Path, ErrConflict, "move target %s is changed by more than one operation in this patch", dst.real))
				continue
			}
			byKey[dk] = owner{u: u, final: true}
		}
		units = append(units, u)
	}

	// A path inside another changed path cannot be applied (x and x/y), and
	// two spellings of one existing file (case or Unicode variants) must not
	// be planned twice.
	type touched struct {
		key, real string
		fi        fs.FileInfo
		u         *unit
	}
	var all []touched
	for _, u := range units {
		all = append(all, touched{pathKey(u.src.real), u.src.real, u.src.fi, u})
		if u.dst != nil {
			all = append(all, touched{pathKey(u.dst.real), u.dst.real, nil, u})
		}
	}
	bad := map[*unit]bool{}
	sep := string(filepath.Separator)
	for i, a := range all {
		for j, b := range all {
			switch {
			case i == j || bad[b.u]:
			case strings.HasPrefix(b.key, a.key+sep):
				bad[b.u] = true
				probs = append(probs, indexed{b.u.index, *problem(b.u.path, ErrConflict, "%s is inside %s, which this patch also changes", b.real, a.real)})
			case j > i && a.u != b.u && a.fi != nil && b.fi != nil && os.SameFile(a.fi, b.fi):
				bad[b.u] = true
				probs = append(probs, indexed{b.u.index, *problem(b.u.path, ErrConflict, "%s and %s are the same file", b.real, a.real)})
			}
		}
	}

	plan := &Plan{}
	for _, u := range units {
		if bad[u] {
			continue
		}
		pf, uprobs := e.planUnit(u, unified)
		if len(uprobs) > 0 {
			for _, up := range uprobs {
				probs = append(probs, indexed{u.index, up})
			}
			continue
		}
		plan.Files = append(plan.Files, *pf)
		plan.Added += pf.Added
		plan.Removed += pf.Removed
	}
	if len(probs) > 0 {
		sort.SliceStable(probs, func(a, b int) bool { return probs[a].index < probs[b].index })
		ve := &VerifyError{}
		for _, ip := range probs {
			ve.Problems = append(ve.Problems, ip.p)
		}
		return nil, ve
	}
	var b strings.Builder
	for _, pf := range plan.Files {
		b.WriteString(pf.Diff)
	}
	plan.Diff = b.String()
	return plan, nil
}

func (e *env) planUnit(u *unit, unified bool) (*PlannedFile, []Problem) {
	fail := func(kind error, format string, args ...any) (*PlannedFile, []Problem) {
		return nil, []Problem{*problem(u.path, kind, format, args...)}
	}
	pf := &PlannedFile{Op: u.op, Path: u.src.real}
	var old []byte
	if u.op == OpAdd {
		if u.src.exists() {
			return fail(ErrConflict, "cannot add %s: the file already exists", u.src.real)
		}
		pf.Mode = 0o644
	} else {
		if !u.src.exists() {
			return fail(ErrConflict, "%s does not exist", u.src.real)
		}
		data, fi, err := readTarget(u.src, e.max)
		if err != nil {
			return fail(classifyIOError(err), "cannot read %s: %v", u.src.real, err)
		}
		old = data
		pf.Existed = true
		pf.Mode = fi.Mode().Perm()
		pf.Old = old
		pf.OldHash = hashBytes(old)
	}
	if u.dst != nil {
		if u.dst.exists() {
			return fail(ErrConflict, "cannot move %s to %s: the target already exists", u.src.real, u.dst.real)
		}
		pf.MoveTo = u.dst.real
	}

	switch u.op {
	case OpDelete:
		if len(u.delHunks) > 0 {
			rest, herrs := applyHunks(old, u.delHunks, unified)
			if len(herrs) > 0 || len(rest) != 0 {
				return fail(ErrConflict, "the file's content does not match the deletion in the patch")
			}
		}
	default:
		var content []byte
		switch {
		case u.base != nil:
			content = []byte(*u.base)
		default:
			if bytes.IndexByte(old, 0) >= 0 {
				return fail(ErrDenied, "%s is a binary file; text hunks cannot be applied", u.src.real)
			}
			content = old
		}
		var probs []Problem
		hunkNo := 0
		for _, st := range u.stages {
			next, herrs := applyHunks(content, st, unified)
			for _, he := range herrs {
				probs = append(probs, Problem{Path: u.path, Hunk: hunkNo + he.hunk, Reason: he.reason, Nearest: he.nearest, err: ErrConflict})
			}
			hunkNo += len(st)
			if len(herrs) > 0 {
				break
			}
			content = next
		}
		if len(probs) > 0 {
			return nil, probs
		}
		if int64(len(content)) > e.max {
			return fail(ErrDenied, "new content of %s is %d bytes, exceeding the %d byte limit", u.src.real, len(content), e.max)
		}
		pf.New = content
	}

	oldName, newName := e.display(u.src.real), e.display(u.src.real)
	switch u.op {
	case OpAdd:
		oldName = ""
	case OpDelete:
		newName = ""
	}
	if u.dst != nil {
		newName = e.display(u.dst.real)
	}
	pf.Diff, pf.Added, pf.Removed = fileDiff(oldName, newName, pf.Old, pf.New, pf.Mode, pf.Mode)
	return pf, nil
}

// display renders an absolute path for diffs: relative to Root when inside
// it, otherwise absolute (slash-separated).
func (e *env) display(abs string) string {
	if rel, ok := relSlash(e.rootCanon, abs); ok && rel != "" {
		return rel
	}
	return filepath.ToSlash(abs)
}

// readTarget reads an existing target through os.Root handles.
func readTarget(t *target, max int64) ([]byte, fs.FileInfo, error) {
	dir, err := openDirChain(t.root, t.dirs, "", nil)
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	return readEntry(dir, t.name, max)
}

func classifyIOError(err error) error {
	switch {
	case errors.Is(err, errLinkInPath):
		return ErrOutsideRoot
	case errors.Is(err, fs.ErrNotExist):
		return ErrConflict
	}
	return ErrDenied
}
