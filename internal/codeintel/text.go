package codeintel

import (
	"bytes"
	"unicode/utf8"
)

// posEncoding is the unit LSP character offsets are counted in for one
// server (negotiated through general.positionEncodings, LSP 3.17).
type posEncoding int

const (
	encUTF16 posEncoding = iota // LSP default
	encUTF8
	encUTF32
)

func parseEncoding(s string) posEncoding {
	switch s {
	case "utf-8":
		return encUTF8
	case "utf-32":
		return encUTF32
	default:
		return encUTF16
	}
}

func (e posEncoding) String() string {
	switch e {
	case encUTF8:
		return "utf-8"
	case encUTF32:
		return "utf-32"
	default:
		return "utf-16"
	}
}

// textIndex maps between byte offsets, LSP positions and 1-based UTF-8
// line/column pairs for one immutable text. Lines are terminated by "\n",
// "\r\n" or a lone "\r", exactly as the LSP specification defines them.
type textIndex struct {
	text  []byte
	lines []int // byte offset of the start of every line; lines[0] == 0
}

func newTextIndex(text []byte) *textIndex {
	lines := make([]int, 1, 1+bytes.Count(text, []byte{'\n'}))
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\n':
			lines = append(lines, i+1)
		case '\r':
			if i+1 < len(text) && text[i+1] == '\n' {
				i++
			}
			lines = append(lines, i+1)
		}
	}
	return &textIndex{text: text, lines: lines}
}

// lineCount is the number of lines (a trailing terminator opens one more,
// empty line, as in LSP).
func (t *textIndex) lineCount() int { return len(t.lines) }

// lineBounds returns the byte range of line (0-based) without its terminator.
func (t *textIndex) lineBounds(line int) (start, end int) {
	if line < 0 {
		return 0, 0
	}
	if line >= len(t.lines) {
		return len(t.text), len(t.text)
	}
	start = t.lines[line]
	end = len(t.text)
	if line+1 < len(t.lines) {
		end = t.lines[line+1]
	}
	for end > start && (t.text[end-1] == '\n' || t.text[end-1] == '\r') {
		end--
	}
	return start, end
}

// lineText returns the content of line (0-based) without its terminator.
func (t *textIndex) lineText(line int) []byte {
	s, e := t.lineBounds(line)
	return t.text[s:e]
}

// lineOf returns the 0-based line containing byte offset off (clamped).
func (t *textIndex) lineOf(off int) int {
	if off <= 0 {
		return 0
	}
	if off > len(t.text) {
		off = len(t.text)
	}
	lo, hi := 0, len(t.lines)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if t.lines[mid] <= off {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// offsetOf converts an LSP position (0-based line, character in enc units)
// to a byte offset. A line past the end clamps to the end of the text and a
// character past the end of the line clamps to the line end (LSP rule); a
// character inside a multi-unit sequence rounds down to the start of the
// code point.
func (t *textIndex) offsetOf(line, char int, enc posEncoding) int {
	if line < 0 {
		return 0
	}
	if line >= len(t.lines) {
		return len(t.text)
	}
	start, end := t.lineBounds(line)
	if char <= 0 {
		return start
	}
	if enc == encUTF8 {
		off := start + char
		if off >= end {
			return end
		}
		for off > start && !utf8.RuneStart(t.text[off]) {
			off--
		}
		return off
	}
	units := 0
	for i := start; i < end; {
		r, size := utf8.DecodeRune(t.text[i:end])
		w := 1
		if enc == encUTF16 && r >= 0x10000 && r != utf8.RuneError {
			w = 2
		}
		if units+w > char {
			return i
		}
		units += w
		i += size
		if units == char {
			return i
		}
	}
	return end
}

// positionOf converts a byte offset to an LSP position in enc units.
func (t *textIndex) positionOf(off int, enc posEncoding) (line, char int) {
	if off < 0 {
		off = 0
	}
	if off > len(t.text) {
		off = len(t.text)
	}
	line = t.lineOf(off)
	start, end := t.lineBounds(line)
	if off > end {
		off = end
	}
	if enc == encUTF8 {
		return line, off - start
	}
	for i := start; i < off; {
		r, size := utf8.DecodeRune(t.text[i:off])
		if enc == encUTF16 && r >= 0x10000 && r != utf8.RuneError {
			char += 2
		} else {
			char++
		}
		i += size
	}
	return line, char
}

// userPos converts a byte offset to a 1-based line and 1-based UTF-8 byte
// column, the coordinates every public API of this package uses.
func (t *textIndex) userPos(off int) (line, col int) {
	l, c := t.positionOf(off, encUTF8)
	return l + 1, c + 1
}

// userOffset converts 1-based line / 1-based UTF-8 byte column to a byte
// offset. ok is false when the line does not exist. Columns past the end of
// the line clamp to the line end.
func (t *textIndex) userOffset(line, col int) (int, bool) {
	if line < 1 || line > len(t.lines) {
		return 0, false
	}
	if col < 1 {
		col = 1
	}
	return t.offsetOf(line-1, col-1, encUTF8), true
}

// splitLinesKeep splits text into segments that each end with their line
// terminator ("\n", "\r\n" or "\r"); the last segment may lack one.
func splitLinesKeep(text []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\n':
			out = append(out, text[start:i+1])
			start = i + 1
		case '\r':
			if i+1 < len(text) && text[i+1] == '\n' {
				i++
			}
			out = append(out, text[start:i+1])
			start = i + 1
		}
	}
	if start < len(text) {
		out = append(out, text[start:])
	}
	return out
}

// lineEdit is a minimal whole-line replacement turning old into new: bytes
// [start, end) of old are replaced by text.
type lineEdit struct {
	start, end int
	text       []byte
}

// minimalLineEdit returns the smallest line-range edit that transforms old
// into new (common leading and trailing lines are kept). ok is false when the
// texts are equal.
func minimalLineEdit(old, new []byte) (lineEdit, bool) {
	if bytes.Equal(old, new) {
		return lineEdit{}, false
	}
	a, b := splitLinesKeep(old), splitLinesKeep(new)
	p := 0
	for p < len(a) && p < len(b) && bytes.Equal(a[p], b[p]) {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && bytes.Equal(a[len(a)-1-s], b[len(b)-1-s]) {
		s++
	}
	prefix := 0
	for _, l := range a[:p] {
		prefix += len(l)
	}
	suffix := 0
	for _, l := range a[len(a)-s:] {
		suffix += len(l)
	}
	newSuffix := 0
	for _, l := range b[len(b)-s:] {
		newSuffix += len(l)
	}
	return lineEdit{start: prefix, end: len(old) - suffix, text: new[prefix : len(new)-newSuffix]}, true
}

// isIdentByte reports bytes that may be part of an identifier in the
// supported languages (ASCII letters, digits, '_' and '$', plus any byte of a
// multi-byte UTF-8 sequence).
func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// findWord returns the byte offset of the first whole-word occurrence of word
// in s at or after from, or -1.
func findWord(s []byte, word string, from int) int {
	if word == "" {
		return -1
	}
	w := []byte(word)
	for from <= len(s)-len(w) {
		i := bytes.Index(s[from:], w)
		if i < 0 {
			return -1
		}
		i += from
		end := i + len(w)
		if (i == 0 || !isIdentByte(s[i-1]) || !isIdentByte(w[0])) &&
			(end == len(s) || !isIdentByte(s[end]) || !isIdentByte(w[len(w)-1])) {
			return i
		}
		from = i + 1
	}
	return -1
}
