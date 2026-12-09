package codeintel

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/proc"
)

// findServer locates a real language server binary or skips the test.
func findServer(t *testing.T, name string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	if p, err := exec.LookPath(name); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
	}
	if out, err := exec.Command("go", "env", "GOPATH").Output(); err == nil {
		for _, dir := range filepath.SplitList(strings.TrimSpace(string(out))) {
			cand := filepath.Join(dir, "bin", name)
			if runtime.GOOS == "windows" {
				cand += ".exe"
			}
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				return cand
			}
		}
	}
	t.Skipf("%s is not installed", name)
	return ""
}

// treeRSSKB returns the summed resident set size in KiB of the process group
// led by pid (the server and the helpers it started; 0 when unknown).
func treeRSSKB(pid int) int {
	if runtime.GOOS == "windows" {
		return 0
	}
	out, err := exec.Command("ps", "-A", "-o", "pgid=,rss=").Output()
	if err != nil {
		return 0
	}
	total := 0
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		if g, _ := strconv.Atoi(f[0]); g == pid {
			n, _ := strconv.Atoi(f[1])
			total += n
		}
	}
	return total
}

// median runs fn n times and returns the median duration.
func median(t *testing.T, n int, fn func() error) time.Duration {
	t.Helper()
	ds := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		start := time.Now()
		if err := fn(); err != nil {
			t.Fatal(err)
		}
		ds = append(ds, time.Since(start))
	}
	for i := 1; i < len(ds); i++ {
		for j := i; j > 0 && ds[j] < ds[j-1]; j-- {
			ds[j], ds[j-1] = ds[j-1], ds[j]
		}
	}
	return ds[len(ds)/2]
}

func lineCol(src, needle string, skip int) (int, int) {
	off := -1
	for i := 0; i <= skip; i++ {
		j := strings.Index(src[off+1:], needle)
		if j < 0 {
			return 0, 0
		}
		off += 1 + j
	}
	l, c := newTextIndex([]byte(src)).userPos(off)
	return l, c
}

func TestGoplsIntegration(t *testing.T) {
	gopls := findServer(t, "gopls")
	ws := canonTempDir(t)
	geoSrc := `package geo

// Point is a point. 😀
type Point struct{ X, Y int }

// Dist returns the squared distance.
func (p Point) Dist(q Point) int {
	dx, dy := p.X-q.X, p.Y-q.Y
	return dx*dx + dy*dy
}

var emoji = "😀𝄞"; func After() int { return 1 }

func Origin() Point { return Point{} }
`
	mainSrc := `package main

import (
	"fmt"

	"example.com/demo/geo"
)

func main() {
	p := geo.Origin()
	fmt.Println(p.Dist(geo.Point{X: 1, Y: 2}), geo.After())
}
`
	writeFiles(t, ws, map[string]string{
		"go.mod":     "module example.com/demo\n\ngo 1.21\n",
		"geo/geo.go": geoSrc,
		"main.go":    mainSrc,
	})
	geo, main := filepath.Join(ws, "geo", "geo.go"), filepath.Join(ws, "main.go")
	p := NewPool(testConfig(map[string]config.LSPServer{"go": {
		Command: []string{gopls}, Extensions: []string{".go"}, LanguageID: "go", RootMarkers: []string{"go.work", "go.mod"},
	}}), nil)
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Cold start: the first request spawns gopls.
	start := time.Now()
	locs, err := p.Definition(ctx, ws, Query{Path: "main.go", Line: 11, Symbol: "Dist"})
	cold := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	dl, dc := lineCol(geoSrc, "Dist(q", 0)
	if len(locs) != 1 || locs[0].Path != geo || locs[0].Line != dl || locs[0].Column != dc {
		t.Fatalf("Definition = %+v, want %s:%d:%d", locs, geo, dl, dc)
	}
	st := p.Status()
	if len(st) != 1 || st[0].State != StateRunning || st[0].Root != ws {
		t.Fatalf("status = %+v", st)
	}
	pid := st[0].PID

	// Columns after astral-plane characters are UTF-8 byte columns.
	al, ac := lineCol(geoSrc, "After", 0)
	locs, err = p.Definition(ctx, ws, Query{Path: "main.go", Line: 11, Symbol: "After"})
	if err != nil || len(locs) != 1 || locs[0].Line != al || locs[0].Column != ac || locs[0].EndColumn != ac+len("After") {
		t.Fatalf("Definition(After) = %+v, %v; want line %d col %d", locs, err, al, ac)
	}

	// Warm outline through the running server.
	start = time.Now()
	syms, engine, err := p.Outline(ctx, ws, "geo/geo.go")
	warmOutline := time.Since(start)
	if err != nil || engine != "lsp" {
		t.Fatalf("Outline = %v %s %v", syms, engine, err)
	}
	var names []string
	var walk func([]Symbol)
	walk = func(ss []Symbol) {
		for _, s := range ss {
			names = append(names, s.Kind+":"+s.Name)
			walk(s.Children)
		}
	}
	walk(syms)
	joined := strings.Join(names, ",")
	for _, want := range []string{"struct:Point", "field:X", "function:Origin", "function:After", "variable:emoji"} {
		if !strings.Contains(joined, want) {
			t.Errorf("outline lacks %s: %s", want, joined)
		}
	}
	if !strings.Contains(joined, "Dist") {
		t.Errorf("outline lacks the Dist method: %s", joined)
	}

	// Warm definition by name (tree-sitter locates the declaration).
	start = time.Now()
	locs, err = p.Definition(ctx, ws, Query{Path: "geo/geo.go", Symbol: "Point.Dist"})
	warmDef := time.Since(start)
	if err != nil || len(locs) != 1 || locs[0].Line != dl {
		t.Fatalf("Definition(Point.Dist) = %+v, %v", locs, err)
	}

	refs, err := p.References(ctx, ws, Query{Path: "geo/geo.go", Line: dl, Symbol: "Dist"}, true)
	if err != nil {
		t.Fatal(err)
	}
	ml, mc := lineCol(mainSrc, "Dist", 0)
	if len(refs) != 2 || refs[0].Path != geo || refs[1] != (Location{Path: main, Line: ml, Column: mc, EndLine: ml, EndColumn: mc + 4}) {
		t.Fatalf("References = %+v", refs)
	}

	// Diagnostics after a (simulated) patch.
	broken := strings.Replace(mainSrc, "p := geo.Origin()", "p := geo.Origin()\n\tvar unused string = 1", 1)
	if err := os.WriteFile(main, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	p.NotifyChanged(ws, []string{"main.go"})
	dctx, dcancel := context.WithTimeout(ctx, 30*time.Second)
	start = time.Now()
	ds, err := diagnosticsReady(dctx, p, ws, []string{"main.go"}, 800*time.Millisecond)
	diagLatency := time.Since(start)
	dcancel()
	if err != nil {
		t.Fatal(err)
	}
	var errs []string
	for _, d := range ds {
		if d.Path != main {
			t.Errorf("diagnostic path %s", d.Path)
		}
		if d.Severity == "error" {
			errs = append(errs, d.Message)
		}
	}
	if len(errs) == 0 || d0line(ds) != 11 {
		t.Fatalf("diagnostics for broken file = %+v", ds)
	}
	// Fixing the file clears them.
	if err := os.WriteFile(main, []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	p.NotifyChanged(ws, nil)
	ds, err = diagnosticsReady(ctx, p, ws, []string{"main.go"}, 800*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if d.Severity == "error" {
			t.Errorf("diagnostic left after fix: %+v", d)
		}
	}

	// Rename across packages, verified through the patcher.
	pl, _ := lineCol(geoSrc, "type Point", 0)
	diff, files, err := p.Rename(ctx, ws, Query{Path: "geo/geo.go", Line: pl, Symbol: "Point"}, "Vec")
	if err != nil {
		t.Fatal(err)
	}
	if files != 2 {
		t.Errorf("rename touched %d files:\n%s", files, diff)
	}
	planned := verifyThroughPatcher(t, ws, diff)
	if !strings.Contains(planned["geo/geo.go"], "type Vec struct") || !strings.Contains(planned["main.go"], "geo.Vec{X: 1") {
		t.Errorf("rename result:\n%s", diff)
	}
	if data, _ := os.ReadFile(geo); string(data) != geoSrc {
		t.Error("Rename wrote to disk")
	}

	steadyOutline := median(t, 7, func() error {
		_, _, err := p.Outline(ctx, ws, "geo/geo.go")
		return err
	})
	steadyDef := median(t, 7, func() error {
		_, err := p.Definition(ctx, ws, Query{Path: "main.go", Line: 11, Symbol: "Dist"})
		return err
	})
	t.Logf("gopls: cold first definition %s; first outline %s, first definition in a new file %s; steady outline %s, steady definition %s; diagnostics after edit %s; RSS %d KiB",
		cold.Round(time.Millisecond), warmOutline.Round(time.Microsecond), warmDef.Round(time.Microsecond),
		steadyOutline.Round(time.Microsecond), steadyDef.Round(time.Microsecond), diagLatency.Round(time.Millisecond), treeRSSKB(pid))

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if proc.Alive(pid) {
		t.Fatal("gopls still running after Close")
	}
}

func d0line(ds []Diagnostic) int {
	for _, d := range ds {
		if d.Severity == "error" {
			return d.Range.Line
		}
	}
	return 0
}

func TestTypeScriptLanguageServerIntegration(t *testing.T) {
	tsls := findServer(t, "typescript-language-server")
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	if _, _, err := hardenedInitOptions("typescript-language-server", tsls, nil); err != nil {
		t.Skipf("no TypeScript installation next to %s: %v", tsls, err)
	}
	ws := canonTempDir(t)
	mathSrc := "// 😀 math helpers\nexport function add(a: number, b: number): number { return a + b; }\nexport const PI = 3.14;\n"
	appSrc := "import { add, PI } from \"./math\";\n\nconst total: number = add(1, 2) + PI;\nconsole.log(total);\n"
	writeFiles(t, ws, map[string]string{
		"package.json":  `{"name":"demo","private":true}`,
		"tsconfig.json": `{"compilerOptions":{"strict":true,"target":"es2020","module":"commonjs"},"include":["src"]}`,
		"src/math.ts":   mathSrc,
		"src/app.ts":    appSrc,
	})
	mathPath, appPath := filepath.Join(ws, "src", "math.ts"), filepath.Join(ws, "src", "app.ts")
	p := NewPool(testConfig(map[string]config.LSPServer{"typescript": {
		Command: []string{tsls, "--stdio"}, Extensions: []string{".ts", ".tsx", ".js"}, LanguageID: "typescript",
		RootMarkers: []string{"tsconfig.json", "package.json"},
	}}), nil)
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	start := time.Now()
	locs, err := p.Definition(ctx, ws, Query{Path: "src/app.ts", Line: 3, Symbol: "add"})
	cold := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	al, ac := lineCol(mathSrc, "add(", 0)
	if len(locs) != 1 || locs[0].Path != mathPath || locs[0].Line != al || locs[0].Column != ac {
		t.Fatalf("Definition = %+v, want %s:%d:%d", locs, mathPath, al, ac)
	}
	pid := p.Status()[0].PID

	if st := p.Status(); len(st) != 1 || st[0].State != StateRunning {
		t.Fatalf("status = %+v", st)
	}

	refs, err := p.References(ctx, ws, Query{Path: "src/math.ts", Line: al, Symbol: "add"}, true)
	if err != nil || len(refs) < 2 {
		t.Fatalf("References = %+v, %v", refs, err)
	}
	foundApp := false
	for _, r := range refs {
		if r.Path == appPath {
			foundApp = true
		}
	}
	if !foundApp {
		t.Errorf("References lack app.ts: %+v", refs)
	}

	start = time.Now()
	syms, engine, err := p.Outline(ctx, ws, "src/math.ts")
	warmOutline := time.Since(start)
	if err != nil || engine != "lsp" || len(syms) < 2 {
		t.Fatalf("Outline = %+v %s %v", syms, engine, err)
	}

	broken := strings.Replace(appSrc, "add(1, 2)", "add(1, \"two\")", 1)
	if err := os.WriteFile(appPath, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	p.NotifyChanged(ws, []string{"src/app.ts"})
	ds, err := diagnosticsReady(ctx, p, ws, []string{"src/app.ts"}, 800*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if d0line(ds) != 3 {
		t.Fatalf("diagnostics = %+v", ds)
	}
	if err := os.WriteFile(appPath, []byte(appSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	p.NotifyChanged(ws, nil)

	diff, files, err := p.Rename(ctx, ws, Query{Path: "src/math.ts", Line: al, Symbol: "add"}, "sum")
	if err != nil {
		t.Fatal(err)
	}
	planned := verifyThroughPatcher(t, ws, diff)
	if files != 2 || !strings.Contains(planned["src/math.ts"], "export function sum(") || !strings.Contains(planned["src/app.ts"], "sum(1, 2)") {
		t.Errorf("rename (%d files):\n%s", files, diff)
	}
	steadyDef := median(t, 7, func() error {
		_, err := p.Definition(ctx, ws, Query{Path: "src/app.ts", Line: 3, Symbol: "add"})
		return err
	})
	t.Logf("typescript-language-server: cold first definition %s, warm outline %s, steady definition %s, RSS %d KiB (server + tsserver)",
		cold.Round(time.Millisecond), warmOutline.Round(time.Microsecond), steadyDef.Round(time.Microsecond), treeRSSKB(pid))
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if proc.Alive(pid) {
		t.Fatal("typescript-language-server still running after Close")
	}
}

func TestPyrightIntegration(t *testing.T) {
	pyright := findServer(t, "pyright-langserver")
	ws := canonTempDir(t)
	src := "def greet(name: str) -> str:\n    return 'hi ' + name\n\n\ngreet('x')\n"
	writeFiles(t, ws, map[string]string{"pyproject.toml": "[project]\nname = \"demo\"\n", "app.py": src})
	p := NewPool(testConfig(map[string]config.LSPServer{"python": {
		Command: []string{pyright, "--stdio"}, Extensions: []string{".py"}, LanguageID: "python", RootMarkers: []string{"pyproject.toml"},
	}}), nil)
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	locs, err := p.Definition(ctx, ws, Query{Path: "app.py", Line: 5, Symbol: "greet"})
	if err != nil || len(locs) != 1 || locs[0].Line != 1 || locs[0].Column != 5 {
		t.Fatalf("Definition = %+v, %v", locs, err)
	}
}

func TestRustAnalyzerIntegration(t *testing.T) {
	ra := findServer(t, "rust-analyzer")
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo is not installed")
	}
	ws := canonTempDir(t)
	src := "pub fn helper() -> u32 { 1 }\n\npub fn run() -> u32 { helper() }\n"
	writeFiles(t, ws, map[string]string{
		"Cargo.toml": "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\n",
		"src/lib.rs": src,
	})
	p := NewPool(testConfig(map[string]config.LSPServer{"rust": {
		Command: []string{ra}, Extensions: []string{".rs"}, LanguageID: "rust", RootMarkers: []string{"Cargo.toml"},
	}}), nil)
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	locs, err := p.Definition(ctx, ws, Query{Path: "src/lib.rs", Line: 3, Symbol: "helper"})
	if err != nil {
		// A rustup proxy without the component installed exits at once; the
		// pool must report that as a failed server, not hang.
		if strings.Contains(err.Error(), "unavailable") || strings.Contains(err.Error(), "not installed") ||
			strings.Contains(err.Error(), "Unknown binary") {
			if st := p.Status(); len(st) != 1 || st[0].State != StateFailed {
				t.Fatalf("broken rust-analyzer not marked failed: %+v", st)
			}
			t.Skipf("rust-analyzer is not usable here: %v", err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("rust-analyzer did not answer: %v", err)
		}
		t.Fatal(err)
	}
	if len(locs) != 1 || locs[0].Line != 1 || locs[0].Column != 8 {
		t.Fatalf("Definition = %+v", locs)
	}
}

// diagnosticsReady calls Diagnostics until no file is pending (a real server
// on a loaded machine can take longer than one freshness cap) or ctx ends.
func diagnosticsReady(ctx context.Context, p *Pool, ws string, paths []string, settle time.Duration) ([]Diagnostic, error) {
	for {
		ds, err := p.Diagnostics(ctx, ws, paths, settle)
		if !errors.Is(err, ErrDiagnosticsPending) || ctx.Err() != nil {
			return ds, err
		}
	}
}
