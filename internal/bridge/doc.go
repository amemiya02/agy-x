// Package bridge is the rule bridge: it discovers instruction files written
// for other coding agents and composes the ones Antigravity does not load
// natively into a single inject step.
//
// # Discovery
//
// Discover walks user-global configuration, then the workspace root, then
// every directory down to the agent's cwd. At each level it looks for:
//
//   - AGENTS.md: loaded natively by Antigravity, so it is listed (Skipped
//     "native") but never injected. Its content still takes part in
//     de-duplication, so a CLAUDE.md that repeats or imports AGENTS.md is not
//     injected a second time.
//   - AGENTS.override.md: Codex's per-directory replacement for AGENTS.md.
//     Antigravity ignores it, so it is injected and framed as overriding the
//     AGENTS.md next to it.
//   - CLAUDE.md and .claude/CLAUDE.md (kind "claude"), CLAUDE.local.md
//     (kind "claude-local").
//   - .claude/rules/**/*.md (kind "claude-rule"). A rule with a `paths:` (or
//     Cursor-style `globs:`) frontmatter list is conditional: it is injected
//     only when one of the given files, or the cwd, falls under a glob. Globs
//     are relative to the directory that holds .claude/. A glob without a
//     slash matches at any depth (`*.ts` = `**/*.ts`); a trailing slash means
//     the whole directory. The cwd matches when it lies inside the glob's
//     literal leading directory and the glob could still match below it, so
//     `src/api/**/*.ts` applies in src/api/handlers but `**/*.test.ts` only
//     ever applies to matching files.
//   - .claude/skills/*/SKILL.md (kind "claude-skill"): only an index of name,
//     description and path is injected; the model reads a skill on demand.
//   - .agents/rules/*.md (and the .agent, _agents, _agent spellings): native
//     Antigravity rules, listed and used for de-duplication only.
//
// With include_global, ~/.claude/CLAUDE.md ($CLAUDE_CONFIG_DIR honoured) and
// ~/.codex/AGENTS.md ($CODEX_HOME honoured; AGENTS.override.md there wins, as
// in Codex) are added as kind "global". The global Claude file follows the
// "CLAUDE.md" source switch and the Codex file follows "AGENTS.md" /
// "AGENTS.override.md".
//
// # Imports
//
// Injected files may import others with Claude-style `@path` tokens (outside
// code spans and fenced code blocks, preceded by start of line or
// whitespace). Paths are relative to the importing file; `~/` and absolute
// paths are allowed within the safety policy below. Imported files are
// appended after the importing file as nested blocks. Imports nest at most
// MaxImportDepth (5) levels, cycles and repeats are reported instead of
// followed, and imports of files that are loaded natively or injected as
// their own block become a one-line pointer. A token that does not name an
// existing file (an @mention, an npm scope) is left untouched, except that
// a refused home path in a repository chain is reported without a lookup.
//
// # Safety policy
//
// Trust follows who controls a file. Repository sources (every file found
// at a workspace level, symlinked or not) and everything reached from them
// are repository-controlled; the global files (~/.claude/CLAUDE.md,
// ~/.codex/AGENTS.md) are the user's own. Every file read, primary or
// imported, is checked after symlink resolution:
//
//   - it must lie inside the workspace or the user's home (or the configured
//     Claude/Codex config directories); an import spelling outside all of
//     them, or a UNC/device path, is not an import and is never looked up;
//   - repository-controlled files may read only the workspace and the
//     user's agent instruction files: files directly in ~/.claude or
//     ~/.codex and files below ~/.claude/rules. Any other home path is
//     refused with a note (lexically, before any lookup, so the note does not
//     reveal whether it exists), and a link that resolves elsewhere is
//     refused after resolution. A repository source that resolves elsewhere
//     is listed as unsafe, and repository rule directories may link only
//     into ~/.claude/rules. The restriction is inherited along an import
//     chain: a permitted ~/.claude file reached from a repository file
//     imports under the same restriction, as does a workspace file reached
//     from a global one. When the workspace is the home directory or
//     contains it, it is no repository boundary: a source may then read only
//     its own directory's subtree (nothing for sources directly in ~), and
//     files inside ~ keep the home rules below. A $CLAUDE_CONFIG_DIR or
//     $CODEX_HOME that is ~ itself (or contains it) is not trusted this way;
//     ~/.claude and ~/.codex always are;
//   - global files keep the home policy: in the home directory only
//     Markdown/text files are read, and hidden path components are refused
//     except agent configuration directories (.claude, .codex, .agents,
//     .agent, .gemini, .cursor, .github);
//   - no file may lie inside the agy-x data directory (case ignored on
//     macOS and Windows), below a .git or .agy-x path component, in
//     projects/ of ~/.claude or $CLAUDE_CONFIG_DIR (other projects'
//     transcripts and memories) or below the top level of ~/.gemini, as
//     spelled or resolved (Antigravity brains, conversations and other
//     session data);
//   - a relative import may not climb out of the root that holds the
//     importing file (`../..` out of the workspace is rejected even when the
//     target exists in the home directory);
//   - credential-like files are refused everywhere (.env*, key and
//     certificate files, .ssh, .aws, .gnupg, .netrc, shell history, ...), as
//     is any file that contains a PEM private key block;
//   - binary files and files larger than 256 KiB (beyond that prefix) are
//     not read.
//
// # Composition
//
// Content is normalised (CRLF, BOM, invalid UTF-8), HTML comments outside
// code are stripped, control characters, ANSI escapes and invisible
// formatting characters (bidi overrides, zero-width spaces, Unicode tag
// characters) are removed, and look-alikes of the framing tags are escaped
// so a file cannot forge another block's source. Blocks are emitted from
// general to specific, each tagged with its workspace-relative source path,
// kind and the paths it applies to. Identical content is injected once.
//
// The text never exceeds the configured max_bytes (0 = DefaultMaxBytes,
// capped at textutil.ModelCap). When it does not all fit, the budget is
// granted nearest scope first (cwd level, then parents, then the workspace
// root, then global files); the block that crosses the limit is cut on a
// line boundary with an in-block marker, the rest are omitted, and a closing
// note names the omitted and truncated files so the model can read them: as
// many as fit in the space the blocks leave (always at least four of each,
// paths shortened from the left so file names survive), counting the rest.
//
// Discover is deterministic: the same tree yields the same Text and Hash,
// and the Hash is independent of where the tree lives on disk (paths are
// hashed in their workspace- or home-relative form).
package bridge
