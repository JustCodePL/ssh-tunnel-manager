import { expect, test } from "@playwright/test";
import { closeTools, expand, openMain, toolWindow, tunnel } from "./helpers";

test.describe("tunnel description", () => {
  test.afterEach(async ({ context, page }) => {
    await closeTools(context, page);
  });

  test("the row shows the first line, and the whole text is in its tooltip", async ({ page, context }) => {
    await openMain(page);
    await expand(page, "prod-db");
    const own = await toolWindow(context, () => tunnel(page, "prod-db").getByTestId("tunnel-settings").click());
    await own.getByTestId("description-input").fill("Primary PostgreSQL\nReplica on db-2");
    await own.getByTestId("tunnel-save").click();

    const summary = tunnel(page, "prod-db").getByTestId("tunnel-description");
    await expect(summary).toHaveText("Primary PostgreSQL");
    await expect(summary).toHaveAttribute("title", "Primary PostgreSQL\nReplica on db-2");

    await own.getByTestId("description-input").fill("");
    await own.getByTestId("tunnel-save").click();
    await expect(tunnel(page, "prod-db").getByTestId("tunnel-description")).toHaveCount(0);
  });
});
