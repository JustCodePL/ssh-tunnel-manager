import { test } from "node:test";
import assert from "node:assert/strict";
import { descriptionFirstLine } from "../src/lib/rowLayout.js";
import { clientRows } from "../src/lib/clients.js";

test("the list shows the first non-empty line of a description", () => {
  assert.equal(descriptionFirstLine(undefined), "");
  assert.equal(descriptionFirstLine(""), "");
  assert.equal(descriptionFirstLine("\n  \n  Web server  \nsecond"), "Web server");
});

test("client rows carry the description of their desktop or host", () => {
  const rows = clientRows(
    [{ id: "web", name: "web", group: "", description: "Host text", portForwards: [] }],
    [{ id: "rd:office", name: "office", address: "10.0.0.2", port: 3389, protocol: "rdp", group: "", pinned: false, description: "Desk" }],
    { web: [{ protocol: "rdp", label: "Remote desktop" }] },
  );
  assert.equal(rows.find((r) => r.kind === "desktop").description, "Desk");
  assert.equal(rows.find((r) => r.kind === "host").description, "Host text");
});
