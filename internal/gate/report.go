package gate

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/lazyre"
	"github.com/amemiya02/agy-x/internal/textutil"
)

var (
	// anchorRE finds a file:line anchor (compilers, linters, test runners):
	// "path:12", "path:12:3", or tsc/MSBuild's "path(12,3)".
	anchorRE = lazyre.New(`(?:^|[\s(\[])((?:[A-Za-z]:)?[\w./\\@+-]*[\w@+-]\.[A-Za-z0-9]+)(?::\d+|\(\d+,\d+\))`)
	// relAnchorRE matches a line that starts with a relative file:line
	// anchor; group 1 is an optional "./" (".\" on Windows), group 2 the
	// path after it.
	relAnchorRE = lazyre.New(`^(\.[/\\])?([\w@+-][\w./\\@+-]*\.[A-Za-z0-9]+):\d+`)
	// goBuildDirRE matches the go command's temporary work directories.
	goBuildDirRE = lazyre.New(`go-build\d+`)
)

// hashNormalizer returns a function that removes run-specific paths (the
// root as given and canonical, the gate directory, the per-run temp
// directory, go-build work directories) before textutil.NormalizeForHash
// removes durations, timestamps, addresses, temp paths and goroutine ids.
func hashNormalizer(root, givenRoot string, te *toolEnv) func(string) string {
	type rep struct{ from, to string }
	var reps []rep
	add := func(from, to string) {
		if from != "" && from != "/" && from != "." {
			reps = append(reps, rep{from, to})
		}
	}
	if te != nil {
		add(te.tmpDir, "<tmp>")
		add(te.gateDir, "<gate>")
	}
	add(root, "<root>")
	if abs, err := filepath.Abs(givenRoot); err == nil {
		add(filepath.Clean(abs), "<root>")
	}
	// Longest first, so a temp dir inside the gate dir is replaced whole.
	sort.SliceStable(reps, func(i, j int) bool { return len(reps[i].from) > len(reps[j].from) })
	return func(s string) string {
		for _, r := range reps {
			s = strings.ReplaceAll(s, r.from, r.to)
		}
		s = goBuildDirRE.ReplaceAllString(s, "go-build<n>")
		return textutil.NormalizeForHash(s)
	}
}

// errorHash is textutil.ShortHash over the failing checks sorted by name:
// for a failed check its name and normalized error lines (CheckResult.Output,
// line by line); for a timed-out check its name and the marker "timeout",
// because a killed process's partial output depends on when the kill landed.
// The same logical failure therefore hashes identically across retries with
// different durations, temp paths and timestamps, while a change in what
// fails, or where (file:line), changes the hash.
func errorHash(checks []CheckResult, norm func(string) string) string {
	var failing []CheckResult
	for _, c := range checks {
		if c.Status == StatusFail || c.Status == StatusTimeout {
			failing = append(failing, c)
		}
	}
	if len(failing) == 0 {
		return ""
	}
	sort.SliceStable(failing, func(i, j int) bool { return failing[i].Name < failing[j].Name })
	var b strings.Builder
	for _, c := range failing {
		b.WriteString("check ")
		b.WriteString(c.Name)
		b.WriteByte('\n')
		if c.Status == StatusTimeout {
			b.WriteString("timeout\n")
			continue
		}
		for _, l := range strings.Split(c.Output, "\n") {
			if n := norm(l); n != "" {
				b.WriteString(n)
				b.WriteByte('\n')
			}
		}
	}
	return textutil.ShortHash(b.String())
}

// buildReport renders the model-facing report, at most max bytes: a status
// line, then the file:line lines of failing checks inside the root, then one
// summary line per check (status, exit code, duration, reason and the exact
// command), then the remaining error output of failing and erroring checks.
// The summary is always kept; the file:line block and the details shrink to
// fit.
func buildReport(res Result, root string, max int) string {
	header := reportHeader(res)
	summary := reportSummary(res)
	anchors := reportAnchors(res, root)
	details := reportDetails(res)

	var b strings.Builder
	b.WriteString(header)
	room := max - len(header) - len(summary)
	if room < 0 {
		summary = textutil.TruncateHead(summary, max-len(header))
		room = 0
	}
	if anchors != "" && room > 0 {
		block := fitLines(anchors, room)
		b.WriteString(block)
		room -= len(block)
	}
	b.WriteString(summary)
	if details != "" && room > 64 {
		b.WriteString(textutil.TruncateHead(details, room))
	}
	return textutil.Truncate(b.String(), max)
}

func reportHeader(res Result) string {
	names := func(st ...string) []string {
		var out []string
		for _, c := range res.Checks {
			for _, s := range st {
				if c.Status == s {
					out = append(out, c.Name)
				}
			}
		}
		return out
	}
	scope := fmt.Sprintf("%d file(s) in scope", len(res.Files))
	switch res.Status {
	case StatusFail:
		failed := names(StatusFail, StatusTimeout)
		return fmt.Sprintf("agy-x quality gate: FAIL (%s; %s). Fix these problems:\n", strings.Join(failed, ", "), scope)
	case StatusError:
		return fmt.Sprintf("agy-x quality gate: ERROR, the checks could not run cleanly (%s; %s).\n", strings.Join(names(StatusError), ", "), scope)
	case StatusPass:
		return fmt.Sprintf("agy-x quality gate: PASS (%s; %s).\n", strings.Join(names(StatusPass), ", "), scope)
	default:
		if len(res.Checks) == 0 {
			return fmt.Sprintf("agy-x quality gate: SKIPPED, no configured check matches the %s.\n", scope)
		}
		return fmt.Sprintf("agy-x quality gate: SKIPPED, no check ran (%s).\n", scope)
	}
}

// reportAnchors lists the distinct file:line lines of failed and timed-out
// checks whose file is inside the root (relative paths, or absolute paths
// under root), in check order.
func reportAnchors(res Result, root string) string {
	seen := map[string]bool{}
	var b strings.Builder
	for _, c := range res.Checks {
		if c.Status != StatusFail && c.Status != StatusTimeout {
			continue
		}
		for _, l := range strings.Split(c.Output, "\n") {
			line := strings.TrimSpace(l)
			if line == "" || seen[line] {
				continue
			}
			m := anchorRE.FindStringSubmatch(line)
			if m == nil || !inRoot(m[1], root) {
				continue
			}
			seen[line] = true
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func inRoot(file, root string) bool {
	if filepath.IsAbs(file) {
		return within(root, canonicalLoose(file))
	}
	return !strings.HasPrefix(filepath.ToSlash(file), "../")
}

func reportSummary(res Result) string {
	if len(res.Checks) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nChecks:\n")
	for _, c := range res.Checks {
		fmt.Fprintf(&b, "- %s: %s", c.Name, strings.ToUpper(c.Status))
		switch c.Status {
		case StatusFail, StatusError:
			if c.ExitCode != 0 {
				fmt.Fprintf(&b, " (exit %d, %s)", c.ExitCode, c.Duration.Round(10*time.Millisecond))
			}
		case StatusPass, StatusTimeout:
			fmt.Fprintf(&b, " (%s)", c.Duration.Round(10*time.Millisecond))
		}
		if c.Reason != "" {
			b.WriteString(": " + oneLine(c.Reason, 400))
		}
		b.WriteByte('\n')
		if c.Command != "" {
			for _, cmd := range strings.Split(c.Command, "\n") {
				b.WriteString("  $ " + textutil.TruncateHead(cmd, 400) + "\n")
			}
		}
	}
	return b.String()
}

func reportDetails(res Result) string {
	var b strings.Builder
	for _, c := range res.Checks {
		if c.Output == "" || (c.Status != StatusFail && c.Status != StatusTimeout && c.Status != StatusError) {
			continue
		}
		fmt.Fprintf(&b, "\n[%s output]\n%s\n", c.Name, c.Output)
	}
	return b.String()
}

// fitLines keeps whole lines of block within max bytes, noting what was cut.
func fitLines(block string, max int) string {
	if len(block) <= max {
		return block
	}
	lines := strings.SplitAfter(block, "\n")
	var b strings.Builder
	for i, l := range lines {
		note := fmt.Sprintf("…%d more file:line lines\n", len(lines)-i)
		if b.Len()+len(l)+len(note) > max {
			if b.Len()+len(note) <= max {
				b.WriteString(note)
			}
			break
		}
		b.WriteString(l)
	}
	return b.String()
}

// summaryLine is the one-line gate_runs summary of a result.
func summaryLine(r Result) string {
	var parts []string
	for _, c := range r.Checks {
		s := c.Name + "=" + c.Status
		if c.Status == StatusSkipped || c.Status == StatusError {
			if c.Reason != "" {
				s += " (" + oneLine(c.Reason, 120) + ")"
			}
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return r.Status + ": no checks selected"
	}
	return textutil.TruncateHead(r.Status+": "+strings.Join(parts, ", "), 1000)
}
