// Eager persistence of view state through app_ui_state. The host gives views
// no storage and no teardown event, so every change that should survive a
// reopen is written as it happens: discrete changes (a tab, a filter)
// immediately, typing after a short debounce. Pending writes are flushed when
// the frame is hidden or discarded (Bridge.onFlush).
import { useCallback, useEffect, useRef, useState } from "react";
import type { Bridge } from "./bridge";

/** Typing debounce; discrete changes are written at once. */
export const TYPING_DEBOUNCE_MS = 150;

type Sink = Pick<Bridge, "persist" | "onFlush">;

/** Persister coalesces writes per key (the latest value wins) and keeps the
 * writes of one key in order, so an older value never lands last. */
export class Persister {
  private pending = new Map<string, unknown>();
  private timers = new Map<string, ReturnType<typeof setTimeout>>();
  private chains = new Map<string, Promise<unknown>>();

  private readonly sink: Sink;

  constructor(sink: Sink) {
    this.sink = sink;
    sink.onFlush(() => void this.flush());
  }

  /** set schedules value for key: after delayMs (0 = in a microtask). */
  set(key: string, value: unknown, delayMs = 0): void {
    this.pending.set(key, value);
    const t = this.timers.get(key);
    if (t !== undefined) clearTimeout(t);
    if (delayMs <= 0) {
      this.timers.delete(key);
      queueMicrotask(() => void this.flushKey(key));
      return;
    }
    this.timers.set(
      key,
      setTimeout(() => {
        this.timers.delete(key);
        void this.flushKey(key);
      }, delayMs),
    );
  }

  /** flush writes every pending value now. */
  flush(): Promise<unknown> {
    for (const t of this.timers.values()) clearTimeout(t);
    this.timers.clear();
    return Promise.all([...this.pending.keys()].map((k) => this.flushKey(k)));
  }

  private flushKey(key: string): Promise<unknown> {
    if (!this.pending.has(key)) return this.chains.get(key) ?? Promise.resolve();
    const value = this.pending.get(key);
    this.pending.delete(key);
    const prev = this.chains.get(key) ?? Promise.resolve();
    const next = prev.then(() => this.sink.persist(key, value));
    this.chains.set(key, next);
    void next.finally(() => {
      if (this.chains.get(key) === next) this.chains.delete(key);
    });
    return next;
  }
}

const persisters = new WeakMap<object, Persister>();

export function persisterFor(bridge: Sink): Persister {
  let p = persisters.get(bridge);
  if (!p) {
    p = new Persister(bridge);
    persisters.set(bridge, p);
  }
  return p;
}

export interface PersistentOptions {
  /** Debounce for this key (typing); 0 writes at once. */
  debounceMs?: number;
}

/** usePersistent is React state that is restored once from app_ui_state and
 * written back on every change. restored is false until the read finished;
 * a change made before then wins over the stored value. */
export function usePersistent<T>(
  bridge: Bridge,
  key: string,
  initial: T,
  opts: PersistentOptions = {},
): [T, (next: T | ((prev: T) => T)) => void, boolean] {
  const [value, setValue] = useState<T>(initial);
  const [restored, setRestored] = useState(false);
  const touched = useRef(false);
  const current = useRef(value);
  current.current = value;
  const debounce = opts.debounceMs ?? 0;

  useEffect(() => {
    let live = true;
    touched.current = false;
    setRestored(false);
    void bridge.restore<T>(key).then((r) => {
      if (!live) return;
      if (r.found && !touched.current) {
        current.current = r.value as T;
        setValue(r.value as T);
      }
      setRestored(true);
    });
    return () => {
      live = false;
    };
  }, [bridge, key]);

  const set = useCallback(
    (next: T | ((prev: T) => T)) => {
      touched.current = true;
      const v = typeof next === "function" ? (next as (p: T) => T)(current.current) : next;
      current.current = v;
      setValue(v);
      persisterFor(bridge).set(key, v, debounce);
    },
    [bridge, key, debounce],
  );
  return [value, set, restored];
}
