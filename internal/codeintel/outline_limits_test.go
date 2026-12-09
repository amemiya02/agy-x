package codeintel

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
)

func bigGoSource(minBytes int) string {
	var b strings.Builder
	b.WriteString("package big\n\n")
	for i := 0; b.Len() <= minBytes; i++ {
		fmt.Fprintf(&b, "func F%d(a, b int) int { return a*%d + b }\n", i, i)
	}
	return b.String()
}

// Files above the tree-sitter limit go to the language server when one is
// configured, and are refused with the limit otherwise.
func TestOutlineOverLimitUsesServer(t *testing.T) {
	h := newFakeHarness(t)
	h.write("big.go", bigGoSource(maxOutlineBytes))
	p := NewPool(testConfig(map[string]config.LSPServer{"go": h.server([]string{".go"}, "no-diag=1")}), nil)
	shortenTimings(p)
	t.Cleanup(func() { p.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	syms, engine, err := p.Outline(ctx, h.ws, "big.go")
	if err != nil || engine != "lsp" || len(syms) < 1000 {
		t.Fatalf("Outline = %d symbols, engine %q, err %v", len(syms), engine, err)
	}

	bare := NewPool(testConfig(nil), nil)
	defer bare.Close()
	if _, _, err := bare.Outline(ctx, h.ws, "big.go"); !errors.Is(err, errOutlineTooLarge) {
		t.Fatalf("without a server: err = %v, want the size limit", err)
	}
}

// A parse tree-sitter stops early is an error, never a partial or empty
// outline.
func TestOutlineParseStoppedEarlyIsReported(t *testing.T) {
	old := tsParseTimeout
	tsParseTimeout = time.Microsecond
	t.Cleanup(func() { tsParseTimeout = old })
	h := newFakeHarness(t)
	h.write("mid.go", bigGoSource(256<<10))
	p := NewPool(testConfig(nil), nil)
	defer p.Close()
	syms, _, err := p.Outline(context.Background(), h.ws, "mid.go")
	if !errors.Is(err, errParseIncomplete) || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("Outline = %d symbols, err %v; want a reported timeout", len(syms), err)
	}
}
