package policy

import "testing"

// matchKey must tell apart commands whose words only concatenate alike.
func TestMatchKeyIsUnambiguous(t *testing.T) {
	cmds := []*cmdInfo{
		{argv: []string{"a\x01b"}},
		{argv: []string{"a"}, views: [][]string{{"b"}}},
		{argv: []string{"a\x00b"}},
		{argv: []string{"a", "b"}},
		{argv: []string{"ab"}},
		{argv: []string{"a"}, dynProg: true, progPat: ""},
		{argv: []string{"a"}},
		// A view's word count must not run into the first word's length.
		{argv: []string{"dbtool", "wipe"}, views: [][]string{{"x"}}},
		{argv: []string{"dbtool", "wipe"}, views: [][]string{{"1:x"}}},
		{argv: []string{"dbtool", "wipe", "", "", "", "", "", "", "", "", "", "", "abcde", "fghij"}},
		{argv: []string{"dbtool4:wipe0:0:0:0:0:0:0:0:0:0:5:abcde5:fghij"}},
		{argv: []string{"14", "x"}},
	}
	seen := map[string]int{}
	for i, c := range cmds {
		k := matchKey(c)
		if j, ok := seen[k]; ok {
			t.Errorf("commands %d and %d share the key %q", j, i, k)
		}
		seen[k] = i
	}
}
