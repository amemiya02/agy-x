package memory

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// Git-aware staleness. A memory's evidence is its files (workspace-relative)
// and the symbols the original fix touched. Evidence is missing when a file
// no longer exists (renames are recognised through git: staged renames from
// `git status`, committed ones from `git log -M`) or when a symbol no longer
// occurs in any of its evidence files (or, for symbol-only evidence, nowhere
// in the repository per `git grep`).

const (
	maxEvidenceRead = 4 << 20 // bytes read per evidence file for symbol checks
	maxGitGreps     = 64      // symbol searches per Govern run
	renameLogDepth  = "500"   // commits scanned for renames
)

type evidenceChecker struct {
	ctx context.Context
	ws  string
	git *vcs.Git

	exists   map[string]bool
	contents map[string]fileText
	greps    map[string]bool
	nGreps   int

	repoChecked bool
	prefix      string // ws relative to the repository top level ("" at the top)
	inRepo      bool
	renames     map[string]string // repo-relative old → new
	renamesDone bool
}

type fileText struct {
	text      string
	truncated bool
	ok        bool
}

func newEvidenceChecker(ctx context.Context, ws string, git *vcs.Git) *evidenceChecker {
	return &evidenceChecker{ctx: ctx, ws: ws, git: git, exists: map[string]bool{}, contents: map[string]fileText{}, greps: map[string]bool{}}
}

func (c *evidenceChecker) abs(rel string) string { return filepath.Join(c.ws, filepath.FromSlash(rel)) }

func (c *evidenceChecker) fileExists(rel string) bool {
	if v, ok := c.exists[rel]; ok {
		return v
	}
	_, err := os.Stat(c.abs(rel))
	v := err == nil
	c.exists[rel] = v
	return v
}

func (c *evidenceChecker) read(rel string) fileText {
	if t, ok := c.contents[rel]; ok {
		return t
	}
	var t fileText
	if f, err := os.Open(c.abs(rel)); err == nil {
		if st, err := f.Stat(); err == nil && st.Mode().IsRegular() {
			b, err := io.ReadAll(io.LimitReader(f, maxEvidenceRead+1))
			if err == nil {
				t.ok = true
				t.truncated = len(b) > maxEvidenceRead
				if t.truncated {
					b = b[:maxEvidenceRead]
				}
				t.text = string(b)
			}
		}
		f.Close()
	}
	c.contents[rel] = t
	return t
}

// repo resolves whether ws is inside a git work tree and its prefix.
func (c *evidenceChecker) repo() bool {
	if c.repoChecked {
		return c.inRepo
	}
	c.repoChecked = true
	if c.git == nil {
		return false
	}
	top, err := c.git.Toplevel(c.ctx, c.ws)
	if err != nil {
		return false
	}
	wsReal, err := filepath.EvalSymlinks(c.ws)
	if err != nil {
		wsReal = c.ws
	}
	if t, err := filepath.EvalSymlinks(top); err == nil {
		top = t
	}
	rel, err := filepath.Rel(top, wsReal)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	if rel = filepath.ToSlash(rel); rel == "." {
		rel = ""
	}
	c.prefix, c.inRepo = rel, true
	return true
}

func (c *evidenceChecker) toRepo(rel string) string {
	if c.prefix == "" {
		return rel
	}
	return c.prefix + "/" + rel
}

func (c *evidenceChecker) fromRepo(p string) (string, bool) {
	if c.prefix == "" {
		return p, true
	}
	if strings.HasPrefix(p, c.prefix+"/") {
		return strings.TrimPrefix(p, c.prefix+"/"), true
	}
	return "", false
}

func (c *evidenceChecker) loadRenames() {
	if c.renamesDone {
		return
	}
	c.renamesDone = true
	c.renames = map[string]string{}
	if !c.repo() {
		return
	}
	// Committed renames, newest first (an older rename never overrides a newer one).
	if out, err := c.git.Run(c.ctx, c.ws, "-c", "core.quotepath=false", "log", "-M", "--diff-filter=R", "--name-status", "-z", "--format=", "-n", renameLogDepth, "HEAD", "--"); err == nil {
		toks := strings.Split(string(out), "\x00")
		for i := 0; i < len(toks); i++ {
			t := strings.TrimLeft(toks[i], "\n")
			if len(t) > 1 && t[0] == 'R' && i+2 < len(toks) {
				oldP, newP := toks[i+1], toks[i+2]
				if _, seen := c.renames[oldP]; !seen {
					c.renames[oldP] = newP
				}
				i += 2
			}
		}
	}
	// Staged (uncommitted) renames win over history.
	if out, err := c.git.Run(c.ctx, c.ws, "-c", "core.quotepath=false", "status", "--porcelain=v1", "-z", "--untracked-files=no"); err == nil {
		toks := strings.Split(string(out), "\x00")
		for i := 0; i < len(toks); i++ {
			rec := toks[i]
			if len(rec) < 4 {
				continue
			}
			x, y := rec[0], rec[1]
			if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
				if i+1 < len(toks) {
					if x == 'R' || y == 'R' {
						c.renames[toks[i+1]] = rec[3:]
					}
					i++
				}
			}
		}
	}
}

// renamedTo follows the rename chain of a workspace-relative path.
func (c *evidenceChecker) renamedTo(rel string) (string, bool) {
	c.loadRenames()
	cur := c.toRepo(rel)
	moved := false
	for hops := 0; hops < 16; hops++ {
		nxt, ok := c.renames[cur]
		if !ok || nxt == cur {
			break
		}
		cur, moved = nxt, true
	}
	if !moved {
		return "", false
	}
	if r, ok := c.fromRepo(cur); ok {
		return r, true
	}
	return path.Join("<outside workspace>", path.Base(cur)), true
}

// symbolInRepo searches the work tree for sym (git grep, word match).
func (c *evidenceChecker) symbolInRepo(sym string) bool {
	if v, ok := c.greps[sym]; ok {
		return v
	}
	if !c.repo() || c.nGreps >= maxGitGreps {
		return true // cannot verify: assume present
	}
	c.nGreps++
	_, err := c.git.Run(c.ctx, c.ws, "grep", "-q", "-I", "-w", "-F", "-e", sym, "--", ".")
	present := true
	var ge *vcs.GitError
	if errors.As(err, &ge) && ge.ExitCode == 1 {
		present = false
	}
	c.greps[sym] = present
	return present
}

// problems lists the evidence that is missing (empty = all present).
func (c *evidenceChecker) problems(ev Evidence) []string {
	var out []string
	var present []string
	for _, f := range ev.Files {
		if c.fileExists(f) {
			present = append(present, f)
			continue
		}
		if to, ok := c.renamedTo(f); ok {
			out = append(out, "renamed "+f+" → "+to)
		} else {
			out = append(out, "deleted "+f)
		}
	}
	for _, sym := range ev.Symbols {
		if len(ev.Files) == 0 {
			if !c.symbolInRepo(sym) {
				out = append(out, "symbol "+sym+" no longer in the workspace")
			}
			continue
		}
		if len(present) == 0 {
			continue // the files themselves are reported
		}
		found := false
		for _, f := range present {
			t := c.read(f)
			if !t.ok || t.truncated || containsWord(t.text, sym) {
				found = true // unreadable or too large to verify counts as present
				break
			}
		}
		if !found {
			out = append(out, "symbol "+sym+" no longer in "+strings.Join(present, ", "))
		}
	}
	return out
}

func staleReasonText(problems []string) string {
	return capBytes("evidence missing: "+strings.Join(problems, "; "), 300)
}

type staleDecision struct {
	id       int64
	status   Status
	reason   string // "" = evidence present
	problems []string
}

func (s *Service) checkStaleness(ctx context.Context, cfg config.MemoryConfig, ws string, now int64, rep *GovernReport) error {
	if ws == "" {
		return nil // global memories carry no workspace evidence
	}
	if st, err := os.Stat(ws); err != nil || !st.IsDir() {
		return nil // workspace unavailable (unmounted, moved): judge nothing
	}
	rows, err := queryMemories(ctx, s.st.DB(), "SELECT "+memCols+" FROM memories WHERE workspace_root=? AND status IN ('active','pending','pinned','stale') AND (evidence_json LIKE '%\"files\"%' OR evidence_json LIKE '%\"symbols\"%') ORDER BY id", ws)
	if err != nil {
		return err
	}
	checker := newEvidenceChecker(ctx, ws, s.git)
	var decisions []staleDecision
	for _, r := range rows {
		if len(r.Evidence.Files) == 0 && len(r.Evidence.Symbols) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		probs := checker.problems(r.Evidence)
		d := staleDecision{id: r.ID, status: r.Status, problems: probs}
		if len(probs) > 0 {
			d.reason = staleReasonText(probs)
		}
		if d.reason == "" && r.StaleReason == "" && r.Status != StatusStale {
			continue // healthy, nothing to change
		}
		decisions = append(decisions, d)
	}
	if len(decisions) == 0 {
		return nil
	}
	staleAfter := max(cfg.StaleAfter.Duration, 0).Milliseconds()
	var marked, restored int
	err = s.st.Write(ctx, func(tx *sql.Tx) error {
		marked, restored = 0, 0
		for _, d := range decisions {
			cur, err := getMemory(ctx, tx, d.id)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if cur.Status != d.status {
				continue // changed since the check; the next run re-evaluates
			}
			if d.reason == "" {
				switch {
				case cur.Status == StatusStale:
					if _, err := tx.ExecContext(ctx, "UPDATE memories SET status='active', stale_reason='', updated_at=? WHERE id=? AND status='stale'", now, d.id); err != nil {
						return err
					}
					if err := audit(ctx, tx, d.id, AuditRestore, "system", map[string]any{"from": "stale", "to": "active", "previous_reason": cur.StaleReason}, now); err != nil {
						return err
					}
					restored++
				case cur.StaleReason != "":
					if _, err := tx.ExecContext(ctx, "UPDATE memories SET stale_reason='' WHERE id=?", d.id); err != nil {
						return err
					}
					if err := audit(ctx, tx, d.id, AuditEvidenceOK, "system", map[string]any{"previous_reason": cur.StaleReason}, now); err != nil {
						return err
					}
				}
				continue
			}
			switch cur.Status {
			case StatusActive:
				since := now
				if cur.StaleReason == "" {
					if _, err := tx.ExecContext(ctx, "UPDATE memories SET stale_reason=? WHERE id=?", d.reason, d.id); err != nil {
						return err
					}
					if err := audit(ctx, tx, d.id, AuditSuspect, "system", map[string]any{"reason": d.reason, "stale_after": cfg.StaleAfter.Duration.String()}, now); err != nil {
						return err
					}
				} else {
					_, at, ok, err := lastAudit(ctx, tx, d.id, AuditSuspect)
					if err != nil {
						return err
					}
					since = cur.UpdatedAt.UnixMilli()
					if ok {
						since = at
					}
				}
				if now-since >= staleAfter {
					if _, err := tx.ExecContext(ctx, "UPDATE memories SET status='stale', stale_reason=?, updated_at=? WHERE id=? AND status='active'", d.reason, now, d.id); err != nil {
						return err
					}
					if err := audit(ctx, tx, d.id, AuditStale, "system", map[string]any{
						"from": "active", "to": "stale", "reason": d.reason,
						"missing_for": (time.Duration(now-since) * time.Millisecond).Round(time.Second).String(),
					}, now); err != nil {
						return err
					}
					marked++
				}
			case StatusPending, StatusPinned:
				// Pending memories are not injected and pinned ones are user-vetted:
				// record the warning, never change their status.
				if cur.StaleReason == "" {
					if _, err := tx.ExecContext(ctx, "UPDATE memories SET stale_reason=? WHERE id=?", d.reason, d.id); err != nil {
						return err
					}
					if err := audit(ctx, tx, d.id, AuditSuspect, "system", map[string]any{"reason": d.reason}, now); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	rep.MarkedStale += marked
	rep.Restored += restored
	return nil
}
