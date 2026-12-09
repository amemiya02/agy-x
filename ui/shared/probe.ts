// window.__agyx is a small, secret-free probe the host-emulation tests read:
// which view booted, whether it is ready, call and persistence counters, the
// call queue's peak concurrency and timing marks. It is present in
// production builds (it costs nothing and helps diagnose a view in a host).

export interface QueueStats {
  inFlight: number;
  peakInFlight: number;
  pending: number;
}

export interface AgyxProbe {
  view: string;
  ready: boolean;
  calls: number;
  failedCalls: number;
  persisted: number;
  errors: string[];
  marks: Record<string, number>;
  queue: () => QueueStats;
}

declare global {
  interface Window {
    __agyx?: AgyxProbe;
  }
}

export function probe(): AgyxProbe {
  if (!window.__agyx) {
    window.__agyx = {
      view: "",
      ready: false,
      calls: 0,
      failedCalls: 0,
      persisted: 0,
      errors: [],
      marks: {},
      queue: () => ({ inFlight: 0, peakInFlight: 0, pending: 0 }),
    };
  }
  return window.__agyx;
}

export function mark(name: string): void {
  probe().marks[name] = performance.now();
}

export function recordError(e: unknown): void {
  const p = probe();
  const msg = e instanceof Error ? e.message : String(e);
  p.errors.push(msg);
  if (p.errors.length > 50) p.errors.splice(0, p.errors.length - 50);
}
