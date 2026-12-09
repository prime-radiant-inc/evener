import {
  authenticate,
  expect,
  expectNoHorizontalOverflow,
  sendFollowUp,
  settledAgentMessages,
  startSession,
  test,
} from "./helpers";

test.describe("responsive smoke", () => {
  test("desktop viewport renders without horizontal overflow and composer submits", async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 800 });
    const info = await authenticate(page);

    await startSession(page, info, "E2E_DESKTOP_601");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_DESKTOP_601" })).toBeVisible();
    await expectNoHorizontalOverflow(page);

    await sendFollowUp(page, "E2E_DESKTOP_FOLLOWUP_602");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_DESKTOP_FOLLOWUP_602" })).toBeVisible();
    await expectNoHorizontalOverflow(page);
  });

  test("mobile viewport has zero horizontal overflow, usable composer, and working Sessions drawer", async ({
    page,
  }) => {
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
  });

  test("the phone pane slot never scrolls into blank space below its page", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await authenticate(page);

    // The phone-shell twin of the desktop dock test: the Session defaults
    // page is far taller than the pane, and its a11y helper spans are
    // position:absolute - they extend only their containing block's
    // scroll range. The pane owns them (PaneScaffold's position: relative
    // + overflow clip), so the slot that stacks panes never gains the
    // page's leftover height as scrollable blank space. Pre-fix, measured
    // live on the hub at this route and size: the slot held one 783px
    // pane and 5643px of scroll range, with 12 helper spans below the
    // fold. ([data-stack-pane] is StackHost's own pane-slot marker.)
    await page.goto("/settings/launch-evener");
    const agentField = page.getByLabel("Agent").first();
    await expect(agentField).toBeVisible();

    // The page keeps its own scrolling: the scroller that owns the loaded
    // form has real range to walk.
    const formScroller = await agentField.evaluate((el) => {
      let node = el.parentElement;
      while (node !== null) {
        if (node.clientHeight > 0 && node.scrollHeight > node.clientHeight + 4) {
          return { found: true };
        }
        node = node.parentElement;
      }
      return { found: false };
    });
    expect(formScroller.found, "the section page lost its own scroller").toBe(true);

    const slotRanges = await page.locator("[data-stack-pane]").evaluateAll((slots) =>
      (slots as HTMLElement[]).map((slot) => ({
        scrollHeight: slot.scrollHeight,
        clientHeight: slot.clientHeight,
      })),
    );
    expect(slotRanges.length).toBeGreaterThan(0);
    for (const range of slotRanges) {
      expect(range.scrollHeight, "pane slot gained scroll range").toBe(range.clientHeight);
    }
  });
});
