import { bindAttachedFilePath, bindFilePath } from "@evener/appwire-client/docContent";
import { beforeEach, expect, test } from "vitest";
import { captureAttentionPlacement, presentAttentionTarget } from "../../shell/attentionPlacement";
import "../session";
import {
  documentPaneState,
  type OpenPaneRecord,
  recordDocumentPaneState,
  resetWorkspaceStoreForTests,
  workspaceStore,
} from "../../shell/workspace";
import { openDocBeside, openSnapshotBeside, type SnapshotParams } from "./openDoc";

beforeEach(() => {
  resetWorkspaceStoreForTests();
});

test("openDocBeside opens a real bound file pane owned by its source", () => {
  const sourceId = workspaceStore.getState().openPane("transcript", { ref: "sess_1" });
  const source = workspaceStore.getState().panes.find((pane) => pane.id === sourceId);
  const reference = bindFilePath("src/x.ts", "/work");
  if (!source || !reference) throw new Error("fixture did not create a source and bound file");

  openDocBeside({ session: "sess_1", reference, sourcePaneId: sourceId });

  const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  expect(document?.params).toEqual({ session: "sess_1", path: "src/x.ts", kind: "file" });
  if (!document) throw new Error("document did not open");
  expect(documentPaneState(document)).toEqual({ reference, origin: source, reopen: 0 });
});

test("openDocBeside opens a real bound image pane with image dedup params", () => {
  const sourceId = workspaceStore.getState().openPane("transcript", { ref: "sess_2" });
  const source = workspaceStore.getState().panes.find((pane) => pane.id === sourceId);
  const reference = bindFilePath("out/pic.png", "/work");
  if (!source || !reference) throw new Error("fixture did not create a source and bound image");

  openDocBeside({ session: "sess_2", reference, sourcePaneId: sourceId });

  const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  expect(document?.params).toEqual({ session: "sess_2", path: "out/pic.png", kind: "image" });
  if (!document) throw new Error("image document did not open");
  expect(documentPaneState(document)).toEqual({ reference, origin: source, reopen: 0 });
});

test.each<{
  name: string;
  type: OpenPaneRecord["type"];
  params: unknown;
  owns: boolean;
}>([
  { name: "matching session", type: "session", params: { ref: "sess_1" }, owns: true },
  { name: "different session", type: "session", params: { ref: "sess_2" }, owns: false },
  { name: "matching transcript", type: "transcript", params: { ref: "sess_1", parentRef: "sess_2" }, owns: true },
  { name: "matching job owner", type: "transcript", params: { ref: "job:run", parentRef: "sess_1" }, owns: true },
  { name: "different job owner", type: "transcript", params: { ref: "job:run", parentRef: "sess_2" }, owns: false },
  { name: "missing job owner", type: "transcript", params: { ref: "job:run" }, owns: false },
  { name: "non-string subject", type: "transcript", params: { ref: 1, parentRef: "sess_1" }, owns: false },
  { name: "missing subject", type: "transcript", params: {}, owns: false },
  { name: "job prefix on a session", type: "session", params: { ref: "job:run", parentRef: "sess_1" }, owns: false },
  { name: "unsupported source type", type: "settings", params: { ref: "sess_1" }, owns: false },
])("openDocBeside keeps the source ownership rule for $name", ({ type, params, owns }) => {
  const source: OpenPaneRecord = { id: "source", type, params, slot: "main" };
  workspaceStore.setState({ panes: [source], focusedPaneId: source.id });
  const reference = bindFilePath("src/owner.ts", "/work");
  if (!reference) throw new Error("fixture did not bind its file");

  openDocBeside({ session: "sess_1", reference, sourcePaneId: source.id });

  const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  if (!document) throw new Error("document did not open");
  expect(documentPaneState(document)).toEqual({ reference, origin: owns ? source : undefined, reopen: 0 });
});

test.each(["session", "transcript"] as const)("openDocBeside retains the invalid %s params error", (type) => {
  const source: OpenPaneRecord = { id: "source", type, params: null, slot: "main" };
  workspaceStore.setState({ panes: [source], focusedPaneId: source.id });
  const reference = bindFilePath("src/owner.ts", "/work");
  if (!reference) throw new Error("fixture did not bind its file");

  expect(() => openDocBeside({ session: "sess_1", reference, sourcePaneId: source.id })).toThrow(TypeError);
  expect(workspaceStore.getState().panes).toEqual([source]);
});

test("openDocBeside chooses presented source and document duplicates", () => {
  const parkedSourceId = workspaceStore.getState().openPane("session", { ref: "sess_1" });
  const sourceEntry = captureAttentionPlacement();
  if (!sourceEntry) throw new Error("missing source placement");
  presentAttentionTarget("sess_away");
  const presentedSourceId = workspaceStore.getState().openPane("session", { ref: "sess_1" });
  const parkedDocId = workspaceStore.getState().openPane("doc", { session: "sess_1", path: "src/x.ts", kind: "file" });
  const parkedDoc = workspaceStore.getState().panes.find((pane) => pane.id === parkedDocId);
  const reference = bindFilePath("src/x.ts", "/work");
  if (!parkedDoc || !reference) throw new Error("missing document fixture");
  recordDocumentPaneState(parkedDoc, { reference, origin: sourceEntry.pane, reopen: 7 });
  const docEntry = captureAttentionPlacement();
  if (!docEntry) throw new Error("missing document placement");
  presentAttentionTarget("sess_elsewhere");
  const presentedDocId = workspaceStore.getState().openPane("doc", {
    session: "sess_1",
    path: "src/x.ts",
    kind: "file",
  });

  openDocBeside({ session: "sess_1", reference, sourcePaneId: parkedSourceId });

  const state = workspaceStore.getState();
  const presentedDoc = state.panes.find((pane) => pane.id === presentedDocId);
  expect(state.focusedPaneId).toBe(presentedDocId);
  if (!presentedDoc) throw new Error("missing presented duplicate document");
  expect(documentPaneState(presentedDoc)).toEqual({
    reference,
    origin: state.panes.find((pane) => pane.id === presentedSourceId),
    reopen: 0,
  });
  expect(documentPaneState(parkedDoc)).toEqual({ reference, origin: sourceEntry.pane, reopen: 7 });
  expect(state.panes.find((pane) => pane.id === docEntry.pane.id)).toBe(docEntry.pane);
});

test("openDocBeside opens a fresh presented document when only parked matches exist", () => {
  const sourceId = workspaceStore.getState().openPane("session", { ref: "sess_1" });
  const sourceEntry = captureAttentionPlacement();
  if (!sourceEntry) throw new Error("missing source placement");
  presentAttentionTarget("sess_away");
  const parkedDocId = workspaceStore.getState().openPane("doc", { session: "sess_1", path: "src/x.ts", kind: "file" });
  const parkedDoc = workspaceStore.getState().panes.find((pane) => pane.id === parkedDocId);
  const reference = bindFilePath("src/x.ts", "/work");
  if (!parkedDoc || !reference) throw new Error("missing parked document fixture");
  recordDocumentPaneState(parkedDoc, { reference, origin: sourceEntry.pane, reopen: 4 });
  const docEntry = captureAttentionPlacement();
  if (!docEntry) throw new Error("missing document placement");
  presentAttentionTarget("sess_elsewhere");

  openDocBeside({ session: "sess_1", reference, sourcePaneId: sourceId });

  const state = workspaceStore.getState();
  const opened = state.panes.find((pane) => pane.type === "doc" && pane.slot !== "parked");
  if (!opened) throw new Error("missing fresh presented document");
  expect(opened.id).not.toBe(parkedDocId);
  expect(opened.params).toEqual({ session: "sess_1", path: "src/x.ts", kind: "file" });
  expect(documentPaneState(opened)).toEqual({ reference, origin: undefined, reopen: 0 });
  expect(documentPaneState(parkedDoc)).toEqual({ reference, origin: sourceEntry.pane, reopen: 4 });
  expect(state.panes).toContain(docEntry.pane);
});

// A composer upload is staged outside every served root: its reference carries
// an absolute target and no working directory. Opening it must validate the
// attached target directly rather than bind a path against a cwd it has none.
test("openDocBeside opens an attached upload outside the working directory and records its concrete target", () => {
  const source: OpenPaneRecord = { id: "source", type: "session", params: { ref: "remote:sess_1" }, slot: "main" };
  workspaceStore.setState({ panes: [source], focusedPaneId: source.id });
  const reference = bindAttachedFilePath("/scratch/uploads/big.png", "big.png", { forceFile: true });
  if (!reference) throw new Error("fixture did not bind its upload");
  expect(reference.cwd).toBe("");

  openDocBeside({ session: "remote:sess_1", reference, sourcePaneId: source.id });

  const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  expect(document?.params).toEqual({
    session: "remote:sess_1",
    path: "big.png",
    root: "attached",
    attachedTarget: "/scratch/uploads/big.png",
    forceFile: true,
    kind: "file",
  });
  if (!document) throw new Error("attached document did not open");
  expect(documentPaneState(document)).toEqual({ reference, origin: source, reopen: 0 });
});

test("openDocBeside keeps an attached image on the image route below the inline limit", () => {
  const source: OpenPaneRecord = { id: "source", type: "session", params: { ref: "remote:sess_2" }, slot: "main" };
  workspaceStore.setState({ panes: [source], focusedPaneId: source.id });
  const reference = bindAttachedFilePath("/scratch/uploads/pic.png", "pic.png");
  if (!reference) throw new Error("fixture did not bind its upload");

  openDocBeside({ session: "remote:sess_2", reference, sourcePaneId: source.id });

  const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  if (!document) throw new Error("attached image document did not open");
  expect(document.params).toEqual({
    session: "remote:sess_2",
    path: "pic.png",
    root: "attached",
    attachedTarget: "/scratch/uploads/pic.png",
    kind: "image",
  });
  expect((document.params as { forceFile?: boolean }).forceFile).toBeUndefined();
});

// Two reads of the same staged name at the same target are the same document;
// asking for the file representation instead of the image preview is a
// different document, or the first pane's saved binding would be overwritten.
test("openDocBeside deduplicates attached panes by target and file-forcing", () => {
  const source: OpenPaneRecord = { id: "source", type: "session", params: { ref: "remote:sess_3" }, slot: "main" };
  workspaceStore.setState({ panes: [source], focusedPaneId: source.id });
  const fileForced = bindAttachedFilePath("/scratch/uploads/notes.txt", "notes.txt", { forceFile: true });
  const plain = bindAttachedFilePath("/scratch/uploads/notes.txt", "notes.txt");
  if (!fileForced || !plain) throw new Error("fixture did not bind its upload");

  openDocBeside({ session: "remote:sess_3", reference: fileForced, sourcePaneId: source.id });
  openDocBeside({ session: "remote:sess_3", reference: fileForced, sourcePaneId: source.id });
  expect(workspaceStore.getState().panes.filter((pane) => pane.type === "doc")).toHaveLength(1);

  openDocBeside({ session: "remote:sess_3", reference: plain, sourcePaneId: source.id });
  const documents = workspaceStore.getState().panes.filter((pane) => pane.type === "doc");
  expect(documents).toHaveLength(2);
  expect(documents.map((pane) => (pane.params as { forceFile?: boolean }).forceFile)).toEqual([true, undefined]);
});

test("openDocBeside keeps two attached uploads of the same name at different targets apart", () => {
  const source: OpenPaneRecord = { id: "source", type: "session", params: { ref: "remote:sess_4" }, slot: "main" };
  workspaceStore.setState({ panes: [source], focusedPaneId: source.id });
  const first = bindAttachedFilePath("/scratch/uploads/one/notes.txt", "notes.txt");
  const second = bindAttachedFilePath("/scratch/uploads/two/notes.txt", "notes.txt");
  if (!first || !second) throw new Error("fixture did not bind its uploads");

  openDocBeside({ session: "remote:sess_4", reference: first, sourcePaneId: source.id });
  openDocBeside({ session: "remote:sess_4", reference: second, sourcePaneId: source.id });

  const documents = workspaceStore.getState().panes.filter((pane) => pane.type === "doc");
  expect(documents).toHaveLength(2);
  expect(documents.map((pane) => (pane.params as { attachedTarget?: string }).attachedTarget)).toEqual([
    "/scratch/uploads/one/notes.txt",
    "/scratch/uploads/two/notes.txt",
  ]);
});

const snapshot = (overrides: Partial<SnapshotParams> = {}): SnapshotParams => ({
  kind: "snapshot",
  session: "remote:sess_s",
  owner: "remote:sess_s",
  displayID: "a".repeat(64),
  path: "report.html",
  ...overrides,
});

test("openSnapshotBeside opens one real snapshot tab owned by its source", () => {
  const sourceId = workspaceStore.getState().openPane("transcript", { ref: "remote:sess_s" });
  const source = workspaceStore.getState().panes.find((pane) => pane.id === sourceId);
  if (!source) throw new Error("fixture did not create a source");

  openSnapshotBeside(snapshot(), sourceId);
  openSnapshotBeside(snapshot(), sourceId);

  const docs = workspaceStore.getState().panes.filter((pane) => pane.type === "doc");
  expect(docs).toHaveLength(1);
  expect(docs[0]?.params).toEqual({
    kind: "snapshot",
    session: "remote:sess_s",
    owner: "remote:sess_s",
    displayID: "a".repeat(64),
    path: "report.html",
  });
  expect(documentPaneState(docs[0]!)?.origin).toBe(source);
  expect(documentPaneState(docs[0]!)?.reference).toBeUndefined();
  expect(docs[0]?.id).toBe(workspaceStore.getState().focusedPaneId);
});

test("openSnapshotBeside keeps distinct owners and displays apart", () => {
  const sourceId = workspaceStore.getState().openPane("transcript", { ref: "remote:sess_s" });
  openSnapshotBeside(snapshot(), sourceId);
  openSnapshotBeside(snapshot({ displayID: "b".repeat(64) }), sourceId);
  openSnapshotBeside(snapshot({ owner: "remote:next" }), sourceId);

  const docs = workspaceStore.getState().panes.filter((pane) => pane.type === "doc");
  expect(docs).toHaveLength(3);
  expect(docs.map((pane) => (pane.params as SnapshotParams).displayID)).toEqual([
    "a".repeat(64),
    "b".repeat(64),
    "a".repeat(64),
  ]);
});

test("openSnapshotBeside keeps the exact source pane for Back beside a competing same-session pane", () => {
  const competitorId = workspaceStore.getState().openPane("session", { ref: "remote:sess_s" });
  const sourceId = workspaceStore.getState().openPane("transcript", { ref: "remote:sess_s" });
  const source = workspaceStore.getState().panes.find((pane) => pane.id === sourceId);
  const competitor = workspaceStore.getState().panes.find((pane) => pane.id === competitorId);
  if (!source || !competitor) throw new Error("fixture did not create both same-session panes");

  openSnapshotBeside(snapshot(), sourceId);
  openSnapshotBeside(snapshot(), sourceId);

  const docs = workspaceStore.getState().panes.filter((pane) => pane.type === "doc");
  expect(docs).toHaveLength(1);
  expect(documentPaneState(docs[0]!)?.origin).toBe(source);
  expect(documentPaneState(docs[0]!)?.origin).not.toBe(competitor);
  expect(documentPaneState(docs[0]!)?.reopen).toBe(1);
});

test("openSnapshotBeside keeps two owners of one session apart without a file binding", () => {
  const sourceId = workspaceStore.getState().openPane("transcript", { ref: "remote:sess_s" });
  openSnapshotBeside(snapshot({ owner: "remote:old" }), sourceId);
  openSnapshotBeside(snapshot({ owner: "remote:new" }), sourceId);

  const docs = workspaceStore.getState().panes.filter((pane) => pane.type === "doc");
  expect(docs).toHaveLength(2);
  expect(docs.map((pane) => documentPaneState(pane!)?.reference)).toEqual([undefined, undefined]);
});

// A restored tab still names the document by the path it was opened with,
// while a cached outline that dropped its tool payload only knows the display
// ID, so its header falls back to a short ID. Both are the same published
// snapshot: reopening it must refocus the restored tab, not start a second copy.
test("openSnapshotBeside refocuses a restored snapshot tab whose label changed", () => {
  const sourceId = workspaceStore.getState().openPane("transcript", { ref: "remote:sess_s" });
  const source = workspaceStore.getState().panes.find((pane) => pane.id === sourceId);
  if (!source) throw new Error("fixture did not create a source");
  // Only a descriptor over the 2 KiB outline limit loses its path, and that
  // takes a deep path whose segments are each valid.
  const segments = Array.from({ length: 240 }, (_, index) => `release-${index}`);
  const deepPath = ["reports", ...segments, "counter.html"].join("/");
  const restoredId = workspaceStore.getState().openPane("doc", snapshot({ path: deepPath }));
  workspaceStore.getState().focusPane(sourceId);
  expect(workspaceStore.getState().focusedPaneId).toBe(sourceId);

  openSnapshotBeside(snapshot({ path: "a".repeat(12) }), sourceId);

  const docs = workspaceStore.getState().panes.filter((pane) => pane.type === "doc");
  expect(docs.map((pane) => pane.id)).toEqual([restoredId]);
  expect(workspaceStore.getState().focusedPaneId).toBe(restoredId);
  expect(documentPaneState(docs[0]!)?.origin).toBe(source);
});
