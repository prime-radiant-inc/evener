import { afterEach, expect, test } from "vitest";
import { documentPaneState, resetWorkspaceStoreForTests, workspaceStore } from "../../shell/workspace";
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

function payloadOf(url: string): Record<string, unknown> {
  const parsed = new URL(url, "https://hub.example");
  const prefix = "#doc:";
  if (!parsed.hash.startsWith(prefix)) throw new Error("expected document deep link");
  return JSON.parse(decodeURIComponent(parsed.hash.slice(prefix.length))) as Record<string, unknown>;
}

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

test("a relative workspace reference stays relative in the clean URL", () => {
  const payload = payloadOf(docDeepLinkURL(request));
  expect(payload).toMatchObject({ session: request.session, path: "docs/spec.md", cwd: "/workspace/project" });
  expect(payload).not.toHaveProperty("readTarget");
});

test("opening the deep link routes the document through the existing pane", () => {
  const url = docDeepLinkURL(request);
  expect(openDocDeepLink(url.slice(url.indexOf("#")))).toBe(true);
  expect(workspaceStore.getState().panes.some((pane) => pane.type === "doc")).toBe(true);
});

test("an absolute workspace reference keeps its captured target after a worktree switch", () => {
  const reference = {
    path: "docs/spec.md",
    cwd: "/workspace/project",
    readTarget: "/workspace/project/docs/spec.md",
    provenance: "absolute",
  } as const;
  const url = docDeepLinkURL({ session: request.session, reference });
  const payload = payloadOf(url);
  expect(payload).toMatchObject({
    session: request.session,
    path: "docs/spec.md",
    cwd: "/workspace/project",
    readTarget: "/workspace/project/docs/spec.md",
  });

  expect(openDocDeepLink(url.slice(url.indexOf("#")))).toBe(true);
  const opened = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  expect(opened && documentPaneState(opened)?.reference).toMatchObject({
    path: "docs/spec.md",
    readTarget: "/workspace/project/docs/spec.md",
    provenance: "absolute",
  });

  const switched = { ...payload, cwd: "/workspace/other" };
  const hash = `#doc:${encodeURIComponent(JSON.stringify(switched))}`;
  expect(openDocDeepLink(hash)).toBe(false);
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
