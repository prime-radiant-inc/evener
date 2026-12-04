import type { ThreadModel } from "@evener/appwire-client";
import { act, render, screen } from "@testing-library/react";
import { beforeEach, expect, test } from "vitest";
import { resetWorkspaceStoreForTests } from "../../shell/workspace";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { ALL_CAPABILITIES } from "../../threadTestUtils";
import type { ActivityScope } from "../statusbar/statusScope";
import { LinksTab } from "./LinksTab";

const REF = "local:links-tab-test";

function makeScope(ref: string): ActivityScope {
  return {
    leaf: {
      ref,
      title: "test",
      tasks: { done: 0, total: 0 },
      ask_pending: false,
      approval_pending: false,
    },
    path: [],
    ancestryKnown: true,
    counts: {
      linksTotal: null,
      activeSubagents: null,
      delegatesTotal: null,
      runningJobs: null,
      jobsTotal: null,
      armedWatches: null,
      watchesTotal: null,
      tasksSettled: 0,
      tasksTotal: 0,
    },
    activity: null,
  };
}

function makeModel(statusType: string, sessionUrls: ThreadModel["sessionUrls"] = []): ThreadModel {
  return {
    ref: REF,
    threadId: "thr_links",
    name: "Links test",
    status: { type: statusType },
    cwd: "/work/a",
    modelProvider: "anthropic/claude-sonnet-4-5",
    model: "anthropic/claude-sonnet-4-5",
    visionModel: "",
    reasoningEffortLevels: [],
    supportsReasoning: false,
    askPending: false,
    pendingEscalations: [],
    turns: [],
    queue: null,
    tasks: null,
    jobsUpdatedAt: null,
    jobsTreeRevision: null,
    lastFrameAt: 0,
    capabilities: ALL_CAPABILITIES,
    goal: null,
    humanNote: "",
    agentNote: "",
    sessionUrls,
    contextUsed: 0,
    contextWindow: 0,
    contextPressure: 0,
    contextAssumed: false,
    compactionThreshold: 0,
    usage: null,
    workMillis: 0,
  };
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
});

test("LinksTab stays pending while the thread model is an unconfirmed cached preview", async () => {
  await act(async () => {
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set(REF, makeModel("")),
    }));
  });

  render(<LinksTab scope={makeScope(REF)} now={1000} />);

  expect(screen.queryByTestId("empty-state")).toBeNull();
  expect(screen.queryByRole("link")).toBeNull();
});

test("LinksTab renders saved links once the confirming read populates status", async () => {
  await act(async () => {
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set(
        REF,
        makeModel("idle", [
          { id: "url_1", url: "https://github.com/prime-radiant-inc/evener/pull/8322", label: "PR #8322" },
        ]),
      ),
    }));
  });

  render(<LinksTab scope={makeScope(REF)} now={1000} />);

  expect(screen.getByRole("link", { name: /PR #8322/ })).toBeTruthy();
});
