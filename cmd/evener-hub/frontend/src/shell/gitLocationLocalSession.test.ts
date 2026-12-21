// @vitest-environment jsdom

import type { ThreadModel } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, renderHook, waitFor } from "@testing-library/react";
import { expect, test } from "vitest";
import { sessionGitIdentity, useLocalSessionGit } from "./gitLocation";

function localThread(overrides: Partial<ThreadModel> = {}): ThreadModel {
  return {
    cwd: "/runtime/checkout",
    resumeRequired: false,
    status: { type: "idle" },
    ...overrides,
  } as unknown as ThreadModel;
}

test("does not probe a divergent runtime checkout when the original project has no recorded origin", async () => {
  const client = new FakeClient();
  client.on("evener/git/head", () => {
    throw new Error("divergent originless project must not probe the runtime checkout");
  });
  const model = localThread({ projectDir: "/home/original-project" });

  const { result } = renderHook(() => useLocalSessionGit(client, "local:session", model));
  await act(async () => {
    await Promise.resolve();
  });

  expect(client.calls).toEqual([]);
  expect(result.current).toEqual({ branch: "", originUrl: "" });
  expect(sessionGitIdentity(model.gitBranch, model.gitOriginUrl, result.current)).toEqual({
    repo: undefined,
    head: "",
  });
});

test("probes a divergent runtime checkout when the project recorded its origin and pairs the same repository", async () => {
  const client = new FakeClient();
  client.on("evener/git/head", ({ cwd }) => {
    expect(cwd).toBe("/runtime/checkout");
    return { head: "feature", originUrl: "git@github.com:owner/home.git" };
  });
  const model = localThread({
    projectDir: "/home/original-project",
    gitBranch: "main",
    gitOriginUrl: "git@github.com:owner/home.git",
  });

  const { result } = renderHook(() => useLocalSessionGit(client, "local:session", model));
  await waitFor(() => expect(result.current.branch).toBe("feature"));

  expect(client.calls).toEqual([
    { method: "evener/git/head", params: { cwd: "/runtime/checkout", includeOrigin: true } },
  ]);
  expect(sessionGitIdentity(model.gitBranch, model.gitOriginUrl, result.current)).toEqual({
    repo: "owner/home",
    head: "feature",
  });
});

test("keeps probing ordinary sessions that carry no divergent project directory", async () => {
  const client = new FakeClient();
  client.on("evener/git/head", () => ({ head: "main", originUrl: "git@github.com:owner/repo.git" }));

  const { result } = renderHook(() => useLocalSessionGit(client, "local:session", localThread()));
  await waitFor(() => expect(result.current.branch).toBe("main"));

  expect(client.calls).toEqual([
    { method: "evener/git/head", params: { cwd: "/runtime/checkout", includeOrigin: true } },
  ]);
});
