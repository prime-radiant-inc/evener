import { afterEach, expect, test } from "vitest";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../shell/workspace";
import { docDeepLinkURL, openDocDeepLink } from "./docDeepLink";
import type { DocumentOpenRequest } from "./openDoc";

const request: DocumentOpenRequest = {
  session: "local:02wMz5Txv1C3Hut0M8GCeB",
  reference: {
    path: "docs/spec.md",
    cwd: "/workspace/project",
    readTarget: "/workspace/project/docs/spec.md",
    provenance: "relative",
  },
  sourcePaneId: "pane-source",
};

afterEach(() => {
  resetWorkspaceStoreForTests();
});

test("a shared document deep link carries the request and no credential", () => {
  const url = new URL(docDeepLinkURL(request), "https://hub.example");
  expect(url.pathname).toBe(`/s/${encodeURIComponent(request.session)}`);
  expect(url.search).toBe("");
  expect(url.href).not.toContain("token=");
  expect(decodeURIComponent(url.hash)).toContain(request.reference.path);
});

test("opening the deep link routes the document through the existing pane", () => {
  const url = docDeepLinkURL(request);
  expect(openDocDeepLink(url.slice(url.indexOf("#")))).toBe(true);
  expect(workspaceStore.getState().panes.some((pane) => pane.type === "doc")).toBe(true);
});

test("shared deep links reject an invalid session, escaping path, or unknown root", () => {
  const prefix = "#doc:";
  const payloads = [
    { session: "../elsewhere", path: "docs/spec.md", cwd: "/workspace/project" },
    { session: request.session, path: "../outside.md", cwd: "/workspace/project" },
    { session: request.session, path: "docs/spec.md", cwd: "/workspace/project", root: "host" },
  ];
  for (const payload of payloads) {
    expect(openDocDeepLink(prefix + encodeURIComponent(JSON.stringify(payload)))).toBe(false);
  }
  expect(workspaceStore.getState().panes.some((pane) => pane.type === "doc")).toBe(false);
});
