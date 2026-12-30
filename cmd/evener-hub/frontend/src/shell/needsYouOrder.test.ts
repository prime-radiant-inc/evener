// @vitest-environment jsdom

import { expect, test } from "vitest";
import "../panes/session";
import { resetNavigationStoreForTests } from "../stores/navigation/store";
import { prefsStore } from "../stores/prefs";
import { resetChromeStoreForTests } from "./chromeStore";
import { focusedSessionRef } from "./focusedSession";
import { createNeedsYouController } from "./needsYouActions";
import { installNeedsYouPage, needsYouRow } from "./needsYouTestUtils";
import { railLiveBands } from "./rail/liveBands";
import { resetWorkspaceStoreForTests, workspaceStore } from "./workspace";

test("the menu and Next follow the live sidebar sort, including changes and tied titles", async () => {
  const oldOrder = prefsStore.getState().liveSessionOrder;
  prefsStore.setState({ liveSessionOrder: "createdAt" });
  const stamp = (day: number) => `2026-05-0${day}T00:00:00Z`;
  const rows = [
    { ...needsYouRow("local:c", "Test"), ask_pending: true, created_at: stamp(1), updated_at: stamp(4) },
    { ...needsYouRow("local:d"), ask_pending: true, created_at: stamp(2), updated_at: stamp(2) },
    { ...needsYouRow("local:a"), ask_pending: true, created_at: stamp(3), updated_at: stamp(5) },
    { ...needsYouRow("local:b", "Test"), ask_pending: true, created_at: stamp(1), updated_at: stamp(4) },
  ];
  installNeedsYouPage(0, rows);
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  const controller = createNeedsYouController();
  const menu = () => controller.getSnapshot().choices.map((choice) => choice.summary.ref);
  const rail = () =>
    railLiveBands([], rows, undefined, prefsStore.getState().liveSessionOrder).needsYou.map((r) => r.session.ref);
  try {
    expect(menu()).toEqual(rail());
    expect(menu()).toEqual(["local:a", "local:d", "local:b", "local:c"]);
    expect(controller.getSnapshot().nextRef).toBe("local:d");
    prefsStore.setState({ liveSessionOrder: "lastActivity" });
    expect(menu()).toEqual(rail());
    expect(menu()).toEqual(["local:a", "local:b", "local:c", "local:d"]);
    expect(controller.getSnapshot().nextRef).toBe("local:b");
    await controller.next();
    expect(focusedSessionRef()).toBe("local:b");
    expect(controller.getSnapshot().nextRef).toBe("local:c");
  } finally {
    controller.dispose();
    prefsStore.setState({ liveSessionOrder: oldOrder });
    resetNavigationStoreForTests();
    resetWorkspaceStoreForTests();
    resetChromeStoreForTests();
    window.history.replaceState({}, "", "/");
  }
});
