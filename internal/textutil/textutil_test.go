package textutil

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateBoundsAndUTF8(t *testing.T) {
	s := strings.Repeat("héllo wörld 日本語 ", 5000)
	for _, max := range []int{1, 10, 64, 100, 1000, ModelCap} {
		got := Truncate(s, max)
		if len(got) > max {
			t.Fatalf("max %d: got %d bytes", max, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("max %d: invalid utf8", max)
		}
	}
	if Truncate("short", 100) != "short" {
		t.Fatal("short strings must pass through")
	}
	got := Truncate(strings.Repeat("a", 1000)+"TAIL", 200)
	if !strings.HasSuffix(got, "TAIL") || !strings.Contains(got, "truncated") {
		t.Fatalf("expected head+tail with marker: %q", got)
	}
}

func TestErrorLinesPicksAnchorsAndSignals(t *testing.T) {
	out := "=== RUN TestX\n--- PASS: TestY\n\x1b[31mmain.go:12:5: undefined: foo\x1b[0m\n  more context\nok   pkg 0.1s\nFAIL\tgithub.com/x/y\t0.2s\n"
	lines := ErrorLines(out, 10, 4096)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "main.go:12:5: undefined: foo") {
		t.Fatalf("missing anchor line: %q", joined)
	}
	if !strings.Contains(joined, "more context") {
		t.Fatalf("missing trailing context: %q", joined)
	}
	if strings.Contains(joined, "PASS") || strings.Contains(joined, "\x1b") {
		t.Fatalf("noise leaked: %q", joined)
	}
}

func TestErrorLinesFallbackAndCaps(t *testing.T) {
	lines := ErrorLines("a\nb\nc\n", 5, 100)
	if len(lines) != 3 {
		t.Fatalf("fallback: %v", lines)
	}
	big := strings.Repeat("x.go:1: error boom\n", 1000)
	if l := ErrorLines(big, 1000, 50); len(strings.Join(l, "\n")) > 50 {
		t.Fatal("byte cap exceeded")
	}
}

func TestNormalizeForHashStable(t *testing.T) {
	a := "panic at 0xdeadbeef after 1.23s 2026-12-08T10:00:00Z /tmp/go-build123/x goroutine 7"
	b := "panic at 0xcafebabe after 9.87s 2026-12-09T11:11:11Z /tmp/go-build999/x goroutine 42"
	if NormalizeForHash(a) != NormalizeForHash(b) {
		t.Fatalf("%q != %q", NormalizeForHash(a), NormalizeForHash(b))
	}
	if NormalizeForHash("error A") == NormalizeForHash("error B") {
		t.Fatal("distinct errors must not collide")
	}
}

func TestHumanBytesAndTokens(t *testing.T) {
	if HumanBytes(512) != "512 B" || HumanBytes(2048) != "2.0 KiB" {
		t.Fatal(HumanBytes(2048))
	}
	if EstimateTokens(8) != 2 || EstimateTokens(0) != 0 {
		t.Fatal("tokens")
	}
}
