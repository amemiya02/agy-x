---
name: ctx
description: Show where this conversation's context window and latency are going (agy-x Context X-Ray) and what to do about it. Use when the user types /ctx or asks about context usage, token cost, cache hit rate or why the agent is slow.
---
# /ctx — Context X-Ray

1. Call `x_context_xray` with no arguments (it reports the current conversation). Pass `probe_mcp: true` only when the user asks to re-measure other MCP servers' tool schemas.
2. The tool returns a compact report: context fill vs. limit, cache hit ratio and cache busts, composition by category, the heaviest steps ("offenders") with their token share, per-turn latency split (model vs. tools), repeated reads/commands, tool-schema overhead per MCP server and concrete suggestions.
3. Reply with at most 8 lines:
   - fill % and trend, cache efficiency;
   - the top 3 offenders with a concrete remedy each (e.g. "re-read of `pkg/api.go` ×4 → use `x_code_outline`", "60 KB test log → re-run with `-run X`");
   - if fill > 60 % or the user asked for it, recommend `/agy-x:compact <intent>`.
4. If the host shows MCP App UIs, mention that the full waterfall is in the agy-x side panel. Do not paste raw tables the tool already rendered.
