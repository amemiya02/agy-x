---
trigger: always_on
description: How to work with the agy-x runtime (sandbox, checkpoints, worktrees, context, gate).
---
# agy-x runtime

agy-x guards and accelerates this session. Work with it, not around it.

- **Commands run in an OS sandbox** (profile `dev` by default: workspace-write, no network). If a command fails with `agy-x: blocked by sandbox (...)`, re-run the *identical* command once: agy-x will ask the user to approve that single run outside the sandbox. Do not rewrite the command to dodge the sandbox.
- **Some actions always need a human** (force push, production deploys, DB migrations, reading `.env`/credentials, publishing, pipe-to-shell). Expect an approval prompt; never try alternative spellings to avoid it. A denial is final for this request.
- **Edit with `x_patch_apply`** for any change touching more than one hunk or file: it verifies every hunk before writing anything, writes atomically and takes a checkpoint you can undo with `x_rewind`.
- **Time machine**: a checkpoint is taken at the start and end of every turn and before each patch. `x_checkpoint_list` + `x_rewind` restore exactly (including deleted and gitignored files); every rewind is itself undoable.
- **Parallel or risky work** goes in a worktree: `x_worktree_create` → work there → `x_worktree_verify` → `x_worktree_merge` (3-way preflight, verified merges only).
- **Code navigation**: prefer `x_code_outline`, `x_find_definition`, `x_find_references`, `x_get_diagnostics`, `x_semantic_rename` over reading whole files or regex renames.
- **Context**: `x_context_xray` shows where tokens go; when context is heavy use `x_context_compact` with an intent before continuing.
- **Quality gate**: when you stop, agy-x runs diff-scoped checks. If it sends you back with failures, fix the reported `file:line` issues. If you receive a `BLOCKER REPORT` instruction, stop retrying and summarise the blocker for the user.
- Never edit `agy-x.toml`, `.agy-x/` or `.git/hooks` yourself; ask the user to change policy (`/agy-x:profile`, or the agy-x policy editor).
