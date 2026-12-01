import test from "node:test";
import assert from "node:assert/strict";
import { isLocalSSHServer, isLoopbackHost } from "../src/lib/hosts.js";

test("loopback addresses are this computer", () => {
  for (const host of ["localhost", "LOCALHOST", "localhost.", "127.0.0.1", "::1", "[::1]", " 127.0.0.1 ", "0:0:0:0:0:0:0:1", "0::1"]) {
    assert.equal(isLoopbackHost(host), true, host);
  }
});

test("other addresses and names are not", () => {
  for (const host of ["", undefined, "mac.local", "10.0.0.1", "128.0.0.1", "127.0.0.256", "127.0.0.01", "127.1.2.3", "::ffff:127.0.0.1", "localhost.example.com", "::2", "::", "1::1", ":::1"]) {
    assert.equal(isLoopbackHost(host), false, String(host));
  }
});

test("only a loopback SSH server on the standard port, without a proxy, is this computer's own", () => {
  assert.equal(isLocalSSHServer({ host: "localhost", port: 22 }), true);
  assert.equal(isLocalSSHServer({ host: "127.0.0.1", port: "" }), true);
  assert.equal(isLocalSSHServer({ host: "127.0.0.1", port: 2222 }), false);
  assert.equal(isLocalSSHServer({ host: "localhost", port: 22, proxyJump: "jump" }), false);
  assert.equal(isLocalSSHServer({ host: "localhost", port: 22, proxyCommand: "nc %h %p" }), false);
  assert.equal(isLocalSSHServer({ host: "mac.local", port: 22 }), false);
});
