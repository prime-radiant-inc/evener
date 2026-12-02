import { expect, test } from "@playwright/test";
import { authenticate, sendFollowUp, settledAgentMessages, startSession, watchRuntimeErrors } from "./helpers";

test.describe("session lifecycle", () => {
  test("loads cleanly with zero console or page errors and connects to the hub", async ({ page }) => {
    const errors = watchRuntimeErrors(page);
    await authenticate(page);

    await expect(page.getByTestId("rail")).toBeVisible();
    await expect(page.getByTestId("rail").getByRole("button", { name: /^(?:\+ )?New session$/ })).toBeVisible();
    expect(errors.pageErrors).toEqual([]);
    expect(errors.consoleErrors).toEqual([]);
  });

  test("starts a session, streams a reply, and runs a follow-up tool turn", async ({ page }) => {
    const errors = watchRuntimeErrors(page);
    const info = await authenticate(page);

    await startSession(page, info, "E2E_LIFECYCLE_OPEN_101");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_LIFECYCLE_OPEN_101" })).toBeVisible();

    await sendFollowUp(page, "E2E_TOOL_TRIGGER");
    await expect(page.locator('[data-tool-name="read_file"]')).toBeVisible();
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_TOOL_DONE E2E_NOTES_SENTINEL_7F3A" })).toBeVisible();

    expect(errors.pageErrors).toEqual([]);
    expect(errors.consoleErrors).toEqual([]);
  });

  test("persists transcript across page reload and stays interactive", async ({ page }) => {
    const errors = watchRuntimeErrors(page);
    const info = await authenticate(page);

    const ref = await startSession(page, info, "E2E_RELOAD_BEFORE_201");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RELOAD_BEFORE_201" })).toBeVisible();

    await page.reload();
    await expect(page).toHaveURL(new RegExp(`/s/${encodeURIComponent(ref)}`));
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RELOAD_BEFORE_201" })).toBeVisible();

    await sendFollowUp(page, "E2E_RELOAD_AFTER_202");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RELOAD_AFTER_202" })).toBeVisible();

    expect(errors.pageErrors).toEqual([]);
    expect(errors.consoleErrors).toEqual([]);
  });
});
