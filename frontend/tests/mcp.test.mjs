import test from "node:test";
import assert from "node:assert/strict";
import { MCP_LEVELS, MCP_OVERRIDES, groupTools, logResultClass, formatLogTime, timeLeft, consentDetail } from "../src/lib/mcp.js";

test("levels go from off to bypass, and overrides start with inherit", () => {
  assert.deepEqual(MCP_LEVELS.map((l) => l.value), ["off", "read", "write", "bypass"]);
  assert.equal(MCP_OVERRIDES[0].value, "");
  assert.equal(MCP_OVERRIDES.length, 5);
});

test("groupTools splits each group into read and write tools", () => {
  const groups = [{ id: "files", label: "Files" }, { id: "logs", label: "Logs" }];
  const tools = [
    { name: "read_file", group: "files", write: false },
    { name: "write_file", group: "files", write: true },
    { name: "get_tunnel_logs", group: "logs", write: false },
  ];
  const out = groupTools(groups, tools);
  assert.deepEqual(out[0].read.map((t) => t.name), ["read_file"]);
  assert.deepEqual(out[0].write.map((t) => t.name), ["write_file"]);
  assert.deepEqual(out[1].write, []);
});

test("log results get a colour class", () => {
  assert.equal(logResultClass("ok"), "ok");
  assert.equal(logResultClass("allowed by the user (for this session)"), "ok");
  assert.equal(logResultClass("denied"), "warn");
  assert.equal(logResultClass("error"), "error");
  assert.equal(logResultClass("disconnected"), "");
});

test("formatLogTime shows the date only for other days", () => {
  const now = new Date(2026, 11, 11, 15, 0, 0);
  assert.equal(formatLogTime(new Date(2026, 11, 11, 9, 5, 7).toISOString(), now), "09:05:07");
  assert.equal(formatLogTime(new Date(2026, 11, 10, 9, 5, 7).toISOString(), now), "2026-12-10 09:05:07");
  assert.equal(formatLogTime("nonsense", now), "");
});

test("timeLeft counts down to the expiry", () => {
  const now = Date.parse("2026-12-11T10:00:00Z");
  assert.equal(timeLeft("2026-12-11T10:02:00Z", now), "2:00");
  assert.equal(timeLeft("2026-12-11T10:00:01.200Z", now), "0:02");
  assert.equal(timeLeft("2026-12-11T09:59:00Z", now), "0:00");
});

test("consentDetail shows characters that hide text and counts lines", () => {
  assert.deepEqual(consentDetail("ls -la\nrm x"), { text: "ls -la\nrm x", lines: 2, hidden: false });
  const shown = consentDetail("echo safe\r# \u001b[2Krm -rf /tmp/x ‮abc");
  assert.equal(shown.hidden, true);
  assert.equal(shown.text, "echo safe␍# ␛[2Krm -rf /tmp/x ⟦U+202E⟧abc");
  assert.equal(shown.lines, 1);
  assert.deepEqual(consentDetail(""), { text: "", lines: 0, hidden: false });
});
