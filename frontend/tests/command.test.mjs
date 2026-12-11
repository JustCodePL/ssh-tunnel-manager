import { test } from "node:test";
import assert from "node:assert/strict";
import { appendOutput, describeResult } from "../src/lib/command.js";

test("output of one stream joins, and the oldest text goes past the limit", () => {
  let state = appendOutput([], "stdout", "abc");
  state = appendOutput(state.segments, "stdout", "def");
  state = appendOutput(state.segments, "stderr", "ERR");
  assert.deepEqual(state.segments, [{ stream: "stdout", text: "abcdef" }, { stream: "stderr", text: "ERR" }]);
  assert.equal(state.trimmed, false);
  state = appendOutput(state.segments, "stdout", "xy", 6);
  assert.deepEqual(state.segments, [{ stream: "stdout", text: "f" }, { stream: "stderr", text: "ERR" }, { stream: "stdout", text: "xy" }]);
  assert.equal(state.trimmed, true);
});

test("a finished command is described in one line", () => {
  assert.equal(describeResult({ exitCode: 0, durationMs: 1234 }).summary, "Exit code 0 after 1.2 s");
  assert.equal(describeResult({ exitCode: null, stopped: true, durationMs: 0 }).summary, "Stopped after 0.0 s");
  assert.equal(describeResult({ exitCode: null, timedOut: true, durationMs: 60000, hint: "h" }).hint, "h");
  assert.equal(describeResult({ exitCode: null, signal: "KILL", durationMs: 10 }).summary, "Killed by SIGKILL after 0.0 s");
  assert.equal(describeResult({ exitCode: 0, durationMs: 0, stdoutOmitted: 10, stderrOmitted: 5 }).summary, "Exit code 0 after 0.0 s, 15 bytes of output omitted in the middle");
});
