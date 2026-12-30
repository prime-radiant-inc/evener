import { formatBytes, type ItemFile, MAX_IMAGE_BYTES } from "@evener/appwire-client";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test } from "vitest";
import {
  documentPaneState,
  type OpenPaneRecord,
  resetWorkspaceStoreForTests,
  workspaceStore,
} from "../../../../shell/workspace";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { FileAttachmentList } from "./FileAttachmentList";

const session = "local:sess_1";

beforeEach(() => {
  resetWorkspaceStoreForTests();
  const source: OpenPaneRecord = { id: "source", type: "session", params: { ref: session }, slot: "main" };
  workspaceStore.setState({ panes: [source], focusedPaneId: source.id });
});

afterEach(() => {
  cleanup();
  resetWorkspaceStoreForTests();
});

function renderFiles(files: ItemFile[] | undefined, options: { inherited?: boolean } = {}) {
  return render(
    <TranscriptRenderProvider sessionRef={session} sourcePaneId="source">
      <FileAttachmentList files={files} sessionRef={session} inherited={options.inherited} />
    </TranscriptRenderProvider>,
  );
}

function documentForPath(path: string) {
  return workspaceStore
    .getState()
    .panes.filter((pane) => pane.type === "doc")
    .find((pane) => (pane.params as { attachedTarget?: string }).attachedTarget === path);
}

test("a staged file renders a control naming the file and its formatted size", () => {
  const file: ItemFile = { name: "report.pdf", size: 2048, path: "/scratch/uploads/report.pdf" };
  renderFiles([file]);
  const control = screen.getByTestId("file-attachment-button");
  expect(control.textContent).toContain(file.name);
  expect(control.textContent).toContain(formatBytes(file.size));
  expect(control.closest("[data-file-attachment-list]")).not.toBeNull();
});

test("clicking a staged file opens its attached target and keeps image sizing below the inline limit", async () => {
  const user = userEvent.setup();
  const file: ItemFile = { name: "pic.png", size: 2 * 1024 * 1024, path: "/scratch/uploads/pic.png" };
  renderFiles([file]);

  await user.click(screen.getByTestId("file-attachment-button"));

  const document = documentForPath(file.path as string);
  if (!document) throw new Error("clicking the file did not open a document");
  expect(document.params).toEqual({
    session,
    path: file.name,
    root: "attached",
    attachedTarget: file.path,
    kind: "image",
  });
  expect(documentPaneState(document)?.reference).toMatchObject({
    path: file.name,
    cwd: "",
    readTarget: file.path,
    root: "attached",
  });
  expect(documentPaneState(document)?.reference?.forceFile).toBeUndefined();
});

test("clicking a pending file with a projected hash threads it into the document reference", async () => {
  const user = userEvent.setup();
  const sha = "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b7470";
  const file: ItemFile = { name: "notes.txt", size: 5, path: "/scratch/uploads/notes.txt", sha };
  renderFiles([file]);

  await user.click(screen.getByTestId("file-attachment-button"));

  const document = documentForPath(file.path as string);
  if (!document) throw new Error("clicking the file did not open a document");
  expect(document.params).toMatchObject({ expectedSha: sha });
  expect(documentPaneState(document)?.reference).toMatchObject({ expectedSha: sha });
});

test("a staged image over the inline limit opens as a file so the pane reads its bytes", async () => {
  const user = userEvent.setup();
  const file: ItemFile = {
    name: "huge.png",
    size: MAX_IMAGE_BYTES + 1,
    path: "/scratch/uploads/huge.png",
  };
  renderFiles([file]);

  await user.click(screen.getByTestId("file-attachment-button"));

  const document = documentForPath(file.path as string);
  if (!document) throw new Error("clicking the file did not open a document");
  expect(document.params).toEqual({
    session,
    path: file.name,
    root: "attached",
    attachedTarget: file.path,
    forceFile: true,
    kind: "file",
  });
  expect(documentPaneState(document)?.reference?.forceFile).toBe(true);
});

test("an inherited row's staged file renders a non-opening marker, in place of a control that would read the ancestor's scratch", async () => {
  const user = userEvent.setup();
  const file: ItemFile = { name: "report.pdf", size: 2048, path: "/scratch/parent/uploads/report.pdf" };
  renderFiles([file], { inherited: true });

  const marker = screen.getByTestId("file-attachment-chip");
  expect(marker.dataset.kind).toBe("inherited");
  expect(marker.textContent).toContain(file.name);
  expect(screen.queryByTestId("file-attachment-button")).toBeNull();

  await user.click(marker);
  expect(workspaceStore.getState().panes.filter((pane) => pane.type === "doc")).toHaveLength(0);
});

test("a pathless pending file renders a non-interactive marker with its name and size", () => {
  const file: ItemFile = { name: "waiting.pdf", size: 512 };
  renderFiles([file]);

  const marker = screen.getByTestId("file-attachment-chip");
  expect(marker.dataset.kind).toBeUndefined();
  expect(marker.textContent).toContain(file.name);
  expect(marker.textContent).toContain(formatBytes(512));
  expect(screen.queryByTestId("file-attachment-button")).toBeNull();
  expect(screen.queryByRole("button")).toBeNull();
});

test("a pathless pending file whose size is unknown states no size", () => {
  const file: ItemFile = { name: "waiting.pdf", size: 0 };
  renderFiles([file]);

  const marker = screen.getByTestId("file-attachment-chip");
  expect(marker.textContent).toContain(file.name);
  expect(marker.textContent).not.toContain(formatBytes(0));
});

test("renders nothing when the item carries no files", () => {
  const { container } = renderFiles(undefined);
  expect(container.firstElementChild).toBeNull();
});
