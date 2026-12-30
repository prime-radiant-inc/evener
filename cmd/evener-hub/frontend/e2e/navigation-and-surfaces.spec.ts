import { authenticate, expect, settledAgentMessages, startSession, test } from "./helpers";

test.describe("navigation and surfaces", () => {
  test("creates two sessions and switches between them via the sidebar rail", async ({ page }) => {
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
  });

  test("toggles Overview and navigates to Settings and back to the session", async ({ page }) => {
    const info = await authenticate(page);

    const ref = await startSession(page, info, "E2E_SURFACES_401");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_SURFACES_401" })).toBeVisible();

    const sidebar = page.getByTestId("activity-sidebar");
    const showOverview = page.getByRole("button", { name: "Show Overview" });
    if (await showOverview.isVisible()) {
      await showOverview.click();
    }
    await expect(sidebar).toBeVisible();
    const pane = page.locator(`[data-pane-scaffold-root="session:${ref}"]`);
    const paper = await pane.evaluate((element) => getComputedStyle(element).backgroundColor);
    await expect(page.getByTestId("rail")).toHaveCSS("background-color", paper);
    await expect(sidebar).toHaveCSS("background-color", paper);
    await page.getByRole("button", { name: "Hide Overview" }).click();
    await expect(sidebar).toBeHidden();

    await page.getByTestId("rail-settings").click();
    await expect(page).toHaveURL(/\/settings/);
    await expect(page.getByRole("navigation", { name: "Settings sections" })).toBeVisible();

    const sessionRow = page.getByTestId("rail").locator(`[data-session-ref="${ref}"]`).first();
    await sessionRow.click();
    await expect(page).toHaveURL(new RegExp(`/s/${encodeURIComponent(ref)}`));
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_SURFACES_401" })).toBeVisible();
  });

  test("a docked pane never scrolls into blank space below its page", async ({ page }) => {
    await authenticate(page);

    // A short viewport (1280 wide keeps the desktop dock shell) makes the
    // Session defaults page much taller than its dock panel. Page content
    // below the panel's edge is the exact shape that once inflated the
    // panel's own scroll range into blank space: absolutely-positioned
    // descendants of the pane - the a11y visuallyHidden helper spans in
    // each row - resolved their containing block to the dock view, which
    // scrolls, instead of the pane that clips them, so the panel gained
    // the page's leftover height as scrollable emptiness the user could
    // scroll into (measured pre-fix on this journey: 4086px of range).
    await page.setViewportSize({ width: 1280, height: 420 });

    await page.getByTestId("rail-settings").click();
    const nav = page.getByRole("navigation", { name: "Settings sections" });
    await expect(nav).toBeVisible();
    await nav.getByRole("button", { name: "Session defaults" }).click();
    await expect(page).toHaveURL(/\/settings\/launch-evener/);

    // The URL flips before the launch settings RPCs finish, and the
    // always-mounted Settings navigation can satisfy a plain descendant
    // height check on its own - so wait for the loaded form (its Agent
    // field), then require the scroller that owns the form to have real
    // range: the page keeps its scrolling, and the measurement below runs
    // against the tall page, not the shell that precedes it.
    const agentField = page.getByLabel("Agent").first();
    await expect(agentField).toBeVisible();
    const formScroller = await agentField.evaluate((el) => {
      let node = el.parentElement;
      while (node !== null) {
        if (node.clientHeight > 0 && node.scrollHeight > node.clientHeight + 4) {
          return { found: true, isDockView: node.classList.contains("dv-view") };
        }
        node = node.parentElement;
      }
      return { found: false, isDockView: false };
    });
    expect(formScroller.found, "the section page lost its own scroller").toBe(true);
    expect(formScroller.isDockView).toBe(false);

    // The dock panel itself must have no scroll range. (.dv-view.visible is
    // dockview's own panel-view DOM - the library's stable structure, not
    // an app module class.)
    const dockRanges = await page.locator('[data-testid="workspace-host"] .dv-view.visible').evaluateAll((views) =>
      (views as HTMLElement[]).map((view) => ({
        scrollHeight: view.scrollHeight,
        clientHeight: view.clientHeight,
      })),
    );
    expect(dockRanges.length).toBeGreaterThan(0);
    for (const range of dockRanges) {
      expect(range.scrollHeight, "dock panel view gained scroll range").toBe(range.clientHeight);
    }
  });

  test("stages and sends a file attachment and renders it in the transcript", async ({ page }) => {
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

    const settledFileButton = page
      .locator('[data-testid="user-message-item"]:not([data-provisional])')
      .getByTestId("file-attachment-button");
    await expect(settledFileButton.filter({ hasText: "e2e-artifact.txt" })).toBeVisible();
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_ATTACH_ACK" })).toBeVisible();
  });
});
