// CallQueue: at most MAX_IN_FLIGHT tasks run at once, FIFO, and a finishing
// task hands its slot to the next waiter so a newcomer cannot slip in.
import { test } from "node:test";
import assert from "node:assert/strict";
import { CallQueue, MAX_IN_FLIGHT } from "../../shared/queue.ts";

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

test("MAX_IN_FLIGHT is 3", () => {
  assert.equal(MAX_IN_FLIGHT, 3);
  assert.throws(() => new CallQueue(0), /limit/);
  assert.throws(() => new CallQueue(Number.NaN), /limit/);
});

test("a burst runs at most 3 at a time, in FIFO order, and drains", async () => {
  const q = new CallQueue();
  const started = [];
  const gates = Array.from({ length: 10 }, () => deferred());
  let maxSeen = 0;
  const all = gates.map((g, i) =>
    q.run(async () => {
      started.push(i);
      maxSeen = Math.max(maxSeen, q.inFlight);
      return g.promise.then(() => i * 10);
    }),
  );
  await Promise.resolve();
  assert.deepEqual(started, [0, 1, 2]);
  assert.equal(q.inFlight, 3);
  assert.equal(q.pending, 7);
  // Finish them out of order; the waiters start in arrival order.
  for (const i of [1, 0, 2, 5, 3, 4, 9, 6, 8, 7]) {
    gates[i].resolve();
    await new Promise((r) => setImmediate(r));
  }
  assert.deepEqual(await Promise.all(all), [0, 10, 20, 30, 40, 50, 60, 70, 80, 90]);
  assert.deepEqual(started, [0, 1, 2, 3, 4, 5, 6, 7, 8, 9]);
  assert.equal(q.peakInFlight, 3);
  assert.ok(maxSeen <= 3);
  assert.equal(q.inFlight, 0);
  assert.equal(q.pending, 0);
});

test("a call arriving while a slot is handed over waits its turn", async () => {
  const q = new CallQueue(3);
  let maxSeen = 0;
  // Not async: run() awaits the promise itself, so A's completion job is
  // queued the moment A resolves, and the newcomer's microtask lands between
  // that job and the waiter's resumption.
  const task = (g) => () => {
    maxSeen = Math.max(maxSeen, q.inFlight);
    return g.promise;
  };
  const a = deferred();
  const others = [deferred(), deferred(), deferred(), deferred()];
  const runs = [q.run(task(a)), q.run(task(others[0])), q.run(task(others[1])), q.run(task(others[2]))];
  await Promise.resolve();
  assert.equal(q.pending, 1);
  // A finishes; before the waiter resumes, a new call arrives (queued in a
  // microtask after A's completion job, ahead of the waiter's resumption).
  a.resolve("a");
  queueMicrotask(() => runs.push(q.run(task(others[3]))));
  await new Promise((r) => setImmediate(r));
  assert.ok(maxSeen <= 3, `in flight reached ${maxSeen}`);
  assert.equal(q.inFlight, 3);
  assert.equal(q.pending, 1);
  for (const d of others) d.resolve("x");
  await Promise.all(runs);
  assert.equal(q.peakInFlight, 3);
  assert.equal(q.inFlight, 0);
});

test("a failing task releases its slot and rejects its caller", async () => {
  const q = new CallQueue(1);
  await assert.rejects(q.run(async () => Promise.reject(new Error("boom"))), /boom/);
  assert.equal(q.inFlight, 0);
  assert.equal(await q.run(async () => "next"), "next");
  const thrown = q.run(() => {
    throw new Error("sync");
  });
  await assert.rejects(thrown, /sync/);
  assert.equal(q.inFlight, 0);
});
