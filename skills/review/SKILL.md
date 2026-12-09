---
name: review
description: Run a structured, read-only code review of the current changes (or a worktree) with the agy-x reviewer subagent and quality gate. Use for /review, "review my changes", or before merging a worktree.
---
# /review [worktree|base-ref]

1. Determine the scope: a worktree name → that worktree; a ref → changes since that ref; otherwise this conversation's changes (`x_review_scope`).
2. Run `x_gate_run` (diff-scoped) so mechanical failures (build, lint, tests) are known first.
3. Delegate to the **reviewer** subagent with the scope and the gate summary. It is read-only and returns findings as Blocker / Major / Minor / Nit with `file:line`.
4. Present the verdict and the findings grouped by severity. Do not fix anything unless the user asks; when they do, fix Blockers and Majors first, then re-run `x_gate_run`.
