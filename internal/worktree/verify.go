package worktree

import (
	"context"
	"errors"
	"fmt"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/gate"
	"github.com/amemiya02/agy-x/internal/sandbox"
)

// Verify auto-commits the worktree and runs the quality gate in it (Root =
// the worktree, inside spec's sandbox). The checks are checks, else
// cfg.Worktree.VerifyChecks; when both are empty every applicable check runs
// (gate.Input.All), because a worktree verification covers the whole branch.
// Changed is every file the branch changed since its merge base with the
// base ref. The result is stored as the record's last verification, together
// with the worktree HEAD it ran on. A pass sets the status to verified and
// any other outcome to active (conflict stays conflict); a merged worktree
// with nothing new since its merge stays merged. The repository lock is not
// held while the gate
// runs; the worktree lock is, so no other operation on this worktree
// interleaves with the run.
func (m *Manager) Verify(ctx context.Context, cfg *config.Config, ws, name string, checks []string, spec sandbox.Spec) (gate.Result, error) {
	if err := m.ready(); err != nil {
		return gate.Result{}, err
	}
	if cfg == nil {
		return gate.Result{}, errors.New("worktree: nil config")
	}
	if err := validateName(name); err != nil {
		return gate.Result{}, err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return gate.Result{}, err
	}
	r, unlock, err := m.lockTree(ctx, rc, name)
	if err != nil {
		return gate.Result{}, err
	}
	defer unlock()
	head, err := m.autoCommit(ctx, rc, &r)
	if err != nil {
		return gate.Result{}, err
	}
	base, err := m.baseCommit(ctx, rc, &r)
	if err != nil {
		return gate.Result{}, err
	}
	mb, err := m.g.MergeBase(ctx, rc.top, base, head)
	if err != nil {
		return gate.Result{}, fmt.Errorf("worktree %s: %w", r.name, err)
	}
	changed, err := m.changedNames(ctx, rc.top, nil, mb, head, "")
	if err != nil {
		return gate.Result{}, fmt.Errorf("worktree %s: changed files: %w", r.name, err)
	}
	if changed == nil {
		changed = []string{} // nil would make the gate ask git for uncommitted changes
	}
	only := checks
	if len(only) == 0 {
		only = cfg.Worktree.VerifyChecks
	}
	in := gate.Input{
		ConversationID: r.conv,
		Workspace:      rc.ws,
		Root:           r.path,
		Config:         cfg,
		Changed:        changed,
		Spec:           spec,
		Only:           append([]string(nil), only...),
		All:            len(only) == 0,
	}
	res, err := gate.Run(ctx, in)
	if err != nil {
		return res, fmt.Errorf("worktree %s: verify: %w", r.name, err)
	}
	meta := r.meta
	meta.Head = head
	meta.Result = &res
	status := StatusActive
	switch {
	case r.status == StatusMerged:
		status = StatusMerged // nothing new since the merge (a new commit resets it)
	case res.Status == gate.StatusPass:
		status = StatusVerified
	case r.status == StatusConflict:
		status = StatusConflict
	}
	if err := m.setStatus(ctx, &r, status, &meta); err != nil {
		return res, err
	}
	m.log.Info("worktree: verified", "name", r.name, "head", head, "status", res.Status)
	return res, nil
}
