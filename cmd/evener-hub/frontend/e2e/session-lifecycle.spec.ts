import {
  authenticate,
  expect,
  finishHeldReplies,
  liveAgentMessages,
  sendFollowUp,
  settledAgentMessages,
  startSession,
  test,
} from "./helpers";

test.describe("session lifecycle", () => {
  test("loads cleanly with zero console or page errors and connects to the hub", async ({ page }) => {
    await authenticate(page);

    await expect(page.getByTestId("rail")).toBeVisible();
    await expect(page.getByTestId("rail").getByRole("button", { name: /^(?:\+ )?New session$/ })).toBeVisible();
  });

  test("starts a session, streams a live reply, and runs a follow-up tool turn", async ({ page }) => {
    const overlayFrames: string[] = [];
    page.on("websocket", (ws) => {
      ws.on("framereceived", ({ payload }) => {
        if (typeof payload !== "string") return;
        try {
          const msg = JSON.parse(payload) as {
            method?: string;
            params?: { delta?: string; item?: { item?: { text?: string } } };
          };
          if (msg.method === "overlay/delta" && typeof msg.params?.delta === "string") {
            overlayFrames.push(msg.params.delta);
          } else if (msg.method === "overlay/upserted" && typeof msg.params?.item?.item?.text === "string") {
            overlayFrames.push(msg.params.item.item.text);
          }
        } catch {
          // Ignore non-JSON frames.
        }
      });
    });

    const info = await authenticate(page);

    await startSession(page, info, "E2E_LIFECYCLE_OPEN_101");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_LIFECYCLE_OPEN_101" })).toBeVisible();

    await sendFollowUp(page, "E2E_TOOL_TRIGGER");
    await expect(page.locator('[data-tool-name="read_file"]')).toBeVisible();
    // A reply recorded before its live frames are published reaches the
    // browser only as history, so read it live while the model holds it open.
    await expect(liveAgentMessages(page).filter({ hasText: "E2E_TOOL_DONE E2E_NOTES_SENTINEL_7F3A" })).toBeVisible();
    expect(overlayFrames.join("")).toContain("E2E_TOOL_DONE E2E_NOTES_SENTINEL_7F3A");

    await finishHeldReplies(page, info);
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_TOOL_DONE E2E_NOTES_SENTINEL_7F3A" })).toBeVisible();
  });

  test("persists transcript across page reload and stays interactive", async ({ page }) => {
    const info = await authenticate(page);

    const ref = await startSession(page, info, "E2E_RELOAD_BEFORE_201");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RELOAD_BEFORE_201" })).toBeVisible();

    await page.reload();
    await expect(page).toHaveURL(new RegExp(`/s/${encodeURIComponent(ref)}`));
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RELOAD_BEFORE_201" })).toBeVisible();

    await sendFollowUp(page, "E2E_RELOAD_AFTER_202");
    await expect(settledAgentMessages(page).filter({ hasText: "E2E_REPLY E2E_RELOAD_AFTER_202" })).toBeVisible();
  });
});
