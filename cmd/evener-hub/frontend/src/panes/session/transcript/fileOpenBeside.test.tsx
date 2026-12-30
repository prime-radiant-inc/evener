import type { ThreadModel } from "@evener/appwire-client";
import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, expect, test } from "vitest";
import { documentPaneState, resetWorkspaceStoreForTests, workspaceStore } from "../../../shell/workspace";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { TranscriptRenderProvider } from "../../../transcriptDisplay/renderContext";
import { installMobileViewport } from "../testing/mobileViewport";
import { FileOpenBesideButton, fileBesideReference } from "./fileOpenBeside";
import "../../doc";

// --- fileBesideReference: binds the file to the served root that contains
// it, or undefined when anything the affordance needs is missing (no path, no
// cwd, or a path outside every root). ------------------------------------

test("fileBesideReference binds an in-cwd path to the working directory", () => {
  expect(fileBesideReference("/home/proj/src/a.ts", "/home/proj")).toEqual({
    path: "src/a.ts",
    cwd: "/home/proj",
    readTarget: "/home/proj/src/a.ts",
    provenance: "absolute",
  });
});

test("fileBesideReference is undefined when the path or cwd is missing, or no served root contains it", () => {
  const served = { artifactsDir: "/state/p/sessions/s1/artifacts", scratchDir: "/tmp/evener-1000/scratch/s1/s1" };
  expect(fileBesideReference(undefined, "/home/proj")).toBeUndefined();
  expect(fileBesideReference("/home/proj/a.ts", undefined)).toBeUndefined();
  expect(fileBesideReference("/home/proj/a.ts", "")).toBeUndefined();
  expect(fileBesideReference("/etc/passwd", "/home/proj")).toBeUndefined();
  expect(fileBesideReference("/etc/passwd", "/home/proj", served)).toBeUndefined();
});

test("fileBesideReference binds a retained artifacts or scratch path and keeps its root and target", () => {
  const artifactsDir = "/state/p/sessions/s1/artifacts";
  const scratchDir = "/tmp/evener-1000/scratch/s1/s1";
  const served = { artifactsDir, scratchDir };

  expect(fileBesideReference(`${artifactsDir}/reports/audit.md`, "/home/proj", served)).toEqual({
    path: "reports/audit.md",
    cwd: artifactsDir,
    readTarget: `${artifactsDir}/reports/audit.md`,
    provenance: "absolute",
    root: "artifacts",
  });
  expect(fileBesideReference(`${scratchDir}/shot.png`, "/home/proj", served)).toEqual({
    path: "shot.png",
    cwd: scratchDir,
    readTarget: `${scratchDir}/shot.png`,
    provenance: "absolute",
    root: "scratch",
  });
});

// --- FileOpenBesideButton: routes a supplied reference through openDocBeside
// under the owning source pane; renders nothing without that owner. --------

function seedThreadCwd(ref: string, cwd: string, served: { artifactsDir?: string; scratchDir?: string } = {}): void {
  const model = { ref, cwd, ...served, turns: [] } as unknown as ThreadModel;
  threadsStore.setState({ threads: new Map([[ref, model]]) });
}

beforeEach(() => {
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
});

test("renders an accessible Open beside button that opens a bound doc owned by the actual source pane", () => {
  seedThreadCwd("ref_a", "/home/proj");
  const sourcePaneId = workspaceStore.getState().openPane("transcript", { ref: "ref_a" });
  const model = threadsStore.getState().threads.get("ref_a");
  const reference = fileBesideReference("/home/proj/src/a.ts", "/home/proj");
  if (reference === undefined) throw new Error("test path did not bind");
  render(
    <TranscriptRenderProvider thread={model} sourcePaneId={sourcePaneId}>
      <FileOpenBesideButton reference={reference} sessionRef="ref_a" />
    </TranscriptRenderProvider>,
  );
  const button = screen.getByRole("button", { name: "Open beside: src/a.ts" });
  fireEvent.click(button);
  const source = workspaceStore.getState().panes.find((pane) => pane.id === sourcePaneId);
  const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  if (!source || !document) throw new Error("actual opening action did not create source and document panes");
  expect(document.params).toEqual({ session: "ref_a", path: "src/a.ts", kind: "file" });
  expect(documentPaneState(document)?.origin).toBe(source);
  expect(documentPaneState(document)?.reference).toEqual({
    path: "src/a.ts",
    cwd: "/home/proj",
    readTarget: "/home/proj/src/a.ts",
    provenance: "absolute",
  });
});

test("a phone opens the document without promising a side-by-side layout", () => {
  const restore = installMobileViewport();
  try {
    const reference = fileBesideReference("/home/proj/src/a.ts", "/home/proj");
    if (!reference) throw new Error("test path did not bind");
    const view = render(<FileOpenBesideButton reference={reference} sessionRef="ref_a" sourcePaneId="source" />);
    expect(screen.getByRole("button", { name: "Open file: src/a.ts" })).toBeTruthy();
    view.unmount();
  } finally {
    restore();
  }
});

test("Open beside is icon-only: no visible text label, but keeps its accessible name and a title tooltip", () => {
  seedThreadCwd("ref_a", "/home/proj");
  const sourcePaneId = workspaceStore.getState().openPane("transcript", { ref: "ref_a" });
  const reference = fileBesideReference("/home/proj/src/a.ts", "/home/proj");
  if (reference === undefined) throw new Error("test path did not bind");
  render(
    <TranscriptRenderProvider thread={threadsStore.getState().threads.get("ref_a")} sourcePaneId={sourcePaneId}>
      <FileOpenBesideButton reference={reference} sessionRef="ref_a" />
    </TranscriptRenderProvider>,
  );
  const button = screen.getByRole("button", { name: "Open beside: src/a.ts" });
  expect(button.textContent).toBe(""); // icon only - the SVG carries no text, aria-hidden
  // The tooltip is the one word everywhere; the PATH stays in the aria-label.
  const title = button.getAttribute("title") ?? "";
  expect(title).not.toBe("");
  expect(title).not.toContain("src/a.ts");
});

test("renders nothing without an owning source pane", () => {
  const reference = fileBesideReference("/home/proj/a.ts", "/home/proj");
  if (reference === undefined) throw new Error("test path did not bind");
  const { container } = render(<FileOpenBesideButton reference={reference} sessionRef="ref_a" />);
  expect(container.firstChild).toBeNull();
});

test("a scratch-bound reference opens under its scratch root, keeping the recorded target", () => {
  const scratchDir = "/tmp/evener-1000/scratch/sess/sess";
  const sourcePaneId = workspaceStore.getState().openPane("transcript", { ref: "ref_a" });
  // The working directory has a same-named file; the absolute scratch path
  // must still bind under scratch, never reinterpreted as workspace-relative.
  const reference = fileBesideReference(`${scratchDir}/report.md`, "/home/proj", { scratchDir });
  if (reference === undefined) throw new Error("scratch path did not bind");
  render(<FileOpenBesideButton reference={reference} sessionRef="ref_a" sourcePaneId={sourcePaneId} />);
  fireEvent.click(screen.getByRole("button", { name: "Open beside: report.md" }));

  const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  if (!document) throw new Error("actual opening action did not create a document pane");
  expect(document.params).toEqual({
    session: "ref_a",
    path: "report.md",
    root: "scratch",
    scratchTarget: `${scratchDir}/report.md`,
    kind: "file",
  });
  expect(documentPaneState(document)?.reference).toEqual(reference);
});
