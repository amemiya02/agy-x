---
name: rewind
description: Restore files to an agy-x Shadow Git checkpoint (exact, including deleted, untracked and gitignored files) without touching the user's git history. Use for /rewind [checkpoint_id], "undo that", "go back to before X".
---
# /rewind [checkpoint_id]

1. If the user gave a checkpoint id (or prefix), use it. Otherwise call `x_checkpoint_list` (most recent first) and pick the checkpoint that matches what the user described — by default the start of the current turn. If more than one is plausible, show the top 3 (id, time, label, files) and ask.
2. Call `x_rewind` with `checkpoint_id` and `dry_run: true` to preview: which files will be restored, removed or left unchanged. Show the summary.
3. Unless the user already said to go ahead, confirm, then call `x_rewind` again with `dry_run: false`. Pass `paths` to restore only some files.
4. Report the result and the **undo id** that `x_rewind` returns: every rewind first takes a safety checkpoint, so `/agy-x:rewind <undo id>` reverts the rewind.
5. Rewind never changes git branches, commits or the index of the user's repository.
