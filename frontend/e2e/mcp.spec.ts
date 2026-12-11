import { expect, test, type BrowserContext, type Page } from "@playwright/test";
import { choose, closeTools, disconnect, expand, openMain, toolWindow, tunnel } from "./helpers";
import { MCPClient } from "./mcpClient";

async function openMCPSettings(page: Page, context: BrowserContext) {
  const settings = await toolWindow(context, () => page.getByTestId("open-settings").click());
  await settings.getByTestId("settings-mcp").click();
  await expect(settings.getByTestId("mcp-level")).toBeVisible();
  return settings;
}

async function setLevel(settings: Page, level: "off" | "read" | "write" | "bypass") {
  await settings.getByTestId(`mcp-level-${level}`).click();
  await expect(settings.getByTestId(`mcp-level-${level}`)).toHaveClass(/on/);
}

/** Answers the next consent request in the page the server build serves for it. */
async function answerConsent(context: BrowserContext, answer: "allow" | "session" | "deny", expectDetail: string | RegExp) {
  const consent = await context.newPage();
  await consent.goto("/?consent=next");
  await expect(consent.getByTestId("consent-action")).toBeVisible({ timeout: 15_000 });
  await expect(consent.getByTestId("consent-detail")).toContainText(expectDetail);
  await expect(consent.getByTestId("consent-client")).toHaveText("e2e-agent");
  await consent.getByTestId(`consent-${answer}`).click();
  await consent.close();
}

test.describe("MCP", () => {
  test.describe.configure({ mode: "serial" });
  let client: MCPClient | null = null;

  test.afterEach(async ({ context, page }) => {
    await client?.close();
    client = null;
    await closeTools(context, page);
  });

  test.afterAll(async ({ browser }) => {
    // Leave MCP off for the other tests.
    const context = await browser.newContext();
    const page = await context.newPage();
    await openMain(page);
    const settings = await openMCPSettings(page, context);
    await setLevel(settings, "off");
    await context.close();
  });

  test("is off by default: the agent sees only the status tool", async ({ page, context }) => {
    await openMain(page);
    const settings = await openMCPSettings(page, context);
    await expect(settings.getByTestId("mcp-level-off")).toHaveClass(/on/);
    await expect(settings.getByTestId("mcp-claude-command")).toContainText(/claude mcp add stm -- ".*stm-server(\.exe)?" mcp/);

    client = new MCPClient();
    const init = await client.initialize();
    expect(init.serverInfo.name).toBe("ssh-tunnel-manager");
    expect(init.instructions).toContain("MCP is disabled");
    expect(await client.toolNames()).toEqual(["status"]);
    const status = await client.call("status");
    expect(status.data.enabled).toBe(false);
    const refused = await client.call("list_tunnels");
    expect(refused.isError).toBe(true);
    expect(refused.text).toContain("Settings → MCP");
  });

  test("Read only lists tunnels and reads files over a connection held for the agent", async ({ page, context }) => {
    await openMain(page);
    await disconnect(page, "stage-a");
    const settings = await openMCPSettings(page, context);
    await setLevel(settings, "read");

    client = new MCPClient();
    await client.initialize();
    const tools = await client.toolNames();
    expect(tools).toContain("list_tunnels");
    expect(tools).toContain("read_file");
    expect(tools).not.toContain("connect_tunnel");
    expect(tools).not.toContain("write_file");
    expect(tools).not.toContain("run_command");

    const list = await client.call("list_tunnels");
    expect(list.isError).toBe(false);
    const names = list.data.tunnels.map((t: any) => t.name);
    expect(names).toEqual(expect.arrayContaining(["prod-web", "stage-a", "laptop"]));
    const prodWeb = list.data.tunnels.find((t: any) => t.name === "prod-web");
    expect(prodWeb.forwards.length).toBeGreaterThan(0);
    expect(prodWeb.keyName).toBe("id_fixture");
    expect(JSON.stringify(list.data)).not.toMatch(/BEGIN|PRIVATE KEY/);

    const read = await client.call("read_file", { tunnel: "stage-a", path: "README.md" });
    expect(read.isError).toBe(false);
    expect(read.data.content).toBe("# Demo\n");
    // The connection the agent opened shows as its own, and closes with the session.
    await expect(tunnel(page, "stage-a")).toHaveAttribute("data-status", "connected");
    await expect(tunnel(page, "stage-a")).toHaveAttribute("data-held", "agent");
    await expect(tunnel(page, "stage-a").getByTestId("held-by-agent")).toBeVisible();

    const write = await client.call("write_file", { tunnel: "stage-a", path: "x.txt", content: "x" });
    expect(write.isError).toBe(true);
    expect(write.text).toContain("Read & write");

    await client.close();
    client = null;
    await expect(tunnel(page, "stage-a")).toHaveAttribute("data-status", "disconnected", { timeout: 15_000 });

    // The activity log shows the calls, without file contents.
    const log = settings.getByTestId("mcp-log-entries");
    await expect(log).toContainText("read_file");
    await expect(log).toContainText("denied");
    await expect(log).toContainText("e2e-agent");
  });

  test("Read & write connects and disconnects tunnels, and asks before overwriting or deleting", async ({ page, context }) => {
    await openMain(page);
    await disconnect(page, "laptop");
    const settings = await openMCPSettings(page, context);
    await setLevel(settings, "write");

    client = new MCPClient();
    await client.initialize();

    const on = await client.call("connect_tunnel", { tunnel: "laptop" });
    expect(on.isError).toBe(false);
    expect(on.data.heldBy).toBe("agent");
    await expect(tunnel(page, "laptop")).toHaveAttribute("data-held", "agent");
    const off = await client.call("disconnect_tunnel", { tunnel: "laptop" });
    expect(off.isError).toBe(false);
    await expect(tunnel(page, "laptop")).toHaveAttribute("data-status", "disconnected");

    // A new file needs no consent.
    const created = await client.call("write_file", { tunnel: "laptop", path: "mcp-notes.txt", content: "first\n" });
    expect(created.isError).toBe(false);
    expect(created.data.created).toBe(true);

    // Overwriting asks; a denial changes nothing.
    let pending = client.call("write_file", { tunnel: "laptop", path: "mcp-notes.txt", content: "second\n" }, 60_000);
    await answerConsent(context, "deny", "mcp-notes.txt");
    let result = await pending;
    expect(result.isError).toBe(true);
    expect(result.text).toContain("denied");
    expect((await client.call("read_file", { tunnel: "laptop", path: "mcp-notes.txt" })).data.content).toBe("first\n");

    pending = client.call("write_file", { tunnel: "laptop", path: "mcp-notes.txt", content: "second\n" }, 60_000);
    await answerConsent(context, "allow", "mcp-notes.txt");
    result = await pending;
    expect(result.isError).toBe(false);
    expect((await client.call("read_file", { tunnel: "laptop", path: "mcp-notes.txt" })).data.content).toBe("second\n");

    pending = client.call("delete_path", { tunnel: "laptop", path: "mcp-notes.txt" }, 60_000);
    await answerConsent(context, "allow", "mcp-notes.txt");
    expect((await pending).isError).toBe(false);
    expect((await client.call("file_info", { tunnel: "laptop", path: "mcp-notes.txt" })).isError).toBe(true);

    // persistent: true turns the tunnel on like the user's switch.
    const kept = await client.call("connect_tunnel", { tunnel: "laptop", persistent: true });
    expect(kept.isError).toBe(false);
    await client.close();
    client = null;
    await expect(tunnel(page, "laptop")).toHaveAttribute("data-status", "connected");
    await expect(tunnel(page, "laptop")).not.toHaveAttribute("data-held", /.+/);
    await disconnect(page, "laptop");
  });

  test("commands stay off until the user turns them on, then run after consent", async ({ page, context }) => {
    await openMain(page);
    const settings = await openMCPSettings(page, context);
    await setLevel(settings, "write");
    client = new MCPClient();
    await client.initialize();
    expect(await client.toolNames()).not.toContain("run_command");

    await settings.getByTestId("mcp-tool-enabled-run_command").check();
    await expect.poll(async () => (await client!.toolNames()).includes("run_command")).toBe(true);
    // The settings told the client to read the list again.
    expect(client.notifications.some((n) => n.method === "notifications/tools/list_changed")).toBe(true);

    const pending = client.call("run_command", { tunnel: "laptop", command: "echo hello from mcp" }, 60_000);
    await answerConsent(context, "allow", "echo hello from mcp");
    const result = await pending;
    expect(result.isError).toBe(false);
    expect(result.data.exitCode).toBe(0);
    expect(result.data.stdout).toBe("hello from mcp\n");

    await settings.getByTestId("mcp-tool-enabled-run_command").uncheck();
    await expect.poll(async () => (await client!.toolNames()).includes("run_command")).toBe(false);
    // The command connected laptop for the agent; it closes with the session.
    await expect(tunnel(page, "laptop")).toHaveAttribute("data-held", "agent");
    await client.close();
    client = null;
    await expect(tunnel(page, "laptop")).toHaveAttribute("data-status", "disconnected", { timeout: 15_000 });
  });

  test("export and import keep the app in step with a config file, after consent", async ({ page, context }) => {
    await openMain(page);
    const settings = await openMCPSettings(page, context);
    await setLevel(settings, "write");
    client = new MCPClient();
    await client.initialize();

    const exported = await client.call("export_config");
    expect(exported.isError).toBe(false);
    const original: string = exported.data.config;
    expect(original).toContain("Host laptop");

    // The file adds one host: the plan says so, and a dry run changes nothing.
    const withNew = `${original}\nHost mcp-synced\n    HostName 127.0.0.1\n    User e2e\n`;
    const plan = await client.call("import_config", { config: withNew, dry_run: true });
    expect(plan.isError).toBe(false);
    expect(plan.data.plan.addHosts).toEqual(["mcp-synced"]);
    expect(plan.data.plan.deleteHosts ?? []).toEqual([]);
    // What the app exported reads back unchanged.
    expect(plan.data.plan.changeHosts ?? []).toEqual([]);
    expect(plan.data.plan.changeRemoteDesktops ?? []).toEqual([]);
    await expect(tunnel(page, "mcp-synced")).toHaveCount(0);

    let pending = client.call("import_config", { config: withNew }, 60_000);
    await answerConsent(context, "allow", "+ Host mcp-synced");
    expect((await pending).isError).toBe(false);
    await expect(tunnel(page, "mcp-synced")).toBeVisible();

    // Syncing back to the original file deletes it again.
    pending = client.call("import_config", { config: original }, 60_000);
    await answerConsent(context, "allow", "- Host mcp-synced");
    expect((await pending).isError).toBe(false);
    await expect(tunnel(page, "mcp-synced")).toHaveCount(0);
  });

  test("a tunnel can hide itself from agents", async ({ page, context }) => {
    await openMain(page);
    const settings = await openMCPSettings(page, context);
    await setLevel(settings, "read");
    await expand(page, "broken-host");
    const own = await toolWindow(context, () => tunnel(page, "broken-host").getByTestId("tunnel-settings").click());
    await own.getByTestId("tunnel-mcp").click();
    await choose(own, "tunnel-mcp-level", "Off");
    await own.getByTestId("tunnel-save").click();

    client = new MCPClient();
    await client.initialize();
    const names = (await client.call("list_tunnels")).data.tunnels.map((t: any) => t.name);
    expect(names).not.toContain("broken-host");
    expect(names).toContain("laptop");
    const refused = await client.call("get_tunnel", { tunnel: "broken-host" });
    expect(refused.isError).toBe(true);
    // A hidden tunnel answers like one that does not exist.
    expect(refused.text).toContain('no tunnel named "broken-host"');

    await own.getByTestId("tunnel-mcp").click();
    await choose(own, "tunnel-mcp-level", "Same as the app");
    await own.getByTestId("tunnel-save").click();
  });
});

test.describe("Command window", () => {
  test.afterEach(async ({ context, page }) => {
    await closeTools(context, page);
  });

  test("runs a command and shows its output and exit code", async ({ page, context }) => {
    await openMain(page);
    await expand(page, "laptop");
    const tool = await toolWindow(context, () => tunnel(page, "laptop").getByRole("button", { name: "Command" }).click());
    await tool.getByTestId("command-input").fill("fixture-stderr oops");
    await tool.getByTestId("command-run").click();
    await expect(tool.getByTestId("command-status")).toHaveAttribute("data-state", "finished", { timeout: 20_000 });
    await expect(tool.getByTestId("command-output")).toContainText("out");
    await expect(tool.getByTestId("command-output")).toContainText("oops");
    await expect(tool.getByTestId("command-status")).toContainText("3");
  });
});
