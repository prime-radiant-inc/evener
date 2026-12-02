import { expect, test } from "@playwright/test";
import {
  authenticate,
  expectNoHorizontalOverflow,
  sendFollowUp,
  settledAgentMessages,
  startSession,
  watchRuntimeErrors,
} from "./helpers";

test.describe("responsive smoke", () => {
  test("desktop viewport renders without horizontal overflow and composer submits", async ({ page }) => {
    const errors = watchRuntimeErrors(page);
    await page.setViewportSize({ width: 1280, height: 800 });
    const info = await authenticate(page);

    await startSession(page, info, "E2E_DESKTOP_601");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_DESKTOP_601" })).toBeVisible();
    await expectNoHorizontalOverflow(page);

    await sendFollowUp(page, "E2E_DESKTOP_FOLLOWUP_602");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_DESKTOP_FOLLOWUP_602" })).toBeVisible();
    await expectNoHorizontalOverflow(page);

    expect(errors.pageErrors).toEqual([]);
    expect(errors.consoleErrors).toEqual([]);
  });

  test("mobile viewport has zero horizontal overflow, usable composer, and working Sessions drawer", async ({
    page,
  }) => {
    const errors = watchRuntimeErrors(page);
    await page.setViewportSize({ width: 390, height: 844 });
    const info = await authenticate(page);

    await startSession(page, info, "E2E_MOBILE_701");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_MOBILE_701" })).toBeVisible();
    await expectNoHorizontalOverflow(page);

    await sendFollowUp(page, "E2E_MOBILE_FOLLOWUP_702");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_MOBILE_FOLLOWUP_702" })).toBeVisible();
    await expectNoHorizontalOverflow(page);

    await page.getByRole("button", { name: /^Sessions/ }).click();
    const drawer = page.getByRole("dialog", { name: "Sessions" });
    await expect(drawer).toBeVisible();
    await expectNoHorizontalOverflow(page);

    await page.keyboard.press("Escape");
    await expect(drawer).toBeHidden();

    expect(errors.pageErrors).toEqual([]);
    expect(errors.consoleErrors).toEqual([]);
  });
});
