---
name: batch
description: Split a large request into independent tasks and run them in parallel agy-x worktrees with worker subagents, then verify and merge them one by one. Use for /batch <goal> or explicitly parallel work.
---
# /batch <goal> — parallel worktrees

1. Break the goal into 2–8 tasks that touch disjoint files and do not depend on each other. If tasks overlap, merge them or order them; say which.
2. Show the task list (name, scope, files) and get the user's go-ahead.
3. For each task, start a **worker-worktree** subagent with a kebab-case worktree name and the task description. Each works only in its own worktree (`x_worktree_create`), verifies with `x_worktree_verify`, and reports back without merging.
4. Track progress with `x_worktree_list`. For each finished task: review its diff (`x_worktree_diff`, or the **reviewer** subagent for larger ones), then `x_worktree_merge` (it refuses unverified or conflicting merges and checkpoints first). Merge sequentially; re-verify later worktrees if an earlier merge touched shared code.
5. Clean up merged worktrees with `x_worktree_cleanup` and summarise: merged, failed (with blocker), skipped.
