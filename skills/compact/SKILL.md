---
name: compact
description: Intent-aware context compaction. Builds a faithful working brief (goal, decisions, files touched, open problems, next steps) from the transcript, then has the host compact and re-injects the brief. Use for /compact <intent> or when context is heavy and the work should continue.
---
# /compact [intent] — intent-aware compaction

1. Take the intent from the user's arguments (what the next phase of work is about). If none was given, infer it in one short phrase from the last user request.
2. Call `x_context_compact` with `intent`. agy-x builds a brief from the transcript ledger: goal, constraints and decisions (with who decided), files created/modified (with checkpoint ids), commands and their final status, unresolved errors, and the next concrete steps — filtered for relevance to the intent.
3. Read the returned brief and correct anything you know to be wrong (do not drop user decisions).
4. Trigger the host's native compaction (the built-in `/compact`) if available; agy-x re-injects the brief automatically at the next invocation after the host's checkpoint, so nothing else is needed. If the host cannot compact, continue with the brief as your working memory.
5. Tell the user in two lines what was kept and what was dropped.
