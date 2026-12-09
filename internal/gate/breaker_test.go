package gate

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func failResult(hash string) Result {
	return Result{
		Status:    StatusFail,
		ErrorHash: hash,
		Files:     []string{"calc.go", "calc_test.go"},
		Checks: []CheckResult{
			{Name: "go-test", Command: "go test -count=1 .", Status: StatusFail, ExitCode: 1, Duration: 1500 * time.Millisecond, Output: "calc_test.go:13: Mul(2, 3) = 6, want 7", Files: []string{"calc_test.go"}},
			{Name: "go-vet", Command: "go vet .", Status: StatusPass, Duration: 300 * time.Millisecond},
		},
		Report:   "agy-x quality gate: FAIL (go-test; 2 file(s) in scope). Fix these problems:\ncalc_test.go:13: Mul(2, 3) = 6, want 7\n",
		Duration: 1800 * time.Millisecond,
	}
}

func passResult() Result {
	return Result{Status: StatusPass, Files: []string{"calc.go"}, Checks: []CheckResult{{Name: "go-test", Status: StatusPass}},
		Report: "agy-x quality gate: PASS (go-test; 1 file(s) in scope).\n"}
}

func decide(t *testing.T, b *Breaker, conv string, max int, r Result) Decision {
	t.Helper()
	d, err := b.Decide(context.Background(), conv, "/ws", max, r)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func assertState(t *testing.T, b *Breaker, conv, state string, attempt int) {
	t.Helper()
	s, a, err := b.State(context.Background(), conv)
	if err != nil {
		t.Fatal(err)
	}
	if s != state || a != attempt {
		t.Fatalf("state %s/%d, want %s/%d", s, a, state, attempt)
	}
}

func TestBreakerSameHashTwiceBlocks(t *testing.T) {
	b := NewBreaker(newStore(t), nil)
	assertState(t, b, "c1", CircuitClosed, 0)

	d := decide(t, b, "c1", 3, failResult("aaa"))
	if !d.Continue || d.State != CircuitClosed || d.Attempt != 1 || strings.HasPrefix(d.Reason, "BLOCKER") {
		t.Fatalf("first failure: %+v", d)
	}
	if !strings.Contains(d.Reason, "attempt 1 of 3") || !strings.Contains(d.Reason, "calc_test.go:13") {
		t.Fatalf("retry reason: %s", d.Reason)
	}
	assertState(t, b, "c1", CircuitClosed, 1)

	d = decide(t, b, "c1", 3, failResult("aaa"))
	if !d.Continue || d.State != CircuitOpen || d.Attempt != 2 {
		t.Fatalf("repeat: %+v", d)
	}
	if !strings.HasPrefix(d.Reason, "BLOCKER REPORT") || !strings.Contains(d.Reason, "twice in a row") ||
		!strings.Contains(d.Reason, "Stop retrying") || !strings.Contains(d.Reason, "file:line") ||
		!strings.Contains(d.Reason, "attempt 1: fail: go-test=fail") || !strings.Contains(d.Reason, "calc_test.go:13") {
		t.Fatalf("blocker reason:\n%s", d.Reason)
	}
	assertState(t, b, "c1", CircuitReleased, 2)
	var stored string
	if err := b.st.DB().QueryRow(`SELECT blocker_report FROM circuit_state WHERE conversation_id = 'c1'`).Scan(&stored); err != nil || stored != d.Reason {
		t.Fatalf("blocker_report not stored: %v", err)
	}

	// Released: further stops are allowed.
	d = decide(t, b, "c1", 3, failResult("aaa"))
	if d.Continue || d.State != CircuitReleased {
		t.Fatalf("released: %+v", d)
	}
	d = decide(t, b, "c1", 3, failResult("bbb"))
	if d.Continue {
		t.Fatalf("released, other failure: %+v", d)
	}

	// A new user turn closes the circuit again.
	if err := b.ResetTurn(context.Background(), "c1"); err != nil {
		t.Fatal(err)
	}
	assertState(t, b, "c1", CircuitClosed, 0)
	d = decide(t, b, "c1", 3, failResult("aaa"))
	if !d.Continue || d.State != CircuitClosed || d.Attempt != 1 {
		t.Fatalf("after reset: %+v", d)
	}

	runs, err := b.History(context.Background(), "c1", 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range runs {
		got = append(got, fmt.Sprintf("%s/%d", r.Status, r.Attempt))
	}
	if want := []string{"fail/1", "fail/2", "fail/2", "released/2", "fail/1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("history %v want %v", got, want)
	}
}

func TestBreakerMaxAttempts(t *testing.T) {
	b := NewBreaker(newStore(t), nil)
	for i, h := range []string{"h1", "h2"} {
		d := decide(t, b, "c", 2, failResult(h))
		if !d.Continue || d.State != CircuitClosed || d.Attempt != i+1 {
			t.Fatalf("attempt %d: %+v", i+1, d)
		}
	}
	d := decide(t, b, "c", 2, failResult("h3"))
	if !d.Continue || d.State != CircuitOpen || d.Attempt != 3 || !strings.HasPrefix(d.Reason, "BLOCKER REPORT") || !strings.Contains(d.Reason, "after 3 attempts (limit 2)") {
		t.Fatalf("over the limit: %+v", d)
	}
	if !strings.Contains(d.Reason, "attempt 1:") || !strings.Contains(d.Reason, "attempt 2:") {
		t.Fatalf("earlier attempts missing:\n%s", d.Reason)
	}
	assertState(t, b, "c", CircuitReleased, 3)
	if d := decide(t, b, "c", 2, failResult("h4")); d.Continue {
		t.Fatalf("released: %+v", d)
	}
	// maxAttempts below 1 counts as 1.
	b2 := NewBreaker(newStore(t), nil)
	if d := decide(t, b2, "c", 0, failResult("x")); !d.Continue || d.State != CircuitClosed {
		t.Fatalf("max 0, first: %+v", d)
	}
	if d := decide(t, b2, "c", 0, failResult("y")); d.State != CircuitOpen {
		t.Fatalf("max 0, second: %+v", d)
	}
}

func TestBreakerPassResets(t *testing.T) {
	b := NewBreaker(newStore(t), nil)
	decide(t, b, "c", 3, failResult("aaa"))
	d := decide(t, b, "c", 3, passResult())
	if d.Continue || d.State != CircuitClosed || d.Attempt != 0 || !strings.Contains(d.Reason, "PASS") {
		t.Fatalf("pass: %+v", d)
	}
	assertState(t, b, "c", CircuitClosed, 0)
	// The previous hash is forgotten: the same failure again is attempt 1.
	if d := decide(t, b, "c", 3, failResult("aaa")); !d.Continue || d.State != CircuitClosed || d.Attempt != 1 {
		t.Fatalf("after pass: %+v", d)
	}
	// A pass also closes a released circuit.
	decide(t, b, "c", 3, failResult("aaa"))
	assertState(t, b, "c", CircuitReleased, 2)
	decide(t, b, "c", 3, passResult())
	assertState(t, b, "c", CircuitClosed, 0)
	runs, _ := b.History(context.Background(), "c", 1)
	if len(runs) != 1 || runs[0].Status != StatusPass || runs[0].Attempt != 3 {
		t.Fatalf("pass row: %+v", runs)
	}
}

func TestBreakerSkippedAndErrorAllowStop(t *testing.T) {
	b := NewBreaker(newStore(t), nil)
	decide(t, b, "c", 3, failResult("aaa"))
	skipped := Result{Status: StatusSkipped, Files: []string{"a.ts"}, Checks: []CheckResult{{Name: "tsc", Status: StatusSkipped, Reason: "tool not installed: npx"}}}
	d := decide(t, b, "c", 3, skipped)
	if d.Continue || d.State != CircuitClosed || d.Attempt != 1 || !strings.Contains(d.Reason, "tsc skipped: tool not installed: npx") {
		t.Fatalf("skipped: %+v", d)
	}
	errored := Result{Status: StatusError, Checks: []CheckResult{{Name: "go-test", Status: StatusError, Reason: "blocked by the OS sandbox (network: proxy.golang.org)"}}}
	d = decide(t, b, "c", 3, errored)
	if d.Continue || !strings.Contains(d.Reason, "could not verify") || !strings.Contains(d.Reason, "proxy.golang.org") {
		t.Fatalf("error: %+v", d)
	}
	none := Result{Status: StatusSkipped, Files: []string{"README.md"}}
	if d := decide(t, b, "c", 3, none); d.Continue || !strings.Contains(d.Reason, "no configured check matches the 1 changed file(s)") {
		t.Fatalf("nothing selected: %+v", d)
	}
	// Skips and errors do not consume attempts or reset the last hash.
	assertState(t, b, "c", CircuitClosed, 1)
	if d := decide(t, b, "c", 3, failResult("aaa")); d.State != CircuitOpen {
		t.Fatalf("same failure after a skip must trip: %+v", d)
	}
	if _, err := b.Decide(context.Background(), "c", "/ws", 3, Result{Status: "weird"}); err == nil {
		t.Fatal("unknown status accepted")
	}
	if _, err := b.Decide(context.Background(), "", "/ws", 3, passResult()); err == nil {
		t.Fatal("empty conversation accepted")
	}
}

func TestBreakerHistory(t *testing.T) {
	b := NewBreaker(newStore(t), nil)
	ctx := context.Background()
	before := time.Now().Add(-time.Second)
	decide(t, b, "c", 9, failResult("h1"))
	decide(t, b, "c", 9, passResult())
	decide(t, b, "other", 9, failResult("zz"))
	runs, err := b.History(ctx, "c", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].Status != StatusPass || runs[1].Status != StatusFail || runs[0].ID <= runs[1].ID {
		t.Fatalf("order: %+v", runs)
	}
	f := runs[1]
	want := failResult("h1")
	if f.Conversation != "c" || f.Workspace != "/ws" || f.ErrorHash != "h1" || f.Report != want.Report || f.DurationMS != 1800 {
		t.Fatalf("row: %+v", f)
	}
	if !reflect.DeepEqual(f.Checks, want.Checks) || !reflect.DeepEqual(f.Files, want.Files) {
		t.Fatalf("decoding:\n%+v\n%+v", f.Checks, want.Checks)
	}
	if f.CreatedAt.Before(before) || f.CreatedAt.After(time.Now().Add(time.Second)) || !strings.HasPrefix(f.Summary, "fail: go-test=fail, go-vet=pass") {
		t.Fatalf("created %v summary %q", f.CreatedAt, f.Summary)
	}
	if runs[0].Checks == nil || runs[0].Files == nil {
		t.Fatal("decoded slices must not be nil")
	}
	// Limits: default 20, max 200.
	for i := 0; i < 205; i++ {
		decide(t, b, "many", 1000, Result{Status: StatusSkipped})
	}
	if runs, _ := b.History(ctx, "many", 0); len(runs) != 20 {
		t.Fatalf("default limit: %d", len(runs))
	}
	if runs, _ := b.History(ctx, "many", 1000); len(runs) != 200 {
		t.Fatalf("max limit: %d", len(runs))
	}
	if runs, _ := b.History(ctx, "nobody", 5); len(runs) != 0 {
		t.Fatalf("unknown conversation: %d", len(runs))
	}
}

func TestBreakerConcurrentConversations(t *testing.T) {
	b := NewBreaker(newStore(t), nil)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			conv := fmt.Sprintf("conv-%d", i)
			hash := fmt.Sprintf("h%d", i)
			steps := []struct {
				r     Result
				cont  bool
				state string
			}{
				{failResult(hash + "a"), true, CircuitClosed},
				{passResult(), false, CircuitClosed},
				{failResult(hash), true, CircuitClosed},
				{failResult(hash), true, CircuitOpen},
				{failResult(hash), false, CircuitReleased},
			}
			for n, s := range steps {
				d, err := b.Decide(ctx, conv, "/ws", 3, s.r)
				if err != nil {
					errs <- err
					return
				}
				if d.Continue != s.cont || d.State != s.state {
					errs <- fmt.Errorf("%s step %d: %+v", conv, n, d)
					return
				}
			}
			if err := b.ResetTurn(ctx, conv); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		conv := fmt.Sprintf("conv-%d", i)
		assertState(t, b, conv, CircuitClosed, 0)
		runs, err := b.History(ctx, conv, 0)
		if err != nil || len(runs) != 5 {
			t.Fatalf("%s: %d runs, %v", conv, len(runs), err)
		}
	}
}

func TestBreakerResetWithoutCircuit(t *testing.T) {
	b := NewBreaker(newStore(t), nil)
	if err := b.ResetTurn(context.Background(), "never-gated"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.st.DB().QueryRow(`SELECT COUNT(*) FROM circuit_state`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("reset created a circuit: %d %v", n, err)
	}
	assertState(t, b, "never-gated", CircuitClosed, 0)
}
