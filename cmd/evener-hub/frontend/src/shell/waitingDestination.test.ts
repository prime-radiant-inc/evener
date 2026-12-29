// @vitest-environment jsdom
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { afterEach, expect, test } from "vitest";
import "../panes/session";
import { connectionStore, resetConnectionStoreForTests } from "../stores/connection";
import { navigationStore, resetNavigationStoreForTests } from "../stores/navigation/store";
import { dismissToast, getToasts } from "../widgets/toast/store";
import { createNeedsYouController, type NeedsYouController } from "./needsYouActions";
import { installNeedsYouPage, needsYouRow } from "./needsYouTestUtils";
import { resetWorkspaceStoreForTests, workspaceStore } from "./workspace";

let controller: NeedsYouController;
function start() {
  const client = new FakeClient("ready");
  connectionStore.getState().connect(client);
  navigationStore.setState({ clientGenerationID: "g" });
  installNeedsYouPage(
    0,
    ["local:b", "local:c"].map((ref) => needsYouRow(ref)),
    { version: { generationId: "g", revision: 1, etag: `"test-0"` } },
  );
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  controller = createNeedsYouController();
  return (refs: string[]) =>
    installNeedsYouPage(
      0,
      refs.map((ref) => needsYouRow(ref)),
      { version: { generationId: "g", revision: 2, etag: '"fresh"' } },
    );
}
afterEach(() => {
  controller?.dispose();
  resetWorkspaceStoreForTests();
  resetNavigationStoreForTests();
  resetConnectionStoreForTests();
  for (const toast of getToasts()) dismissToast(toast.id);
  window.history.replaceState({}, "", "/");
});

test("Next skips a session resolved by a concurrent reviewer with one history entry", async () => {
  const update = start();
  const first = controller.getSnapshot().nextRef;
  const other = first === "local:b" ? "local:c" : "local:b";
  const length = window.history.length;
  update([other]);
  await controller.next();
  expect(window.location.pathname).toBe(`/s/${encodeURIComponent(other)}`);
  expect(window.history.length).toBe(length + 1);
});

test("choosing a named session cannot substitute another session after resolution", () => {
  const update = start();
  update(["local:c"]);
  controller.select("local:b");
  expect(window.location.pathname).toBe("/s/local%3Aa");
});

test("removing the pressed row before pointer release cancels the hop", async () => {
  const update = start();
  const pressed = controller.getSnapshot().nextRef!;
  update([pressed === "local:b" ? "local:c" : "local:b"]);
  await controller.next(pressed);
  expect(window.location.pathname).toBe("/s/local%3Aa");
  expect(getToasts()).toHaveLength(0);
});

test.each([true, false])(
  "concurrent resolution on arrival never redirects the reader again, engaged=%s",
  async (engaged) => {
    const update = start();
    await controller.next();
    const destination = window.location.pathname;
    expect(destination).not.toBe("/s/local%3Aa");
    if (engaged) document.dispatchEvent(new Event("pointerdown"));
    update([]);
    expect(window.location.pathname).toBe(destination);
    expect(getToasts()).toHaveLength(0);
  },
);
