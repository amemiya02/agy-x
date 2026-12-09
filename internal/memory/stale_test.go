package memory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/vcs"
)

type repo struct {
	t   *testing.T
	git *vcs.Git
	dir string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	g, err := vcs.FindGit()
	if err != nil {
		t.Skipf("git not available: %v", err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &repo{t: t, git: g, dir: dir}
	r.git1("init", "-q")
	return r
}

func (r *repo) git1(args ...string) {
	r.t.Helper()
	base := []string{"-c", "user.name=agy-x test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}
	if out, err := r.git.Run(context.Background(), r.dir, append(base, args...)...); err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (r *repo) write(rel, content string) {
	r.t.Helper()
	p := filepath.Join(r.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) commit(msg string) {
	r.git1("add", "-A")
	r.git1("commit", "-q", "-m", msg)
}

func fixAt(wsRoot string, files []string, symbols []string) Candidate {
	return Candidate{Workspace: wsRoot, Kind: "fix", Confidence: 0.8,
		Content:  "`go build ./...` failed: undefined: NewClient. Fixed by editing " + strings.Join(files, ", ") + ".",
		Evidence: Evidence{Conversation: "c", Steps: []int{1, 2, 3}, Files: files, Symbols: symbols, Source: SourceErrorFix}}
}

func TestStalenessDeleteRestore(t *testing.T) {
	r := newRepo(t)
	r.write("pkg/a.go", "package pkg\n\nfunc NewClient() {}\n")
	r.write("pkg/b.go", "package pkg\n")
	r.commit("init")
	e := newEnv(t, r.git)
	e.cfg.StaleAfter.Duration = 0
	m := e.promote(fixAt(r.dir, []string{"pkg/a.go"}, []string{"NewClient"}))
	if rep := e.govern(r.dir); rep != (GovernReport{}) {
		t.Fatalf("healthy evidence changed state: %+v", rep)
	}

	if err := os.Remove(filepath.Join(r.dir, "pkg", "a.go")); err != nil {
		t.Fatal(err)
	}
	rep := e.govern(r.dir)
	got := e.get(m.ID)
	if rep.MarkedStale != 1 || got.Status != StatusStale || got.StaleReason != "evidence missing: deleted pkg/a.go" {
		t.Fatalf("after delete: %+v %+v", rep, got)
	}
	if rep := e.govern(r.dir); rep != (GovernReport{}) {
		t.Fatalf("second run not idempotent: %+v", rep)
	}

	r.git1("checkout", "--", "pkg/a.go")
	rep = e.govern(r.dir)
	got = e.get(m.ID)
	if rep.Restored != 1 || got.Status != StatusActive || got.StaleReason != "" {
		t.Fatalf("after restore: %+v %+v", rep, got)
	}
	acts := e.auditActions(m.ID)
	if !hasString(acts, AuditSuspect) || !hasString(acts, AuditStale) || acts[len(acts)-1] != AuditRestore {
		t.Fatalf("audit = %v", acts)
	}
}

func TestStalenessRenames(t *testing.T) {
	r := newRepo(t)
	r.write("old/committed.go", "package old\n")
	r.write("old/staged.go", "package old\n")
	r.commit("init")
	e := newEnv(t, r.git)
	e.cfg.StaleAfter.Duration = 0
	committed := e.promote(fixAt(r.dir, []string{"old/committed.go"}, nil))
	staged := e.promote(Candidate{Workspace: r.dir, Kind: "fix", Confidence: 0.8, Content: "Second fix touching old/staged.go only.",
		Evidence: Evidence{Files: []string{"old/staged.go"}, Source: SourceErrorFix}})

	if err := os.MkdirAll(filepath.Join(r.dir, "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.git1("mv", "old/committed.go", "new/committed.go")
	r.commit("move committed")
	r.git1("mv", "old/staged.go", "new/staged.go") // staged, not committed

	rep := e.govern(r.dir)
	if rep.MarkedStale != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if got := e.get(committed.ID).StaleReason; got != "evidence missing: renamed old/committed.go → new/committed.go" {
		t.Fatalf("committed rename reason = %q", got)
	}
	if got := e.get(staged.ID).StaleReason; got != "evidence missing: renamed old/staged.go → new/staged.go" {
		t.Fatalf("staged rename reason = %q", got)
	}
}

func TestStalenessSymbolGone(t *testing.T) {
	r := newRepo(t)
	r.write("a.go", "package a\n\nfunc NewClient() {}\n")
	r.write("sym.go", "package a\n\nconst UniqueMarkerSymbol = 1\n")
	r.commit("init")
	e := newEnv(t, r.git)
	e.cfg.StaleAfter.Duration = 0
	m := e.promote(fixAt(r.dir, []string{"a.go"}, []string{"NewClient"}))
	symOnly := e.promote(Candidate{Workspace: r.dir, Kind: "warning", Confidence: 0.9, Content: "UniqueMarkerSymbol must stay in sync with the server.",
		Evidence: Evidence{Symbols: []string{"UniqueMarkerSymbol"}}})
	e.govern(r.dir)

	r.write("a.go", "package a\n\nfunc NewClientV2() {}\n")
	r.write("sym.go", "package a\n")
	r.commit("drop symbols")
	rep := e.govern(r.dir)
	if rep.MarkedStale != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if got := e.get(m.ID).StaleReason; got != "evidence missing: symbol NewClient no longer in a.go" {
		t.Fatalf("reason = %q", got)
	}
	if got := e.get(symOnly.ID).StaleReason; got != "evidence missing: symbol UniqueMarkerSymbol no longer in the workspace" {
		t.Fatalf("symbol-only reason = %q", got)
	}
	r.write("a.go", "package a\n\nfunc NewClient() {}\n")
	if rep := e.govern(r.dir); rep.Restored != 1 || e.get(m.ID).Status != StatusActive {
		t.Fatalf("symbol back: %+v", rep)
	}
}

func TestStalenessGraceAndArchive(t *testing.T) {
	r := newRepo(t)
	r.write("x.go", "package x\n")
	r.write("pinned.go", "package x\n")
	r.write("pending.go", "package x\n")
	r.commit("init")
	e := newEnv(t, r.git)
	e.cfg.StaleAfter.Duration = 72 * time.Hour
	e.cfg.ArchiveAfter.Duration = 720 * time.Hour
	e.cfg.MinUtility = 0 // isolate staleness from pruning over the long clock jumps
	m := e.promote(fixAt(r.dir, []string{"x.go"}, nil))
	pinned := e.promote(Candidate{Workspace: r.dir, Kind: "fact", Confidence: 0.9, Content: "pinned.go holds the wire format.",
		Evidence: Evidence{Files: []string{"pinned.go"}}})
	if _, err := e.svc.Act(e.ctx, pinned.ID, ActionPin, "", "", ""); err != nil {
		t.Fatal(err)
	}
	pending := e.promote(Candidate{Workspace: r.dir, Kind: "fact", Confidence: 0.2, Content: "pending.go is generated.",
		Evidence: Evidence{Files: []string{"pending.go"}}})
	if pending.Status != StatusPending {
		t.Fatalf("pending = %+v", pending)
	}
	for _, f := range []string{"x.go", "pinned.go", "pending.go"} {
		if err := os.Remove(filepath.Join(r.dir, f)); err != nil {
			t.Fatal(err)
		}
	}

	rep := e.govern(r.dir)
	got := e.get(m.ID)
	if rep.MarkedStale != 0 || got.Status != StatusActive || !strings.Contains(got.StaleReason, "deleted x.go") {
		t.Fatalf("grace period: %+v %+v", rep, got)
	}
	e.clock.Advance(71 * time.Hour)
	if rep := e.govern(r.dir); rep.MarkedStale != 0 {
		t.Fatalf("went stale inside the grace period: %+v", rep)
	}
	e.clock.Advance(2 * time.Hour)
	if rep := e.govern(r.dir); rep.MarkedStale != 1 || e.get(m.ID).Status != StatusStale {
		t.Fatalf("not stale after stale_after: %+v", rep)
	}
	e.clock.Advance(719 * time.Hour)
	if rep := e.govern(r.dir); rep.Archived != 0 {
		t.Fatalf("archived early: %+v", rep)
	}
	e.clock.Advance(time.Hour)
	if rep := e.govern(r.dir); rep.Archived != 1 || e.get(m.ID).Status != StatusArchived {
		t.Fatalf("not archived after archive_after: %+v", rep)
	}
	if p := e.get(pinned.ID); p.Status != StatusPinned || !strings.Contains(p.StaleReason, "deleted pinned.go") {
		t.Fatalf("pinned = %+v", p)
	}
	if p := e.get(pending.ID); p.Status != StatusPending || !strings.Contains(p.StaleReason, "deleted pending.go") {
		t.Fatalf("pending = %+v", p)
	}
	acts := e.auditActions(m.ID)
	want := []string{AuditPromote, AuditSuspect, AuditStale, ActionArchive}
	if strings.Join(acts, ",") != strings.Join(want, ",") {
		t.Fatalf("audit = %v, want %v", acts, want)
	}

	// Evidence returning during the grace period clears the suspicion.
	r.write("pinned.go", "package x\n")
	e.govern(r.dir)
	if p := e.get(pinned.ID); p.StaleReason != "" {
		t.Fatalf("pinned warning not cleared: %+v", p)
	}
	if acts := e.auditActions(pinned.ID); acts[len(acts)-1] != AuditEvidenceOK {
		t.Fatalf("pinned audit = %v", acts)
	}
}

func TestStalenessWithoutGit(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc Run() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, nil) // git not installed
	e.cfg.StaleAfter.Duration = 0
	m := e.promote(fixAt(dir, []string{"main.go"}, []string{"Run"}))
	symOnly := e.promote(Candidate{Workspace: dir, Kind: "warning", Confidence: 0.9, Content: "Run must stay idempotent.",
		Evidence: Evidence{Symbols: []string{"Run"}}})
	if rep := e.govern(dir); rep != (GovernReport{}) {
		t.Fatalf("healthy: %+v", rep)
	}
	if err := os.Remove(filepath.Join(dir, "main.go")); err != nil {
		t.Fatal(err)
	}
	rep := e.govern(dir)
	if rep.MarkedStale != 1 || e.get(m.ID).StaleReason != "evidence missing: deleted main.go" {
		t.Fatalf("os.Stat fallback: %+v %+v", rep, e.get(m.ID))
	}
	if e.get(symOnly.ID).Status != StatusActive {
		t.Fatal("symbol-only evidence cannot be verified without git and must be kept")
	}

	// git installed but the workspace is not a repository behaves the same.
	if g, err := vcs.FindGit(); err == nil {
		e2 := newEnv(t, g)
		e2.cfg.StaleAfter.Duration = 0
		if err := os.WriteFile(filepath.Join(dir, "other.go"), []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		m2 := e2.promote(fixAt(dir, []string{"other.go"}, nil))
		os.Remove(filepath.Join(dir, "other.go"))
		if rep := e2.govern(dir); rep.MarkedStale != 1 || e2.get(m2.ID).StaleReason != "evidence missing: deleted other.go" {
			t.Fatalf("non-repo: %+v", rep)
		}
	}
}

func TestStalenessWorkspaceInRepoSubdir(t *testing.T) {
	r := newRepo(t)
	r.write("svc/api/handler.go", "package api\n")
	r.commit("init")
	wsRoot := filepath.Join(r.dir, "svc")
	e := newEnv(t, r.git)
	e.cfg.StaleAfter.Duration = 0
	m := e.promote(fixAt(wsRoot, []string{"api/handler.go"}, nil))
	r.git1("mv", "svc/api/handler.go", "svc/api/routes.go")
	if rep := e.govern(wsRoot); rep.MarkedStale != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if got := e.get(m.ID).StaleReason; got != "evidence missing: renamed api/handler.go → api/routes.go" {
		t.Fatalf("reason = %q", got)
	}
}
