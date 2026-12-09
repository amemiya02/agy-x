package memory

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
)

var ws = absPath("/work/proj")

func pref(content string, conf float64, conv string, steps ...int) Candidate {
	return Candidate{Workspace: ws, Kind: string(KindPreference), Content: content, Confidence: conf,
		Evidence: Evidence{Conversation: conv, Steps: steps, Source: SourceCorrection}}
}

func TestStageFingerprintDedupe(t *testing.T) {
	e := newEnv(t, nil)
	c := pref("Use pnpm, not npm.", 0.7, "conv-a", 3)
	if n := e.stage(c, c); n != 1 {
		t.Fatalf("in-batch duplicate staged: %d", n)
	}
	if n := e.stage(c); n != 0 {
		t.Fatalf("re-extraction of the same steps staged again: %d", n)
	}
	if n := e.stage(pref("use PNPM, not npm", 0.7, "conv-a", 9)); n != 1 {
		t.Fatalf("same content from later steps must be staged (reinforcement): %d", n)
	}
	if n := e.stage(pref("Use pnpm, not npm.", 0.7, "conv-b", 3)); n != 1 {
		t.Fatalf("other conversation must be staged: %d", n)
	}
	noSteps := Candidate{Workspace: ws, Kind: "fact", Content: "CI runs on Linux only."}
	if e.stage(noSteps) != 1 || e.stage(noSteps) != 0 {
		t.Fatal("pending step-less duplicate staged twice")
	}
	if n := e.stage(Candidate{Workspace: ws, Kind: "bogus", Content: "x"}, Candidate{Workspace: ws, Kind: "fact", Content: " \x00 "}); n != 0 {
		t.Fatalf("invalid candidates staged: %d", n)
	}
	if p, err := e.svc.PendingStaged(e.ctx, ws); err != nil || p != 4 {
		t.Fatalf("pending = %d %v", p, err)
	}
	// After governance the step-less candidate may be staged again.
	e.govern(ws)
	if e.stage(noSteps) != 1 {
		t.Fatal("processed step-less candidate blocked a new observation")
	}
}

func TestGovernPromoteAndExactMerge(t *testing.T) {
	e := newEnv(t, nil)
	e.stage(pref("Use pnpm, not npm.", 0.7, "conv-a", 3), pref("use pnpm, NOT npm", 0.7, "conv-b", 5))
	rep := e.govern(ws)
	if rep.Promoted != 1 || rep.Merged != 1 {
		t.Fatalf("report = %+v", rep)
	}
	ms := e.list(ws)
	if len(ms) != 1 {
		t.Fatalf("memories = %+v", ms)
	}
	m := ms[0]
	u0 := initialUtility(0.7, false)
	wantU := u0 + (1-u0)*0.7
	if m.Status != StatusActive || m.Hits != 2 || math.Abs(m.Utility-wantU) > 1e-9 {
		t.Fatalf("memory = %+v, want utility %v", m, wantU)
	}
	if m.Evidence.Conversation != "conv-b" || !reflect.DeepEqual(m.Evidence.Steps, []int{5}) {
		t.Fatalf("evidence = %+v", m.Evidence)
	}
	if got := e.auditActions(m.ID); !reflect.DeepEqual(got, []string{AuditPromote, AuditMerge}) {
		t.Fatalf("audit = %v", got)
	}
	if e.count("SELECT COUNT(*) FROM memory_staging WHERE processed_at IS NULL") != 0 {
		t.Fatal("staging not processed")
	}
}

func TestGovernFTSJaccardMerge(t *testing.T) {
	e := newEnv(t, nil)
	base := "Run go test with -race before pushing changes to the store package"
	e.promote(Candidate{Workspace: ws, Kind: "convention", Content: base, Confidence: 0.8})
	// Same tokens, different wording/punctuation/case → similar (not exact).
	e.stage(Candidate{Workspace: ws, Kind: "convention", Content: "Run `go test` with -race before pushing changes to the store package!!", Confidence: 0.8,
		Evidence: Evidence{Conversation: "c2", Steps: []int{1}, Files: []string{"internal/store/store.go"}}})
	// Different kind with same text is not merged.
	e.stage(Candidate{Workspace: ws, Kind: "preference", Content: base, Confidence: 0.8})
	// Unrelated convention is not merged.
	e.stage(Candidate{Workspace: ws, Kind: "convention", Content: "Keep migrations append-only; never edit an applied migration", Confidence: 0.8})
	rep := e.govern(ws)
	if rep.Merged != 1 || rep.Promoted != 2 {
		t.Fatalf("report = %+v", rep)
	}
	var conv []Memory
	for _, m := range e.list(ws) {
		if m.Kind == KindConvention {
			conv = append(conv, m)
		}
	}
	if len(conv) != 2 {
		t.Fatalf("conventions = %+v", conv)
	}
	var merged Memory
	for _, m := range conv {
		if m.Content == base {
			merged = m
		}
	}
	if merged.Hits != 2 || !reflect.DeepEqual(merged.Evidence.Files, []string{"internal/store/store.go"}) {
		t.Fatalf("merged = %+v", merged)
	}
	entries, _ := e.svc.Audit(e.ctx, merged.ID)
	last := entries[len(entries)-1]
	if last.Action != AuditMerge || !strings.Contains(last.Detail, `"match":"similar"`) || !strings.Contains(last.Detail, `"jaccard"`) {
		t.Fatalf("merge audit = %+v", last)
	}
}

func TestGovernLowConfidencePendingUntilCorroborated(t *testing.T) {
	e := newEnv(t, nil)
	cmd := func(conv string) Candidate {
		return Candidate{Workspace: ws, Kind: "command", Content: "Test command: `go test ./...`.", Confidence: 0.3,
			Evidence: Evidence{Conversation: conv, Steps: []int{2}, Commands: []string{"go test ./..."}, Source: SourceCommand}}
	}
	m := e.promote(cmd("c1"))
	if m.Status != StatusPending {
		t.Fatalf("single observation should stay pending: %+v", m)
	}
	e.stage(cmd("c2"))
	e.govern(ws)
	m = e.get(m.ID)
	if m.Status != StatusActive || m.Hits != 2 {
		t.Fatalf("corroborated command not activated: %+v", m)
	}
	acts := e.auditActions(m.ID)
	if acts[len(acts)-1] != AuditActivate {
		t.Fatalf("audit = %v", acts)
	}
}

func TestRequireApproval(t *testing.T) {
	e := newEnv(t, nil)
	e.cfg.RequireApproval = true
	m := e.promote(pref("From now on, run gofmt before committing.", 0.8, "c", 1))
	if m.Status != StatusPending {
		t.Fatalf("status = %s", m.Status)
	}
	e.stage(pref("From now on, run gofmt before committing.", 0.8, "c2", 1))
	e.govern(ws)
	if e.get(m.ID).Status != StatusPending {
		t.Fatal("corroboration must not bypass require_approval")
	}
	r, err := e.svc.Remember(e.ctx, e.cfg, ws, KindFact, "Deploys happen on Fridays.", "")
	if err != nil || r.Status != StatusPending {
		t.Fatalf("remember under approval = %+v %v", r, err)
	}
	a, err := e.svc.Act(e.ctx, m.ID, ActionApprove, "", "looks right", "")
	if err != nil || a.Status != StatusActive {
		t.Fatalf("approve = %+v %v", a, err)
	}
}

func TestDecayAndPruneMath(t *testing.T) {
	e := newEnv(t, nil)
	e.cfg.MinUtility = 0.15
	m := e.remember(ws, KindFact, "The API gateway caches responses for 60 seconds.", "")
	pinned := e.remember(ws, KindFact, "Releases are cut from the release/* branches.", "")
	if _, err := e.svc.Act(e.ctx, pinned.ID, ActionPin, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if m.Utility != RememberUtility {
		t.Fatalf("initial utility %v", m.Utility)
	}
	e.govern(ws) // establishes the decay anchor
	e.clock.Advance(DecayHalfLife)
	e.govern(ws)
	if u := e.get(m.ID).Utility; math.Abs(u-RememberUtility/2) > 1e-9 {
		t.Fatalf("after one half-life utility = %v, want %v", u, RememberUtility/2)
	}
	// Running again at the same instant must not decay again.
	if rep := e.govern(ws); rep != (GovernReport{}) {
		t.Fatalf("idempotent run changed things: %+v", rep)
	}
	if u := e.get(m.ID).Utility; math.Abs(u-RememberUtility/2) > 1e-9 {
		t.Fatalf("double decay: %v", u)
	}
	// Half a half-life → factor 2^-0.5.
	e.clock.Advance(DecayHalfLife / 2)
	e.govern(ws)
	want := RememberUtility / 2 * math.Pow(2, -0.5)
	if u := e.get(m.ID).Utility; math.Abs(u-want) > 1e-9 {
		t.Fatalf("utility = %v, want %v", u, want)
	}
	// 0.8 → 0.15 needs log2(0.8/0.15) ≈ 2.415 half-lives; we are at 1.5.
	e.clock.Advance(DecayHalfLife)
	rep := e.govern(ws)
	if rep.Pruned != 1 {
		t.Fatalf("report = %+v, utility = %v", rep, want/2)
	}
	if _, err := getMemory(e.ctx, e.st.DB(), m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pruned memory still present: %v", err)
	}
	acts := e.auditActions(m.ID)
	if acts[len(acts)-1] != AuditPrune {
		t.Fatalf("audit = %v", acts)
	}
	if p := e.get(pinned.ID); p.Status != StatusPinned || p.Utility != RememberUtility {
		t.Fatalf("pinned memory decayed or pruned: %+v", p)
	}
	if DecayFactor(0) != 1 || math.Abs(DecayFactor(2*DecayHalfLife)-0.25) > 1e-12 {
		t.Fatal("DecayFactor")
	}
}

func snapshot(e *env) (string, int) {
	var b strings.Builder
	for _, m := range e.list("*") {
		fmt.Fprintf(&b, "%d|%s|%s|%s|%s|%.12f|%d\n", m.ID, m.Status, m.Content, m.StaleReason, m.UpdatedAt, m.Utility, m.Hits)
	}
	return b.String(), e.count("SELECT COUNT(*) FROM memory_audit")
}

func TestGovernIdempotent(t *testing.T) {
	e := newEnv(t, nil)
	e.stage(pref("Use pnpm, not npm.", 0.7, "a", 1), pref("Use pnpm, not npm.", 0.7, "b", 1),
		Candidate{Workspace: ws, Kind: "fix", Content: "`make` failed: missing header. Fixed by editing gone.h.", Confidence: 0.6,
			Evidence: Evidence{Files: []string{"gone.h"}, Steps: []int{4}, Conversation: "a"}})
	first := e.govern(ws)
	if first.Promoted != 2 || first.Merged != 1 {
		t.Fatalf("first = %+v", first)
	}
	s1, a1 := snapshot(e)
	if second := e.govern(ws); second != (GovernReport{}) {
		t.Fatalf("second run changed things: %+v", second)
	}
	s2, a2 := snapshot(e)
	if s1 != s2 || a1 != a2 {
		t.Fatalf("state changed:\n%s(%d)\nvs\n%s(%d)", s1, a1, s2, a2)
	}
}

func TestActTransitionsAndAudit(t *testing.T) {
	e := newEnv(t, nil)
	m := e.remember(ws, KindConvention, "Use conventional commits.", "")
	steps := []struct {
		action string
		want   Status
	}{
		{ActionPin, StatusPinned}, {ActionPin, StatusPinned}, {ActionUnpin, StatusActive},
		{ActionArchive, StatusArchived}, {ActionRestore, StatusActive}, {ActionApprove, StatusActive},
	}
	for _, s := range steps {
		got, err := e.svc.Act(e.ctx, m.ID, s.action, "", "note "+s.action, "alice")
		if err != nil || got.Status != s.want {
			t.Fatalf("%s: %+v %v", s.action, got, err)
		}
	}
	want := []string{AuditRemember, ActionPin, ActionUnpin, ActionArchive, ActionRestore}
	if got := e.auditActions(m.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("audit = %v, want %v (no-ops must not be audited)", got, want)
	}
	entries, _ := e.svc.Audit(e.ctx, m.ID)
	if entries[1].Actor != "alice" || !strings.Contains(entries[1].Detail, `"note":"note pin"`) || !strings.Contains(entries[1].Detail, `"to":"pinned"`) {
		t.Fatalf("entry = %+v", entries[1])
	}
	if _, err := e.svc.Act(e.ctx, m.ID, "explode", "", "", ""); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("invalid action err = %v", err)
	}
	if _, err := e.svc.Act(e.ctx, 99999, ActionPin, "", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id err = %v", err)
	}
	if _, err := e.svc.Act(e.ctx, m.ID, ActionArchive, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Act(e.ctx, m.ID, ActionPin, "", "", ""); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("pin archived err = %v", err)
	}

	// edit: content replaced, fingerprint follows, duplicates refused.
	other := e.remember(ws, KindConvention, "Squash merge feature branches.", "")
	ed, err := e.svc.Act(e.ctx, other.ID, ActionEdit, "Squash-merge feature branches into main.", "clarify", "")
	if err != nil || ed.Content != "Squash-merge feature branches into main." {
		t.Fatalf("edit = %+v %v", ed, err)
	}
	if _, err := e.svc.Act(e.ctx, other.ID, ActionEdit, "Use conventional commits.", "", ""); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate edit err = %v", err)
	}
	if _, err := e.svc.Act(e.ctx, other.ID, ActionEdit, "  ", "", ""); !errors.Is(err, ErrEmptyContent) {
		t.Fatalf("empty edit err = %v", err)
	}
	if _, err := e.svc.Audit(e.ctx, 424242); !errors.Is(err, ErrNotFound) {
		t.Fatalf("audit of unknown id err = %v", err)
	}
}

func TestDeleteLeavesTombstone(t *testing.T) {
	e := newEnv(t, nil)
	m := e.promote(pref("Always use tabs for indentation in Makefiles.", 0.8, "c1", 1))
	del, err := e.svc.Act(e.ctx, m.ID, ActionDelete, "", "wrong", "")
	if err != nil || del.ID != m.ID {
		t.Fatalf("delete = %+v %v", del, err)
	}
	e.stage(pref("Always use tabs for indentation in Makefiles.", 0.8, "c2", 1))
	if rep := e.govern(ws); rep.Promoted != 0 || rep.Merged != 0 {
		t.Fatalf("deleted memory re-learned: %+v", rep)
	}
	if acts := e.auditActions(m.ID); acts[len(acts)-1] != ActionDelete {
		t.Fatalf("audit = %v", acts)
	}
	// An explicit Remember overrides the tombstone.
	r := e.remember(ws, KindPreference, "Always use tabs for indentation in Makefiles.", "")
	if r.Status != StatusActive {
		t.Fatalf("remember after delete = %+v", r)
	}
}

func TestUserArchivedNotRevived(t *testing.T) {
	e := newEnv(t, nil)
	m := e.promote(pref("Prefer errgroup over raw WaitGroups.", 0.8, "c1", 1))
	if _, err := e.svc.Act(e.ctx, m.ID, ActionArchive, "", "", "bob"); err != nil {
		t.Fatal(err)
	}
	e.stage(pref("Prefer errgroup over raw WaitGroups.", 0.8, "c2", 1))
	e.govern(ws)
	if got := e.get(m.ID); got.Status != StatusArchived || got.Hits != 1 {
		t.Fatalf("user-archived memory revived: %+v", got)
	}
}

func TestRememberSemantics(t *testing.T) {
	e := newEnv(t, nil)
	m := e.remember(ws, "", "The integration tests need Docker running.", "./test/")
	if m.Kind != KindFact || m.ScopePath != "test" || m.Status != StatusActive || m.Evidence.Source != SourceUser {
		t.Fatalf("remember = %+v", m)
	}
	again := e.remember(ws, KindFact, "the integration tests need docker running", "")
	if again.ID != m.ID || again.Hits != 1 {
		t.Fatalf("explicit re-assertion must be idempotent: %+v", again)
	}
	// The same fact seen as an x_memory_remember call in the transcript is
	// deduplicated without an extra hit.
	e.stage(Candidate{Workspace: ws, Kind: "fact", Content: "The integration tests need Docker running.", Confidence: 1,
		Evidence: Evidence{Conversation: "c", Steps: []int{7}, Source: SourceRemember}})
	e.govern(ws)
	if got := e.get(m.ID); got.Hits != 1 || got.Evidence.Conversation != "c" {
		t.Fatalf("transcript copy counted twice: %+v", got)
	}
	if _, err := e.svc.Remember(e.ctx, e.cfg, ws, "architecture", "x", ""); !errors.Is(err, ErrInvalidKind) {
		t.Fatalf("unknown kind err = %v", err)
	}
	if _, err := e.svc.Remember(e.ctx, e.cfg, ws, KindFact, "\x00\u200b", ""); !errors.Is(err, ErrEmptyContent) {
		t.Fatalf("empty content err = %v", err)
	}
	if _, err := e.svc.Remember(e.ctx, e.cfg, ws, KindFact, "x y z", "../outside"); err == nil {
		t.Fatal("scope outside the workspace accepted")
	}
	off := e.cfg
	off.Enabled = false
	if _, err := e.svc.Remember(e.ctx, off, ws, KindFact, "x y z", ""); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled err = %v", err)
	}
	g := e.remember("", KindPreference, "Answer in English unless asked otherwise.", "")
	if g.Workspace != "" {
		t.Fatalf("global memory = %+v", g)
	}
}

func TestListAndSearch(t *testing.T) {
	e := newEnv(t, nil)
	a := e.remember(ws, KindFix, "SQLite database is locked errors come from long write transactions in internal/store.", "internal/store")
	e.remember(ws, KindCommand, "Test command: `go test -race ./...`.", "")
	g := e.remember("", KindPreference, "Keep commit messages under 72 characters.", "")
	other := e.remember(absPath("/work/other"), KindFact, "Other workspace fact about database locks.", "")
	if _, err := e.svc.Act(e.ctx, a.ID, ActionPin, "", "", ""); err != nil {
		t.Fatal(err)
	}

	all := e.list(ws)
	if len(all) != 3 {
		t.Fatalf("list ws = %d", len(all))
	}
	if got, _ := e.svc.List(e.ctx, "", "all", "", 0, 10); len(got) != 1 || got[0].ID != g.ID {
		t.Fatalf("global list = %+v", got)
	}
	if got, _ := e.svc.List(e.ctx, "*", "", "", 0, 10); len(got) != 4 {
		t.Fatalf("all workspaces = %d", len(got))
	}
	if got, _ := e.svc.List(e.ctx, ws, "pinned", "", 0, 10); len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("pinned filter = %+v", got)
	}
	page1, _ := e.svc.List(e.ctx, ws, "", "", 0, 2)
	page2, _ := e.svc.List(e.ctx, ws, "", "", 2, 2)
	if len(page1) != 2 || len(page2) != 1 || page1[0].ID == page2[0].ID {
		t.Fatalf("paging = %v / %v", page1, page2)
	}
	if _, err := e.svc.List(e.ctx, ws, "bogus", "", 0, 10); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("bad status err = %v", err)
	}
	if got, _ := e.svc.List(e.ctx, ws, "all", "database locked", 0, 10); len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("fts list = %+v", got)
	}

	res, err := e.svc.Search(e.ctx, ws, "why is the database locked", 5)
	if err != nil || len(res) != 1 || res[0].ID != a.ID {
		t.Fatalf("search = %+v %v", res, err)
	}
	for _, m := range res {
		if m.ID == other.ID {
			t.Fatal("search leaked another workspace")
		}
	}
	top, _ := e.svc.Search(e.ctx, ws, "", 2)
	if len(top) != 2 || top[0].ID != a.ID {
		t.Fatalf("empty-query search = %+v", top)
	}
}
