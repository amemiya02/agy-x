// Package policy decides whether an agent tool call may run unattended, needs
// a human approval, or is denied, and whether a command must be wrapped in the
// OS sandbox (`agy-x sbx`).
//
// The engine is layered (see docs/contracts/phase1.md, "internal/policy"):
//
//  1. Managed rules (compiled into the binary, config.ManagedRules) set a floor
//     that nothing can lower. Semantic analyzers report command-shaped dangers
//     that token prefixes cannot express (force pushes via +refspec,
//     pipe-to-shell, destructive rm targets, deleting agy-x's own state)
//     under the same managed rule ids.
//  2. Path boundaries: writes outside the writable roots ask; sandbox.deny_write
//     paths are denied. Paths are resolved through symlinks on the deepest
//     existing ancestor, so neither symlinks nor ".." can escape.
//  3. User rules: the most specific matching rule overrides the profile default
//     and path-boundary asks, never a managed floor.
//  4. Profile defaults by approval mode, sandbox availability and escalation.
//
// Shell command lines are parsed with mvdan.cc/sh (POSIX) or a conservative
// tokenizer (PowerShell/cmd, or when parsing fails) and flattened into simple
// commands: pipelines, lists, subshells, command/process substitutions,
// functions, aliases and wrappers (sudo, env, timeout, xargs, sh -c, eval,
// cmd /c, powershell -Command, find -exec, git -c/aliases, ...) are unwrapped.
// Restrictive rules are additionally matched against conservative token
// streams whenever static analysis is incomplete (dynamic program names,
// unparseable input, inline interpreter code), so obfuscation can only make a
// decision stricter, never looser.
//
// Evaluate is safe for concurrent use. It is pure apart from read-only
// filesystem access (symlink resolution and glob expansion of command operands)
// and keeps no state between calls.
package policy
