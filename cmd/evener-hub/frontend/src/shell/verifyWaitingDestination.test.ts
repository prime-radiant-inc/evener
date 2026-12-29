// @vitest-environment jsdom
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { afterEach, expect, test, vi } from "vitest";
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
  const reply = deferred<string[]>();
  client.on("evener/navigation/read", async (params) =>
    wireSnapshot(
      params,
      { sessions: (await reply.promise).map((ref) => needsYouRow(ref)), remaining: 0 },
      '"fresh"',
      2,
      "g",
    ),
  );
  controller = createNeedsYouController();
  return reply;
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
  const reply = start();
  const first = controller.getSnapshot().nextRef;
  const other = first === "local:b" ? "local:c" : "local:b";
  const length = window.history.length;
  const hop = controller.next();
  expect(window.location.pathname).toBe("/s/local%3Aa");
  reply.resolve([other]);
  await hop;
  expect(window.location.pathname).toBe(`/s/${encodeURIComponent(other)}`);
  expect(window.history.length).toBe(length + 1);
});

test("choosing a named session cannot substitute another session after resolution", async () => {
  const reply = start();
  controller.select("local:b");
  reply.resolve(["local:c"]);
  await vi.waitFor(() => expect(getToasts().at(-1)?.kind).toBe("info"));
  expect(window.location.pathname).toBe("/s/local%3Aa");
});

test("new reader input cancels a held destination check", async () => {
  const reply = start();
  const hop = controller.next();
  document.dispatchEvent(new Event("beforeinput"));
  reply.resolve(["local:b", "local:c"]);
  await hop;
  expect(window.location.pathname).toBe("/s/local%3Aa");
  expect(getToasts()).toHaveLength(0);
});

test.each([true, false])(
  "concurrent resolution on arrival never redirects the reader again, engaged=%s",
  async (engaged) => {
    const reply = start();
    const hop = controller.next();
    reply.resolve(["local:b", "local:c"]);
    await hop;
    const destination = window.location.pathname;
    expect(destination).not.toBe("/s/local%3Aa");
    if (engaged) document.dispatchEvent(new Event("pointerdown"));
    installNeedsYouPage(0, []);
    expect(window.location.pathname).toBe(destination);
    expect(getToasts()).toHaveLength(engaged ? 0 : 1);
  },
);
