package uiassets

import (
	"bytes"
	"regexp"
	"testing"
)

var external = regexp.MustCompile(`(?i)<script[^>]+src=|<link[^>]+href=["']https?:|@import\s+url\(|https?://fonts\.`)

func TestViewsEmbeddedAndSelfContained(t *testing.T) {
	want := []string{"config-viewer", "dashboard", "inline", "sidepanel"}
	got := Views()
	if len(got) != len(want) {
		t.Fatalf("views = %v, want %v", got, want)
	}
	for i, v := range want {
		if got[i] != v {
			t.Fatalf("views = %v, want %v", got, want)
		}
		b, err := HTML(v)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(bytes.TrimSpace(bytes.ToLower(b)), []byte("<!doctype html>")) {
			t.Errorf("%s: missing doctype", v)
		}
		if external.Match(b) {
			t.Errorf("%s: references external assets (CSP default-src 'none')", v)
		}
		if len(b) > 10<<20 {
			t.Errorf("%s: %d bytes exceeds the 10 MiB host cap", v, len(b))
		}
	}
	for _, bad := range []string{"", "../inline", "inline.html", `a\b`} {
		if _, err := HTML(bad); err == nil {
			t.Errorf("HTML(%q) accepted", bad)
		}
	}
}
