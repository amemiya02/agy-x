package patcher

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/amemiya02/agy-x/internal/lazyre"
)

// rawLine is one input line with its 1-based line number.
type rawLine struct {
	no   int
	text string // without the line terminator and a trailing '\r'
}

// Parse accepts the Codex/Antigravity apply_patch envelope (*** Begin Patch /
// *** Add File / *** Update File / *** Move to / *** Delete File / @@ / *** End
// of File / *** End Patch) and git/unified diffs (diff --git, ---/+++ with
// a/ b/ prefixes and /dev/null, @@ -a,b +c,d @@, rename from/to, new/deleted
// file mode, "\ No newline at end of file"). Tolerates CRLF and heredoc
// wrappers (<<'EOF' ... EOF).
func Parse(text string) (*Patch, error) {
	text = strings.TrimPrefix(text, "\uFEFF")
	lines := trimBlankLines(splitPatchLines(text))
	if len(lines) == 0 {
		return nil, &ParseError{Msg: "empty patch"}
	}
	lines = unwrapPatch(lines)
	if len(lines) == 0 {
		return nil, &ParseError{Msg: "empty patch inside wrapper"}
	}
	first := strings.TrimSpace(lines[0].text)
	if first == "*** Begin Patch" {
		return parseApplyPatch(lines)
	}
	if strings.HasPrefix(first, "*** ") {
		return nil, &ParseError{Line: lines[0].no, Msg: fmt.Sprintf("apply_patch must start with \"*** Begin Patch\", got %q", clip(first))}
	}
	if looksUnified(lines) {
		return parseUnified(lines)
	}
	return nil, &ParseError{Line: lines[0].no, Msg: "unrecognized patch format: expected \"*** Begin Patch\" or a unified diff (diff --git / --- / +++ / @@)"}
}

func splitPatchLines(text string) []rawLine {
	parts := strings.Split(text, "\n")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	out := make([]rawLine, len(parts))
	for i, p := range parts {
		out[i] = rawLine{no: i + 1, text: strings.TrimSuffix(p, "\r")}
	}
	return out
}

// trimBlankLines drops leading whitespace-only lines and trailing lines that
// are empty or whitespace-only without a leading space (a trailing " " line
// can be the empty context line of a unified hunk).
func trimBlankLines(lines []rawLine) []rawLine {
	for len(lines) > 0 && strings.TrimSpace(lines[0].text) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 {
		t := lines[len(lines)-1].text
		if strings.TrimSpace(t) != "" || (t != "" && t[0] == ' ') {
			break
		}
		lines = lines[:len(lines)-1]
	}
	return lines
}

var heredocRE = lazyre.New(`<<-?\s*(?:'([^'\s]+)'|"([^"\s]+)"|([A-Za-z_][A-Za-z0-9_.-]*))`)

// unwrapPatch strips surrounding markdown fences and shell heredoc wrappers
// such as `apply_patch <<'EOF'` ... `EOF`.
func unwrapPatch(lines []rawLine) []rawLine {
	for range 3 {
		if len(lines) == 0 {
			return lines
		}
		first := strings.TrimSpace(lines[0].text)
		if strings.HasPrefix(first, "```") {
			lines = lines[1:]
			if n := len(lines); n > 0 && strings.TrimSpace(lines[n-1].text) == "```" {
				lines = lines[:n-1]
			}
			lines = trimBlankLines(lines)
			continue
		}
		if isPatchLine(first) {
			return lines
		}
		m := heredocRE.FindStringSubmatch(first)
		if m == nil {
			return lines
		}
		delim := m[1] + m[2] + m[3]
		lines = lines[1:]
		if n := len(lines); n > 0 && strings.TrimSpace(lines[n-1].text) == delim {
			lines = lines[:n-1]
		}
		lines = trimBlankLines(lines)
	}
	return lines
}

func isPatchLine(s string) bool {
	return strings.HasPrefix(s, "***") || strings.HasPrefix(s, "diff ") ||
		strings.HasPrefix(s, "--- ") || strings.HasPrefix(s, "+++ ") || strings.HasPrefix(s, "@@")
}

func looksUnified(lines []rawLine) bool {
	for i, l := range lines {
		if strings.HasPrefix(l.text, "diff --git ") || strings.HasPrefix(l.text, "@@ -") {
			return true
		}
		if strings.HasPrefix(l.text, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1].text, "+++ ") {
			return true
		}
	}
	return false
}

func clip(s string) string {
	const max = 80
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// ---------------------------------------------------------------------------
// apply_patch

const (
	hdrBegin   = "*** Begin Patch"
	hdrEnd     = "*** End Patch"
	hdrAdd     = "*** Add File:"
	hdrDelete  = "*** Delete File:"
	hdrUpdate  = "*** Update File:"
	hdrMoveTo  = "*** Move to:"
	hdrEOF     = "*** End of File"
	hunkMarker = "@@"
)

// unifiedInApplyPatchRE recognises "@@ -12,7 +12,8 @@ heading" written inside
// an apply_patch hunk header.
var unifiedInApplyPatchRE = lazyre.New(`^-(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@ ?(.*)$`)

func parseApplyPatch(lines []rawLine) (*Patch, error) {
	p := &Patch{Format: FormatApplyPatch}
	i := 1
	for {
		if i >= len(lines) {
			return nil, &ParseError{Line: lines[len(lines)-1].no, Msg: "missing \"*** End Patch\" at the end of the patch"}
		}
		ln := lines[i]
		t := strings.TrimRight(ln.text, " \t")
		switch {
		case strings.TrimSpace(t) == "":
			i++
		case t == hdrEnd:
			for _, rest := range lines[i+1:] {
				if strings.TrimSpace(rest.text) != "" {
					return nil, &ParseError{Line: rest.no, Msg: "unexpected content after \"*** End Patch\""}
				}
			}
			if len(p.Files) == 0 {
				return nil, &ParseError{Line: ln.no, Msg: "patch contains no file operations"}
			}
			return p, nil
		case t == hdrBegin:
			return nil, &ParseError{Line: ln.no, Msg: "nested \"*** Begin Patch\""}
		case strings.HasPrefix(t, hdrAdd):
			path, err := headerPath(ln, t, hdrAdd)
			if err != nil {
				return nil, err
			}
			fc, next, err := parseAddBody(lines, i+1, path)
			if err != nil {
				return nil, err
			}
			p.Files = append(p.Files, fc)
			i = next
		case strings.HasPrefix(t, hdrDelete):
			path, err := headerPath(ln, t, hdrDelete)
			if err != nil {
				return nil, err
			}
			p.Files = append(p.Files, FileChange{Op: OpDelete, Path: path})
			i++
			if i < len(lines) {
				nt := strings.TrimRight(lines[i].text, " \t")
				if nt != "" && !strings.HasPrefix(nt, "***") {
					return nil, &ParseError{Line: lines[i].no, Msg: fmt.Sprintf("unexpected line after \"*** Delete File: %s\" (a deleted file has no body)", path)}
				}
			}
		case strings.HasPrefix(t, hdrUpdate):
			path, err := headerPath(ln, t, hdrUpdate)
			if err != nil {
				return nil, err
			}
			fc, next, err := parseUpdateBody(lines, i+1, path, ln.no)
			if err != nil {
				return nil, err
			}
			p.Files = append(p.Files, fc)
			i = next
		case strings.HasPrefix(t, hdrMoveTo):
			return nil, &ParseError{Line: ln.no, Msg: "\"*** Move to:\" must directly follow an \"*** Update File:\" line"}
		case t == hdrEOF:
			return nil, &ParseError{Line: ln.no, Msg: "\"*** End of File\" outside an \"*** Update File:\" hunk"}
		case strings.HasPrefix(t, "***"):
			return nil, &ParseError{Line: ln.no, Msg: fmt.Sprintf("unknown directive %q (expected *** Add File:, *** Update File:, *** Delete File: or *** End Patch)", clip(t))}
		case strings.HasPrefix(t, hunkMarker) || t[0] == ' ' || t[0] == '+' || t[0] == '-':
			return nil, &ParseError{Line: ln.no, Msg: "hunk line outside an \"*** Update File:\" section"}
		default:
			return nil, &ParseError{Line: ln.no, Msg: fmt.Sprintf("expected a file operation (*** Add File:, *** Update File:, *** Delete File:) or *** End Patch, got %q", clip(t))}
		}
	}
}

func headerPath(ln rawLine, t, prefix string) (string, error) {
	path := strings.TrimSpace(t[len(prefix):])
	if path == "" {
		return "", &ParseError{Line: ln.no, Msg: fmt.Sprintf("%q is missing a path", prefix)}
	}
	return path, nil
}

func parseAddBody(lines []rawLine, i int, path string) (FileChange, int, error) {
	var b strings.Builder
	for i < len(lines) {
		lt := lines[i].text
		if strings.HasPrefix(lt, "+") {
			b.WriteString(lt[1:])
			b.WriteByte('\n')
			i++
			continue
		}
		if strings.TrimSpace(lt) == "" {
			// A blank line is an empty content line when more content
			// follows, and a section separator otherwise.
			j := i
			for j < len(lines) && strings.TrimSpace(lines[j].text) == "" {
				j++
			}
			if j < len(lines) && strings.HasPrefix(lines[j].text, "+") {
				for ; i < j; i++ {
					b.WriteByte('\n')
				}
				continue
			}
			break
		}
		if strings.HasPrefix(lt, "***") {
			break
		}
		return FileChange{}, 0, &ParseError{Line: lines[i].no, Msg: fmt.Sprintf("\"*** Add File: %s\": every content line must start with '+', got %q", path, clip(lt))}
	}
	return FileChange{Op: OpAdd, Path: path, Content: b.String()}, i, nil
}

func parseUpdateBody(lines []rawLine, i int, path string, headerLine int) (FileChange, int, error) {
	fc := FileChange{Op: OpUpdate, Path: path}
	if i < len(lines) {
		t := strings.TrimRight(lines[i].text, " \t")
		if strings.HasPrefix(t, hdrMoveTo) {
			to, err := headerPath(lines[i], t, hdrMoveTo)
			if err != nil {
				return fc, 0, err
			}
			fc.MoveTo = to
			i++
		}
	}
	var (
		cur       *Hunk
		curLine   int // line number of the current hunk's first line
		curMarked bool
		pending   []rawLine // bare empty lines not yet committed
	)
	finish := func() error {
		if cur == nil {
			return nil
		}
		if len(cur.Lines) == 0 {
			return &ParseError{Line: curLine, Msg: fmt.Sprintf("empty hunk in \"*** Update File: %s\"", path)}
		}
		fc.Hunks = append(fc.Hunks, *cur)
		cur = nil
		return nil
	}
	commitPending := func() {
		for range pending {
			cur.Lines = append(cur.Lines, Line{Kind: ' '})
		}
		pending = nil
	}
loop:
	for i < len(lines) {
		ln := lines[i]
		lt := ln.text
		t := strings.TrimRight(lt, " \t")
		switch {
		case strings.HasPrefix(t, hunkMarker):
			pending = nil
			ctx := strings.TrimSpace(t[len(hunkMarker):])
			if cur != nil && len(cur.Lines) == 0 && curMarked {
				// Stacked "@@ <context>" lines narrow the location.
				if ctx != "" {
					if cur.Context != "" {
						cur.Context += "\n"
					}
					cur.Context += ctx
				}
			} else {
				if err := finish(); err != nil {
					return fc, 0, err
				}
				cur = &Hunk{}
				curLine = ln.no
				curMarked = true
				if m := unifiedInApplyPatchRE.FindStringSubmatch(ctx); m != nil {
					n, err := strconv.Atoi(m[1])
					if err != nil {
						return fc, 0, &ParseError{Line: ln.no, Msg: "malformed line number in hunk header"}
					}
					cur.OldStart = n
					ctx = strings.TrimSpace(m[5])
				}
				cur.Context = ctx
			}
			i++
		case t == hdrEOF:
			if cur == nil || len(cur.Lines) == 0 {
				return fc, 0, &ParseError{Line: ln.no, Msg: "\"*** End of File\" must follow hunk lines"}
			}
			if cur.EndOfFile {
				return fc, 0, &ParseError{Line: ln.no, Msg: "duplicate \"*** End of File\""}
			}
			commitPending()
			cur.EndOfFile = true
			i++
		case strings.HasPrefix(t, "***"):
			break loop
		case lt == "" || (strings.TrimSpace(lt) == "" && lt[0] != ' '):
			// An empty context line whose leading space was stripped.
			if cur == nil {
				// Blank lines before the first hunk carry no meaning.
				i++
				continue
			}
			pending = append(pending, ln)
			i++
		case lt[0] == ' ' || lt[0] == '-' || lt[0] == '+':
			if cur == nil {
				if len(fc.Hunks) > 0 {
					return fc, 0, &ParseError{Line: ln.no, Msg: "hunk line without an \"@@\" header"}
				}
				// The first hunk may omit its "@@" line.
				cur = &Hunk{}
				curLine = ln.no
			}
			if cur.EndOfFile {
				return fc, 0, &ParseError{Line: ln.no, Msg: "hunk lines after \"*** End of File\" (start a new hunk with \"@@\")"}
			}
			commitPending()
			cur.Lines = append(cur.Lines, Line{Kind: lt[0], Text: lt[1:]})
			i++
		default:
			return fc, 0, &ParseError{Line: ln.no, Msg: fmt.Sprintf("unexpected line in \"*** Update File: %s\": hunk lines must start with ' ' (context), '-' (remove), '+' (add) or \"@@\", got %q", path, clip(lt))}
		}
	}
	if err := finish(); err != nil {
		return fc, 0, err
	}
	if len(fc.Hunks) == 0 && fc.MoveTo == "" {
		return fc, 0, &ParseError{Line: headerLine, Msg: fmt.Sprintf("\"*** Update File: %s\" has no hunks", path)}
	}
	return fc, i, nil
}
