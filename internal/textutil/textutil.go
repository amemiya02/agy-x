// Package textutil holds the payload-shaping helpers that keep every
// model-facing string under the 32 KiB budget and extract high-signal lines
// from noisy tool output.
package textutil

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/lazyre"
)

const (
	// ModelCap is the hard cap for any text returned to the LLM.
	ModelCap = 32 * 1024
	// HostResultCap is the host's CallToolResult cap stored on the trajectory.
	HostResultCap = 1 << 20
)

// Truncate returns s limited to max bytes, keeping a head and tail slice and a
// marker describing what was elided. The result is always valid UTF-8 and
// never exceeds max bytes.
func Truncate(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	marker := fmt.Sprintf("\n…[%d bytes truncated]…\n", len(s)-max)
	if len(marker)+16 >= max {
		return validPrefix(s, max)
	}
	budget := max - len(marker)
	head := budget * 2 / 3
	tail := budget - head
	h := validPrefix(s, head)
	t := validSuffix(s, tail)
	// Recompute the marker with the exact elided count.
	elided := len(s) - len(h) - len(t)
	marker = fmt.Sprintf("\n…[%d bytes truncated]…\n", elided)
	out := h + marker + t
	for len(out) > max && len(t) > 0 {
		t = validSuffix(t, len(t)-(len(out)-max))
		out = h + marker + t
	}
	return out
}

// TruncateHead keeps only the first max bytes (valid UTF-8) plus a marker.
func TruncateHead(s string, max int) string {
	if len(s) <= max {
		return s
	}
	marker := fmt.Sprintf("\n…[%d more bytes]", len(s)-max)
	if len(marker) >= max {
		return validPrefix(s, max)
	}
	return validPrefix(s, max-len(marker)) + marker
}

func validPrefix(s string, n int) string {
	if n >= len(s) {
		return s
	}
	if n <= 0 {
		return ""
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func validSuffix(s string, n int) string {
	if n >= len(s) {
		return s
	}
	if n <= 0 {
		return ""
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

var ansiRE = lazyre.New(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07`)

// StripANSI removes terminal escape sequences and carriage returns.
func StripANSI(s string) string {
	s = ansiRE.ReplaceAllString(s, "")
	return strings.ReplaceAll(s, "\r", "")
}

var (
	// file:line[:col] anchors used by compilers, linters and test runners.
	anchorRE = lazyre.New(`(?m)([A-Za-z]:)?[\w./\\@+-]+\.[A-Za-z0-9]+:\d+(:\d+)?`)
	signalRE = lazyre.New(`(?i)(\berror\b|\berr\b:|\bfail(ed|ure)?\b|panic:|fatal|exception|traceback|assert|expected|undefined|cannot|not found|unexpected|denied|✗|✘|\bE\d{3,5}\b|\bTS\d{3,5}\b|--- FAIL|^FAIL\b|\bwarning:)`)
	noiseRE  = lazyre.New(`(?i)^\s*(ok\s|pass\b|PASS\b|\d+ passing|=== RUN|--- PASS|downloading|compiling|building|info:)`)
)

// ErrorLines extracts the highest-signal lines from tool output: lines with a
// file:line anchor or an error keyword, plus one line of trailing context,
// de-duplicated and capped at maxLines / maxBytes.
func ErrorLines(output string, maxLines, maxBytes int) []string {
	output = StripANSI(output)
	lines := strings.Split(output, "\n")
	seen := make(map[string]bool)
	var out []string
	size := 0
	add := func(l string) bool {
		l = strings.TrimRight(l, " \t")
		if strings.TrimSpace(l) == "" || seen[l] {
			return true
		}
		if len(l) > 400 {
			l = validPrefix(l, 400) + "…"
		}
		if size+len(l)+1 > maxBytes || len(out) >= maxLines {
			return false
		}
		seen[l] = true
		out = append(out, l)
		size += len(l) + 1
		return true
	}
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if noiseRE.MatchString(l) {
			continue
		}
		if anchorRE.MatchString(l) || signalRE.MatchString(l) {
			if !add(l) {
				break
			}
			// Trailing context often holds the actual message (Go, rustc, tsc).
			if i+1 < len(lines) && strings.HasPrefix(lines[i+1], " ") && !noiseRE.MatchString(lines[i+1]) {
				if !add(lines[i+1]) {
					break
				}
				i++
			}
		}
	}
	if len(out) == 0 {
		// Nothing matched: fall back to the last non-empty lines.
		for i := len(lines) - 1; i >= 0 && len(out) < 8; i-- {
			if strings.TrimSpace(lines[i]) != "" {
				out = append([]string{strings.TrimRight(lines[i], " \t")}, out...)
			}
		}
	}
	return out
}

var (
	hexAddrRE  = lazyre.New(`0x[0-9a-fA-F]+`)
	durationRE = lazyre.New(`\b\d+(\.\d+)?(ns|µs|us|ms|s|m|h)\b`)
	timeRE     = lazyre.New(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?`)
	tmpPathRE  = lazyre.New(`(/private)?/(tmp|var/folders)/[^\s:]+|[A-Za-z]:\\Users\\[^\\]+\\AppData\\Local\\Temp\\[^\s:]+`)
	goroutRE   = lazyre.New(`goroutine \d+`)
	pidRE      = lazyre.New(`\bpid[ =:]\d+\b`)
	wsRE       = lazyre.New(`\s+`)
)

// NormalizeForHash removes volatile fragments (addresses, durations,
// timestamps, temp paths, goroutine ids) so the same logical failure hashes
// identically across retries.
func NormalizeForHash(s string) string {
	s = StripANSI(s)
	s = timeRE.ReplaceAllString(s, "<time>")
	s = hexAddrRE.ReplaceAllString(s, "<hex>")
	s = durationRE.ReplaceAllString(s, "<dur>")
	s = tmpPathRE.ReplaceAllString(s, "<tmp>")
	s = goroutRE.ReplaceAllString(s, "goroutine <n>")
	s = pidRE.ReplaceAllString(s, "pid <n>")
	s = wsRE.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// Hash returns a hex SHA-256 of s.
func Hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ShortHash returns the first 12 hex chars of Hash(s).
func ShortHash(s string) string { return Hash(s)[:12] }

// EstimateTokens is the coarse bytes→tokens estimate used when the host does
// not report token counts (≈4 bytes/token for code and English).
func EstimateTokens(n int) int {
	if n <= 0 {
		return 0
	}
	return (n + 3) / 4
}

// HumanBytes renders a byte count compactly.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// FirstLine returns the first non-empty line of s, trimmed and capped.
func FirstLine(s string, max int) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return TruncateHead(l, max)
		}
	}
	return ""
}
