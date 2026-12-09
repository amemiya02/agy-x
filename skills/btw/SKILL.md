---
name: btw
description: Answer a side question without derailing the current task. Use for /btw <question> or quick asides while work is in progress.
---
# /btw <question> — side question

1. Call `x_btw` with the `question`. agy-x answers from what it already knows (git state, recent errors from the transcript ledger, memories, worktrees, checkpoints, context usage, outlines of files the question names) without changing task state; the model sees a short summary and the full evidence renders in a card.
2. Give the user the answer in a few lines. If the tool says it needs a file read or command, do only read-only work to answer.
3. Then resume the task you were doing, exactly where you left off. Do not change plans because of the aside unless the user explicitly asks.
