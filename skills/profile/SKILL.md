---
name: profile
description: Show or hot-switch the agy-x security profile for this workspace (readonly, dev, strict, ci). Use for /profile <name> or when the user asks to relax or tighten sandboxing and approvals.
---
# /profile [readonly|dev|strict|ci]

Profiles (configured in `agy-x.toml`, these are the defaults):
- **readonly** — no writes anywhere, commands sandboxed read-only, no network.
- **dev** — workspace-write sandbox, no network; sandbox failures escalate to a one-off approval; non-security hooks fail open.
- **strict** — like dev but every unsandboxed action asks, the quality gate is on and agy-x fails closed if it cannot decide.
- **ci** — non-interactive: anything that would ask is denied; fails closed.

1. Without an argument call `x_profile` and report the active profile, where it comes from (session override, config, default) and its key settings.
2. With an argument call `x_profile` with `profile: <name>` (`clear: true` returns to the configured default). The switch applies to the next tool call; no restart.
3. Security rules marked *managed* (force push, production deploys, DB migrations, secret reads, self-tampering) apply in every profile; switching never disables them.
