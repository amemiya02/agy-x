// zod (used by the ext-apps SDK to validate host messages) probes for eval
// support with `Function("")` when its first object schema is built. The
// host CSP has no 'unsafe-eval', so the probe is refused and reported as a
// securitypolicyviolation even though zod catches the error. jitless skips
// the probe. zod keeps its config on globalThis, so setting it here, before
// any module that imports zod is evaluated, covers every copy of zod.
// This module must stay the first import of boot.tsx and bridge.ts.
const g = globalThis as { __zod_globalConfig?: { jitless?: boolean } };
(g.__zod_globalConfig ??= {}).jitless = true;

export {};
