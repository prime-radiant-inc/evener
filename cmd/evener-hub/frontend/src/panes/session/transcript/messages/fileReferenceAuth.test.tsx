import type { ThreadModel } from "@evener/appwire-client";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { resetWorkspaceStoreForTests } from "../../../../shell/workspace";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { AgentMarkdown } from "./AgentMarkdown";

const thread = {
  ref: "local:02wMz5Txv1C3Hut0M8GCeB",
  cwd: "/workspace/project",
  artifactsDir: "",
  scratchDir: "",
} as unknown as ThreadModel;

afterEach(() => {
  cleanup();
  resetWorkspaceStoreForTests();
  window.localStorage.clear();
  vi.restoreAllMocks();
});

function expectCleanDocumentLink(link: HTMLElement, expectedPath: string) {
  const url = new URL(link.getAttribute("href") ?? "", "https://hub.example");
  const prefix = "#doc:";
  expect(url.pathname).toBe(`/s/${encodeURIComponent(thread.ref)}`);
  expect(url.search).toBe("");
  expect(url.href).not.toContain("token=");
  expect(url.hash.startsWith(prefix)).toBe(true);
  const payload = JSON.parse(decodeURIComponent(url.hash.slice(prefix.length))) as Record<string, unknown>;
  expect(payload).toMatchObject({ session: thread.ref, path: expectedPath, cwd: thread.cwd });
  expect(link.getAttribute("target")).toBe("_blank");
  expect(link.getAttribute("rel")).toBe("noopener noreferrer");
}

test.each([
  ["file", "The importer reads docs/report.md.", "docs/report.md"],
  ["image", "The chart is out/pic.png.", "out/pic.png"],
])("%s links use a clean native destination and keep ordinary clicks in the app", (_kind, source, path) => {
  render(
    <TranscriptRenderProvider thread={thread} sourcePaneId="pane-1">
      <AgentMarkdown source={source} live={false} />
    </TranscriptRenderProvider>,
  );
  const link = screen.getByRole("link");
  expectCleanDocumentLink(link, path);

  for (const init of [{ ctrlKey: true }, { metaKey: true }, { shiftKey: true }, { altKey: true }]) {
    const event = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0, ...init });
    expect(link.dispatchEvent(event)).toBe(true);
    expect(event.defaultPrevented).toBe(false);
  }
  const contextMenu = new MouseEvent("contextmenu", { bubbles: true, cancelable: true });
  expect(link.dispatchEvent(contextMenu)).toBe(true);
  expect(contextMenu.defaultPrevented).toBe(false);

  const ordinary = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
  expect(link.dispatchEvent(ordinary)).toBe(false);
  expect(ordinary.defaultPrevented).toBe(true);
});
