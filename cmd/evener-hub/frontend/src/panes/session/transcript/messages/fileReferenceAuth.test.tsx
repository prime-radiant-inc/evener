import type { ThreadModel } from "@evener/appwire-client";
import { cleanup, render } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { captureNewTabs, openedNewTab } from "../../../../shell/openInNewTab.testSupport";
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
  window.localStorage.clear();
  vi.restoreAllMocks();
});

test("file links open a clean SPA document URL in a new tab", () => {
  window.localStorage.setItem("evener_hub_auth_token", "secret");
  const anchors = captureNewTabs();
  const { container } = render(
    <TranscriptRenderProvider thread={thread} sourcePaneId="pane-1">
      <AgentMarkdown source={"The importer reads docs/report.md."} live={false} />
    </TranscriptRenderProvider>,
  );
  const link = [...container.querySelectorAll("a[href]")].find((anchor) =>
    new URL(anchor.getAttribute("href") ?? "", "https://hub.example").pathname.endsWith("/doc/file"),
  );
  expect(link).toBeTruthy();
  expect(link?.getAttribute("href")).not.toContain("token=");
  link?.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, button: 0, ctrlKey: true }));
  const opened = openedNewTab(anchors);
  const url = new URL(opened.url ?? "", "https://hub.example");
  expect(url.pathname).toBe(`/s/${encodeURIComponent("local:02wMz5Txv1C3Hut0M8GCeB")}`);
  expect(url.href).not.toContain("token=");
  expect(decodeURIComponent(url.hash)).toContain("docs/report.md");
});

test("image links open a clean SPA document URL in a new tab", () => {
  window.localStorage.setItem("evener_hub_auth_token", "secret");
  const anchors = captureNewTabs();
  const { container } = render(
    <TranscriptRenderProvider thread={thread} sourcePaneId="pane-1">
      <AgentMarkdown source={"The chart is out/pic.png."} live={false} />
    </TranscriptRenderProvider>,
  );
  const link = [...container.querySelectorAll("a[href]")].find((anchor) =>
    new URL(anchor.getAttribute("href") ?? "", "https://hub.example").pathname.endsWith("/doc/image"),
  );
  expect(link).toBeTruthy();
  expect(link?.getAttribute("href")).not.toContain("token=");
  link?.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, button: 0, ctrlKey: true }));
  const opened = openedNewTab(anchors);
  const url = new URL(opened.url ?? "", "https://hub.example");
  expect(url.pathname).toBe(`/s/${encodeURIComponent("local:02wMz5Txv1C3Hut0M8GCeB")}`);
  expect(url.href).not.toContain("token=");
  expect(decodeURIComponent(url.hash)).toContain("out/pic.png");
});
