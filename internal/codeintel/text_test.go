package codeintel

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

func TestTextIndexLines(t *testing.T) {
	text := []byte("a\nbb\r\nccc\rdddd\n")
	idx := newTextIndex(text)
	if idx.lineCount() != 5 {
		t.Fatalf("lineCount = %d, want 5", idx.lineCount())
	}
	want := []string{"a", "bb", "ccc", "dddd", ""}
	for i, w := range want {
		if got := string(idx.lineText(i)); got != w {
			t.Errorf("line %d = %q, want %q", i, got, w)
		}
	}
	if s, e := idx.lineBounds(99); s != len(text) || e != len(text) {
		t.Errorf("lineBounds past end = %d,%d", s, e)
	}
	for off, line := range map[int]int{0: 0, 1: 0, 2: 1, 4: 1, 5: 1, 6: 2, 9: 2, 10: 3, 14: 3, 15: 4, 99: 4, -3: 0} {
		if got := idx.lineOf(off); got != line {
			t.Errorf("lineOf(%d) = %d, want %d", off, got, line)
		}
	}
	if newTextIndex(nil).lineCount() != 1 {
		t.Error("empty text must have one line")
	}
}

// TestUTF16Astral checks conversions on a line mixing ASCII, 2-byte, 3-byte
// and astral-plane (4-byte UTF-8, surrogate pair in UTF-16) characters.
func TestUTF16Astral(t *testing.T) {
	line := "a😀b€c𝄞d é"
	text := []byte("first\r\n" + line + "\nlast")
	idx := newTextIndex(text)
	start, _ := idx.lineBounds(1)

	// Reference conversion: walk runes.
	type point struct{ byteOff, u16, u32 int }
	var pts []point
	u16, u32 := 0, 0
	for i, r := range line {
		pts = append(pts, point{i, u16, u32})
		u16 += len(utf16.Encode([]rune{r}))
		u32++
	}
	pts = append(pts, point{len(line), u16, u32})

	for _, p := range pts {
		off := start + p.byteOff
		if got := idx.offsetOf(1, p.u16, encUTF16); got != off {
			t.Errorf("offsetOf(utf16 %d) = %d, want %d", p.u16, got, off)
		}
		if got := idx.offsetOf(1, p.u32, encUTF32); got != off {
			t.Errorf("offsetOf(utf32 %d) = %d, want %d", p.u32, got, off)
		}
		if got := idx.offsetOf(1, p.byteOff, encUTF8); got != off {
			t.Errorf("offsetOf(utf8 %d) = %d, want %d", p.byteOff, got, off)
		}
		if l, c := idx.positionOf(off, encUTF16); l != 1 || c != p.u16 {
			t.Errorf("positionOf(%d, utf16) = %d:%d, want 1:%d", off, l, c, p.u16)
		}
		if l, c := idx.positionOf(off, encUTF32); l != 1 || c != p.u32 {
			t.Errorf("positionOf(%d, utf32) = %d:%d, want 1:%d", off, l, c, p.u32)
		}
		if l, c := idx.positionOf(off, encUTF8); l != 1 || c != p.byteOff {
			t.Errorf("positionOf(%d, utf8) = %d:%d, want 1:%d", off, l, c, p.byteOff)
		}
		if l, c := idx.userPos(off); l != 2 || c != p.byteOff+1 {
			t.Errorf("userPos(%d) = %d:%d, want 2:%d", off, l, c, p.byteOff+1)
		}
		if got, ok := idx.userOffset(2, p.byteOff+1); !ok || got != off {
			t.Errorf("userOffset(2, %d) = %d, %v; want %d", p.byteOff+1, got, ok, off)
		}
	}

	// A UTF-16 offset inside the surrogate pair of 😀 (units 1..3) rounds
	// down to the start of the code point.
	if got := idx.offsetOf(1, 2, encUTF16); got != start+1 {
		t.Errorf("mid-surrogate offset = %d, want %d", got, start+1)
	}
	// A UTF-8 offset inside a multi-byte sequence rounds down too.
	if got := idx.offsetOf(1, 3, encUTF8); got != start+1 {
		t.Errorf("mid-sequence utf8 offset = %d, want %d", got, start+1)
	}
	// Characters past the end of the line clamp to the line end (before CR LF).
	if got := idx.offsetOf(0, 100, encUTF16); got != 5 {
		t.Errorf("clamped char = %d, want 5", got)
	}
	if got := idx.offsetOf(0, 100, encUTF8); got != 5 {
		t.Errorf("clamped utf8 char = %d, want 5", got)
	}
	// Lines past the end clamp to the end of the text; negative values to 0.
	if got := idx.offsetOf(10, 0, encUTF16); got != len(text) {
		t.Errorf("clamped line = %d, want %d", got, len(text))
	}
	if got := idx.offsetOf(-1, 5, encUTF16); got != 0 {
		t.Errorf("negative line = %d", got)
	}
	// An offset pointing at the \n of a CRLF maps to the line end.
	if l, c := idx.positionOf(6, encUTF16); l != 0 || c != 5 {
		t.Errorf("positionOf(LF of CRLF) = %d:%d, want 0:5", l, c)
	}
	if _, ok := idx.userOffset(4, 1); ok {
		t.Error("userOffset accepted a line past the end")
	}
	if got, ok := idx.userOffset(3, 999); !ok || got != len(text) {
		t.Errorf("userOffset clamped column = %d, %v", got, ok)
	}
}

func TestPositionRoundTripRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	alphabet := []string{"a", "Z", " ", "\t", "é", "€", "😀", "𝄞", "\n", "\r\n", "\r", "中"}
	for iter := 0; iter < 200; iter++ {
		var b strings.Builder
		for i := 0; i < rng.Intn(60); i++ {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		text := []byte(b.String())
		idx := newTextIndex(text)
		for off := 0; off <= len(text); off++ {
			if off < len(text) && !utf8.RuneStart(text[off]) {
				continue
			}
			for _, enc := range []posEncoding{encUTF8, encUTF16, encUTF32} {
				l, c := idx.positionOf(off, enc)
				back := idx.offsetOf(l, c, enc)
				// Offsets inside a line terminator map to the line end.
				s, e := idx.lineBounds(l)
				want := off
				if off > e {
					want = e
				}
				if back != want || back < s {
					t.Fatalf("text %q off %d enc %v: position %d:%d → %d, want %d", text, off, enc, l, c, back, want)
				}
			}
		}
	}
}

func TestParseEncoding(t *testing.T) {
	for in, want := range map[string]posEncoding{"utf-8": encUTF8, "utf-16": encUTF16, "utf-32": encUTF32, "": encUTF16, "latin1": encUTF16} {
		if got := parseEncoding(in); got != want {
			t.Errorf("parseEncoding(%q) = %v", in, got)
		}
	}
	if encUTF8.String() != "utf-8" || encUTF16.String() != "utf-16" || encUTF32.String() != "utf-32" {
		t.Error("String mismatch")
	}
}

func applyLineEdit(old []byte, e lineEdit) []byte {
	out := append([]byte{}, old[:e.start]...)
	out = append(out, e.text...)
	return append(out, old[e.end:]...)
}

func TestMinimalLineEdit(t *testing.T) {
	cases := []struct {
		old, new   string
		start, end int
		text       string
	}{
		{"a\nb\nc\n", "a\nB\nc\n", 2, 4, "B\n"},
		{"a\nb\nc\n", "a\nb\nc\nd\n", 6, 6, "d\n"},
		{"a\nb\nc\n", "x\na\nb\nc\n", 0, 0, "x\n"},
		{"a\nb\nc\n", "a\nc\n", 2, 4, ""},
		{"a\nb", "a\nb\n", 2, 3, "b\n"},
		{"a\r\nb\r\nc", "a\r\nX\r\nc", 3, 6, "X\r\n"},
		{"", "new\n", 0, 0, "new\n"},
		{"gone\n", "", 0, 5, ""},
		{"x\ny\nx\n", "x\nx\n", 2, 4, ""},
	}
	for _, tc := range cases {
		e, ok := minimalLineEdit([]byte(tc.old), []byte(tc.new))
		if !ok {
			t.Fatalf("%q→%q: no edit", tc.old, tc.new)
		}
		if e.start != tc.start || e.end != tc.end || string(e.text) != tc.text {
			t.Errorf("%q→%q: edit [%d,%d)=%q, want [%d,%d)=%q", tc.old, tc.new, e.start, e.end, e.text, tc.start, tc.end, tc.text)
		}
		if got := applyLineEdit([]byte(tc.old), e); string(got) != tc.new {
			t.Errorf("%q→%q: applying edit gives %q", tc.old, tc.new, got)
		}
	}
	if _, ok := minimalLineEdit([]byte("same"), []byte("same")); ok {
		t.Error("equal texts produced an edit")
	}
	// Random round trips, including mixed line endings.
	rng := rand.New(rand.NewSource(2))
	lines := []string{"a\n", "b\n", "c\r\n", "d\r", "e", "😀\n", "\n"}
	gen := func() []byte {
		var b bytes.Buffer
		for i := 0; i < rng.Intn(12); i++ {
			b.WriteString(lines[rng.Intn(len(lines))])
		}
		return b.Bytes()
	}
	for i := 0; i < 2000; i++ {
		a, b := gen(), gen()
		e, ok := minimalLineEdit(a, b)
		if !ok {
			if !bytes.Equal(a, b) {
				t.Fatalf("%q→%q: no edit", a, b)
			}
			continue
		}
		if got := applyLineEdit(a, e); !bytes.Equal(got, b) {
			t.Fatalf("%q→%q: edit %+v gives %q", a, b, e, got)
		}
		// The edit range must start and end on line boundaries of a, so the
		// LSP range is expressible as whole lines.
		idx := newTextIndex(a)
		for _, off := range []int{e.start, e.end} {
			l, c := idx.positionOf(off, encUTF16)
			if c != 0 && off != len(a) {
				t.Fatalf("%q→%q: edit bound %d is at %d:%d, not a line start", a, b, off, l, c)
			}
		}
	}
}

func TestFindWord(t *testing.T) {
	cases := []struct {
		s, w string
		from int
		want int
	}{
		{"foo foobar barfoo foo", "foo", 0, 0},
		{"foo foobar barfoo foo", "foo", 1, 18},
		{"xfoo foo_ $foo foo", "foo", 0, 15},
		{"a.Name(Name)", "Name", 0, 2},
		{"é_x x", "x", 0, 5},
		{"operator+ +", "+", 0, 8},
		{"none", "", 0, -1},
		{"ab", "abc", 0, -1},
	}
	for _, tc := range cases {
		if got := findWord([]byte(tc.s), tc.w, tc.from); got != tc.want {
			t.Errorf("findWord(%q, %q, %d) = %d, want %d", tc.s, tc.w, tc.from, got, tc.want)
		}
	}
}

func TestSplitLinesKeep(t *testing.T) {
	got := splitLinesKeep([]byte("a\r\nb\rc\n\nd"))
	want := []string{"a\r\n", "b\r", "c\n", "\n", "d"}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if string(got[i]) != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}
