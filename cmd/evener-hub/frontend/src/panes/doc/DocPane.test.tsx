import { once } from "node:events";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { Thread, ThreadModel, ThreadReadResponse } from "@evener/appwire-client";
import {
  bindArtifactPath,
  bindAttachedFilePath,
  bindFilePath,
  DOC_FILE_MAX_BYTES,
} from "@evener/appwire-client/docContent";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { DockviewApi } from "dockview-core";
import { lazy, StrictMode } from "react";
import { afterAll, afterEach, beforeEach, expect, onTestFinished, test, vi } from "vitest";
import { connectIPhoneHost } from "../../shell/iPhoneHost";
import { registerPaneForTests } from "../../shell/paneRegistry";
import { PaneVisibilityContext } from "../../shell/paneVisibility";
import {
  documentPaneState,
  recordDocumentPaneState,
  registerDockviewApi,
  resetWorkspaceStoreForTests,
  useWorkspaceStore,
  workspaceStore,
} from "../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { installMobileViewport } from "../session/testing/mobileViewport";
import DocPane from "./DocPane";
import docpaneStyles from "./docpane.module.css";
import { type DocPaneParams, type DocParams, openDocBeside } from "./openDoc";
import "./index";
import "../../testing/cloneableBlob";
import { ALL_CAPABILITIES } from "../../threadTestUtils";

const remoteRef = "remote:034MXwo6BpPH0QQCgdICSf";
let ref: string;
function thread(cwd = "/work/a"): Thread {
  return {
    id: "thr_owner",
    sessionId: "sess_owner",
    preview: "test",
    ephemeral: false,
    modelProvider: "anthropic/claude-sonnet-4-5",
    createdAt: 1000,
    updatedAt: 1000,
    status: { type: "idle" },
    cwd,
    cliVersion: "1.0.0",
    source: "evener",
    evener: {
      ref,
      capabilities: ALL_CAPABILITIES,
      queue: { revision: 0 },
    },
  };
}
let cwd: string;
let client: FakeClient;
let requests: URL[];
let probes: URL[];
let answer: (request: IncomingMessage, response: ServerResponse) => void;
let closeHTTP: () => Promise<void>;
const nativeFetch = globalThis.fetch;
let images: HTMLImageElement[];

async function listenHTTP(server: Server): Promise<string> {
  for (let attempt = 0; attempt < 64; attempt += 1) {
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    const address = server.address();
    if (!address || typeof address === "string") throw new Error("expected TCP fixture");
    // Installed Node 22 Fetch's highest forbidden port is 10080. The sandbox
    // can allocate these as ephemeral ports, so use the safe range above it.
    if (address.port > 10080) return `http://127.0.0.1:${address.port}`;
    await new Promise<void>((resolve, reject) => server.close((error) => (error ? reject(error) : resolve())));
  }
  throw new Error("could not obtain a Fetch-safe HTTP fixture port in 64 attempts");
}

afterAll(
  registerPaneForTests({
    id: "session",
    title: () => "test session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  }),
);
beforeEach(async () => {
  ref = remoteRef;
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
  cwd = "/work/a";
  requests = [];
  probes = [];
  images = [];
  client = new FakeClient("ready");
  client.on("thread/read", () => ({ thread: thread(cwd) }));
  client.on("thread/unsubscribe", () => ({}));
  connectionStore.getState().connect(client);
  answer = (_request, response) => {
    response.setHeader("Content-Type", "text/plain");
    response.end("healthy bytes");
  };
  const server = createServer((request, response) => {
    // Do not leave native fetch pooled sockets alive across fixture retirement.
    response.setHeader("Connection", "close");
    const url = new URL(request.url ?? "", "http://fixture");
    if (request.method === "HEAD") {
      probes.push(url);
      response.setHeader("X-Doc-Version", "stable");
      response.end();
      return;
    }
    requests.push(url);
    answer(request, response);
  });
  const origin = await listenHTTP(server);
  vi.stubGlobal("fetch", (url: string, options?: RequestInit) => nativeFetch(new URL(url, origin), options));
  vi.stubGlobal("Image", function imageRequest() {
    const image = document.createElement("img");
    images.push(image);
    return image;
  });
  closeHTTP = async () => {
    server.closeAllConnections();
    await new Promise<void>((resolve, reject) => server.close((error) => (error ? reject(error) : resolve())));
  };
});
afterEach(async () => {
  cleanup();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  registerDockviewApi(null);
  await closeHTTP();
});
function respond(body: string | Uint8Array, status = 200, headers: Record<string, string> = {}) {
  answer = (_request, response) => {
    response.writeHead(status, { "Content-Type": "text/plain", ...headers });
    response.end(body);
  };
}
function renderDoc(path: string, kind: "file" | "image" = "file", retained = true) {
  const sourcePaneId = workspaceStore.getState().openPane("session", { ref });
  if (retained) {
    const reference = bindFilePath(path, cwd);
    if (!reference) throw new Error("expected reference");
    openDocBeside({ session: ref, sourcePaneId, reference });
  } else workspaceStore.getState().openPane("doc", { session: ref, path, kind });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected real document pane");
  const view = render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  return { ...view, pane, sourcePaneId };
}
async function publishCWD(next: string) {
  cwd = next;
  await act(async () => {
    client.emitNotification({ method: "evener/thread/resync", params: { ref, threadId: "thr_owner" } });
  });
  await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.cwd).toBe(next));
}

test("a text file renders as a copyable code block, with normalized title and an absolute requested target", async () => {
  ref = "local:document";
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  const messages: unknown[] = [];
  vi.stubGlobal("ReactNativeWebView", { postMessage: (json: string) => messages.push(JSON.parse(json)) });
  respond("plain body line");
  const { pane, rerender, unmount } = renderDoc("./src//notes.txt");
  expect((await screen.findByText("plain body line")).closest("pre")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Copy" })).toBeTruthy();
  expect(screen.queryByRole("radiogroup")).toBeNull();
  expect(screen.getByRole("heading", { name: "notes.txt" })).toBeTruthy();
  expect(requests[0]?.searchParams.get("path")).toBe("/work/a/src/notes.txt");
  expect(requests[0]?.searchParams.get("session")).toBe(ref);
  await userEvent.click(screen.getByRole("button", { name: "Open in…" }));
  expect(messages).toEqual([{ type: "shareDocument", ref, path: "/work/a/src/notes.txt", namePath: "src/notes.txt" }]);
  const doc = (focused: boolean, visible: boolean) => (
    <PaneVisibilityContext value={visible}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={focused} />
    </PaneVisibilityContext>
  );
  rerender(doc(true, true));
  expect(messages.at(-1)).toEqual({ type: "readingDocument", active: true });
  rerender(doc(true, false));
  expect(messages.at(-1)).toEqual({ type: "readingDocument", active: false });
  rerender(doc(true, true));
  unmount();
  expect(messages.slice(-2)).toEqual([
    { type: "readingDocument", active: true },
    { type: "readingDocument", active: false },
  ]);
});
test("a hosted remote text preview offers only actions its hub can serve", async () => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  vi.stubGlobal("ReactNativeWebView", { postMessage: vi.fn() });
  respond("preview");
  renderDoc("docs/remote.txt");
  expect(await screen.findByText("preview")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Copy" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Open in…" })).toBeNull();
});
test("a long text file shows every line, never folded to its tail", async () => {
  // Well past CodeBlock's fold threshold, so a fold would hide the head.
  const source = Array.from({ length: 250 }, (_, i) => `line ${i + 1}`).join("\n");
  respond(source);
  const { container } = renderDoc("src/long.txt");
  await waitFor(() => expect(container.querySelector("pre")?.textContent).toBe(source));
  const actions = screen.getByTestId("doc-actions");
  for (const name of ["Download", "Reload", "Copy"]) {
    expect(actions.contains(screen.getByRole("button", { name }))).toBe(true);
  }
  expect(screen.queryByRole("button", { name: /earlier line/ })).toBeNull();
});
test("a markdown file uses the sanitizing Markdown widget and prose host", async () => {
  respond("# Heading\n\nbody");
  renderDoc("docs/README.md");
  const heading = await screen.findByRole("heading", { name: "Heading" });
  expect(heading.tagName).toBe("H1");
  expect(heading.closest(`.${docpaneStyles.markdown}`)).toBeTruthy();
  expect(screen.getByRole("radio", { name: "Rendered" }).getAttribute("aria-checked")).toBe("true");
  expect(screen.getByRole("radio", { name: "Raw" }).getAttribute("aria-checked")).toBe("false");
});
test("Raw shows the exact literal source of the same read and Rendered restores the safe render", async () => {
  const source = "# Heading\n\nbody with **weight**";
  respond(source);
  const { container } = renderDoc("docs/README.md");
  await screen.findByRole("heading", { name: "Heading" });
  const reads = requests.length;

  await userEvent.click(screen.getByRole("radio", { name: "Raw" }));

  expect(screen.queryByRole("heading", { name: "Heading" })).toBeNull();
  expect(container.querySelector("pre")?.textContent).toBe(source);
  expect(requests).toHaveLength(reads);

  await userEvent.click(screen.getByRole("radio", { name: "Rendered" }));

  expect(await screen.findByRole("heading", { name: "Heading" })).toBeTruthy();
  expect(requests).toHaveLength(reads);
});
test("Raw survives a same-file Reload and a different file starts rendered", async () => {
  respond("# Alpha\n\nalpha body");
  const { container } = renderDoc("docs/readme.md");
  await screen.findByRole("heading", { name: "Alpha" });
  await userEvent.click(screen.getByRole("radio", { name: "Raw" }));
  expect(container.querySelector("pre")?.textContent).toBe("# Alpha\n\nalpha body");
  const reads = requests.length;

  respond("# Beta\n\nbeta body");
  fireEvent.click(screen.getByRole("button", { name: "Reload" }));
  await waitFor(() => expect(container.querySelector("pre")?.textContent).toBe("# Beta\n\nbeta body"));
  expect(screen.getByRole("radio", { name: "Raw" }).getAttribute("aria-checked")).toBe("true");
  expect(requests).toHaveLength(reads + 1);

  respond("# Gamma\n\ngamma body");
  await publishCWD("/work/b");
  expect(await screen.findByRole("heading", { name: "Gamma" })).toBeTruthy();
  expect(screen.getByRole("radio", { name: "Rendered" }).getAttribute("aria-checked")).toBe("true");
  expect(requests.map((request) => request.searchParams.get("path"))).toContain("/work/b/docs/readme.md");
});
test("raw HTML is neutralized", async () => {
  respond("before <img src=x onerror=alert(1)> after");
  const { container } = renderDoc("docs/EVIL.md");
  await screen.findByText(/before/);
  expect(container.querySelector("img")).toBeNull();
});
function clickObservingPrevented(link: HTMLElement, init?: MouseEventInit): boolean {
  let observed = false;
  let prevented = false;
  const observe = (event: MouseEvent) => {
    observed = true;
    prevented = event.defaultPrevented;
    event.preventDefault(); // Observe ordinary navigation without asking jsdom to navigate.
  };
  document.addEventListener("click", observe, { once: true });
  try {
    fireEvent.click(link, init);
  } finally {
    document.removeEventListener("click", observe);
  }
  if (!observed) throw new Error("click did not reach the document");
  return prevented;
}
function renderedLinkAt(index: number): HTMLElement {
  const link = screen.getAllByRole("link")[index];
  if (!link) throw new Error("missing rendered link");
  return link;
}
function clickRenderedLink(index: number, init?: MouseEventInit): boolean {
  return clickObservingPrevented(renderedLinkAt(index), init);
}
function clickIgnoredRenderedLink(index: number, init?: MouseEventInit) {
  const panes = workspaceStore.getState().panes;
  expect(clickRenderedLink(index, init)).toBe(false);
  expect(workspaceStore.getState().panes).toBe(panes);
  expect(screen.queryByRole("alert")).toBeNull();
}
function clickRefusedRenderedLink(index: number) {
  const panes = workspaceStore.getState().panes;
  expect(clickRenderedLink(index)).toBe(true);
  expect(workspaceStore.getState().panes).toBe(panes);
  expect(screen.getByRole("alert")).toBeTruthy();
}
function openedDocument(sessionRef: string, path: string, root?: DocParams["root"]) {
  return workspaceStore
    .getState()
    .panes.find(
      (pane) =>
        pane.type === "doc" &&
        (pane.params as Partial<DocParams>).session === sessionRef &&
        (pane.params as Partial<DocParams>).path === path &&
        (pane.params as Partial<DocParams>).root === root,
    );
}
test.each([remoteRef, "local:034MXwo6BpPH0QQCgdICSf"])(
  "rendered Markdown links use the open document's %s host and directory",
  async (sessionRef) => {
    ref = sessionRef;
    respond(
      [
        "[one](notes%20here.md)",
        "[two](plain%25%23%3F.md)",
        "[three](../ranking%20file.md)",
        "[four](file:///work/a/my%20reports/100%25%23%3F/report.txt)",
        "[five](../../../outside.md)",
        "[six](file:///etc/passwd)",
        "[seven](https://example.com/reports/notes.md)",
        "[eight](//example.com/reports/notes.md)",
        "[nine](?download=1)",
        "[ten](#section)",
        "[eleven](mailto:user@example.com)",
        "[twelve](job:job_123)",
      ].join("\n\n"),
    );
    const specialDir = "my reports/100%#?";
    const { container, sourcePaneId } = renderDoc(`${specialDir}/README.md`);
    expect(await screen.findAllByRole("link")).toHaveLength(11);

    expect(clickRenderedLink(0)).toBe(true);
    const sibling = openedDocument(sessionRef, `${specialDir}/notes here.md`);
    expect(sibling).toMatchObject({
      params: { session: sessionRef, path: `${specialDir}/notes here.md`, kind: "file" },
      slot: "secondary",
    });
    expect(sibling && documentPaneState(sibling)).toMatchObject({
      reference: {
        cwd: "/work/a",
        path: `${specialDir}/notes here.md`,
        provenance: "relative",
        readTarget: `/work/a/${specialDir}/notes here.md`,
      },
      origin: { id: sourcePaneId, params: { ref: sessionRef } },
    });

    expect(clickRenderedLink(1)).toBe(true);
    const punctuation = openedDocument(sessionRef, `${specialDir}/plain%#?.md`);
    expect(punctuation && documentPaneState(punctuation)?.reference).toMatchObject({
      cwd: "/work/a",
      path: `${specialDir}/plain%#?.md`,
      readTarget: `/work/a/${specialDir}/plain%#?.md`,
    });

    expect(clickRenderedLink(2)).toBe(true);
    const parent = openedDocument(sessionRef, "my reports/ranking file.md");
    expect(parent && documentPaneState(parent)?.reference).toMatchObject({
      cwd: "/work/a",
      path: "my reports/ranking file.md",
      readTarget: "/work/a/my reports/ranking file.md",
    });

    expect(clickRenderedLink(3)).toBe(true);
    const report = openedDocument(sessionRef, `${specialDir}/report.txt`);
    expect(report && documentPaneState(report)?.reference).toMatchObject({
      cwd: "/work/a",
      path: `${specialDir}/report.txt`,
      readTarget: `/work/a/${specialDir}/report.txt`,
    });

    const openedPanes = workspaceStore.getState().panes;
    expect(openedPanes.filter((pane) => pane.type === "doc")).toHaveLength(5);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(renderedLinkAt(6).getAttribute("href")).toBe("https://example.com/reports/notes.md");
    expect(renderedLinkAt(6).getAttribute("target")).toBe("_blank");
    clickIgnoredRenderedLink(6);
    expect(renderedLinkAt(7).getAttribute("href")).toBe("//example.com/reports/notes.md");
    clickIgnoredRenderedLink(7);
    expect(renderedLinkAt(8).getAttribute("href")).toBe("?download=1");
    clickIgnoredRenderedLink(8);
    expect(renderedLinkAt(9).getAttribute("href")).toBe("#section");
    clickIgnoredRenderedLink(9);
    expect(renderedLinkAt(10).getAttribute("href")).toBe("mailto:user@example.com");
    clickIgnoredRenderedLink(10);
    const job = container.querySelector('[data-entity-href="job:job_123"]');
    if (!job) throw new Error("expected inert custom-scheme link");
    fireEvent.click(job);
    expect(workspaceStore.getState().panes).toBe(openedPanes);
    expect(screen.queryByRole("alert")).toBeNull();
    clickIgnoredRenderedLink(0, { ctrlKey: true });

    clickRefusedRenderedLink(4);
    clickRefusedRenderedLink(5);
    expect(clickRenderedLink(0)).toBe(true);
    expect(screen.queryByRole("alert")).toBeNull();
  },
);
test("rendered Markdown links in a retained artifacts document stay on its root", async () => {
  const artifactsDir = "/state/projects/example/sessions/sess_owner/artifacts";
  client.on("thread/read", () => ({
    thread: { ...thread(cwd), evener: { ...thread(cwd).evener, artifactsDir } },
  }));
  respond(["[one](notes%20here.md)", "[two](../ranking%20file.md)", "[three](../../../outside.md)"].join("\n\n"));
  const sourcePaneId = workspaceStore.getState().openPane("session", { ref });
  const reference = bindArtifactPath(`${artifactsDir}/my reports/100%#?/README.md`, artifactsDir);
  if (!reference) throw new Error("expected artifact reference");
  openDocBeside({ session: ref, reference, sourcePaneId });
  const source = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  if (!source) throw new Error("expected artifact document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={source.params as DocParams} paneId={source.id} focused={false} />
    </PaneVisibilityContext>,
  );
  expect(await screen.findAllByRole("link")).toHaveLength(3);

  expect(clickRenderedLink(0)).toBe(true);
  const siblingPath = "my reports/100%#?/notes here.md";
  const sibling = openedDocument(ref, siblingPath, "artifacts");
  expect(sibling).toMatchObject({
    params: {
      session: ref,
      path: siblingPath,
      root: "artifacts",
      artifactTarget: `${artifactsDir}/${siblingPath}`,
      kind: "file",
    },
  });
  expect(sibling && documentPaneState(sibling)).toMatchObject({
    reference: {
      cwd: artifactsDir,
      path: siblingPath,
      provenance: "absolute",
      readTarget: `${artifactsDir}/${siblingPath}`,
      root: "artifacts",
    },
    origin: { id: sourcePaneId, params: { ref } },
  });

  expect(clickRenderedLink(1)).toBe(true);
  const parentPath = "my reports/ranking file.md";
  const parent = openedDocument(ref, parentPath, "artifacts");
  expect(parent?.params).toMatchObject({
    session: ref,
    path: parentPath,
    root: "artifacts",
    artifactTarget: `${artifactsDir}/${parentPath}`,
    kind: "file",
  });
  expect(parent && documentPaneState(parent)?.reference).toMatchObject({
    cwd: artifactsDir,
    path: parentPath,
    readTarget: `${artifactsDir}/${parentPath}`,
    root: "artifacts",
  });

  const panesBefore = workspaceStore.getState().panes;
  expect(panesBefore.filter((pane) => pane.type === "doc")).toHaveLength(3);
  expect(screen.queryByRole("alert")).toBeNull();
  clickRefusedRenderedLink(2);
});
test("binary file preserves filename and human size notice", async () => {
  respond(new Uint8Array(2048), 200, { "Content-Type": "application/octet-stream" });
  renderDoc("out/blob.bin");
  expect(await screen.findByTestId("empty-state")).toBeTruthy();
  expect(screen.getByText(/blob\.bin \(2 KiB\)/)).toBeTruthy();
});
test.each([
  ["the hub's whole-file total", { "X-Doc-Total-Size": `${3 * 1024 * 1024}` }, /huge\.bin \(3 MiB\)/],
  ["the received head when the hub sends no total", {}, /huge\.bin \(512 KiB\)/],
] as const)("a truncated binary labels its size from %s", async (_case, headers, label) => {
  respond(new Uint8Array(DOC_FILE_MAX_BYTES), 200, {
    "Content-Type": "application/octet-stream",
    "X-Doc-Truncated": "true",
    ...headers,
  });
  renderDoc("out/huge.bin");
  expect(await screen.findByTestId("empty-state")).toBeTruthy();
  expect(screen.getByText(label)).toBeTruthy();
  // The pane renders no content bytes, so a partial-content claim would be false.
  expect(screen.queryByTestId("doc-truncated-notice")).toBeNull();
  expect(screen.getByRole("button", { name: "Download" })).toBeTruthy();
});
test("truncated file preserves the 512 KiB cap, true total and partial content", async () => {
  respond(`partial head${" ".repeat(DOC_FILE_MAX_BYTES - 12)}`, 200, {
    "X-Doc-Truncated": "true",
    "X-Doc-Total-Size": `${2 * 1024 * 1024}`,
  });
  renderDoc("logs/huge.log");
  expect(await screen.findByText("partial head")).toBeTruthy();
  expect(screen.getByTestId("doc-truncated-notice")).toBeTruthy();
  expect(screen.getByText("Showing the first 512 KiB of 2 MiB.")).toBeTruthy();
});
test("untruncated file shows no truncation notice", async () => {
  respond("small");
  renderDoc("small.txt");
  await screen.findByText("small");
  expect(screen.queryByText(/truncated/i)).toBeNull();
});
test.each([
  [404, "File not available"],
  [403, "Access denied"],
  [501, "Open it on the host"],
  [503, "Couldn't load file"],
] as const)("HTTP %i renders its actual classified error", async (status, title) => {
  respond("unavailable", status);
  renderDoc("plan.md");
  expect(await screen.findByText(title)).toBeTruthy();
});
test("loading placeholder while HTTP response is deferred", async () => {
  answer = () => {};
  const view = renderDoc("slow.txt");
  expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
  await act(async () => {});
  view.unmount();
  await act(async () => {});
});
test.each([false, true])("restore hydrates the saved session (with origin %s)", async (hasOrigin) => {
  let hydrate: ((response: ThreadReadResponse) => void) | undefined;
  const readResponse = (): ThreadReadResponse => ({
    thread: thread(),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 0 },
  });
  client.on("thread/read", async () => ({
    ...(await new Promise<ThreadReadResponse>((resolve) => {
      hydrate = resolve;
    })),
  }));
  const serialized = JSON.stringify([
    { id: "p1", params: { paneType: "session", paneParams: { ref: "local:unrelated" } } },
    { id: "p2", params: { paneType: "doc", paneParams: { session: ref, path: "plan.md", kind: "file" } } },
  ]);
  // Only the dockview serialization boundary is doubled. restoreLayout,
  // retained pane state, session hydration and HTTP reads remain production.
  const host = {
    panels: [] as Array<{ id: string; params: unknown }>,
    activePanel: { id: "p1" },
    fromJSON(value: string) {
      this.panels = JSON.parse(value);
    },
    clear() {
      this.panels = [];
    },
    removePanel() {},
  };
  registerDockviewApi(host as unknown as DockviewApi);
  expect(workspaceStore.getState().restoreLayout(serialized)).toBe(true);
  registerDockviewApi(null);
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.id === "p2");
  if (!pane) throw new Error("missing restored doc");
  expect(documentPaneState(pane)).toBeUndefined();
  if (hasOrigin)
    recordDocumentPaneState(pane, { reference: undefined, origin: workspaceStore.getState().panes[0], reopen: 0 });
  const view = render(<DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />);
  await waitFor(() => expect(hydrate).toBeTypeOf("function"));
  expect(requests).toHaveLength(0);
  await act(async () => hydrate?.(readResponse()));
  await screen.findByText("healthy bytes");
  expect(
    client.calls.filter((call) => call.method === "thread/read").map((call) => (call.params as { ref: string }).ref),
  ).toEqual([ref]);
  expect(probes[0]?.searchParams.get("format")).toBe("download");
  expect(probes[0]?.searchParams.get("session")).toBe(ref);
  expect(probes[0]?.searchParams.get("path")).toBe("/work/a/plan.md");
  expect(requests[0]?.searchParams.get("path")).toBe("/work/a/plan.md");
  expect(documentPaneState(pane)?.reference?.cwd).toBe("/work/a");
  view.unmount();
  await waitFor(() => expect(client.calls.some((call) => call.method === "thread/unsubscribe")).toBe(true));
  expect(threadsStore.getState().threads.has(ref)).toBe(false);
  expect(
    client.calls.filter((call) => call.method === "thread/read").map((call) => (call.params as { ref: string }).ref),
  ).toEqual([ref]);
});
test.each(["plan.md", "/work/a/plan.md"])(
  "owning cwd publication clears %s immediately, B failure and late A cannot publish, explicit B reopen recovers",
  async (path) => {
    let aReads = 0;
    let lateA: (() => void) | undefined;
    answer = (request, response) => {
      const target = new URL(request.url ?? "", "http://fixture").searchParams.get("path");
      response.setHeader("Content-Type", "text/plain");
      if (target === "/work/a/plan.md" && cwd === "/work/a") {
        aReads += 1;
        if (aReads === 1) response.end("A bytes");
        else lateA = () => response.end("late A bytes");
      } else {
        response.statusCode = target === "/work/a/plan.md" ? 403 : 503;
        response.end("unavailable");
      }
    };
    const view = renderDoc(path);
    await screen.findByText("A bytes");
    fireEvent.click(screen.getByRole("button", { name: "Reload" }));
    await waitFor(() => expect(lateA).toBeTypeOf("function"));
    await publishCWD("/work/b");
    expect(screen.queryByText("A bytes")).toBeNull();
    expect(documentPaneState(view.pane)?.reference).toMatchObject({
      cwd: "/work/b",
      readTarget: path.startsWith("/") ? "/work/a/plan.md" : "/work/b/plan.md",
    });
    await act(async () => lateA?.());
    await screen.findByText(path.startsWith("/") ? "Access denied" : "Couldn't load file");
    expect(screen.queryByText("late A bytes")).toBeNull();
    respond("B bytes");
    const reference = bindFilePath("plan.md", "/work/b");
    if (!reference) throw new Error("expected B");
    act(() => openDocBeside({ session: ref, sourcePaneId: view.sourcePaneId, reference }));
    expect(await screen.findByText("B bytes")).toBeTruthy();
    expect(workspaceStore.getState().panes.filter((pane) => pane.type === "doc")).toHaveLength(1);
  },
);
test("actual Reload recovers a created missing file without remounting", async () => {
  const directory = await mkdtemp(join(tmpdir(), "evener-doc-created-"));
  const file = join(directory, "created.txt");
  cwd = directory;
  answer = async (request, response) => {
    const target = new URL(request.url ?? "", "http://fixture").searchParams.get("path");
    response.setHeader("Content-Type", "text/plain");
    if (target !== file) {
      response.statusCode = 403;
      response.end("unexpected target");
      return;
    }
    try {
      response.end(await readFile(file, "utf8"));
    } catch (error) {
      response.statusCode =
        typeof error === "object" && error !== null && "code" in error && error.code === "ENOENT" ? 404 : 500;
      response.end("file unavailable");
    }
  };
  const view = renderDoc("created.txt");
  try {
    await screen.findByText("File not available");
    await writeFile(file, "created bytes", "utf8");
    fireEvent.click(screen.getByRole("button", { name: "Reload" }));
    expect(await screen.findByText("created bytes")).toBeTruthy();
    expect(requests.map((request) => request.searchParams.get("path"))).toEqual([file, file]);
  } finally {
    view.unmount();
    await rm(directory, { recursive: true, force: true });
  }
});
test("same-identity failed Reload retains healthy bytes and actual error explanation", async () => {
  renderDoc("plan.md");
  await screen.findByText("healthy bytes");
  respond("attachment unavailable", 503);
  fireEvent.click(screen.getByRole("button", { name: "Reload" }));
  await screen.findByText(/readDocFile: error \(status 503\)/);
  expect(screen.getByText("healthy bytes")).toBeTruthy();
});
async function loadImage() {
  await waitFor(() => expect(images.length).toBeGreaterThan(0));
  await act(async () => fireEvent.load(images.at(-1) as HTMLImageElement));
}
test("image authenticated generation request, filename, no raw read and zoom behavior", async () => {
  onTestFinished(installMobileViewport());
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  const messages: unknown[] = [];
  vi.stubGlobal("ReactNativeWebView", { postMessage: (json: string) => messages.push(JSON.parse(json)) });
  const disconnect = connectIPhoneHost(vi.fn());
  if (disconnect) onTestFinished(disconnect);
  renderDoc("out/pic.png", "image");
  await loadImage();
  const image = screen.getByTestId("doc-image");
  const url = new URL(image.getAttribute("src") ?? "", "http://fixture");
  expect(url.pathname).toBe("/doc/image");
  expect(url.searchParams.get("session")).toBe(ref);
  expect(url.searchParams.get("path")).toBe("/work/a/out/pic.png");
  expect(url.searchParams.get("read")).toBeTruthy();
  expect(image.getAttribute("alt")).toBe("pic.png");
  expect(requests).toHaveLength(0);
  await userEvent.click(screen.getByRole("button", { name: "Open in…" }));
  expect(messages).toContainEqual({ type: "shareDocument", ref, path: "/work/a/out/pic.png", namePath: "out/pic.png" });
  expect(screen.getByRole("button", { name: "Zoom image" })).toBeTruthy();
  const user = userEvent.setup();
  expect(screen.queryByRole("dialog")).toBeNull();
  await user.click(image);
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(messages).toContainEqual({ type: "covered", active: true });
  expect(screen.getByTestId("doc-lightbox-img").getAttribute("src")).toBe(image.getAttribute("src"));
  await user.keyboard("{Escape}");
  expect(messages.at(-1)).toEqual({ type: "covered", active: false });
});
test("a failed remote image falls back to its readable file and later recovers", async () => {
  const total = 9 * 1024 * 1024;
  renderDoc("out/huge.png", "image");
  await waitFor(() => expect(images).toHaveLength(1));
  const attempted = new URL(images[0]?.src ?? "", "http://fixture");
  expect(attempted.pathname).toBe("/doc/image");
  expect(attempted.searchParams.get("path")).toBe("/work/a/out/huge.png");
  // The image route cannot serve the file and the raw route is down: the pane
  // reports it unavailable rather than offering an action it cannot back.
  respond("attachment unavailable", 503);
  await act(async () => fireEvent.error(images[0] as HTMLImageElement));
  expect(await screen.findByTestId("empty-state")).toBeTruthy();
  expect(screen.queryByTestId("doc-image")).toBeNull();
  expect(screen.queryByRole("button", { name: "Download" })).toBeNull();
  // The file itself is readable through the bounded raw read: a capped body
  // with the whole file's declared total. The pane shows the binary file and
  // the original whole-file download, not an error.
  respond(new Uint8Array(DOC_FILE_MAX_BYTES), 200, {
    "Content-Type": "application/octet-stream",
    "X-Doc-Truncated": "true",
    "X-Doc-Total-Size": `${total}`,
  });
  fireEvent.click(screen.getByRole("button", { name: "Reload" }));
  await waitFor(() => expect(images).toHaveLength(2));
  await act(async () => fireEvent.error(images[1] as HTMLImageElement));
  expect(await screen.findByRole("button", { name: "Download" })).toBeTruthy();
  expect(screen.queryByTestId("doc-image")).toBeNull();
  expect(screen.queryByTestId("doc-truncated-notice")).toBeNull();
  const rawReads = requests.filter((url) => url.pathname === "/doc/file" && url.searchParams.get("format") === "raw");
  expect(rawReads.map((url) => url.searchParams.get("path"))).toEqual(["/work/a/out/huge.png", "/work/a/out/huge.png"]);
  const anchors = captureDownloadAnchors();
  fireEvent.click(screen.getByRole("button", { name: "Download" }));
  expect(anchors).toHaveLength(1);
  expectDownloadAnchor(anchors[0] as HTMLAnchorElement, "/work/a/out/huge.png", "huge.png");
});

test.each(["main", "secondary"] as const)(
  "visible %s document reads independently of focus, hiding pauses and close releases ownership",
  async (slot) => {
    const sourcePaneId = workspaceStore.getState().openPane("session", { ref });
    const reference = bindFilePath("plan.md", cwd);
    if (!reference) throw new Error("expected reference");
    openDocBeside({ session: ref, sourcePaneId, reference });
    const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
    if (!pane) throw new Error("expected doc");
    if (slot === "main") workspaceStore.getState().promotePane(pane.id);
    workspaceStore.getState().focusPane(sourcePaneId);
    const paneId = pane.id;
    function Mounted({ visible }: { visible: boolean }) {
      const record = useWorkspaceStore((state) => state.panes.find((candidate) => candidate.id === paneId));
      return (
        record && (
          <PaneVisibilityContext value={visible}>
            <DocPane params={record.params as DocParams} paneId={record.id} focused={false} />
          </PaneVisibilityContext>
        )
      );
    }
    const view = render(
      <StrictMode>
        <Mounted visible={false} />
      </StrictMode>,
    );
    await waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(true));
    expect(requests).toHaveLength(0);
    view.rerender(
      <StrictMode>
        <Mounted visible />
      </StrictMode>,
    );
    await screen.findByText("healthy bytes");
    expect(requests).toHaveLength(1);
    view.rerender(
      <StrictMode>
        <Mounted visible={false} />
      </StrictMode>,
    );
    respond("current bytes");
    fireEvent.click(screen.getByRole("button", { name: "Reload" }));
    expect(requests).toHaveLength(1);
    view.rerender(
      <StrictMode>
        <Mounted visible />
      </StrictMode>,
    );
    await screen.findByText("current bytes");
    expect(requests).toHaveLength(2);
    act(() => workspaceStore.getState().closePane(pane.id));
    await waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(false));
    expect(screen.queryByText("current bytes")).toBeNull();
  },
);

test("image reopen and Reload retain healthy image until load, cwd replacement clears it and retired load cannot publish", async () => {
  const view = renderDoc("pic.png", "image");
  await loadImage();
  const first = screen.getByTestId("doc-image").getAttribute("src");
  const reference = bindFilePath("pic.png", cwd);
  if (!reference) throw new Error("expected image reference");
  act(() => openDocBeside({ session: ref, sourcePaneId: view.sourcePaneId, reference }));
  await waitFor(() => expect(images).toHaveLength(2));
  expect(screen.getByTestId("doc-image").getAttribute("src")).toBe(first);
  await act(async () => fireEvent.error(images[1] as HTMLImageElement));
  expect(screen.getByTestId("doc-image").getAttribute("src")).toBe(first);
  expect(screen.getByRole("status").textContent).toMatch(/Image/);
  fireEvent.click(screen.getByRole("button", { name: "Reload" }));
  await waitFor(() => expect(images).toHaveLength(3));
  await publishCWD("/work/b");
  expect(screen.queryByTestId("doc-image")).toBeNull();
  await act(async () => fireEvent.load(images[2] as HTMLImageElement));
  await waitFor(() => expect(images).toHaveLength(4));
  expect(screen.queryByTestId("doc-image")).toBeNull();
  const replacement = images[3] as HTMLImageElement;
  expect(new URL(replacement.src).searchParams.get("path")).toBe("/work/b/pic.png");
  await act(async () => fireEvent.load(replacement));
  expect(screen.getByTestId("doc-image").getAttribute("src")).not.toBe(first);
});

test("unbound restored read waits for ready before one owning lease and releases it on close", async () => {
  client = new FakeClient("connecting");
  client.on("thread/read", () => ({ thread: thread() }));
  client.on("thread/unsubscribe", () => ({}));
  connectionStore.getState().connect(client);
  const view = renderDoc("plan.md", "file", false);
  expect(client.calls).toHaveLength(0);
  expect(requests).toHaveLength(0);
  act(() => client.emitStateChange("ready"));
  await screen.findByText("healthy bytes");
  const admitted = client.calls.filter((call) => call.method === "thread/read");
  expect(admitted.length).toBeGreaterThan(0);
  expect(new Set(admitted.map((call) => (call.params as { ref: string }).ref))).toEqual(new Set([ref]));
  act(() => client.emitStateChange("ready"));
  expect(client.calls.filter((call) => call.method === "thread/read")).toHaveLength(admitted.length);
  view.unmount();
  await waitFor(() => expect(client.calls.filter((call) => call.method === "thread/unsubscribe")).toHaveLength(1));
  expect(threadsStore.getState().threads.has(ref)).toBe(false);
});

// A workspace restored from a saved layout rebuilds a document pane from its
// params alone, with no in-memory reference. An artifacts document must still
// name the file it read: its path relative to the artifacts root, plus the
// root it came from, and the pane rebinds against the directory the thread
// snapshot advertises.
test("a restored artifacts document reads the same retained file again", async () => {
  const artifactsDir = "/state/projects/example/sessions/sess_owner/artifacts";
  client.on("thread/read", () => ({
    thread: { ...thread(cwd), evener: { ...thread(cwd).evener, artifactsDir } },
  }));
  respond("retained report body");
  const relativePath = "docs-quality-repairs.md";
  workspaceStore.getState().openPane("doc", {
    session: ref,
    path: relativePath,
    root: "artifacts",
    artifactTarget: `${artifactsDir}/${relativePath}`,
    kind: "file",
  });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  await screen.findByText("retained report body");
  const read = requests.map((url) => url.searchParams.get("path"));
  expect(read).toEqual([`${artifactsDir}/${relativePath}`]);
});

test("a restored snapshot document reads its display instead of the file renderer", async () => {
  respond("snapshot body");
  const displayID = "c".repeat(64);
  workspaceStore.getState().openPane("doc", {
    session: ref,
    kind: "snapshot",
    owner: "remote:owner",
    displayID,
    path: "report.html",
  });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocPaneParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  expect(await screen.findByText("snapshot body")).toBeTruthy();
  expect(requests.map((url) => url.pathname)).toEqual([
    `/api/html-displays/${encodeURIComponent("remote:owner")}/${displayID}`,
  ]);
});

// A saved artifacts pane records the concrete file it opened. A stable ref can
// outlive the session it named (Clear moves the ref to a new session), and
// that session may hold a different report of the same name. Restoring must
// read the recorded target or refuse, never silently show the replacement.
test("a restored artifacts document does not adopt a replacement session's same-named file", async () => {
  const oldDir = "/state/projects/example/sessions/sess_owner/artifacts";
  const newDir = "/state/projects/example/sessions/sess_replacement/artifacts";
  client.on("thread/read", () => ({
    thread: { ...thread(cwd), evener: { ...thread(cwd).evener, artifactsDir: newDir } },
  }));
  respond("replacement report body");
  workspaceStore.getState().openPane("doc", {
    session: ref,
    path: "report.md",
    root: "artifacts",
    artifactTarget: `${oldDir}/report.md`,
    kind: "file",
  });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  // The pane must settle on the structural unavailable state rather than sit on
  // a skeleton: the snapshot has arrived and does not contain the target. The
  // assertion is the marker, not the copy.
  await waitFor(() => expect(screen.getByTestId("empty-state").getAttribute("data-reason")).toBe("unavailable"));
  expect(requests.map((url) => url.searchParams.get("path"))).not.toContain(`${newDir}/report.md`);
  expect(screen.queryByText("replacement report body")).toBeNull();
});

// A scratch document restores the same way: the params alone carry what the
// pane read — the path relative to the scratch root, the root it came from,
// and the concrete target — and the pane rebinds against the scratch
// directory the thread snapshot advertises.
test("a restored scratch document reads the same scratch file again", async () => {
  const scratchDir = "/tmp/evener-1000/scratch/sess_owner/sess_owner";
  client.on("thread/read", () => ({
    thread: { ...thread(cwd), evener: { ...thread(cwd).evener, scratchDir } },
  }));
  respond("scratch notes body");
  const relativePath = "scratch-notes.md";
  workspaceStore.getState().openPane("doc", {
    session: ref,
    path: relativePath,
    root: "scratch",
    scratchTarget: `${scratchDir}/${relativePath}`,
    kind: "file",
  });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  await screen.findByText("scratch notes body");
  const read = requests.map((url) => url.searchParams.get("path"));
  expect(read).toEqual([`${scratchDir}/${relativePath}`]);
});

// A stable ref that now names a replacement session must not substitute that
// session's same-named scratch file for the recorded one: the pane reads the
// recorded target or refuses.
test("a restored scratch document does not adopt a replacement session's same-named file", async () => {
  const oldDir = "/tmp/evener-1000/scratch/sess_owner/sess_owner";
  const newDir = "/tmp/evener-1000/scratch/sess_replacement/sess_replacement";
  client.on("thread/read", () => ({
    thread: { ...thread(cwd), evener: { ...thread(cwd).evener, scratchDir: newDir } },
  }));
  respond("replacement scratch body");
  workspaceStore.getState().openPane("doc", {
    session: ref,
    path: "shot.png",
    root: "scratch",
    scratchTarget: `${oldDir}/shot.png`,
    kind: "file",
  });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  await waitFor(() => expect(screen.getByTestId("empty-state").getAttribute("data-reason")).toBe("unavailable"));
  expect(requests.map((url) => url.searchParams.get("path"))).not.toContain(`${newDir}/shot.png`);
  expect(screen.queryByText("replacement scratch body")).toBeNull();
});

// Two same-named reports in different sessions are different documents. The
// document identity includes the concrete target, so opening the second must
// not match (and overwrite) the first pane's saved reference.
test("same-named reports in different artifact directories are different documents", () => {
  const sourcePaneId = workspaceStore.getState().openPane("session", { ref });
  const first = bindArtifactPath("/state/a/sessions/s1/artifacts/report.md", "/state/a/sessions/s1/artifacts");
  const second = bindArtifactPath("/state/b/sessions/s2/artifacts/report.md", "/state/b/sessions/s2/artifacts");
  if (!first || !second) throw new Error("expected artifact references");
  act(() => openDocBeside({ session: ref, sourcePaneId, reference: first }));
  const firstDocument = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!firstDocument) throw new Error("expected the first document");
  act(() => openDocBeside({ session: ref, sourcePaneId, reference: second }));
  // The first pane keeps the document it opened. Matching on session, name and
  // root alone would have reused that pane and overwritten its saved target.
  expect((firstDocument.params as DocParams).artifactTarget).toBe("/state/a/sessions/s1/artifacts/report.md");
  expect(documentPaneState(firstDocument)?.reference?.readTarget).toBe("/state/a/sessions/s1/artifacts/report.md");
  const targets = workspaceStore
    .getState()
    .panes.filter((candidate) => candidate.type === "doc")
    .map((document) => (document.params as DocParams).artifactTarget);
  expect(targets).toEqual(["/state/a/sessions/s1/artifacts/report.md", "/state/b/sessions/s2/artifacts/report.md"]);
});

// A completed snapshot may advertise no artifacts root at all, which is a
// supported answer for a session this hub serves none for. A restored artifacts
// pane must say the file is unavailable then, not wait on a skeleton for a read
// that will never run.
test("a restored artifacts document says unavailable when the snapshot advertises no root", async () => {
  client.on("thread/read", () => ({
    thread: thread(cwd),
  }));
  respond("should not be read");
  workspaceStore.getState().openPane("doc", {
    session: ref,
    path: "report.md",
    root: "artifacts",
    artifactTarget: "/state/a/sessions/s1/artifacts/report.md",
    kind: "file",
  });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  await waitFor(() => expect(screen.getByTestId("empty-state").getAttribute("data-reason")).toBe("unavailable"));
  expect(requests.map((url) => url.searchParams.get("path"))).not.toContain("/state/a/sessions/s1/artifacts/report.md");
});

// A cached shell or unconfirmed cached preview publishes before the
// authoritative read and carries no artifacts/scratch root yet. The pane must
// stay pending while that is true, not tell the user the report is gone.
test.each([
  [
    "cached shell",
    { cacheShell: true, statusType: "idle" },
    { root: "artifacts" as const, artifactTarget: "/state/a/sessions/s1/artifacts/report.md" },
  ],
  [
    "unconfirmed artifacts preview",
    { cacheShell: false, statusType: "" },
    { root: "artifacts" as const, artifactTarget: "/state/a/sessions/s1/artifacts/report.md" },
  ],
  [
    "unconfirmed scratch preview",
    { cacheShell: false, statusType: "" },
    { root: "scratch" as const, scratchTarget: "/state/a/sessions/s1/scratch/notes.md" },
  ],
])("a restored document stays pending while the thread is a %s", async (_label, mode, target) => {
  client.on("thread/read", () => new Promise(() => {}));
  await act(async () => {
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set(ref, {
        ...hydrateThreadForTest(cwd),
        status: { type: mode.statusType },
      }),
      ...(mode.cacheShell ? { cacheLifetimes: new Map(state.cacheLifetimes).set(ref, { shell: true }) } : {}),
    }));
  });
  respond("not read");
  workspaceStore.getState().openPane("doc", {
    session: ref,
    path: "report.md",
    ...target,
    kind: "file",
  });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  expect(screen.queryByTestId("empty-state")).toBeNull();
});

test("an unconfirmed preview with history.failed reports metadata unavailable without blocking later recovery", async () => {
  client.on("thread/read", () => new Promise(() => {}));
  const base = hydrateThreadForTest(cwd);
  await act(async () => {
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set(ref, {
        ...base,
        status: { type: "" },
        history: {
          ...(base.history ?? {
            bootGeneration: "1",
            epoch: 1,
            length: 0,
            appliedGeneration: 1,
            issuedGeneration: 1,
            deferredPages: [],
            turns: [],
          }),
          failed: "history corrupt",
        },
      }),
    }));
  });
  respond("not read");
  workspaceStore.getState().openPane("doc", {
    session: ref,
    path: "report.md",
    root: "artifacts",
    artifactTarget: "/state/a/sessions/s1/artifacts/report.md",
    kind: "file",
  });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  expect(screen.getByTestId("empty-state").getAttribute("data-reason")).toBe("unavailable");

  // A later confirming read clears history.failed and binds the document normally.
  respond("recovered content");
  await act(async () => {
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set(ref, {
        ...base,
        status: { type: "idle" },
        artifactsDir: "/state/a/sessions/s1/artifacts",
      }),
    }));
  });
  await screen.findByText("recovered content");
});

// hydrateThreadForTest builds the model a cached shell publishes: no
// artifacts root, and nothing authoritative behind it yet.
function hydrateThreadForTest(at: string): ThreadModel {
  const wire = thread(at);
  return {
    ref,
    threadId: wire.id,
    name: wire.name ?? "",
    status: wire.status,
    modelProvider: wire.modelProvider,
    model: wire.modelProvider,
    visionModel: "",
    askPending: false,
    awaitingAnswer: false,
    pendingEscalations: [],
    turns: [],
    queue: null,
    tasks: null,
    jobsUpdatedAt: null,
    jobsTreeRevision: null,
    lastFrameAt: 0,
    capabilities: wire.evener.capabilities,
    goal: null,
    humanNote: "",
    agentNote: "",
    sessionUrls: [],
    contextUsed: 0,
    contextWindow: 0,
    contextPressure: 0,
    contextAssumed: false,
    compactionThreshold: 0,
    usage: null,
    workMillis: 0,
    reasoningEffortLevels: [],
    supportsReasoning: false,
    cwd: at,
  } as ThreadModel;
}

// A composer upload lives outside every served root and carries its own
// absolute stage target. Restoring it must bind that target directly, even on
// a remote session whose snapshot advertises no scratch directory at all.
test("a restored attached document reads its staged target on a remote session without a scratch root", async () => {
  respond("staged upload bytes");
  workspaceStore.getState().openPane("doc", {
    session: ref,
    path: "upload.bin",
    root: "attached",
    attachedTarget: "/scratch/uploads/upload.bin",
    kind: "file",
  });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  expect(await screen.findByText("staged upload bytes")).toBeTruthy();
  expect(screen.queryByTestId("empty-state")).toBeNull();
  expect(requests.map((url) => url.searchParams.get("path"))).toEqual(["/scratch/uploads/upload.bin"]);
});

// A restored attached document whose upload target did not survive (an older
// persisted pane, a cleared scratch directory) has no bytes to ask for. It
// reports the file unavailable instead of waiting on a fetch forever.
test("a restored attached document with no target reports the file unavailable", async () => {
  workspaceStore.getState().openPane("doc", { session: ref, path: "gone.bin", root: "attached", kind: "file" });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected a document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  expect(await screen.findByTestId("empty-state")).toBeTruthy();
  expect(requests).toEqual([]);
});

function captureDownloadAnchors() {
  const anchors: HTMLAnchorElement[] = [];
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
    anchors.push(this);
  });
  return anchors;
}

function expectDownloadAnchor(anchor: HTMLAnchorElement, path: string, name: string) {
  const url = new URL(anchor.getAttribute("href") ?? "", "http://fixture");
  expect(url.pathname).toBe("/doc/file");
  expect(url.searchParams.get("format")).toBe("download");
  expect(url.searchParams.get("session")).toBe(ref);
  expect(url.searchParams.get("path")).toBe(path);
  expect(anchor.getAttribute("download")).toBe(name);
}

test.each<
  [string, string | Uint8Array, number, Record<string, string>, string, string, string, string, string, boolean]
>([
  [
    "a local binary file offers one whole-file download above its content",
    new Uint8Array(2048),
    200,
    { "Content-Type": "application/octet-stream" },
    "local:document",
    "out/blob.bin",
    "empty-state",
    "/work/a/out/blob.bin",
    "blob.bin",
    false,
  ],
  [
    "a local truncated file keeps one whole-file download above its preview",
    `partial head${" ".repeat(DOC_FILE_MAX_BYTES - 12)}`,
    200,
    {
      "X-Doc-Truncated": "true",
      "X-Doc-Total-Size": `${2 * 1024 * 1024}`,
    },
    "local:document",
    "logs/huge.log",
    "doc-truncated-notice",
    "/work/a/logs/huge.log",
    "huge.log",
    false,
  ],
  [
    "a host-qualified binary preview downloads through its owning host",
    new Uint8Array(2048),
    200,
    { "Content-Type": "application/octet-stream" },
    remoteRef,
    "out/blob.bin",
    "empty-state",
    "/work/a/out/blob.bin",
    "blob.bin",
    true,
  ],
])(
  "%s",
  async (_name, body, status, headers, sessionRef, file, expectedTestId, expectedPath, expectedName, describedBy) => {
    ref = sessionRef;
    respond(body, status, headers);
    renderDoc(file);
    expect(await screen.findByTestId(expectedTestId)).toBeTruthy();
    const buttons = screen.getAllByRole("button", { name: "Download" });
    expect(buttons).toHaveLength(1);
    expect(buttons[0]?.hasAttribute("aria-describedby")).toBe(describedBy);
    const anchors = captureDownloadAnchors();

    fireEvent.click(buttons[0] as HTMLElement);

    expect(anchors).toHaveLength(1);
    expectDownloadAnchor(anchors[0] as HTMLAnchorElement, expectedPath, expectedName);
  },
);

// A remote session's Download depends on the owning host serving whole files.
// The visible caption is the button's own description, so a touch user reads
// the same guidance a pointer user would get from hover.
test("a remote download's visible help describes its owning-host requirement without another read", async () => {
  const source = "# Heading\n\nbody";
  respond(source);
  const { container } = renderDoc("docs/README.md");
  await screen.findByRole("heading", { name: "Heading" });
  const reads = requests.length;

  const button = screen.getByRole("button", { name: "Download" });
  const help = document.getElementById(button.getAttribute("aria-describedby") ?? "");
  expect(help).not.toBeNull();
  expect(help?.textContent?.trim()).not.toBe("");
  expect(help?.hasAttribute("aria-hidden")).toBe(false);
  expect(screen.getByTestId("doc-actions").contains(help)).toBe(true);

  await userEvent.click(screen.getByRole("radio", { name: "Raw" }));
  expect(container.querySelector("pre")?.textContent).toBe(source);
  const anchors = captureDownloadAnchors();
  fireEvent.click(screen.getByRole("button", { name: "Download" }));

  expectDownloadAnchor(anchors[0] as HTMLAnchorElement, "/work/a/docs/README.md", "README.md");
  expect(requests).toHaveLength(reads);
});

test("markdown keeps one whole-file download above the content in both modes", async () => {
  ref = "local:document";
  respond("# Heading\n\nbody");
  renderDoc("docs/README.md");
  await screen.findByRole("heading", { name: "Heading" });
  const anchors = captureDownloadAnchors();

  fireEvent.click(screen.getByRole("button", { name: "Download" }));
  await userEvent.click(screen.getByRole("radio", { name: "Raw" }));
  expect(screen.getAllByRole("button", { name: "Download" })).toHaveLength(1);
  fireEvent.click(screen.getByRole("button", { name: "Download" }));

  expect(anchors).toHaveLength(2);
  for (const anchor of anchors) expectDownloadAnchor(anchor, "/work/a/docs/README.md", "README.md");
});

test("a local image's action area downloads its original whole-file bytes", async () => {
  ref = "local:document";
  renderDoc("out/pic.png", "image");
  await loadImage();
  expect(screen.getAllByRole("button", { name: "Download" })).toHaveLength(1);
  const anchors = captureDownloadAnchors();

  fireEvent.click(screen.getByRole("button", { name: "Download" }));

  expect(anchors).toHaveLength(1);
  expectDownloadAnchor(anchors[0] as HTMLAnchorElement, "/work/a/out/pic.png", "pic.png");
});

// A composer upload's staged target is outside every served root, so a failed
// image preview falls back to that exact target: the download offered is the
// original staged file, not the upload's display name in the working directory.
test("an attached image that cannot preview still offers its staged original download", async () => {
  respond(new Uint8Array(2048), 200, { "Content-Type": "application/octet-stream" });
  const sourcePaneId = workspaceStore.getState().openPane("session", { ref });
  const reference = bindAttachedFilePath("/scratch/uploads/broken.png", "broken.png");
  if (!reference) throw new Error("expected an attached reference");
  openDocBeside({ session: ref, sourcePaneId, reference });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected real document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  await waitFor(() => expect(images).toHaveLength(1));
  await act(async () => fireEvent.error(images[0] as HTMLImageElement));
  expect(await screen.findByRole("button", { name: "Download" })).toBeTruthy();
  expect(requests.map((url) => url.searchParams.get("path"))).toEqual(["/scratch/uploads/broken.png"]);
  const anchors = captureDownloadAnchors();

  fireEvent.click(screen.getByRole("button", { name: "Download" }));

  expectDownloadAnchor(anchors[0] as HTMLAnchorElement, "/scratch/uploads/broken.png", "broken.png");
});

// Two uploads can share a display name while the hub stages each under its own
// name. The pane shows report.csv, so the download it offers is named
// report.csv too, even though the bytes come from the staged target.
test("an attached upload downloads its staged bytes under its display name", async () => {
  respond("gamma,3\n");
  const sourcePaneId = workspaceStore.getState().openPane("session", { ref });
  const reference = bindAttachedFilePath("/state/scratch/uploads/report-cfb8a6b9.csv", "report.csv");
  if (!reference) throw new Error("expected an attached reference");
  openDocBeside({ session: ref, sourcePaneId, reference });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected real document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  const anchors = captureDownloadAnchors();

  fireEvent.click(await screen.findByRole("button", { name: "Download" }));

  expectDownloadAnchor(anchors[0] as HTMLAnchorElement, "/state/scratch/uploads/report-cfb8a6b9.csv", "report.csv");
  const url = new URL(anchors[0]?.getAttribute("href") ?? "", "http://fixture");
  expect(url.searchParams.get("name")).toBe("report.csv");
});

test("an attached upload whose read differs from its projected hash surfaces the mismatch", async () => {
  const actualSha = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08";
  respond("changed", 200, { ETag: `"${actualSha}"` });
  const sourcePaneId = workspaceStore.getState().openPane("session", { ref });
  const reference = bindAttachedFilePath("/state/scratch/uploads/report.csv", "report.csv", {
    expectedSha: "0".repeat(64),
  });
  if (!reference) throw new Error("expected an attached reference");
  openDocBeside({ session: ref, sourcePaneId, reference });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected real document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );

  const notice = await screen.findByTestId("doc-integrity-notice");
  expect(notice.textContent).toContain("content hash");
});

test("a verified attachment download without crypto.subtle saves the exact bytes after matching its hash", async () => {
  vi.stubGlobal("crypto", {});
  const sha = "7b13421e5997dd03f43e4cfbbb79dd42eddbe73112928f65cac1f64eca1f96f4";
  const body = "downloaded bytes";
  answer = (request, response) => {
    const url = new URL(request.url ?? "", "http://fixture");
    response.setHeader("Content-Type", "text/plain");
    if (url.searchParams.get("format") === "download") {
      response.end(body);
      return;
    }
    response.setHeader("ETag", `"${sha}"`);
    response.end(body);
  };
  const sourcePaneId = workspaceStore.getState().openPane("session", { ref });
  const reference = bindAttachedFilePath("/state/scratch/uploads/report.csv", "report.csv", { expectedSha: sha });
  if (!reference) throw new Error("expected an attached reference");
  openDocBeside({ session: ref, sourcePaneId, reference });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected real document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  const button = await screen.findByRole("button", { name: "Download" });
  let saved: Blob | undefined;
  const create = vi.spyOn(URL, "createObjectURL").mockImplementation((value) => {
    saved = value as Blob;
    return "blob:verified-download";
  });
  const revoke = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);
  const anchors = captureDownloadAnchors();

  fireEvent.click(button);

  await waitFor(() => expect(anchors).toHaveLength(1));
  expect(anchors[0]?.getAttribute("href")).toBe("blob:verified-download");
  expect(anchors[0]?.getAttribute("download")).toBe("report.csv");
  expect(create).toHaveBeenCalledTimes(1);
  expect(saved).toBeDefined();
  expect(await saved?.text()).toBe(body);
  expect(revoke).toHaveBeenCalledWith("blob:verified-download");
  expect(requests.filter((url) => url.searchParams.get("format") === "download")).toHaveLength(1);
});

test("a verified attachment download without crypto.subtle rejects a mismatched body without saving", async () => {
  vi.stubGlobal("crypto", {});
  const sha = "7b13421e5997dd03f43e4cfbbb79dd42eddbe73112928f65cac1f64eca1f96f4";
  answer = (request, response) => {
    const url = new URL(request.url ?? "", "http://fixture");
    response.setHeader("Content-Type", "text/plain");
    if (url.searchParams.get("format") === "download") {
      response.end("changed bytes");
      return;
    }
    response.setHeader("ETag", `"${sha}"`);
    response.end("downloaded bytes");
  };
  const sourcePaneId = workspaceStore.getState().openPane("session", { ref });
  const reference = bindAttachedFilePath("/state/scratch/uploads/report.csv", "report.csv", { expectedSha: sha });
  if (!reference) throw new Error("expected an attached reference");
  openDocBeside({ session: ref, sourcePaneId, reference });
  const pane = workspaceStore.getState().panes.find((candidate) => candidate.type === "doc");
  if (!pane) throw new Error("expected real document pane");
  render(
    <PaneVisibilityContext value={true}>
      <DocPane params={pane.params as DocParams} paneId={pane.id} focused={false} />
    </PaneVisibilityContext>,
  );
  const button = await screen.findByRole("button", { name: "Download" });
  const create = vi.spyOn(URL, "createObjectURL");
  const anchors = captureDownloadAnchors();

  fireEvent.click(button);

  const notice = await screen.findByTestId("doc-download-error");
  expect(notice.textContent).toContain("content hash");
  expect(anchors).toHaveLength(0);
  expect(create).not.toHaveBeenCalled();
});
