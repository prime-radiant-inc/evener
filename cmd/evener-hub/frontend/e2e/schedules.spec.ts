import { dirname, join } from "node:path";
import { authenticate, expect, test } from "./helpers";

test.describe("schedules", () => {
  test("opens the Schedules pane from the command palette and shows the hub schedules directory empty state", async ({
    page,
  }) => {
    const info = await authenticate(page);
    await expect(page.getByTestId("rail")).toBeVisible();

    await page.keyboard.press("ControlOrMeta+k");
    const paletteInput = page.getByRole("combobox", { name: "Command palette" });
    await expect(paletteInput).toBeVisible();
    await paletteInput.fill("/schedules");

    const option = page.getByRole("option", { name: /Open schedules/i });
    await expect(option).toBeVisible();
    await option.click();

    const expectedSchedulesDir = join(dirname(info.work_dir), "state", "evener", "schedules");
    const emptyState = page.locator('[data-testid="empty-state"][data-reason="empty"]');
    await expect(emptyState).toBeVisible();
    await expect(emptyState).toContainText(expectedSchedulesDir);
  });
});
