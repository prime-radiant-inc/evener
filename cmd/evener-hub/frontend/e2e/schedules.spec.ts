import { mkdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { authenticate, expect, settledAgentMessages, test } from "./helpers";

test.describe("schedules", () => {
  test("navigates to /schedules via palette and direct reload, controls a live job, opens its session, and deletes it", async ({
    page,
  }) => {
    const info = await authenticate(page);
    await expect(page.getByTestId("rail")).toBeVisible();

    // 1. Open via command palette -> URL becomes /schedules and empty state shows the hub schedules dir.
    await page.keyboard.press("ControlOrMeta+k");
    const paletteInput = page.getByRole("combobox", { name: "Command palette" });
    await expect(paletteInput).toBeVisible();
    await paletteInput.fill("/schedules");

    const option = page.getByRole("option", { name: /Open schedules/i });
    await expect(option).toBeVisible();
    await option.click();

    await expect(page).toHaveURL(/\/schedules$/);
    const schedulesDir = join(dirname(info.work_dir), "state", "evener", "schedules");
    const emptyState = page.locator('[data-testid="empty-state"][data-reason="empty"]');
    await expect(emptyState).toBeVisible();
    await expect(emptyState).toContainText(schedulesDir);

    // 2. Write a real schedule TOML file and hard-reload /schedules to prove direct URL persistence.
    const jobId = "e2e_smoke_job";
    const jobPath = join(schedulesDir, `${jobId}.toml`);
    mkdirSync(schedulesDir, { recursive: true });
    writeFileSync(
      jobPath,
      [
        'name = "E2E Smoke Schedule"',
        'cron = "0 9 * * *"',
        'timezone = "UTC"',
        'session = "sticky"',
        `cwd = ${JSON.stringify(info.work_dir)}`,
        `model = ${JSON.stringify(info.model)}`,
        'prompt = "E2E_SCHEDULE_SMOKE_PING"',
        "",
      ].join("\n"),
      "utf8",
    );

    try {
      await page.reload();
      await expect(page).toHaveURL(/\/schedules$/);

      const row = page.getByRole("listitem", { name: "E2E Smoke Schedule" });
      await expect(row).toBeVisible();
      await expect(row).toContainText(info.work_dir);
      await expect(row).toContainText(info.model);
      await expect(row).toContainText("E2E_SCHEDULE_SMOKE_PING");

      // 3. Toggle enabled off and back on via evener/hub/schedule/set_enabled.
      const enabledSwitch = row.getByRole("switch", { name: "Enabled" });
      await expect(enabledSwitch).toHaveAttribute("aria-checked", "true");
      await enabledSwitch.click();
      await expect(enabledSwitch).toHaveAttribute("aria-checked", "false");
      await enabledSwitch.click();
      await expect(enabledSwitch).toHaveAttribute("aria-checked", "true");

      // 4. Trigger Run now, wait for a clickable session link on the row, and follow it into the session.
      await row.getByRole("button", { name: "Run now" }).click();
      const sessionLink = row.getByRole("link").first();
      await expect(sessionLink).toBeVisible({ timeout: 20_000 });
      await sessionLink.click();

      await page.waitForURL((url) => url.pathname.startsWith("/s/"));
      await expect(settledAgentMessages(page).first()).toBeVisible({ timeout: 20_000 });

      // 5. Return to /schedules, expand Run history, then delete via ConfirmDialog.
      await page.goto("/schedules");
      const rowAfter = page.getByRole("listitem", { name: "E2E Smoke Schedule" });
      await expect(rowAfter).toBeVisible();

      const runsToggle = rowAfter.getByRole("button", { name: /run history/i });
      await runsToggle.click();
      await expect(rowAfter.getByRole("list", { name: /run history/i })).toBeVisible({ timeout: 15_000 });

      await rowAfter.getByRole("button", { name: /Delete E2E Smoke Schedule/i }).click();
      const dialog = page.getByRole("dialog");
      await expect(dialog).toBeVisible();
      await dialog.getByRole("button", { name: "Delete", exact: true }).click();

      await expect(rowAfter).toBeHidden();
      await expect(emptyState).toBeVisible();
    } finally {
      rmSync(jobPath, { force: true });
    }
  });
});
