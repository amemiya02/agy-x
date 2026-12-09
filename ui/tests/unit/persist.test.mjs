// Persister: eager writes (discrete changes in a microtask, typing after a
// debounce), latest value wins per key, writes of a key stay in order, and
// a flush (pagehide / teardown) writes everything pending at once.
import { test, mock } from "node:test";
import assert from "node:assert/strict";
import { Persister, TYPING_DEBOUNCE_MS } from "../../shared/persist.ts";

function sink() {
  const writes = [];
  const holds = [];
  let flushFn;
  return {
    writes,
    holds,
    flush: () => flushFn(),
    hold: false,
    onFlush(fn) {
      flushFn = fn;
      return () => {};
    },
    persist(key, value) {
      writes.push([key, value]);
      if (!this.hold) return Promise.resolve(true);
      return new Promise((r) => holds.push(() => r(true)));
    },
  };
}

const tick = () => new Promise((r) => setImmediate(r));

test("the typing debounce is at most 150 ms", () => {
  assert.ok(TYPING_DEBOUNCE_MS > 0 && TYPING_DEBOUNCE_MS <= 150);
});

test("discrete changes are written in a microtask; the latest value wins", async () => {
  const s = sink();
  const p = new Persister(s);
  p.set("tab", "steps");
  p.set("tab", "policy");
  p.set("filter", { kind: "fact" });
  assert.deepEqual(s.writes, []);
  await Promise.resolve();
  await tick();
  assert.deepEqual(s.writes, [
    ["tab", "policy"],
    ["filter", { kind: "fact" }],
  ]);
});

test("typing is debounced per key", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const s = sink();
  const p = new Persister(s);
  p.set("draft", "a", TYPING_DEBOUNCE_MS);
  t.mock.timers.tick(100);
  p.set("draft", "ab", TYPING_DEBOUNCE_MS);
  t.mock.timers.tick(100);
  assert.deepEqual(s.writes, []);
  t.mock.timers.tick(TYPING_DEBOUNCE_MS);
  await Promise.resolve();
  assert.deepEqual(s.writes, [["draft", "ab"]]);
});

test("writes of one key stay in order behind a slow write", async () => {
  const s = sink();
  s.hold = true;
  const p = new Persister(s);
  p.set("k", 1);
  await tick();
  assert.deepEqual(s.writes, [["k", 1]]);
  p.set("k", 2);
  p.set("k", 3);
  await tick();
  // 2 was superseded before it was sent; 3 waits for 1 to land.
  assert.deepEqual(s.writes, [["k", 1]]);
  s.holds.shift()();
  await tick();
  assert.deepEqual(s.writes, [
    ["k", 1],
    ["k", 3],
  ]);
  s.holds.shift()();
  await tick();
});

test("flush writes pending debounced values at once", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const s = sink();
  const p = new Persister(s);
  p.set("draft", "unsaved text", 10_000);
  p.set("other", 1, 10_000);
  s.flush();
  await Promise.resolve();
  assert.deepEqual(s.writes, [
    ["draft", "unsaved text"],
    ["other", 1],
  ]);
  // The cancelled timers do not write again.
  t.mock.timers.tick(20_000);
  await Promise.resolve();
  assert.equal(s.writes.length, 2);
});

test("null, false and 0 are values like any other", async () => {
  const s = sink();
  const p = new Persister(s);
  p.set("a", null);
  p.set("b", false);
  p.set("c", 0);
  await tick();
  assert.deepEqual(s.writes, [
    ["a", null],
    ["b", false],
    ["c", 0],
  ]);
});

mock.reset();
