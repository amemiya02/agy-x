package policy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

func BenchmarkEvaluate(b *testing.B) {
	e, err := New(config.Defaults())
	if err != nil {
		b.Fatal(err)
	}
	ws := filepath.Join(b.TempDir(), "ws")
	if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
		b.Fatal(err)
	}
	cases := []struct {
		name string
		req  Request
	}{
		{"safe-command", Request{Tool: "run_command", Args: map[string]any{"CommandLine": "git status && go test ./...", "Cwd": ws}}},
		{"force-push", Request{Tool: "run_command", Args: map[string]any{"CommandLine": "sudo env A=1 git -C . push origin +main", "Cwd": ws}}},
		{"write-file", Request{Tool: "write_file", Args: map[string]any{"TargetFile": filepath.Join(ws, "src", "main.go"), "CodeContent": "package main"}}},
	}
	for _, c := range cases {
		req := c.req
		req.Workspace, req.Cwd, req.Profile, req.SandboxAvailable = ws, ws, "strict", true
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if r := e.Evaluate(req); r.Decision == "" {
					b.Fatal("empty decision")
				}
			}
		})
	}
}
