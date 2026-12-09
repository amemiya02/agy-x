// Package codeintel gives the daemon code intelligence: a lazily populated
// pool of language servers (gopls, typescript-language-server,
// pyright-langserver, rust-analyzer, or anything configured under
// codeintel.servers) and an in-process tree-sitter outline engine.
//
// # Language servers
//
// A server is spawned on first use per (language, root), where root is the
// nearest directory from the file up to the workspace containing one of the
// server's root markers (else the workspace). Servers speak LSP 3.17 over
// stdio with Content-Length framing. The client negotiates UTF-8 positions
// when the server offers them and converts UTF-16 (or UTF-32) otherwise;
// every public coordinate is a 1-based line and 1-based UTF-8 byte column.
// Requests carry ids and are cancelled with $/cancelRequest when the
// caller's context ends; ContentModified/ServerCancelled are retried.
// Server→client requests are answered (workspace/configuration from the
// configured init options, workDoneProgress/create, register/unregister
// capability, workspaceFolders; workspace/applyEdit is always refused,
// because edits go through the daemon's patcher). publishDiagnostics is
// cached per document with its version; servers with diagnosticProvider are
// queried with the pull model instead.
//
// Lifecycle: initialize/initialized on start, shutdown/exit on eviction or
// Close, then a process-tree kill (internal/proc: process group on POSIX,
// Job Object on Windows) if the server does not exit in time; descendants
// are swept even after a clean exit. A crashed server is restarted with
// exponential backoff (0.5 s, 1 s, 2 s); after more than 3 crashes within
// 10 minutes it is marked failed and requests fail fast until the window
// passes. Sweep evicts servers idle for longer than idle_ttl (default 15
// min) and at most max_servers (default 6) run at once (LRU eviction, idle
// servers first). Starting is never tied to a request's context, so a caller
// that times out leaves the server warming up for the next call.
//
// Documents are opened on demand (at most 64 per server, LRU) and kept in
// sync with the disk: every request re-checks the file (identity, size,
// mtime) and sends a minimal line-range didChange when it changed;
// NotifyChanged forces a content comparison and also sends
// workspace/didChangeWatchedFiles so servers drop stale caches of files
// that are not open.
//
// # Security
//
// Servers run outside the OS sandbox, so the pool must be built from global
// configuration only. Commands are bare names looked up in a sanitized PATH
// (absolute entries outside the workspace only) or absolute paths; relative
// paths are refused. The environment is reduced to an allowlist (toolchain,
// locale, proxy and OS variables; no credentials). Safety defaults stop
// well-known servers from executing repository code: rust-analyzer runs
// without build scripts, proc-macro expansion or check-on-save, and
// typescript-language-server is pinned to the tsserver installed next to it
// instead of the workspace's node_modules/typescript (configured init
// options override these defaults). Files outside the workspace are never
// opened. Rename never writes: it returns a git-style unified diff.
//
// # Tree-sitter
//
// Outlines for Go, TypeScript, TSX, JavaScript, Python and Rust come from
// github.com/odvcencio/gotreesitter's per-language grammar packages. Grammar
// blobs are decoded on first use and unloaded by Sweep when idle; this
// package has no init-time work of its own. Build release binaries with
// -tags 'grammar_subset grammar_subset_go grammar_subset_typescript
// grammar_subset_tsx grammar_subset_javascript grammar_subset_python
// grammar_subset_rust' so the grammar runtime compiles only the scanners of
// these six languages (without the tags the binary is larger and package
// initialisation registers all 200+ grammars' lexers, but behaves the same).
package codeintel
