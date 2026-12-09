// Package memory is agy-x's two-stage long-term project memory with
// governance.
//
// # Stage 1: extraction
//
// Extract is pure and deterministic (no I/O, no LLM): the daemon calls it
// asynchronously after each Stop with the transcript steps since the
// previous extraction and passes the result to Stage, which writes
// memory_staging rows. Heuristics: error→fix pairs, user corrections and
// preferences (English, Chinese, Japanese wording), stable build/test/lint
// commands, and explicit x_memory_remember calls. Stage dedupes by
// fingerprint: the same candidate from the same conversation steps is
// staged once, so re-extracting a transcript is harmless.
//
// # Stage 2: governance
//
// Govern consolidates staging rows into memories (exact fingerprint, then
// FTS5 candidates with token Jaccard ≥ MergeJaccard), decays utility with
// a DecayHalfLife half-life, prunes memories below min_utility (never pinned
// ones), checks evidence against the workspace (files via os.Stat with git
// rename detection, symbols inside their files or via git grep), and moves
// memories through the lifecycle:
//
//	pending ──approve / corroboration──▶ active ◀──restore── stale ──archive_after──▶ archived
//	                                       │  ▲                ▲
//	                                       │  └─ evidence back ┘
//	                                       └── evidence missing for stale_after ──┘
//
// Config semantics (config.MemoryConfig):
//
//   - require_approval: every new memory starts pending and needs Act
//     approve; otherwise memories start active when their initial utility
//     (0.25 + 0.5·confidence) reaches ActivationUtility, and low-confidence
//     ones stay pending until a later candidate corroborates them;
//   - min_utility: prune threshold for active and pending memories;
//   - stale_after: grace period between evidence going missing (the memory
//     is "suspect": stale_reason set, still injectable at half weight) and
//     the memory becoming stale (0 = immediately);
//   - archive_after: how long a memory stays stale before it is archived
//     (0 = immediately);
//   - staging_threshold and govern_interval: the daemon's Govern cadence
//     (see ShouldGovern and PendingStaged);
//   - top_k, max_inject_bytes: Inject limits; enabled gates Inject, Govern
//     and Remember.
//
// Pinned memories are user-vetted: they are never decayed, pruned, staled
// or archived automatically (missing evidence only sets a warning). Deleting
// a memory leaves a tombstone so the same content is not re-learned; a
// memory archived by a person is likewise never revived from transcripts.
//
// # Injection
//
// Inject ranks injectable memories by BM25 on the query × utility × recency
// × scope match and renders the best TopK that fit max_inject_bytes as one
// framed system message, recording them in the injections table
// (InjectionKind) so a conversation never sees the same memory twice.
//
// # Untrusted content
//
// Memory text originates from transcripts, so it is untrusted. Sanitize
// strips control and invisible characters and neutralises role/turn markup
// before anything is stored; RenderNotes re-sanitises, flattens each note to
// one labelled line inside a block that tells the model the notes are data,
// not instructions; LooksLikeInjection flags instruction-like wording, which
// is rendered with an explicit warning and never auto-injected unless a user
// pinned the memory.
package memory
