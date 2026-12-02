import { expect, test } from "@playwright/test";
import { authenticate, settledAgentMessages, startSession, watchRuntimeErrors } from "./helpers";

test.describe("navigation and surfaces", () => {
  test("creates two sessions and switches between them via the sidebar rail", async ({ page }) => {
    const errors = watchRuntimeErrors(page);
    const info = await authenticate(page);

    const firstRef = await startSession(page, info, "E2E_RAIL_FIRST_301");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RAIL_FIRST_301" })).toBeVisible();

    const secondRef = await startSession(page, info, "E2E_RAIL_SECOND_302");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RAIL_SECOND_302" })).toBeVisible();
    expect(secondRef).not.toBe(firstRef);

    const rail = page.getByTestId("rail");
    const firstRow = rail.locator(`[data-session-ref="${firstRef}"]`).first();
    await expect(firstRow).toBeVisible();
    await firstRow.click();

    await expect(page).toHaveURL(new RegExp(`/s/${encodeURIComponent(firstRef)}`));
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RAIL_FIRST_301" })).toBeVisible();

    const secondRow = rail.locator(`[data-session-ref="${secondRef}"]`).first();
    await secondRow.click();
    await expect(page).toHaveURL(new RegExp(`/s/${encodeURIComponent(secondRef)}`));
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RAIL_SECOND_302" })).toBeVisible();

    expect(errors.pageErrors).toEqual([]);
    expect(errors.consoleErrors).toEqual([]);
  });

  test("toggles Overview and navigates to Settings and back to the session", async ({ page }) => {
    const errors = watchRuntimeErrors(page);
    const info = await authenticate(page);

    const ref = await startSession(page, info, "E2E_SURFACES_401");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_SURFACES_401" })).toBeVisible();

    const sidebar = page.getByTestId("activity-sidebar");
    const showOverview = page.getByRole("button", { name: "Show Overview" });
    if (await showOverview.isVisible()) {
      await showOverview.click();
    }
    await expect(sidebar).toBeVisible();
    await sidebar.getByRole("button", { name: "Hide Overview" }).click();
    await expect(sidebar).toBeHidden();

    await page.getByTestId("rail-settings").click();
    await expect(page).toHaveURL(/\/settings/);
    await expect(page.getByRole("navigation", { name: "Settings sections" })).toBeVisible();

    const sessionRow = page.getByTestId("rail").locator(`[data-session-ref="${ref}"]`).first();
    await sessionRow.click();
    await expect(page).toHaveURL(new RegExp(`/s/${encodeURIComponent(ref)}`));
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_SURFACES_401" })).toBeVisible();

    expect(errors.pageErrors).toEqual([]);
    expect(errors.consoleErrors).toEqual([]);
  });

  test("stages and sends a file attachment and renders it in the transcript", async ({ page }) => {
    const errors = watchRuntimeErrors(page);
    const info = await authenticate(page);

    await startSession(page, info, "E2E_ATTACH_BASE_501");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_ATTACH_BASE_501" })).toBeVisible();

    const fileInput = page.locator('input[type="file"]').first();
    await fileInput.setInputFiles({
      name: "e2e-artifact.txt",
      mimeType: "text/plain",
      buffer: Buffer.from("E2E_ATTACHMENT_PAYLOAD_502\n"),
    });

    await expect(page.getByTestId("attachment-file")).toBeVisible();
    const editor = page.getByRole("textbox", { name: "Message", exact: true });
    await editor.click();
    await editor.fill("E2E_ATTACH_TRIGGER E2E_ATTACH_MSG_503");
    await page.getByTestId("composer-submit").click();

    const userRowWithFile = page
      .getByTestId("user-message-item")
      .filter({ has: page.locator('[data-testid="file-attachment-button"], [data-testid="file-attachment-chip"]') });
    await expect(userRowWithFile).toBeVisible();
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_ATTACH_ACK" })).toBeVisible();

    expect(errors.pageErrors).toEqual([]);
    expect(errors.consoleErrors).toEqual([]);
  });
});
