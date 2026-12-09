package gate

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
)

func TestErrorHashStableAcrossNoise(t *testing.T) {
	root := "/Users/dev/proj"
	te := &toolEnv{gateDir: "/Users/dev/Library/Application Support/agy-x/gate", tmpDir: "/Users/dev/Library/Application Support/agy-x/gate/tmp/run-123"}
	norm := hashNormalizer(root, root, te)
	run := func(dur, tmp, ts, addr, build string) []CheckResult {
		return []CheckResult{
			{Name: "go-vet", Status: StatusPass, Output: "ok " + dur},
			{Name: "go-test", Status: StatusFail, Output: strings.Join([]string{
				"--- FAIL: TestMul (" + dur + ")",
				"    calc_test.go:13: Mul(2, 3) = 6, want 7",
				"panic at " + addr + " goroutine 7 [running]",
				"log " + ts + " wrote " + tmp + "/out.txt",
				"link " + build + "/b001/exe/calc.test",
				"FAIL\texample.com/calc\t" + dur,
			}, "\n")},
		}
	}
	a := errorHash(run("0.31s", "/var/folders/ab/T/TestX123/001", "2026-12-08T10:00:00Z", "0xc000012345", "/Users/dev/Library/Application Support/agy-x/gate/tmp/run-123/go-build111"), norm)
	norm2 := hashNormalizer(root, root, &toolEnv{gateDir: te.gateDir, tmpDir: te.gateDir + "/tmp/run-999"})
	b := errorHash(run("12ms", "/private/tmp/TestX999/004", "2026-12-09 11:22:33.456+01:00", "0xc0000abcde", te.gateDir+"/tmp/run-999/go-build987654"), norm2)
	if a == "" || a != b {
		t.Fatalf("hash not stable: %s vs %s", a, b)
	}
	// A different location is a different failure.
	moved := run("0.31s", "/tmp/x", "", "", "")
	moved[1].Output = strings.Replace(moved[1].Output, "calc_test.go:13", "calc_test.go:14", 1)
	if errorHash(moved, norm) == errorHash(run("0.31s", "/tmp/x", "", "", ""), norm) {
		t.Fatal("a moved failure must change the hash")
	}
	// Check order does not matter; passing checks do not contribute.
	r := run("1s", "/tmp/a", "", "", "")
	rev := []CheckResult{r[1], r[0]}
	if errorHash(r, norm) != errorHash(rev, norm) {
		t.Fatal("order-dependent hash")
	}
	// Timeouts hash by name, not by partial output.
	t1 := []CheckResult{{Name: "slow", Status: StatusTimeout, Output: "progress 10%"}}
	t2 := []CheckResult{{Name: "slow", Status: StatusTimeout, Output: "progress 70%"}}
	if errorHash(t1, norm) != errorHash(t2, norm) {
		t.Fatal("timeout hash depends on partial output")
	}
	if errorHash([]CheckResult{{Name: "x", Status: StatusPass}}, norm) != "" {
		t.Fatal("no failing check, no hash")
	}
}

func TestAggregateStatus(t *testing.T) {
	cr := func(sts ...string) []CheckResult {
		var out []CheckResult
		for i, s := range sts {
			out = append(out, CheckResult{Name: fmt.Sprint(i), Status: s})
		}
		return out
	}
	cases := []struct {
		in   []CheckResult
		want string
	}{
		{nil, StatusSkipped},
		{cr(StatusSkipped, StatusSkipped), StatusSkipped},
		{cr(StatusPass, StatusSkipped), StatusPass},
		{cr(StatusPass, StatusError), StatusError},
		{cr(StatusError, StatusFail), StatusFail},
		{cr(StatusPass, StatusTimeout), StatusFail},
	}
	for _, c := range cases {
		if got := aggregateStatus(c.in); got != c.want {
			t.Errorf("%v: got %s want %s", c.in, got, c.want)
		}
	}
}

func TestReportBudgetAndOrder(t *testing.T) {
	var out []string
	for i := 0; i < 400; i++ {
		out = append(out, fmt.Sprintf("pkg/file%03d.go:%d:2: undefined: thing%d", i, i+1, i))
	}
	res := Result{
		Status: StatusFail,
		Files:  []string{"pkg/a.go"},
		Checks: []CheckResult{
			{Name: "go-vet", Status: StatusFail, ExitCode: 1, Command: "go vet ./pkg", Output: strings.Join(out, "\n")},
			{Name: "tsc", Status: StatusSkipped, Reason: "tool not installed: npx", Command: "npx --no-install tsc --noEmit -p ."},
			{Name: "go-test", Status: StatusTimeout, Duration: 2 * time.Minute, Reason: "timed out after 2m0s; process tree killed", Command: "go test -count=1 ./pkg"},
		},
	}
	for _, max := range []int{6000, 1500, 600} {
		rep := buildReport(res, "/root", max)
		if len(rep) > max {
			t.Fatalf("report %d > %d bytes", len(rep), max)
		}
		first := strings.Index(rep, "pkg/file000.go:1:2")
		sum := strings.Index(rep, "Checks:")
		if max >= 1500 && (first < 0 || sum < 0 || first > sum) {
			t.Fatalf("max %d: file:line must come first, then the summary:\n%s", max, rep)
		}
		if max >= 1500 {
			for _, want := range []string{"- go-vet: FAIL (exit 1", "$ go vet ./pkg", "- tsc: SKIPPED: tool not installed: npx", "- go-test: TIMEOUT", "more file:line lines"} {
				if !strings.Contains(rep, want) {
					t.Fatalf("max %d: report lacks %q:\n%s", max, want, rep)
				}
			}
		}
	}
	// Anchors outside the root are not listed first.
	root, goroot := "/root", "/usr/local/go"
	if runtime.GOOS == "windows" {
		root, goroot = `C:\root`, `C:\Go`
	}
	inside := filepath.Join(root, "pkg", "a.go") + ":3: boom"
	res.Checks[0].Output = filepath.Join(goroot, "src", "testing", "testing.go") + ":1690 +0x1d\n" + inside
	rep := buildReport(res, root, 6000)
	head := rep[:strings.Index(rep, "Checks:")]
	if strings.Contains(head, "testing.go:1690") || !strings.Contains(head, inside) {
		t.Fatalf("anchor block:\n%s", head)
	}
}

func TestFormatOutputBound(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&b, "x.go:%d: error number %d %s\n", i, i, strings.Repeat("y", 50))
	}
	if got := formatOutput(b.String()); len(got) > outputMaxBytes || got == "" {
		t.Fatalf("output %d bytes", len(got))
	}
	// No error-shaped line: the tail is kept, still bounded.
	long := strings.Repeat(strings.Repeat("z", 3000)+"\n", 20)
	if got := formatOutput(long); len(got) > outputMaxBytes || got == "" {
		t.Fatalf("fallback output %d bytes", len(got))
	}
	if formatOutput(" \n\t") != "" {
		t.Fatal("blank output")
	}
}

func TestMissingToolDetection(t *testing.T) {
	cases := []struct {
		code    int
		out     string
		cmdline string
		want    string
		ok      bool
	}{
		{127, "sh: 1: ruff: not found\n", "ruff check a.py", "ruff", true},
		{127, "/bin/sh: line 1: ruff: command not found\n", "ruff check a.py", "ruff", true},
		{127, "zsh:1: command not found: ruff\n", "ruff check a.py", "ruff", true},
		{127, "sh: ruff: not found\n", "ruff check a.py", "ruff", true},
		{127, "sh: line 1: ruff: not found\n", "ruff check a.py", "ruff", true},
		{127, "bash: ./node_modules/.bin/tsc: No such file or directory\n", "./node_modules/.bin/tsc --noEmit", "./node_modules/.bin/tsc", true},
		{127, "zsh:1: no such file or directory: ./node_modules/.bin/tsc\n", "./node_modules/.bin/tsc --noEmit", "./node_modules/.bin/tsc", true},
		{127, "ksh: ./node_modules/.bin/tsc: not found\n", "./node_modules/.bin/tsc --noEmit", "./node_modules/.bin/tsc", true},
		{9009, "'ruff' is not recognized as an internal or external command,\noperable program or batch file.\n", "ruff check a.py", "ruff", true},
		{1, "ruff : The term 'ruff' is not recognized as the name of a cmdlet, function, script file, or operable program.\n    + FullyQualifiedErrorId : CommandNotFoundException\n", "ruff check a.py", "ruff", true},
		{1, "npm error could not determine executable to run\n", "npx --no-install tsc --noEmit -p .", "tsc", true},
		{1, "npm error code ENOTCACHED\nnpm error request to https://registry.npmjs.org/tsc failed: cache mode is 'only-if-cached' but no cached response is available.\n", "npx --no-install --offline tsc --noEmit -p .", "tsc", true},
		{1, "npm error npx canceled due to missing packages and no YES option: [\"tsc@2.0.4\"]\n", "npx --no-install --offline tsc --noEmit -p .", "tsc", true},
		{1, "ruff: The term 'ruff' is not recognized as a name of a cmdlet, function, script file, or executable program.\nCheck the spelling of the name.\n", "ruff check a.py", "ruff", true},
		{1, "ruff : The term 'ruff' is not recognized as the name of a\ncmdlet, function, script file, or operable program.\n", "ruff check a.py", "ruff", true},
		{1, "    + CategoryInfo          : ObjectNotFound: (ruff:String) [], CommandNotFoundException\n", "ruff check a.py", "ruff", true},
		// A tool that prints "not found" for something else is a failure.
		{1, "helper: command not found\n", "go test ./...", "", false},
		{127, "ci.sh: line 3: helper: command not found\n", "sh ci.sh", "", false},
		{127, "ci.sh: line 3: helper: not found\n", "sh ci.sh", "", false},
		{127, "", "ruff check a.py", "", false},
		{127, "FAIL\n", "./ci.sh", "", false},
		{127, "", "env helper", "", false},
		{127, "./ci.sh: line 3: ./helper: No such file or directory\n", "./ci.sh", "", false},
		{1, "bash: ./node_modules/.bin/tsc: No such file or directory\n", "./node_modules/.bin/tsc --noEmit", "", false},
		{1, "sh: go: not found\n", "go test ./...", "", false},
		{1, "error: go: not found\n", "go test ./...", "", false},
		{1, "bash: go: command not found\n", "go test ./...", "", false},
		{1, "zsh:1: command not found: go\n", "go test ./...", "", false},
		{1, "--- FAIL: TestShell\n    shell_test.go:9: got CommandNotFoundException\nFAIL\n", "go test ./...", "", false},
		{1, "    + CategoryInfo          : ObjectNotFound: (helper:String) [], CommandNotFoundException\n", "ruff check a.py", "", false},
		{2, "a.ts(1,7): error TS2322: Type '\"npm error code ENOTCACHED\"' is not assignable to type '\"a\"'.\n", "npx --no-install --offline tsc --noEmit -p .", "", false},
		{1, "a.ts\n  1:7  error  'npm ERR! could not determine executable to run' is unused  no-unused-vars\n", "npx --no-install eslint .", "", false},
		{1, "config file not found\n", "ruff check a.py", "", false},
		{2, "'other' is not recognized as an internal or external command\n", "ruff check a.py", "", false},
		{0, "zsh:1: command not found: x\n", "x", "", false},
	}
	for _, c := range cases {
		got, ok := missingTool(outcome{exitCode: c.code, output: c.out}, c.cmdline)
		if ok != c.ok || got != c.want {
			t.Errorf("%d %q: got %q %v want %q %v", c.code, c.out, got, ok, c.want, c.ok)
		}
	}
}

func TestCaptureBounds(t *testing.T) {
	var c capture
	chunk := strings.Repeat("a", 1000) + "\n"
	for i := 0; i < 1000; i++ {
		c.Write([]byte(chunk))
	}
	c.Write([]byte("LAST LINE\n"))
	s := c.String()
	if len(s) > captureHead+captureTail+100 || !strings.HasSuffix(s, "LAST LINE\n") || !strings.Contains(s, "bytes of output omitted") {
		t.Fatalf("capture %d bytes", len(s))
	}
}

func TestConcurrencyLimit(t *testing.T) {
	if isWindows() {
		t.Skip("uses POSIX shell syntax")
	}
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)
	if concurrency() != 2 {
		t.Fatalf("concurrency %d with GOMAXPROCS 4", concurrency())
	}
	root := tempRoot(t)
	writeFile(t, root, "a.txt", "")
	var checks []config.GateCheck
	for i := 0; i < 6; i++ {
		n := fmt.Sprint(i)
		checks = append(checks, config.GateCheck{Name: "c" + n, Match: []string{"*.txt"},
			Command: "touch running." + n + "; sleep 0.4; ls running.* | wc -l > seen." + n + "; rm running." + n})
	}
	cfg := withChecks(defaultConfig(t), checks...)
	start := time.Now()
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a.txt"}, Spec: fullAccessSpec(root)})
	if r.Status != StatusPass {
		t.Fatalf("got\n%s", dump(r))
	}
	maxSeen := 0
	for i := 0; i < 6; i++ {
		var n int
		fmt.Sscan(readFile(t, root, "seen."+fmt.Sprint(i)), &n)
		maxSeen = max(maxSeen, n)
	}
	if maxSeen > 2 {
		t.Fatalf("%d checks ran at once, limit 2", maxSeen)
	}
	// Six 0.4s checks, two at a time: about 1.2s, clearly less than serial.
	if el := time.Since(start); el > 2300*time.Millisecond {
		t.Fatalf("checks did not run concurrently: %s", el)
	}
}

func TestRebaseAnchors(t *testing.T) {
	out := "# example.com/tools/x\nx/x.go:5:2: bad\n./y.go:3: worse\n\tz_test.go:7: indented\n/abs/a.go:1: absolute"
	want := "# example.com/tools/x\ntools/x/x.go:5:2: bad\n./tools/y.go:3: worse\n\tz_test.go:7: indented\n/abs/a.go:1: absolute"
	if got := rebaseAnchors(out, "tools"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// go vet on Windows prints backslashes; the rebased anchor keeps them.
	wantWin := "tools/x\\x.go:5:24: bad"
	if runtime.GOOS == "windows" {
		wantWin = `tools\x\x.go:5:24: bad`
	}
	if got := rebaseAnchors(`x\x.go:5:24: bad`, "tools"); got != wantWin {
		t.Errorf("got %q want %q", got, wantWin)
	}
}
