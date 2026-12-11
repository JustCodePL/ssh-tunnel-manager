import { expect, type BrowserContext, type Page } from "@playwright/test";

const CONTROL_PORT = Number(process.env.STM_E2E_CONTROL_PORT ?? 34116);

export async function dropConnections() {
  await fetch(`http://127.0.0.1:${CONTROL_PORT}/drop`);
}

export async function openMain(page: Page) {
  await page.goto("/");
  // The window opens on the tab used last, which another test may have changed.
  await page.getByTestId("main-tab-tunnels").click();
  await expect(page.getByTestId("tunnel-list")).toBeVisible();
  await expect(tunnel(page, "prod-web")).toBeVisible();
}

export function tunnel(page: Page, name: string) {
  return page.locator(`[data-testid="tunnel"][data-name="${name}"]`);
}

export function toggle(page: Page, name: string) {
  return tunnel(page, name).getByRole("switch");
}

export async function connect(page: Page, name: string) {
  const row = tunnel(page, name);
  // A connection only tools hold is turned on too, so it outlives them.
  if ((await row.getAttribute("data-status")) !== "connected" || (await row.getAttribute("data-held")) === "tools") {
    await toggle(page, name).click();
  }
  await expect(row).toHaveAttribute("data-status", "connected", { timeout: 20_000 });
  await expect(row).not.toHaveAttribute("data-held", "tools");
}

/** Turns a tunnel off, agreeing to close the tools that run over it. */
export async function disconnect(page: Page, name: string) {
  const row = tunnel(page, name);
  if ((await row.getAttribute("data-held")) !== null) {
    // The switch of a connection only tools or an agent hold turns it on first.
    await toggle(page, name).click();
    await expect(row).not.toHaveAttribute("data-held", /.+/);
  }
  if ((await row.getAttribute("data-status")) === "connected") {
    await toggle(page, name).click();
  }
  await expect(async () => {
    const confirm = page.getByTestId("confirm-yes");
    if (await confirm.isVisible()) await confirm.click();
    await expect(row).toHaveAttribute("data-status", "disconnected", { timeout: 500 });
  }).toPass({ timeout: 10_000 });
}

export async function expand(page: Page, name: string) {
  const row = tunnel(page, name).locator(".row");
  if ((await row.getAttribute("aria-expanded")) !== "true") await row.click();
}

/** Picks an option in the app's own dropdown. */
export async function choose(page: Page, testid: string, label: string | RegExp, index = 0) {
  await page.getByTestId(testid).nth(index).click();
  await page.getByRole("option", { name: label, exact: typeof label === "string" }).click();
}

/** Runs an action that opens a tool window and returns that window. */
export async function toolWindow(context: BrowserContext, action: () => Promise<unknown>): Promise<Page> {
  const opened = context.waitForEvent("page");
  await action();
  const page = await opened;
  await page.waitForLoadState();
  await expect(page.getByTestId("tool-window")).toBeVisible();
  return page;
}

export async function closeTools(context: BrowserContext, keep: Page) {
  for (const page of context.pages()) {
    if (page === keep) continue;
    await page.evaluate(() => (window as any).stmCloseWindow?.()).catch(() => {});
    await page.close();
  }
}

/** The servers the fixture runs without SSH. */
export async function directServers(): Promise<{ vnc: number; rdp: number; rdpFingerprint: string }> {
  const response = await fetch(`http://127.0.0.1:${CONTROL_PORT}/direct`);
  return response.json();
}

export function client(page: Page, name: string) {
  return page.locator(`[data-testid="client"][data-name="${name}"]`);
}

/** Opens the Clients tab and removes a desktop a failed earlier run left. */
export async function openClients(page: Page, ...leftovers: string[]) {
  await openMain(page);
  await page.getByTestId("main-tab-clients").click();
  await expect(page.getByTestId("client-list")).toBeVisible();
  for (const name of leftovers) {
    const row = client(page, name);
    if (!(await row.count())) continue;
    await row.getByTestId("client-menu").click();
    await page.getByTestId("client-actions").getByRole("menuitem", { name: "Delete" }).click();
    await page.getByTestId("confirm-yes").click();
    await expect(row).toHaveCount(0);
  }
}
