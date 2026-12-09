// Package transcript re-exports the standalone github.com/amemiya02/agy-x/pkg/transcript
// parser, tailer, ledger and X-Ray alongside agy-x's SQLite persistence helpers.
package transcript

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/config"
	pkgtranscript "github.com/amemiya02/agy-x/pkg/transcript"
)

const (
	DefaultLargeReadBytes     = pkgtranscript.DefaultLargeReadBytes
	DefaultVerboseOutputBytes = pkgtranscript.DefaultVerboseOutputBytes
	DefaultContextWindow      = pkgtranscript.DefaultContextWindow
	DefaultTailBytes          = pkgtranscript.DefaultTailBytes
	MaxLineBytes              = pkgtranscript.MaxLineBytes
	BriefCap                  = pkgtranscript.BriefCap

	SourceSystem = pkgtranscript.SourceSystem
	SourceModel  = pkgtranscript.SourceModel
	SourceUser   = pkgtranscript.SourceUser

	TypeUserInput       = pkgtranscript.TypeUserInput
	TypePlannerResponse = pkgtranscript.TypePlannerResponse
	TypeGeneric         = pkgtranscript.TypeGeneric
	TypeSystemMessage   = pkgtranscript.TypeSystemMessage
	TypeCheckpoint      = pkgtranscript.TypeCheckpoint
	TypeErrorMessage    = pkgtranscript.TypeErrorMessage

	StatusDone     = pkgtranscript.StatusDone
	StatusError    = pkgtranscript.StatusError
	StatusRunning  = pkgtranscript.StatusRunning
	StatusCanceled = pkgtranscript.StatusCanceled
)

var ErrNotStep = pkgtranscript.ErrNotStep

type (
	CacheBust     = pkgtranscript.CacheBust
	Cursor        = pkgtranscript.Cursor
	Ledger        = pkgtranscript.Ledger
	MCPSchemaCost = pkgtranscript.MCPSchemaCost
	Media         = pkgtranscript.Media
	Offender      = pkgtranscript.Offender
	Repeat        = pkgtranscript.Repeat
	Report        = pkgtranscript.Report
	Slice         = pkgtranscript.Slice
	Step          = pkgtranscript.Step
	ToolCall      = pkgtranscript.ToolCall
	ToolError     = pkgtranscript.ToolError
	ToolOutput    = pkgtranscript.ToolOutput
	ToolRecord    = pkgtranscript.ToolRecord
	Totals        = pkgtranscript.Totals
	Turn          = pkgtranscript.Turn
	WaterfallItem = pkgtranscript.WaterfallItem
	XRayOptions   = pkgtranscript.XRayOptions
)

func FileIdentity(path string) (string, error) { return pkgtranscript.FileIdentity(path) }
func ParseLine(b []byte) (Step, error)         { return pkgtranscript.ParseLine(b) }
func ParseToolOutput(content string) ToolOutput {
	return pkgtranscript.ParseToolOutput(content)
}
func Tail(cur Cursor, maxBytes int64) (steps []Step, next Cursor, reset bool, skipped int, err error) {
	return pkgtranscript.Tail(cur, maxBytes)
}
func UserText(content string) string { return pkgtranscript.UserText(content) }

// NewLedger returns an empty ledger configured from config.TranscriptConfig.
func NewLedger(conversationID string, cfg config.TranscriptConfig) *Ledger {
	return pkgtranscript.NewLedger(conversationID, pkgtranscript.Config{
		ContextWindow:      cfg.ContextWindow,
		LargeReadBytes:     cfg.LargeReadBytes,
		VerboseOutputBytes: cfg.VerboseOutputBytes,
	})
}

func clipBytes(s string, n int) string {
	if len(s) <= n {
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

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const ell = "…"
	if n <= len(ell) {
		return clipBytes(s, n)
	}
	return clipBytes(s, n-len(ell)) + ell
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func firstLine(s string, n int) string {
	for s != "" {
		line, rest, _ := strings.Cut(s, "\n")
		if t := strings.TrimSpace(line); t != "" {
			return clip(t, n)
		}
		s = rest
	}
	return ""
}

func shortPath(p string, n int) string {
	if len(p) <= n {
		return p
	}
	sep := "/"
	if strings.Contains(p, `\`) && !strings.Contains(p, "/") {
		sep = `\`
	}
	parts := strings.Split(p, sep)
	if len(parts) > 3 {
		p = "…" + sep + strings.Join(parts[len(parts)-3:], sep)
	}
	return clip(p, n)
}

func valueBytes(v any) int {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		return len(x)
	case map[string]any:
		n := 0
		for k, e := range x {
			n += len(k) + valueBytes(e)
		}
		return n
	case []any:
		n := 0
		for _, e := range x {
			n += valueBytes(e)
		}
		return n
	case float64:
		return len(strconv.FormatFloat(x, 'f', -1, 64))
	case json.Number:
		return len(x.String())
	case int:
		return len(strconv.Itoa(x))
	case int64:
		return len(strconv.FormatInt(x, 10))
	case bool:
		return len(strconv.FormatBool(x))
	default:
		return 0
	}
}
