import "../../../testing/cloneableBlob";
import { act, cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, beforeAll, beforeEach, expect, onTestFinished, test, vi } from "vitest";
import { appliedReceipt } from "../../../mutationReceiptTestUtils";
import { resetActivitySidebarStoreForTests } from "../../../shell/activitybar/activitySidebarStore";
import { paletteStore } from "../../../shell/palette/paletteController";
import { resetWorkspaceStoreForTests } from "../../../shell/workspace";
import { installLocalStorage, MemoryStorage } from "../../../storageTestUtils";
import * as AttachmentHydration from "../../../stores/attachmentHydration";
import { useCommandCatalog } from "../../../stores/commandCatalog";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { resetPrefsStoreForTests } from "../../../stores/prefs";
import { resetThreadsStoreForTests } from "../../../stores/threads";
import { ALL_CAPABILITIES as FULL_CAPABILITIES } from "../../../threadTestUtils";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import { toastKinds } from "../../../widgets/toast/toastTestUtils";
import { createTestComposerSource } from "../testing/composerSource";
import { replaceEditorText, selectEditorText } from "../testing/editor";
import { resetAskDockStoreForTests } from "./askDock/askDockStore";
import * as ImageEncoding from "./attachments/encodeImage";
import { resetComposerFocusStoreForTests } from "./composerFocus";
import { acpThread, mountComposerWithHandle, submitButton, textarea } from "./composerTestUtils";
import { readDraft, writeComposerDraft } from "./draft";
import { resetPendingTurnsStoreForTests } from "./queue/pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "./queue/testing/flushPendingTurnsProjection";
import { resetQuoteInsertStoreForTests } from "./quoteInsert";

beforeAll(async () => {
  installLocalStorage(new MemoryStorage());
  await import("../index");
});

beforeEach(() => {
  globalThis.indexedDB = new IDBFactory();
  localStorage.clear();
  resetPrefsStoreForTests();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
  resetPendingTurnsStoreForTests();
  // askDockStore reconciles reactively off threadsStore (registered once at
  // module load - askDockStore.ts's own header comment), so its byRef map
  // outlives resetThreadsStoreForTests() the same way the toast store
  // outlives RTL's cleanup below: without this, a pending-ask batch minted
  // for "ref_a" in one test would still be sitting there for the next
  // test's own "ref_a" mount.
  resetAskDockStoreForTests();
  resetQuoteInsertStoreForTests();
  resetComposerFocusStoreForTests();
  useCommandCatalog.setState(useCommandCatalog.getInitialState());
  // The toast store is module state that outlives RTL's own cleanup, so a
  // toast pushed by one test would otherwise still be in the next test's
  // tree and make a getByText for the same message ambiguous.
  resetToastStoreForTests();
  paletteStore.setState({ open: false, query: "" });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  resetActivitySidebarStoreForTests();
  resetWorkspaceStoreForTests();
});

function installNativeShareHost(path: string) {
  const previous = window.location.href;
  window.history.replaceState({}, "", path);
  const agent = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  const postMessage = vi.fn();
  vi.stubGlobal("ReactNativeWebView", { postMessage });
  onTestFinished(() => {
    window.history.replaceState({}, "", previous);
    agent.mockRestore();
    vi.unstubAllGlobals();
  });
  return {
    placed: () =>
      postMessage.mock.calls.map(([raw]) => JSON.parse(raw)).filter((message) => message.type === "sharePlaced"),
    deliver: (destination = path, origin = "") =>
      act(() => {
        window.dispatchEvent(
          new MessageEvent("message", {
            origin,
            data: JSON.stringify({
              type: "shareText",
              path: destination,
              id: "payload",
              text: "incoming",
            }),
          }),
        );
      }),
  };
}

test("the focused iPhone composer retries a share after its draft write is rejected", async () => {
  const path = "/s/local%3Aone";
  const { placed, deliver } = installNativeShareHost(path);
  writeComposerDraft("local:one", { text: "existing draft", skillNames: [] });
  const source = createTestComposerSource("local:one");
  const { fake } = await mountComposerWithHandle("local:one", {}, { focused: true, source });
  const editor = textarea();
  deliver("/s/other");
  deliver(path, "https://another.example");
  expect(editor.textContent).toBe("existing draft");
  const failedWrites = vi.spyOn(localStorage, "setItem").mockImplementation(() => {
    throw new Error("quota");
  });
  deliver(path);
  expect(editor.textContent).toBe("existing draft");
  expect(screen.getByRole("alert")).toBeTruthy();
  expect(placed()).not.toContainEqual({
    type: "sharePlaced",
    id: "payload",
    path,
  });
  const user = userEvent.setup();
  // Sync ProseMirror's selection to the end before typing so its 20ms
  // mount-focus selection sync cannot outrace user.type()'s async click
  // selectionchange in jsdom and snap the caret back to offset 0.
  selectEditorText(editor, editor.textContent?.length ?? 0);
  await user.type(editor, " edit", { skipClick: true });
  expect(editor.textContent).toBe("existing draft edit");
  expect(readDraft("local:one")).toBe("existing draft");
  failedWrites.mockRestore();
  await user.click(screen.getByRole("button", { name: "Retry" }));
  expect(editor.textContent).toBe("existing draft edit\n\nincoming");
  expect(readDraft("local:one")).toBe("existing draft edit\n\nincoming");
  expect(screen.queryByRole("alert")).toBeNull();
  expect(placed()).toContainEqual({
    type: "sharePlaced",
    id: "payload",
    path,
  });
  deliver(path);
  expect(editor.textContent).toBe("existing draft edit\n\nincoming");
  expect(fake.calls.filter((call) => call.method === "turn/start")).toHaveLength(0);
});

test("an unrelated send does not consume a failed share and retry saves it into the now empty draft", async () => {
  const path = "/s/local%3Aone";
  const { placed, deliver } = installNativeShareHost(path);
  const { fake } = await mountComposerWithHandle("local:one", {}, { focused: true });
  let releaseStart: (() => void) | undefined;
  fake.on(
    "turn/start",
    (params) =>
      new Promise((resolve) => {
        releaseStart = () =>
          resolve({
            receipt: appliedReceipt(params.clientMutationId, "thread_one"),
            turn: { id: "turn_one", status: "inProgress", itemsView: "" },
          });
      }),
  );
  vi.spyOn(localStorage, "setItem").mockImplementationOnce(() => {
    throw new Error("quota");
  });
  deliver(path);
  expect(screen.getByRole("alert")).toBeTruthy();
  const user = userEvent.setup();
  const editor = textarea();
  await user.type(editor, "unrelated message");
  await user.click(screen.getByRole("button", { name: "Send" }));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "turn/start")).toHaveLength(1));
  expect(editor.textContent).toBe("");
  expect(screen.getByRole("alert")).toBeTruthy();
  await act(async () => releaseStart?.());
  expect(screen.getByRole("alert")).toBeTruthy();
  expect(editor.textContent).toBe("");
  expect(placed()).not.toContainEqual({
    type: "sharePlaced",
    id: "payload",
    path,
  });
  await user.click(screen.getByRole("button", { name: "Retry" }));
  expect(editor.textContent).toBe("incoming");
  expect(readDraft("local:one")).toBe("incoming");
  expect(screen.queryByRole("alert")).toBeNull();
  expect(placed()).toContainEqual({
    type: "sharePlaced",
    id: "payload",
    path,
  });
});

function deliverShareFile(
  path: string,
  id: string,
  text: string,
  file: { name: string; mediaType: string; data: string },
): void {
  deliverShareFiles(path, id, text, [file]);
}

function deliverShareFiles(
  path: string,
  id: string,
  text: string,
  files: readonly { name: string; mediaType: string; data: string }[],
): void {
  const deliver = (message: Record<string, unknown>) =>
    act(() => {
      window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(message) }));
    });
  deliver({ type: "shareBegin", path, id, text, fileCount: files.length });
  files.forEach((file, index) => {
    deliver({
      type: "shareFileChunk",
      path,
      id,
      index,
      chunkIndex: 0,
      chunkCount: 1,
      name: file.name,
      mediaType: file.mediaType,
      data: file.data,
    });
  });
  deliver({ type: "shareCommit", path, id });
}

test("an ACP composer leaves a file-bearing iPhone share on the phone without merging its caption", async () => {
  const ref = "local:one";
  const path = "/s/local%3Aone";
  const { placed } = installNativeShareHost(path);
  const source = createTestComposerSource(ref);
  await mountComposerWithHandle(ref, acpThread(ref), { focused: true, source });
  replaceEditorText(textarea(), "original");
  deliverShareFile(path, "acp-file-share", "shared caption", {
    name: "notes.txt",
    mediaType: "text/plain",
    data: btoa("bytes"),
  });
  await waitFor(() => expect(source.attachments.getState().items.every((item) => !item.pending)).toBe(true));
  expect(textarea().textContent).toBe("original");
  expect(screen.queryByTestId("attachment-file")).toBeNull();
  expect(toastKinds()).toEqual(["error"]);
  expect(placed()).toEqual([]);
});

test("a file-bearing iPhone share stages tiles, ignores redelivery, and acknowledges only after the turn commits", async () => {
  const path = "/s/local%3Aone";
  const { placed } = installNativeShareHost(path);
  const { fake } = await mountComposerWithHandle(
    "local:one",
    {
      evener: {
        ref: "local:one",
        mutationStateAuthoritative: true,
        capabilities: { ...FULL_CAPABILITIES, fileInput: true },
        queue: { revision: 0 },
      },
    },
    { focused: true },
  );
  fake.on("turn/start", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, "thread_one"),
    turn: { id: "turn_one", status: "inProgress", itemsView: "" },
  }));
  const file = { name: "notes.txt", mediaType: "text/plain", data: btoa("shared bytes") };
  deliverShareFile(path, "file-share", "shared note", file);
  await screen.findByTestId("attachment-file");
  expect(textarea().textContent).toContain("[file 1]");
  expect(textarea().textContent).toContain("shared note");
  expect(screen.getByText("notes.txt")).toBeTruthy();
  expect(placed()).toEqual([]);

  deliverShareFile(path, "file-share", "shared note", file);
  expect(screen.getAllByTestId("attachment-file")).toHaveLength(1);
  expect(textarea().textContent?.match(/\[file 1\]/g)).toHaveLength(1);
  expect(placed()).toEqual([]);

  await waitFor(() => expect(submitButton().disabled).toBe(false));
  fireEvent.click(submitButton());
  await flushPendingTurnsProjectionForTests();
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "turn/start")).toHaveLength(1));
  await waitFor(() => expect(placed()).toEqual([{ type: "sharePlaced", id: "file-share", path }]));
});

test("a shared image that falls back to a file still acknowledges its share at the same marker", async () => {
  const path = "/s/local%3Aone";
  const { placed } = installNativeShareHost(path);
  vi.spyOn(ImageEncoding, "encodeImage").mockRejectedValueOnce(
    new ImageEncoding.ImageEncodeError("tooLarge", "encoded image exceeds 8 MB limit"),
  );
  const { fake } = await mountComposerWithHandle(
    "local:one",
    {
      evener: {
        ref: "local:one",
        mutationStateAuthoritative: true,
        capabilities: { ...FULL_CAPABILITIES, fileInput: true },
        queue: { revision: 0 },
      },
    },
    { focused: true },
  );
  deliverShareFile(path, "image-share", "", { name: "shot.png", mediaType: "image/png", data: btoa("not-a-png") });
  await waitFor(() => expect(textarea().textContent).toBe("[file 1]"));
  expect(screen.getByText("shot.png")).toBeTruthy();

  await waitFor(() => expect(submitButton().disabled).toBe(false));
  fireEvent.click(submitButton());
  await flushPendingTurnsProjectionForTests();
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "turn/start")).toHaveLength(1));
  await waitFor(() => expect(placed()).toEqual([{ type: "sharePlaced", id: "image-share", path }]));
});

test("a file-bearing iPhone share appends its marker instead of replacing selected draft text", async () => {
  const path = "/s/local%3Aone";
  installNativeShareHost(path);
  await mountComposerWithHandle(
    "local:one",
    {
      evener: {
        ref: "local:one",
        mutationStateAuthoritative: true,
        capabilities: { ...FULL_CAPABILITIES, fileInput: true },
        queue: { revision: 0 },
      },
    },
    { focused: true },
  );
  const editor = textarea();
  replaceEditorText(editor, "keep this selected text");
  // Select "selected" so a selection-replacing ingest would delete it.
  selectEditorText(editor, 10, 18);
  deliverShareFile(path, "selection-share", "", {
    name: "notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByTestId("attachment-file");
  expect(textarea().textContent).toBe("keep this selected text[file 1]");
});

test("a file share whose second file fails after admission is never acknowledged", async () => {
  const path = "/s/local%3Aone";
  const { placed } = installNativeShareHost(path);
  const realSnapshotBlob = AttachmentHydration.snapshotBlob;
  vi.spyOn(AttachmentHydration, "snapshotBlob").mockImplementation(async (source, mediaType) =>
    (source as File).name === "bad.txt" ? Promise.reject(new Error("unreadable")) : realSnapshotBlob(source, mediaType),
  );
  onTestFinished(() => {
    vi.restoreAllMocks();
  });
  const { fake } = await mountComposerWithHandle(
    "local:one",
    {
      evener: {
        ref: "local:one",
        mutationStateAuthoritative: true,
        capabilities: { ...FULL_CAPABILITIES, fileInput: true },
        queue: { revision: 0 },
      },
    },
    { focused: true },
  );
  fake.on("turn/start", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, "thread_one"),
    turn: { id: "turn_one", status: "inProgress", itemsView: "" },
  }));
  deliverShareFiles(path, "partial-share", "", [
    { name: "good.txt", mediaType: "text/plain", data: btoa("good bytes") },
    { name: "bad.txt", mediaType: "text/plain", data: btoa("bad bytes") },
  ]);
  await waitFor(() => expect(screen.getAllByTestId("attachment-file")).toHaveLength(1));
  await waitFor(() => expect(submitButton().disabled).toBe(false));
  fireEvent.click(submitButton());
  await flushPendingTurnsProjectionForTests();
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "turn/start")).toHaveLength(1));
  await waitFor(() => expect(screen.queryByTestId("attachment-file")).toBeNull());
  expect(placed()).toEqual([]);
});

test("a file share whose whole file set survives is acknowledged after the turn commits", async () => {
  const path = "/s/local%3Aone";
  const { placed } = installNativeShareHost(path);
  const { fake } = await mountComposerWithHandle(
    "local:one",
    {
      evener: {
        ref: "local:one",
        mutationStateAuthoritative: true,
        capabilities: { ...FULL_CAPABILITIES, fileInput: true },
        queue: { revision: 0 },
      },
    },
    { focused: true },
  );
  fake.on("turn/start", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, "thread_one"),
    turn: { id: "turn_one", status: "inProgress", itemsView: "" },
  }));
  deliverShareFiles(path, "whole-share", "", [
    { name: "one.txt", mediaType: "text/plain", data: btoa("one bytes") },
    { name: "two.txt", mediaType: "text/plain", data: btoa("two bytes") },
  ]);
  await waitFor(() => expect(screen.getAllByTestId("attachment-file")).toHaveLength(2));
  await waitFor(() => expect(submitButton().disabled).toBe(false));
  fireEvent.click(submitButton());
  await flushPendingTurnsProjectionForTests();
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "turn/start")).toHaveLength(1));
  await waitFor(() => expect(placed()).toEqual([{ type: "sharePlaced", id: "whole-share", path }]));
});
