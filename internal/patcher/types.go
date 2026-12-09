package patcher

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Op is the kind of change made to one file.
type Op string

const (
	OpAdd    Op = "add"
	OpUpdate Op = "update"
	OpDelete Op = "delete"
)

// Patch formats reported in Patch.Format.
const (
	FormatApplyPatch = "apply_patch"
	FormatUnified    = "unified"
)

// DefaultMaxFileBytes is the per-file size limit used when
// Options.MaxFileBytes is zero.
const DefaultMaxFileBytes int64 = 8 << 20

// Hunk is one contiguous change inside an updated file.
type Hunk struct {
	// Context is the text after "@@ " (apply_patch; stacked "@@" lines are
	// joined with "\n") or the heading after the second "@@" of a unified
	// hunk header. It is used to disambiguate repeated code.
	Context string
	// OldStart is the 1-based old line number of a unified hunk (0 = unknown).
	OldStart int
	Lines    []Line
	// EndOfFile is set by "*** End of File" and by unified
	// "\ No newline at end of file" markers: the hunk must end at EOF.
	EndOfFile bool
	// OldMissingNewline / NewMissingNewline record a unified
	// "\ No newline at end of file" marker after the old-side / new-side last
	// line of the hunk.
	OldMissingNewline bool
	NewMissingNewline bool
}

// Line is one hunk line: Kind is ' ' (context), '-' (removed) or '+' (added).
type Line struct {
	Kind byte
	Text string
}

// FileChange is one file operation of a patch.
type FileChange struct {
	Op      Op
	Path    string // as written in the patch (relative or absolute)
	MoveTo  string // rename target for OpUpdate ("" = none)
	Hunks   []Hunk // OpUpdate hunks; for unified OpDelete, the deleted content
	Content string // full content for OpAdd
}

// Patch is a parsed patch.
type Patch struct {
	Format string // "apply_patch" | "unified"
	Files  []FileChange
}

// Options configures path resolution and write boundaries.
type Options struct {
	Root          string   // workspace (or worktree) root; relative patch paths resolve here (or Cwd if set)
	Cwd           string   // base for relative patch paths; relative values are joined to Root
	WritableRoots []string // absolute; default [Root]
	DenyWrite     []string // doublestar globs (relative to Root and to each writable root) or absolute paths
	MaxFileBytes  int64    // default 8 MiB per file
}

// PlannedFile is one verified file change.
type PlannedFile struct {
	Op       Op
	Path     string      // absolute, symlink-resolved target
	MoveTo   string      // absolute, symlink-resolved
	Existed  bool        // the file existed at Verify time (update/delete)
	Mode     os.FileMode // permission bits: preserved for updates; 0644 for adds
	Old, New []byte
	OldHash  string // hex sha256 of Old ("" for adds); TOCTOU check at Apply
	Added    int
	Removed  int
	Diff     string // unified diff for this file
}

// Plan is the verified, fully computed result of a patch. Nothing has been
// written yet.
type Plan struct {
	Files          []PlannedFile
	Added, Removed int
	Diff           string // combined unified diff
}

// Hooks are callbacks invoked by Apply.
type Hooks struct {
	// BeforeApply runs after the TOCTOU re-check and before the first write;
	// the daemon snapshots originals (including deletions) into shadow git.
	// An error aborts Apply before anything is written.
	BeforeApply func(plan *Plan) error
}

// Result describes an applied plan.
type Result struct {
	Files          []FileResult
	Added, Removed int
	Diff           string
}

// FileResult describes one applied file change.
type FileResult struct {
	Op           Op
	Path, MoveTo string
	Added        int
	Removed      int
}

var (
	// ErrOutsideRoot: the path resolves outside every writable root.
	ErrOutsideRoot = errors.New("patcher: path outside writable roots")
	// ErrDenied: the path is protected (.git internals, DenyWrite, symlink,
	// non-regular file, invalid name, size limit, binary file).
	ErrDenied = errors.New("patcher: write denied")
	// ErrConflict: the patch does not apply to the current files (hunk not
	// found or ambiguous, add over an existing file, missing file, ...).
	ErrConflict = errors.New("patcher: patch does not apply")
	// ErrStale: a file or path changed between Verify and Apply.
	ErrStale = errors.New("patcher: files changed since verify")
	// ErrInvalidPatch: the patch text is malformed (see *ParseError).
	ErrInvalidPatch = errors.New("patcher: invalid patch")
)

// ParseError reports malformed patch text.
type ParseError struct {
	Line int // 1-based line number in the input (0 = whole input)
	Msg  string
}

func (e *ParseError) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("patcher: parse error at line %d: %s", e.Line, e.Msg)
	}
	return "patcher: parse error: " + e.Msg
}

// Unwrap makes errors.Is(err, ErrInvalidPatch) true.
func (e *ParseError) Unwrap() error { return ErrInvalidPatch }

// VerifyError lists every problem found by Verify.
type VerifyError struct{ Problems []Problem }

// Problem is one failing file or hunk.
type Problem struct {
	Path    string // path as written in the patch
	Hunk    int    // 1-based hunk index within the file; 0 = file-level problem
	Reason  string
	Nearest string // closest region of the file for a hunk that did not match

	err error // sentinel classification (ErrOutsideRoot, ErrDenied, ...)
}

// Err returns the sentinel error that classifies the problem (nil if none).
func (p Problem) Err() error { return p.err }

func (e *VerifyError) Error() string {
	var b strings.Builder
	if len(e.Problems) == 1 {
		b.WriteString("patcher: verify failed: ")
	} else {
		fmt.Fprintf(&b, "patcher: verify failed (%d problems):", len(e.Problems))
	}
	for _, p := range e.Problems {
		if len(e.Problems) > 1 {
			b.WriteString("\n- ")
		}
		b.WriteString(p.Path)
		if p.Hunk > 0 {
			fmt.Fprintf(&b, " (hunk %d)", p.Hunk)
		}
		b.WriteString(": ")
		b.WriteString(p.Reason)
		if p.Nearest != "" {
			b.WriteString("\n  nearest match:\n")
			b.WriteString(indent(p.Nearest, "    "))
		}
	}
	return b.String()
}

// Unwrap returns the distinct sentinel errors of all problems, so that
// errors.Is(err, ErrOutsideRoot) etc. work on a *VerifyError.
func (e *VerifyError) Unwrap() []error {
	var out []error
	seen := map[error]bool{}
	for _, p := range e.Problems {
		if p.err != nil && !seen[p.err] {
			seen[p.err] = true
			out = append(out, p.err)
		}
	}
	return out
}

// ApplyError reports a failed Apply.
type ApplyError struct {
	Op   Op
	Path string // absolute path of the failing file
	Err  error  // cause
	// Written is false when the failure happened before the first write.
	Written bool
	// RolledBack is true when nothing was written or every applied step was
	// undone; false means the workspace may be partially patched.
	RolledBack   bool
	RollbackErrs []error
}

func (e *ApplyError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "patcher: apply failed")
	if e.Path != "" {
		fmt.Fprintf(&b, " at %s %s", e.Op, e.Path)
	}
	fmt.Fprintf(&b, ": %v", e.Err)
	switch {
	case !e.Written:
		b.WriteString("; nothing was written")
	case e.RolledBack:
		b.WriteString("; all changes were rolled back")
	default:
		b.WriteString("; ROLLBACK INCOMPLETE, the workspace may be partially patched:")
		for _, re := range e.RollbackErrs {
			b.WriteString("\n- ")
			b.WriteString(re.Error())
		}
	}
	return b.String()
}

func (e *ApplyError) Unwrap() error { return e.Err }

func indent(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}
