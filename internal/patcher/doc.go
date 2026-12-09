// Package patcher is agy-x's in-process patch engine. It parses patches in the
// Codex/Antigravity apply_patch envelope and in git/unified diff form, verifies
// them against the workspace without writing anything (Verify), and then
// applies a verified plan atomically with rollback (Apply).
//
// # Formats
//
// apply_patch: "*** Begin Patch", then any number of "*** Add File: <path>"
// (every content line starts with '+'), "*** Delete File: <path>" and
// "*** Update File: <path>" sections, the latter optionally followed by
// "*** Move to: <path>" and by hunks introduced with "@@" or "@@ <context
// line>". Several "@@ <context>" lines may be stacked to narrow the location
// (stored in Hunk.Context joined with "\n"). Hunk lines start with ' ', '-' or
// '+'; "*** End of File" anchors a hunk at the end of the file; the patch ends
// with "*** End Patch". The first hunk of an Update File section may omit its
// "@@" line, as in the reference implementation. Parse is lenient about a
// missing leading space on empty context lines, blank lines between file
// sections, surrounding heredoc wrappers (apply_patch <<'EOF' ... EOF) or
// markdown fences, a UTF-8 BOM, CRLF line endings and leading/trailing
// whitespace. Everything else is strict and reported as a *ParseError carrying
// the 1-based line number of the offending input line.
//
// unified: one or more file sections with optional "diff --git" headers and
// git extended headers (index, new/deleted file mode, old/new mode, rename
// from/to, similarity index), "---"/"+++" names with a/ b/ prefixes or
// /dev/null, quoted (C-style escaped) names, "@@ -l,s +l,s @@ heading" hunks
// and "\ No newline at end of file" markers. Text before the first file header
// (commit messages, mail headers) is ignored. Binary, copy, symlink and
// submodule diffs are rejected with a clear error. Mode changes are accepted
// syntactically but not applied: the patcher preserves the permission bits of
// updated files and creates new files with mode 0644. When a hunk's line
// counts disagree with its body, the body is re-delimited by the next hunk or
// file header instead of failing (Verify still requires every context line to
// match the file).
//
// # Seeking
//
// Hunks of one file are located in order; each search starts after the
// previous hunk's match. Every hunk's old side (context and '-' lines) is
// searched in four passes: exact, trailing-whitespace-insensitive,
// surrounding-whitespace-insensitive, and with typographic punctuation (curly
// quotes, dashes, non-breaking and other unicode spaces) normalised. The first
// pass with any match decides. Several matches in that pass are disambiguated
// by the hunk's "@@" context lines (the hunk is the first match after the
// context chain); unified hunks are additionally disambiguated by their line
// number (the closest match to the expected position wins; ties are
// ambiguous). A hunk that still matches more than once is reported as
// ambiguous. Context lines are kept byte-for-byte from the file, added lines
// use the file's dominant line ending (CRLF files stay CRLF), and the
// trailing-newline state of the file is preserved unless a unified
// "\ No newline at end of file" marker changes it.
//
// # Boundaries
//
// Every path is resolved by evaluating symlinks on its deepest existing
// ancestor and joining the remainder, then walked component by component
// through os.Root handles so that no component is a symlink, junction or other
// link. Writes are refused when the target is outside every writable root,
// when the final component is an existing symlink (even one pointing inside
// the root), a directory or a device, pipe or socket, when any path component
// relative to a root is ".git" (compared case-insensitively), when the path
// matches a DenyWrite glob (case-insensitive; a match on a directory denies
// everything below it), when the path contains NUL or control characters and,
// on Windows, for reserved device names, alternate data streams (':'),
// components ending in '.' or ' ', drive-relative paths and paths that only
// match a writable root case-insensitively. Files larger than MaxFileBytes are
// refused, as are binary (NUL-containing) files for updates.
//
// # Apply
//
// Apply re-resolves every path, re-checks boundaries and the sha256 of every
// original (ErrStale on any change), runs Hooks.BeforeApply, and then writes
// each file to a 0600 temp file in the target directory, sets the final mode,
// fsyncs it, renames it into place and fsyncs the directory (best effort on
// Windows, where directories cannot be flushed). Missing parent directories
// are created inside the writable root and remembered. Move sources and
// deletions are removed only after every write succeeded. On any failure the
// already-applied steps are undone in reverse order from the in-memory
// originals and the returned *ApplyError names the failing file, the cause and
// whether the rollback fully succeeded. Apply calls are serialised within the
// process.
package patcher
