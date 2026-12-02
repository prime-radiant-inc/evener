import { cleanup, render } from "@testing-library/react";
import { createElement } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { connectIPhoneHost, hasIPhoneSQLiteCache, iPhoneHost, useIPhoneShare } from "./iPhoneHost";

const PATH = "/s/local%3Aone";
const postMessage = vi.fn();

function Host({ path, place }: { path: string | null; place: (id: string, text: string, files: File[]) => void }) {
  useIPhoneShare(path, place);
  return null;
}

function deliver(message: Record<string, unknown>): void {
  window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(message) }));
}

function mountShare(place: (id: string, text: string, files: File[]) => void) {
  return render(createElement(Host, { path: PATH, place }));
}

beforeEach(() => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  vi.stubGlobal("ReactNativeWebView", { postMessage });
  window.history.replaceState({}, "", PATH);
  postMessage.mockClear();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

test("reassembles multi-chunk, multi-file shares and decodes 0-byte files", async () => {
  const place = vi.fn();
  mountShare(place);
  deliver({ type: "shareBegin", path: PATH, id: "share-1", text: "hello", fileCount: 2 });
  deliver({
    type: "shareFileChunk",
    path: PATH,
    id: "share-1",
    index: 0,
    chunkIndex: 0,
    chunkCount: 2,
    name: "a.txt",
    mediaType: "text/plain",
    data: "YWJj",
  });
  deliver({
    type: "shareFileChunk",
    path: PATH,
    id: "share-1",
    index: 0,
    chunkIndex: 1,
    chunkCount: 2,
    name: "a.txt",
    mediaType: "text/plain",
    data: "ZA==",
  });
  deliver({
    type: "shareFileChunk",
    path: PATH,
    id: "share-1",
    index: 1,
    chunkIndex: 0,
    chunkCount: 1,
    name: "empty.bin",
    mediaType: "application/octet-stream",
    data: "",
  });
  deliver({ type: "shareCommit", path: PATH, id: "share-1" });

  expect(place).toHaveBeenCalledTimes(1);
  const [id, text, files] = place.mock.calls[0] as [string, string, File[]];
  expect(id).toBe("share-1");
  expect(text).toBe("hello");
  expect(files.map((file) => file.name)).toEqual(["a.txt", "empty.bin"]);
  expect(files[0]?.type).toBe("text/plain");
  expect(await files[0]?.text()).toBe("abcd");
  expect(files[1]?.size).toBe(0);
});

test("keeps the text-only share message backwards compatible", () => {
  const place = vi.fn();
  mountShare(place);
  deliver({ type: "shareText", path: PATH, id: "text-share", text: "from the extension" });
  expect(place).toHaveBeenCalledWith("text-share", "from the extension", []);
});

test("ignores a share addressed to another path", () => {
  const place = vi.fn();
  mountShare(place);
  deliver({ type: "shareBegin", path: "/s/elsewhere", id: "share-1", text: "", fileCount: 1 });
  deliver({
    type: "shareFileChunk",
    path: "/s/elsewhere",
    id: "share-1",
    index: 0,
    chunkIndex: 0,
    chunkCount: 1,
    name: "a.txt",
    mediaType: "text/plain",
    data: btoa("x"),
  });
  deliver({ type: "shareCommit", path: "/s/elsewhere", id: "share-1" });
  expect(place).not.toHaveBeenCalled();
});

test("a malformed base64 chunk discards the share without throwing", () => {
  const place = vi.fn();
  mountShare(place);
  deliver({ type: "shareBegin", path: PATH, id: "share-1", text: "", fileCount: 1 });
  deliver({
    type: "shareFileChunk",
    path: PATH,
    id: "share-1",
    index: 0,
    chunkIndex: 0,
    chunkCount: 1,
    name: "a.txt",
    mediaType: "text/plain",
    data: "@@@",
  });
  expect(() => deliver({ type: "shareCommit", path: PATH, id: "share-1" })).not.toThrow();
  expect(place).not.toHaveBeenCalled();

  deliver({ type: "shareBegin", path: PATH, id: "share-2", text: "", fileCount: 1 });
  deliver({
    type: "shareFileChunk",
    path: PATH,
    id: "share-2",
    index: 0,
    chunkIndex: 0,
    chunkCount: 1,
    name: "b.txt",
    mediaType: "text/plain",
    data: btoa("ok"),
  });
  deliver({ type: "shareCommit", path: PATH, id: "share-2" });
  expect(place).toHaveBeenCalledTimes(1);
});

test("disagreeing chunk counts abort the share", () => {
  const place = vi.fn();
  mountShare(place);
  deliver({ type: "shareBegin", path: PATH, id: "share-1", text: "", fileCount: 1 });
  deliver({
    type: "shareFileChunk",
    path: PATH,
    id: "share-1",
    index: 0,
    chunkIndex: 0,
    chunkCount: 2,
    name: "a.txt",
    mediaType: "text/plain",
    data: btoa("a"),
  });
  deliver({
    type: "shareFileChunk",
    path: PATH,
    id: "share-1",
    index: 0,
    chunkIndex: 0,
    chunkCount: 3,
    name: "a.txt",
    mediaType: "text/plain",
    data: btoa("a"),
  });
  deliver({ type: "shareCommit", path: PATH, id: "share-1" });
  expect(place).not.toHaveBeenCalled();
});

test("a shareAbort clears the active assembly", () => {
  const place = vi.fn();
  mountShare(place);
  deliver({ type: "shareBegin", path: PATH, id: "share-1", text: "", fileCount: 1 });
  deliver({
    type: "shareFileChunk",
    path: PATH,
    id: "share-1",
    index: 0,
    chunkIndex: 0,
    chunkCount: 1,
    name: "a.txt",
    mediaType: "text/plain",
    data: btoa("x"),
  });
  deliver({ type: "shareAbort", path: PATH, id: "share-1" });
  deliver({ type: "shareCommit", path: PATH, id: "share-1" });
  expect(place).not.toHaveBeenCalled();
});

test("unmounting clears an incomplete assembly", () => {
  const place = vi.fn();
  const mounted = mountShare(place);
  deliver({ type: "shareBegin", path: PATH, id: "share-1", text: "", fileCount: 1 });
  mounted.unmount();
  deliver({ type: "shareCommit", path: PATH, id: "share-1" });
  expect(place).not.toHaveBeenCalled();
});

test("connect advertises file-bearing shares alongside text and needs-you navigation", () => {
  const stop = connectIPhoneHost(vi.fn());
  expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw as string))).toContainEqual({
    type: "ready",
    capabilities: ["incomingShare", "incomingShareFiles", "needsYouNavigation"],
  });
  stop?.();
});

test("withdraws the share target when the composer releases it and re-announces it on return", () => {
  const place = vi.fn();
  const mounted = mountShare(place);
  const targets = () =>
    postMessage.mock.calls
      .map(([raw]) => JSON.parse(raw as string) as { type: string })
      .filter((message) => message.type === "shareTarget");
  expect(targets()).toContainEqual({ type: "shareTarget", path: PATH });

  mounted.rerender(createElement(Host, { path: null, place }));
  expect(targets()).toContainEqual({ type: "shareTarget", path: null, from: PATH });

  mounted.rerender(createElement(Host, { path: PATH, place }));
  expect(targets().at(-1)).toEqual({ type: "shareTarget", path: PATH });

  mounted.unmount();
  expect(targets().at(-1)).toEqual({ type: "shareTarget", path: null, from: PATH });
});

test("requires both native tokens for the SQLite cache", () => {
  const userAgent = (value: string) => vi.spyOn(navigator, "userAgent", "get").mockReturnValue(value);
  userAgent("EvenerNative/1 EvenerSQLiteCache/1");
  expect(hasIPhoneSQLiteCache()).toBe(true);
  userAgent("EvenerSQLiteCache/1 EvenerNative/1 EvenerSessionHeader/1");
  expect(hasIPhoneSQLiteCache()).toBe(true);
  userAgent("EvenerNative/1");
  expect(hasIPhoneSQLiteCache()).toBe(false);
  userAgent("EvenerSQLiteCache/1");
  expect(hasIPhoneSQLiteCache()).toBe(false);
  userAgent("EvenerNative/1x EvenerSQLiteCache/1");
  expect(hasIPhoneSQLiteCache()).toBe(false);
  userAgent("XEvenerSQLiteCache/1 EvenerNative/1");
  expect(hasIPhoneSQLiteCache()).toBe(false);
});

test("requires the native host for the SQLite cache even when both tokens are present", () => {
  vi.stubGlobal("ReactNativeWebView", undefined);
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerSQLiteCache/1");
  expect(iPhoneHost()).toBeUndefined();
  expect(hasIPhoneSQLiteCache()).toBe(false);
});
