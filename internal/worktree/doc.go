// Package worktree manages isolated git worktrees for parallel agent tasks:
// creation under a configured directory, automatic commits of agent edits,
// bounded diffs, sandboxed verification through the quality gate, conflict
// preflight, merging back into the user's branch, and cleanup.
//
// # Layout
//
// A worktree named <name> lives at <toplevel>/<worktree.dir>/<name> (an
// absolute worktree.dir is used as is) on branch <worktree.branch_prefix><name>.
// The toplevel is the work tree that contains the workspace; it is also the
// "target worktree": new worktrees branch from its current branch (or its
// HEAD when detached) and merges go into its current branch. Records live in
// the store's worktrees table, keyed by (workspace root, name).
//
// # Keeping the worktrees out of the user's status
//
// Create writes <worktree.dir>/.gitignore containing "*" when that file does
// not exist yet. The rule travels with the directory, needs no change to
// shared repository state, does not affect the linked worktrees themselves
// (git reads .gitignore files only inside a work tree) and disappears with the
// directory. If a .gitignore that agy-x did not write already exists there and
// does not ignore the worktrees, Create falls back to an anchored pattern in
// <common git dir>/info/exclude. The user's tracked .gitignore is never edited.
//
// # Internal commits and merges
//
// Before Diff, Verify, Preflight and Merge, every uncommitted change in the
// worktree (modified, deleted and untracked files, except agy-x's own .agy-x
// state directory) is committed on the worktree branch as "agy-x: <task>"
// with author and committer "agy-x <agy-x@localhost>", supplied through the
// GIT_AUTHOR_* and GIT_COMMITTER_* variables so no user identity is needed.
// These commits, and the merge into the target branch, run with
// core.hooksPath pointing at the null device, --no-verify and
// commit.gpgSign=false:
//
//   - Hooks run outside the OS sandbox on agent-written content. A
//     pre-commit or post-merge hook that runs linters, package managers or
//     build scripts would execute code and configuration the agent controls
//     (package.json scripts, lint configs) with the user's full privileges.
//   - Hooks that reject or rewrite commits (ticket-number checks, formatters)
//     would make the automatic commits fail or change unpredictably.
//   - Signing would block on a pinentry prompt in a headless daemon and would
//     attest the user's authorship of agent-generated commits.
//
// Automatic garbage collection and maintenance are disabled for the same
// commands so they never take repository-wide locks behind the scenes.
//
// Git commands that run inside a worktree are pinned to that worktree's
// administrative directory with GIT_DIR, GIT_COMMON_DIR and GIT_WORK_TREE,
// after checking that the worktree's .git file points into
// <common git dir>/worktrees, that the administrative directory's gitdir file
// points back at it, and that its commondir file names the repository's
// common directory (git's ref store reads that file even when GIT_COMMON_DIR
// is set). A sandboxed agent can write to its worktree and to the worktree's
// private git directory, so without these checks a rewritten .git or
// commondir file could point these unsandboxed git commands at an
// attacker-controlled configuration (core.fsmonitor and similar settings run
// commands) or redirect ref updates. A worktree that fails them is refused
// with ErrUnsafe and reported as missing.
//
// # Locking
//
// Operations that touch the repository's shared state (creating and removing
// worktrees, creating and deleting branches, and everything a merge does in
// the target worktree) are serialised by a process-wide lock keyed by the
// canonical common git directory. Operations confined to one worktree (its
// status, automatic commit, diff and gate run) take only a process-wide lock
// keyed by the worktree path, so different worktrees proceed concurrently: a
// linked worktree has its own index (.git/worktrees/<id>/index) and its
// branch ref has its own lock file. When both locks are needed, the
// worktree lock is taken first. The repository lock is never held while the
// gate runs. Waiting for a lock honours context cancellation.
//
// Once an operation has started changing a work tree or the repository (git
// worktree add in Create, the automatic commit, the merge into the target,
// and the removal in Cleanup) it runs to completion, or is rolled back, under
// a context detached from the caller's cancellation and bounded by a timeout:
// killing git halfway through would leave a stale index.lock and a partially
// updated work tree behind. Cancellation is checked just before that point.
// If git fails during a merge, the target is restored only when its HEAD has
// not moved; a HEAD that already carries the planned merge commit counts as
// success, and any other HEAD is left alone and reported.
//
// # Git version
//
// Preflight and Merge need git >= 2.38 (merge-tree --write-tree); Create
// refuses older versions so that no worktree is created that could not be
// merged.
package worktree
