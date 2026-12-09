//go:build windows

package policy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/protocol"
)

func TestResolvePathWindowsJunctionsAndNormalization(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(base, "WorkSpace")
	out := filepath.Join(base, "OutDir")
	deep := filepath.Join(out, "DeepSub")
	for _, d := range []string{ws, deep} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "File.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Long path (> MAX_PATH) to verify FindFirstFileW still canonicalizes via \\?\.
	longDir := filepath.Join(ws, strings.Repeat("a", 80), strings.Repeat("b", 80), strings.Repeat("c", 80))
	if err := os.MkdirAll(longDir, 0o755); err != nil {
		t.Fatal(err)
	}
	longFile := filepath.Join(longDir, "DeepFile.txt")
	if err := os.WriteFile(longFile, []byte("long"), 0o644); err != nil {
		t.Fatal(err)
	}
	if len(longFile) < 260 {
		t.Fatalf("expected longFile >= 260 chars, got %d", len(longFile))
	}

	// NTFS directory junctions require no elevated privileges on Windows.
	mkJunction := func(link, target string) {
		t.Helper()
		cmd := exec.Command("cmd", "/c", "mklink", "/J", link, target)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mklink /J %s -> %s: %v\n%s", link, target, err, out)
		}
	}
	junc := filepath.Join(ws, "junc")
	mkJunction(junc, deep)

	// Dangling junction (target removed after creation).
	gone := filepath.Join(base, "GoneTarget")
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(ws, "dangling")
	mkJunction(dangling, gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	// Junction loop (a -> b, b -> a).
	loopA := filepath.Join(ws, "loopA")
	loopB := filepath.Join(ws, "loopB")
	mkJunction(loopA, loopB)
	mkJunction(loopB, loopA)

	vol := filepath.VolumeName(ws)
	lowerDriveWS := strings.ToLower(vol) + ws[len(vol):]
	lowerCaseWS := strings.ToLower(ws)
	sep := string(filepath.Separator)

	cases := []struct {
		in, want string
		ok       bool
	}{
		// Drive-letter and NTFS case canonicalisation (existing, missing tail, and > MAX_PATH).
		{lowerDriveWS, ws, true},
		{lowerCaseWS, ws, true},
		{filepath.Join(lowerCaseWS, "file.txt"), filepath.Join(ws, "File.txt"), true},
		{filepath.Join(lowerCaseWS, "Missing", "Leaf.txt"), filepath.Join(ws, "Missing", "Leaf.txt"), true},
		{strings.ToLower(longFile), longFile, true},
		// Trailing dots and spaces stripped for both existing and missing components.
		{filepath.Join(ws, "file.txt."), filepath.Join(ws, "File.txt"), true},
		{filepath.Join(ws, "agy-x.toml."), filepath.Join(ws, "agy-x.toml"), true},
		{filepath.Join(ws, "agy-x.toml "), filepath.Join(ws, "agy-x.toml"), true},
		{filepath.Join(ws, ".agy-x.", "shadow", "x"), filepath.Join(ws, ".agy-x", "shadow", "x"), true},
		// Dot/space-only components fail closed (never fabricate a child path).
		{ws + sep + ".. ", "", false},
		{ws + sep + ". ", "", false},
		{ws + sep + "...", "", false},
		{filepath.Join(ws, "missing") + sep + ".. ", "", false},
		{ws + sep + "sub" + sep + ".." + sep + ".. ", "", false},
		// Alternate Data Streams: final stream resolves base; non-final / empty base fails closed.
		{filepath.Join(ws, "file.txt:$DATA"), filepath.Join(ws, "File.txt"), true},
		{filepath.Join(ws, "agy-x.toml::$DATA"), filepath.Join(ws, "agy-x.toml"), true},
		{filepath.Join(ws, "agy-x.toml.:$DATA"), filepath.Join(ws, "agy-x.toml"), true},
		{filepath.Join(ws, "junc:$DATA"), deep, true},
		{filepath.Join(ws, "dangling:$DATA"), gone, true},
		{filepath.Join(ws, ":stream"), "", false},
		{filepath.Join(ws, "..:$DATA"), "", false},
		{filepath.Join(ws, "file.txt:$DATA", "child"), "", false},
		// Wildcards (including DOS wildcards <, >, ") must not expand via FindFirstFile.
		{filepath.Join(ws, "*"), filepath.Join(ws, "*"), true},
		{filepath.Join(ws, "?"), filepath.Join(ws, "?"), true},
		{filepath.Join(ws, "<"), filepath.Join(ws, "<"), true},
		{filepath.Join(ws, ">"), filepath.Join(ws, ">"), true},
		{filepath.Join(ws, `"`), filepath.Join(ws, `"`), true},
		// Directory junctions: existing, missing child, ".." after junction, dangling, loop.
		{filepath.Join(junc, "child.txt"), filepath.Join(deep, "child.txt"), true},
		{junc + sep + ".." + sep + "sib.txt", filepath.Join(out, "sib.txt"), true},
		{filepath.Join(strings.ToUpper(junc), "child.txt"), filepath.Join(deep, "child.txt"), true},
		{filepath.Join(dangling, "leaf.txt"), filepath.Join(gone, "leaf.txt"), true},
		{filepath.Join(loopA, "x"), "", false},
	}

	shared := &pathCtx{}
	for _, c := range cases {
		got, ok := resolvePath(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("resolvePath(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
		for _, pc := range []*pathCtx{{}, shared} {
			for pass := 0; pass < 2; pass++ {
				if mg, mok := pc.resolve(c.in); mok != ok || mg != got {
					t.Errorf("memoised resolve(%q) pass %d = %q, %v; want %q, %v", c.in, pass, mg, mok, got, ok)
				}
			}
		}
		if ok {
			if again, aok := shared.resolve(got); !aok || again != got {
				t.Errorf("memoised resolve not idempotent: %q -> %q, %v", got, again, aok)
			}
		}
	}

	// Policy end-to-end check: Windows ADS, trailing dots/spaces, and dot-space escapes
	// cannot bypass deny_write or workspace containment.
	eng, err := New(config.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	for _, denied := range []string{
		filepath.Join(ws, "agy-x.toml:$DATA"),
		filepath.Join(ws, "agy-x.toml."),
		filepath.Join(ws, "agy-x.toml "),
		filepath.Join(ws, ".git", "config::$DATA"),
		filepath.Join(ws, ".git", "hooks", "pre-commit "),
		filepath.Join(ws, ".agy-x.", "shadow", "x"),
	} {
		r := eng.Evaluate(Request{
			Tool:      "write_file",
			Args:      map[string]any{"TargetFile": denied, "CodeContent": "x"},
			Workspace: ws,
			Cwd:       ws,
			Profile:   "dev",
		})
		if r.Decision != protocol.DecisionDeny {
			t.Errorf("write to %q: decision = %q (%s), want deny", denied, r.Decision, r.RuleID)
		}
	}
	r := eng.Evaluate(Request{
		Tool:      "write_file",
		Args:      map[string]any{"TargetFile": ws + sep + ".. ", "CodeContent": "x"},
		Workspace: ws,
		Cwd:       ws,
		Profile:   "dev",
	})
	if r.Decision != protocol.DecisionAsk && r.Decision != protocol.DecisionDeny {
		t.Errorf("write to %q: decision = %q, want ask or deny", ws+sep+".. ", r.Decision)
	}

	// Junction to a deny_write directory accessed via ADS must still be denied
	// (no rcache sentinel poisoning between repeated resolutions in Evaluate).
	hooksDir := filepath.Join(ws, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hookJunc := filepath.Join(ws, "hookjunc")
	mkJunction(hookJunc, hooksDir)
	r = eng.Evaluate(Request{
		Tool:      "write_file",
		Args:      map[string]any{"TargetFile": filepath.Join(hookJunc, "pre-commit:$DATA"), "CodeContent": "x"},
		Workspace: ws,
		Cwd:       ws,
		Profile:   "dev",
	})
	if r.Decision != protocol.DecisionDeny {
		t.Errorf("write through junction ADS to hooks: decision = %q (%s), want deny", r.Decision, r.RuleID)
	}
	r = eng.Evaluate(Request{
		Tool:      "write_file",
		Args:      map[string]any{"TargetFile": hookJunc + ":$DATA", "CodeContent": "x"},
		Workspace: ws,
		Cwd:       ws,
		Profile:   "dev",
	})
	if r.Decision != protocol.DecisionDeny {
		t.Errorf("write to junction ADS itself: decision = %q (%s), want deny", r.Decision, r.RuleID)
	}

	// Forward-slash UNC/device volume normalization keeps winFindPath valid.
	if got := normVolumeName("//server/share"); got != `\\server\share` {
		t.Errorf("normVolumeName(//server/share) = %q", got)
	}
	if got := normVolumeName("//?/C:"); got != `\\?\C:` {
		t.Errorf("normVolumeName(//?/C:) = %q", got)
	}
	longUNC := `\\server\share\` + strings.Repeat("a", 250)
	if got := winFindPath(longUNC); !strings.HasPrefix(got, `\\?\UNC\server\share\`) {
		t.Errorf("winFindPath(longUNC) = %q", got)
	}
}
