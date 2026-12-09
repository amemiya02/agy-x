// Pure helpers over inline-card payloads (no JSX, unit-tested with
// `node --test`).

/** fileLines picks "path:line[:col]: message" lines out of check output,
 * at most max of them, trimmed. */
export function fileLines(output: string | undefined, max = 8): string[] {
  if (!output) return [];
  const out: string[] = [];
  for (const l of output.split("\n")) {
    if (out.length >= max) break;
    if (/^\s*[\w./\\-]+\.\w+:\d+(:\d+)?:/.test(l)) out.push(l.trim());
  }
  return out;
}

/** cardKey identifies one tool result across remounts (the same chat
 * message) for its persisted UI state: the card kind and an FNV-1a hash of
 * the result text. */
export function cardKey(card: string, text: string): string {
  let h = 2166136261;
  for (let i = 0; i < text.length; i++) h = Math.imul(h ^ text.charCodeAt(i), 16777619);
  return `${card || "text"}:${(h >>> 0).toString(36)}`;
}
