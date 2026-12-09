package worktree

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/textutil"
)

const (
	// DiffCap bounds the text Diff returns.
	DiffCap = 256 << 10
	// diffBatchBytes bounds the blob bytes one git diff invocation may have
	// to print, so a huge file cannot make the daemon buffer a huge patch.
	diffBatchBytes = 8 << 20
	// diffBatchArgBytes bounds the pathspec bytes per invocation (Windows
	// limits a command line to 32 KiB).
	diffBatchArgBytes = 16 << 10
)

var diffArgs = []string{"-c", "core.quotePath=false", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames"}

// Diff auto-commits the worktree and returns its changes relative to the
// merge base of the base ref and the worktree branch: a unified diff, or a
// --stat summary when statOnly. path ("" = everything) limits the diff to one
// root-relative path inside the worktree. The text is capped at DiffCap bytes
// with a marker saying what was left out.
func (m *Manager) Diff(ctx context.Context, ws, name string, statOnly bool, path string) (string, error) {
	if err := m.ready(); err != nil {
		return "", err
	}
	if err := validateName(name); err != nil {
		return "", err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return "", err
	}
	r, unlock, err := m.lockTree(ctx, rc, name)
	if err != nil {
		return "", err
	}
	defer unlock()
	rel, err := cleanRelPath(r.path, path)
	if err != nil {
		return "", err
	}
	head, err := m.autoCommit(ctx, rc, &r)
	if err != nil {
		return "", err
	}
	base, err := m.baseCommit(ctx, rc, &r)
	if err != nil {
		return "", err
	}
	mb, err := m.g.MergeBase(ctx, rc.top, base, head)
	if err != nil {
		return "", fmt.Errorf("worktree %s: %w", r.name, err)
	}
	var spec []string
	if rel != "" {
		spec = []string{":(literal)" + rel}
	}
	if statOnly {
		args := append(append([]string{}, diffArgs...), "--stat=160,120", mb, head, "--")
		out, err := m.g.Run(ctx, rc.top, append(args, spec...)...)
		if err != nil {
			return "", fmt.Errorf("worktree %s: diff: %w", r.name, err)
		}
		return textutil.Truncate(string(out), DiffCap), nil
	}
	return m.boundedPatch(ctx, rc.top, mb, head, spec)
}

// rawEntry is one `git diff --raw` record.
type rawEntry struct {
	path     string
	old, new string // blob OIDs (all zeros when absent)
	gitlink  bool
}

func (m *Manager) rawDiff(ctx context.Context, dir, from, to string, spec []string) ([]rawEntry, error) {
	args := append(append([]string{}, diffArgs...), "--raw", "-z", "--no-abbrev", from, to, "--")
	out, err := m.g.Run(ctx, dir, append(args, spec...)...)
	if err != nil {
		return nil, fmt.Errorf("worktree: diff --raw: %w", err)
	}
	tok := splitNul(out)
	var list []rawEntry
	for i := 0; i+1 < len(tok); i += 2 {
		f := strings.Fields(strings.TrimPrefix(tok[i], ":"))
		if len(f) < 5 {
			return nil, fmt.Errorf("worktree: malformed diff --raw record %q", tok[i])
		}
		list = append(list, rawEntry{path: tok[i+1], old: f[2], new: f[3], gitlink: f[0] == "160000" || f[1] == "160000"})
	}
	return list, nil
}

// blobSizes returns the sizes of the given objects (missing ones are absent).
func (m *Manager) blobSizes(ctx context.Context, dir string, oids []string) (map[string]int64, error) {
	if len(oids) == 0 {
		return map[string]int64{}, nil
	}
	out, err := m.runInput(ctx, dir, nil, strings.Join(oids, "\n")+"\n", "cat-file", "--batch-check=%(objectname) %(objectsize)")
	if err != nil {
		return nil, fmt.Errorf("worktree: cat-file: %w", err)
	}
	sizes := map[string]int64{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue // "<oid> missing" or the trailing empty line
		}
		if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
			sizes[f[0]] = n
		}
	}
	return sizes, nil
}

func isZeroOID(s string) bool { return strings.Trim(s, "0") == "" }

// boundedPatch produces the unified diff from..to in batches whose blob
// sizes are bounded, stops once DiffCap is reached, and appends a marker
// that names how much was left out.
func (m *Manager) boundedPatch(ctx context.Context, dir, from, to string, spec []string) (string, error) {
	entries, err := m.rawDiff(ctx, dir, from, to, spec)
	if err != nil || len(entries) == 0 {
		return "", err
	}
	var oids []string
	for _, e := range entries {
		for _, o := range []string{e.old, e.new} {
			if !isZeroOID(o) && !e.gitlink {
				oids = append(oids, o)
			}
		}
	}
	sizes, err := m.blobSizes(ctx, dir, oids)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	shown, omittedLarge := 0, 0
	var batch []string
	batchBytes, batchArgs := int64(0), 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		args := append(append([]string{}, diffArgs...), from, to, "--")
		out, err := m.g.Run(ctx, dir, append(args, batch...)...)
		if err != nil {
			return fmt.Errorf("worktree: diff: %w", err)
		}
		b.Write(out)
		shown += len(batch)
		batch, batchBytes, batchArgs = nil, 0, 0
		return nil
	}
	i := 0
	for ; i < len(entries) && b.Len() < DiffCap; i++ {
		e := entries[i]
		size := sizes[e.old] + sizes[e.new]
		if size > diffBatchBytes {
			if err := flush(); err != nil {
				return "", err
			}
			fmt.Fprintf(&b, "diff --git a/%s b/%s\n(diff of a %s change omitted: larger than %s)\n",
				e.path, e.path, textutil.HumanBytes(size), textutil.HumanBytes(diffBatchBytes))
			omittedLarge++
			continue
		}
		ps := ":(literal)" + e.path
		if len(batch) > 0 && (batchBytes+size > diffBatchBytes || batchArgs+len(ps) > diffBatchArgBytes) {
			if err := flush(); err != nil {
				return "", err
			}
			if b.Len() >= DiffCap {
				break
			}
		}
		batch = append(batch, ps)
		batchBytes += size
		batchArgs += len(ps) + 1
	}
	if err := flush(); err != nil {
		return "", err
	}
	if b.Len() <= DiffCap && shown+omittedLarge == len(entries) {
		return b.String(), nil
	}
	return capPatch(b.String(), len(entries)), nil
}

// capPatch cuts text to fit DiffCap together with a truncation marker,
// preferring a line boundary. files is the number of changed files; the
// marker counts those whose diff header did not make it into the result.
func capPatch(text string, files int) string {
	const reserve = 160 // room for the marker
	keep := DiffCap - reserve
	if keep > len(text) {
		keep = len(text)
	}
	for keep < len(text) && keep > 0 && !utf8.RuneStart(text[keep]) {
		keep--
	}
	if nl := strings.LastIndexByte(text[:keep], '\n'); nl > keep/2 {
		keep = nl + 1
	}
	shown := strings.Count("\n"+text[:keep], "\ndiff --git ")
	return text[:keep] + fmt.Sprintf("\n…[diff truncated at %s: %d bytes cut, %d of %d files not shown]…\n",
		textutil.HumanBytes(DiffCap), len(text)-keep, files-shown, files)
}
