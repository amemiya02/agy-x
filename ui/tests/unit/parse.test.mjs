import { test } from "node:test";
import assert from "node:assert/strict";
import { cardKey, fileLines } from "../../inline/parse.ts";

test("fileLines picks path:line[:col]: lines from check output", () => {
  const out = [
    "# example.com/calc",
    "./calc.go:12:2: undefined: Mull",
    "notes.txt:2:TODO: line two",
    "  internal/x/y_test.go:40: expected 3, got 4",
    "src\\win\\a.ts:7:1: unused import",
    "FAIL\texample.com/calc [build failed]",
    "calc.go: not a location",
    "",
  ].join("\n");
  assert.deepEqual(fileLines(out), [
    "./calc.go:12:2: undefined: Mull",
    "notes.txt:2:TODO: line two",
    "internal/x/y_test.go:40: expected 3, got 4",
    "src\\win\\a.ts:7:1: unused import",
  ]);
  assert.deepEqual(fileLines(undefined), []);
  assert.deepEqual(fileLines(""), []);
  const many = Array.from({ length: 20 }, (_, i) => `a.go:${i + 1}: e`).join("\n");
  assert.equal(fileLines(many).length, 8);
  assert.deepEqual(fileLines(many, 2), ["a.go:1: e", "a.go:2: e"]);
});

test("cardKey is stable per card and result text", () => {
  assert.equal(cardKey("gate", "hello"), cardKey("gate", "hello"));
  assert.notEqual(cardKey("gate", "hello"), cardKey("gate", "hello!"));
  assert.notEqual(cardKey("gate", "x"), cardKey("patch", "x"));
  assert.match(cardKey("", "x"), /^text:[0-9a-z]+$/);
  assert.match(cardKey("checkpoints", "a".repeat(100_000)), /^checkpoints:[0-9a-z]{1,7}$/);
});
