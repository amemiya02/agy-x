import { test } from "node:test";
import assert from "node:assert/strict";
import { clampText, fmtAgo, fmtBytes, fmtDuration, fmtPct, fmtTokens, fmtUSD, plural, shortId } from "../../shared/format.ts";

test("fmtBytes", () => {
  assert.equal(fmtBytes(undefined), "—");
  assert.equal(fmtBytes(Number.NaN), "—");
  assert.equal(fmtBytes(0), "0 B");
  assert.equal(fmtBytes(1023), "1023 B");
  assert.equal(fmtBytes(1024), "1.0 KiB");
  assert.equal(fmtBytes(1536), "1.5 KiB");
  assert.equal(fmtBytes(150 * 1024), "150 KiB");
  assert.equal(fmtBytes(1024 * 1024 - 1), "1.0 MiB");
  assert.equal(fmtBytes(80 * 1024 * 1024), "80.0 MiB");
  assert.equal(fmtBytes(-2048), "-2.0 KiB");
  assert.equal(fmtBytes(5 * 1024 ** 5), "5120 TiB");
});

test("fmtDuration never shows a unit's own limit", () => {
  assert.equal(fmtDuration(null), "—");
  assert.equal(fmtDuration(0.25), "0.25 ms");
  assert.equal(fmtDuration(14.6), "15 ms");
  assert.equal(fmtDuration(999.4), "999 ms");
  assert.equal(fmtDuration(999.6), "1.0 s");
  assert.equal(fmtDuration(1500), "1.5 s");
  assert.equal(fmtDuration(9949), "9.9 s");
  assert.equal(fmtDuration(9950), "10 s");
  assert.equal(fmtDuration(59_499), "59 s");
  assert.equal(fmtDuration(59_500), "1m 0s");
  assert.equal(fmtDuration(119_600), "2m 0s");
  assert.equal(fmtDuration(3_599_400), "59m 59s");
  assert.equal(fmtDuration(3_599_600), "1h 0m");
  assert.equal(fmtDuration(-1500), "-1.5 s");
});

test("fmtAgo", () => {
  const now = Date.parse("2026-12-08T12:00:00Z");
  assert.equal(fmtAgo(0, now), "—");
  assert.equal(fmtAgo(now - 10_000, now), "just now");
  assert.equal(fmtAgo(now + 60_000, now), "just now");
  assert.equal(fmtAgo(now - 5 * 60_000, now), "5m ago");
  assert.equal(fmtAgo(now - 3 * 3_600_000, now), "3h ago");
  assert.equal(fmtAgo(now - 2 * 86_400_000, now), "2d ago");
  assert.equal(fmtAgo(Date.parse("2026-10-01T08:00:00Z"), now), "2026-10-01");
});

test("fmtTokens rounds into the next unit at the boundary", () => {
  assert.equal(fmtTokens(undefined), "—");
  assert.equal(fmtTokens(999), "999");
  assert.equal(fmtTokens(1000), "1.0k");
  assert.equal(fmtTokens(9_949), "9.9k");
  assert.equal(fmtTokens(9_950), "10k");
  assert.equal(fmtTokens(999_499), "999k");
  assert.equal(fmtTokens(999_999), "1.00M");
  assert.equal(fmtTokens(12_345_678), "12.3M");
});

test("fmtUSD, fmtPct, shortId, plural", () => {
  assert.equal(fmtUSD(0), "$0");
  assert.equal(fmtUSD(0.00123), "$0.0012");
  assert.equal(fmtUSD(12.345), "$12.35");
  assert.equal(fmtUSD(1234.5), "$1,235");
  assert.equal(fmtPct(0.4567), "46%");
  assert.equal(fmtPct(0.4567, 1), "45.7%");
  assert.equal(fmtPct(undefined), "—");
  assert.equal(shortId("0123456789abcdef"), "01234567");
  assert.equal(shortId("", 4), "—");
  assert.equal(plural(1, "file"), "1 file");
  assert.equal(plural(2, "file"), "2 files");
  assert.equal(plural(0, "entry", "entries"), "0 entries");
});

test("clampText cuts on code points", () => {
  assert.equal(clampText("abc", 3), "abc");
  assert.equal(clampText("abcd", 3), "abc…");
  assert.equal(clampText("🙂🙂🙂", 2), "🙂🙂…");
});
