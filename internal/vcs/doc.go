// Package vcs wraps the system git binary: repository helpers, worktree
// primitives and the per-workspace Shadow repository that backs checkpoints
// and rewind.
//
// # Shadow repository
//
// Every workspace gets a private repository at <ws>/.agy-x/shadow:
//
//	shadow/git       GIT_DIR (sha1, created with an empty template, no hooks)
//	shadow/index     GIT_INDEX_FILE
//	shadow/lock      inter-process lock serialising Checkpoint/Rewind/Prune
//	shadow/captures  journal of blobs written by CaptureFiles, anchored to refs
//	                 by the next locked operation
//
// GIT_WORK_TREE is always passed explicitly; core.worktree is never set. The
// shadow never shares objects with the user's repository (no alternates), so a
// snapshot is self-contained and lossless. The shadow overrides every
// attribute-driven conversion ($GIT_DIR/info/attributes has the highest
// precedence): blobs hold the exact bytes found on disk regardless of
// .gitattributes filters, eol or working-tree-encoding settings.
//
// Refs:
//
//	refs/agy-x/all                     newest checkpoint of any conversation
//	refs/agy-x/checkpoints/<conv>      newest checkpoint of one conversation
//	refs/agy-x/blobs/<checkpoint id>   tree anchoring the blobs listed in that
//	                                   checkpoint's metadata trailer
//	refs/agy-x/captures/<ns>-<rand>    tree anchoring CaptureFiles output
//
// Checkpoint metadata is a single JSON trailer line ("Agyx-Meta: {...}") in
// the commit message. Prune keeps commit IDs stable: it never rewrites
// commits, it cuts history by listing the oldest kept commits in
// $GIT_DIR/shallow and lets git gc drop everything that became unreachable.
//
// # Git versions
//
// Shadow checkpoints need git >= 2.20. MergeTree needs git >= 2.38 (and
// >= 2.40 when an explicit merge base is given). WorktreeList uses the NUL
// separated porcelain format on git >= 2.36 and the newline format before.
//
// # Platform notes
//
// On Windows the exec bit is not tracked (core.filemode is false): captured
// regular files are recorded as 100644. Symlinks are captured and restored
// only when the process may create them (developer mode or the
// SeCreateSymbolicLinkPrivilege); otherwise Rewind reports them in
// RewindResult.Skipped. Nested git repositories inside a workspace are
// recorded as gitlinks by git and are never removed or replaced by Rewind.
package vcs
