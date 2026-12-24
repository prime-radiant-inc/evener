import { type ItemModel, makeTranscriptDisplayConfig, type ThreadModel } from "@evener/appwire-client";
import { activityChangedNotification } from "@evener/appwire-client/testing/notifications";
import {
  subagentResumedDelegatesResponse,
  subagentWireStep,
} from "@evener/appwire-client/testing/subagentWireFixtures";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeAll, expect, test } from "vitest";
import { conversationOpenParentRef, resetWorkspaceStoreForTests, workspaceStore } from "../../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { sessionActivitySnapshot } from "../../../stores/sessionActivity";
import {
  activityClient,
  activityContext,
  activityDelegate,
  activityRef,
  activitySummary,
} from "../../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests } from "../../../stores/threads";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { conversationContextIncludes } from "./openTranscript";
import { TranscriptBody } from "./TranscriptBody";
import { seedCurrentDelegate } from "./tools/currentDelegate.testFixture";
import { currentDelegate, resetSubagentModuleStoreForTests } from "./tools/subagentModuleStore";
import { installTranscriptGeometry } from "./transcriptReadingGeometryTestUtils";
import { useEntityView } from "./useEntityView";

function SelectedSnapshot({ model }: { model: ThreadModel }) {
  const { entities, ownerRef } = useEntityView(model.ref, model);
  const selected = currentDelegate("dlg_reported", ownerRef, model, entities, "local:child-dlg_reported");
  return <output data-testid="selected-snapshot">{JSON.stringify(selected)}</output>;
}
beforeAll(async () => {
  await import("../");
});
afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  resetSubagentModuleStoreForTests();
  resetThreadsStoreForTests();
  resetDisclosureStoreForTests();
  resetWorkspaceStoreForTests();
});

test("appending a tool in the active turn leaves its settled sibling alone", async ({ onTestFinished }) => {
  const geometry = installTranscriptGeometry(() => ({ width: 700, viewportHeight: 500, rowHeights: [80, 80, 0] }));
  onTestFinished(() => geometry.restore());
  const model = seedCurrentDelegate(activityRef, "dlg_work", "running");
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  let reads = 0;
  const file: ItemModel = {
    id: "read",
    turnId: "t1",
    type: "commandExecution",
    status: "completed",
    text: "",
    toolName: "read_file",
    argumentsJSON: JSON.stringify({ file_path: "example.txt" }),
    get outputImages() {
      reads++;
      return undefined;
    },
  };
  const next = { ...file, id: "write", toolName: "write_file" };
  const body = (items: ItemModel[]) => (
    <TranscriptBody
      model={{ ...model, turns: [{ id: file.turnId, status: "inProgress", items }] }}
      config={config}
      surface="live"
      sessionRef={model.ref}
      disclosureScope="live:append"
    />
  );
  reads = 0;
  const { rerender } = render(body([file]));
  await act(async () => geometry.notify());
  const first = screen.getByTestId("tool-call-item");
  expect(reads).toBeGreaterThan(0);
  reads = 0;
  await act(async () => rerender(body([file, next])));
  expect(screen.getAllByTestId("tool-call-item").map((node) => node.dataset.itemId)).toEqual([file.id, next.id]);
  expect(screen.getAllByTestId("tool-call-item")[0]).toBe(first);
  expect(reads).toBe(0);
});

test("inline activity updates only the affected tool without remeasuring the transcript", async ({
  onTestFinished,
}) => {
  const geometry = installTranscriptGeometry(() => ({ width: 700, viewportHeight: 500, rowHeights: [80, 80, 0] }));
  onTestFinished(() => geometry.restore());
  const client = activityClient();
  let delegate = activityDelegate({ delegateId: "dlg_work" });
  let other = activityDelegate({ delegateId: "dlg_other", childRef: "remote:other" });
  const model = seedCurrentDelegate(activityRef, delegate.delegateId, "running", undefined, {
    transcriptRef: delegate.childRef,
  });
  const output = JSON.stringify({
    delegate_id: delegate.delegateId,
    transcript_ref: delegate.childRef,
    status: "running",
  });
  let delegateReads = 0;
  let attachmentReads = 0;
  const receipt = {
    ...subagentWireStep("call_delegate_1"),
    get output() {
      delegateReads++;
      return output;
    },
    get outputImages() {
      attachmentReads++;
      return undefined;
    },
  };
  let fileReads = 0;
  const file: ItemModel = {
    id: "read",
    turnId: receipt.turnId,
    type: "commandExecution",
    text: "",
    status: "completed",
    get toolName() {
      fileReads++;
      return "read_file";
    },
    argumentsJSON: JSON.stringify({ file_path: "example.txt" }),
  };
  model.turns = [{ id: receipt.turnId, status: "completed", items: [file, receipt] }];
  client.on("evener/thread/delegates/list", () => ({
    context: activityContext(),
    scope: "subtree",
    delegates: [delegate, other],
    page: { complete: true, issues: [] },
  }));
  connectionStore.setState({ client, state: "ready" });
  let measurements = 0;
  render(
    <TranscriptBody
      model={model}
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
      surface="live"
      sessionRef={model.ref}
      disclosureScope="live:delegate"
      onMeasurementsChange={() => measurements++}
    />,
  );
  await act(async () => geometry.notify());
  const status = () => screen.getByTestId("delegate-status-word").getAttribute("data-kind");
  const dot = () => screen.getByTestId("tool-row-status").querySelector("[data-state]")?.getAttribute("data-state");
  expect(status()).toBe("running");
  expect(dot()).toBe("working");
  expect(screen.getAllByTestId("tool-call-item")).toHaveLength(2);
  expect(fileReads).toBeGreaterThan(0);
  expect(delegateReads).toBeGreaterThan(0);
  expect(attachmentReads).toBeGreaterThan(0);
  expect(measurements).toBeGreaterThan(0);
  fileReads = 0;
  delegateReads = 0;
  measurements = 0;
  const target = { ref: activityRef, threadId: "owner" };
  client.on("evener/thread/activity/read", ({ scope }) => {
    const summary = activitySummary(activityRef, scope);
    summary.jobs.active = 1;
    return summary;
  });
  await act(async () => client.emitNotification(activityChangedNotification(target, ["summary"])));
  expect(sessionActivitySnapshot(client, activityRef, "session")?.summary?.jobs.active).toBe(1);
  expect.soft(measurements).toBe(0);
  expect.soft(delegateReads).toBe(0);
  expect.soft(fileReads).toBe(0);
  fileReads = 0;
  measurements = 0;
  attachmentReads = 0;
  other = { ...other, status: "completed", outcome: "done", terminal: true, projectionRevision: 2 };
  await act(async () => client.emitNotification(activityChangedNotification(target, ["delegates"])));
  expect(
    sessionActivitySnapshot(client, activityRef, "subtree")?.delegates.rows.find(
      (row) => row.delegateId === other.delegateId,
    )?.terminal,
  ).toBe(true);
  expect(status()).toBe("running");
  expect(dot()).toBe("working");
  expect.soft(attachmentReads).toBe(0);
  delegate = { ...delegate, status: "completed", outcome: "done", terminal: true, projectionRevision: 2 };
  await act(async () => client.emitNotification(activityChangedNotification(target, ["delegates"])));
  expect(status()).toBe("done");
  expect(dot()).toBe("ended");
  expect(measurements).toBe(0);
  expect(fileReads).toBe(0);
});

test.each([
  [2, undefined, 2, "done", true],
  [2, 1, 2, "done", true],
  [2, 2, 2, "done", true],
  [2, 3, 3, "running", false],
  [2, 0, 2, "done", true],
  [0, 2, 2, "running", false],
  [0, 0, 0, "running", false],
] as const)(
  "API generation %s and diagnostics generation %s choose one current snapshot",
  async (apiGeneration, diagnosticGeneration, selectedGeneration, selectedKind, hasReport) => {
    const response = subagentResumedDelegatesResponse();
    const current = response.delegates.find((row) => row.delegateId === "dlg_reported");
    if (!current) throw new Error("recorded resumed delegate missing");
    expect(current.runGeneration).toBe(2);
    // The recorded row now carries a projectionRevision. Pin the diagnostics
    // authority to the same revision so the revision tie-break is inert: the
    // chosen snapshot must follow runGeneration (and, at equal proven
    // generations, settlement).
    expect(current.projectionRevision).toBeTypeOf("number");
    const sharedRevision = current.projectionRevision;
    current.runGeneration = apiGeneration;
    const recorded = subagentWireStep("call_delegate_1");
    const receipt = {
      ...recorded,
      output: JSON.stringify({
        ...JSON.parse(recorded.output ?? "{}"),
        delegate_id: current.delegateId,
        transcript_ref: current.childRef,
      }),
    };
    const model = seedCurrentDelegate(response.context.ref, current.delegateId, "running", undefined, {
      runGeneration: diagnosticGeneration ?? 1,
      transcriptRef: current.childRef,
      projectionRevision: sharedRevision,
    });
    if (diagnosticGeneration === undefined) model.delegates = undefined;
    model.turns = [{ id: receipt.turnId, status: "completed", items: [receipt] }];
    const client = activityClient();
    client.on("evener/thread/delegates/list", ({ scope }) => ({ ...response, scope: scope ?? "subtree" }));
    client.on("evener/thread/activity/read", ({ scope }) => ({
      ...activitySummary(model.ref, scope),
      context: response.context,
    }));
    client.on("evener/thread/jobs/list", () => ({
      context: response.context,
      scope: "session",
      jobs: [],
      page: { complete: true, issues: [] },
    }));
    connectionStore.setState({ client, state: "ready" });
    render(
      <>
        <TranscriptBody
          model={model}
          config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
          surface="preview"
          sessionRef={model.ref}
          disclosureScope="review:delegate-generation"
        />
        <SelectedSnapshot model={model} />
      </>,
    );
    await waitFor(() =>
      expect(sessionActivitySnapshot(client, model.ref, "subtree")?.delegates.rows).toHaveLength(
        response.delegates.length,
      ),
    );
    const selected = JSON.parse(screen.getByTestId("selected-snapshot").textContent ?? "null");
    expect.soft(selected.runGeneration).toBe(selectedGeneration);
    expect.soft(selected.reportPreview).toBe(hasReport ? current.reportPreview : undefined);
    expect.soft(screen.getByTestId("delegate-status-word").getAttribute("data-kind")).toBe(selectedKind);
    const bodyId = screen.getByTestId("tool-call-body").id;
    const toggle = screen.getByTestId("tool-row").querySelector(`button[aria-controls="${bodyId}"]`);
    if (!toggle) throw new Error("delegate disclosure missing");
    fireEvent.click(toggle);
    expect.soft(screen.getByTestId("delegate-lifecycle").getAttribute("data-kind")).toBe(selectedKind);
    expect(client.calls.filter((call) => call.method === "thread/read").map((call) => call.params)).toEqual([
      { ref: model.ref, includeTurns: false, subscribe: true, replaceSubscription: false },
    ]);
  },
);

test("older finished delegate cards recover settled status from later activity pages without diagnostics delegates", async () => {
  const sessionRef = "local:owner-paged";
  const context = { ...activityContext(sessionRef), availability: "retained" as const };
  const cursors: Array<string | undefined> = [];
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ scope }) => ({ ...activitySummary(sessionRef, scope), context }));
  client.on("evener/thread/jobs/list", ({ scope }) => ({
    context,
    scope: scope ?? "session",
    jobs: [],
    page: { complete: true, issues: [] },
  }));
  client.on("evener/thread/delegates/list", ({ scope, cursor }) => {
    cursors.push(cursor);
    if (!cursor) {
      return {
        context,
        scope: scope ?? "session",
        delegates: [
          activityDelegate({
            delegateId: "dlg_newest",
            ownerRef: sessionRef,
            rootRef: sessionRef,
            childRef: "local:child-newest",
            status: "completed",
            outcome: "done",
            terminal: true,
          }),
        ],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    return {
      context,
      scope: scope ?? "session",
      delegates: [
        activityDelegate({
          delegateId: "dlg_older_done",
          ownerRef: sessionRef,
          rootRef: sessionRef,
          childRef: "local:child-older-done",
          status: "completed",
          outcome: "done",
          terminal: true,
        }),
        activityDelegate({
          delegateId: "dlg_older_outlined",
          ownerRef: sessionRef,
          rootRef: sessionRef,
          childRef: "local:child-older-outlined",
          status: "failed",
          outcome: "failed",
          terminal: true,
        }),
      ],
      page: { complete: true, issues: [] },
    };
  });
  connectionStore.setState({ client, state: "ready" });

  const model = seedCurrentDelegate(sessionRef, "dlg_newest", "done");
  model.delegates = undefined;
  model.turns = [
    {
      id: "turn-older",
      status: "completed",
      items: [
        {
          id: "item-older-done",
          turnId: "turn-older",
          type: "commandExecution",
          toolName: "delegate",
          text: "",
          callId: "call-older-done",
          output: JSON.stringify({
            delegate_id: "dlg_older_done",
            status: "running",
            transcript_ref: "local:child-older-done",
          }),
          status: "completed",
        },
        {
          id: "item-older-outlined",
          turnId: "turn-older",
          type: "commandExecution",
          toolName: "delegate",
          text: "",
          callId: "call-older-outlined",
          bodyOmitted: true,
          outlineMeta: {
            delegate: {
              delegateId: "dlg_older_outlined",
              transcriptRef: "local:child-older-outlined",
              status: "failed",
            },
          },
          status: "completed",
        },
      ],
    },
  ];

  render(
    <TranscriptBody
      model={model}
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
      surface="preview"
      sessionRef={sessionRef}
      disclosureScope="review:paged-delegates"
    />,
  );

  await waitFor(() =>
    expect(screen.getAllByTestId("delegate-status-word").map((el) => el.getAttribute("data-kind"))).toEqual([
      "done",
      "failed",
    ]),
  );
  expect(cursors).toEqual([undefined, "page-2"]);

  // Collapsing the outlined delegate card keeps its settled status word rather
  // than dropping back to unknown before body hydration.
  const bodies = screen.getAllByTestId("tool-call-body");
  const outlinedBody = bodies[1];
  if (!outlinedBody) throw new Error("outlined delegate body missing");
  const toggle = document.querySelector(`button[aria-controls="${outlinedBody.id}"]`);
  if (!toggle) throw new Error("outlined delegate disclosure missing");
  fireEvent.click(toggle);
  expect(screen.getByTestId("delegate-lifecycle").getAttribute("data-kind")).toBe("failed");
});

test("job_status row resolves inline delegate control from later activity pages when launch and report are outside window", async () => {
  const sessionRef = "local:owner-status-paged";
  const olderDelegateId = "dlg_02wMz5TxvEMoJEDTDGOTil";
  const context = { ...activityContext(sessionRef), availability: "retained" as const };
  const cursors: Array<string | undefined> = [];
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ scope }) => ({ ...activitySummary(sessionRef, scope), context }));
  client.on("evener/thread/jobs/list", ({ scope }) => ({
    context,
    scope: scope ?? "session",
    jobs: [],
    page: { complete: true, issues: [] },
  }));
  client.on("evener/thread/delegates/list", ({ scope, cursor }) => {
    cursors.push(cursor);
    if (!cursor) {
      return {
        context,
        scope: scope ?? "session",
        delegates: [
          activityDelegate({
            delegateId: "dlg_newest",
            ownerRef: sessionRef,
            rootRef: sessionRef,
            childRef: "local:child-newest",
            status: "completed",
            outcome: "done",
            terminal: true,
          }),
        ],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    return {
      context,
      scope: scope ?? "session",
      delegates: [
        activityDelegate({
          delegateId: olderDelegateId,
          ownerRef: sessionRef,
          rootRef: sessionRef,
          childRef: "local:child-status-older",
          status: "completed",
          outcome: "done",
          terminal: true,
        }),
      ],
      page: { complete: true, issues: [] },
    };
  });
  connectionStore.setState({ client, state: "ready" });

  const model = seedCurrentDelegate(sessionRef, "dlg_newest", "done");
  model.delegates = undefined;
  model.turns = [
    {
      id: "turn-status-only",
      status: "completed",
      items: [
        {
          id: "item-job-status",
          turnId: "turn-status-only",
          type: "commandExecution",
          toolName: "job_status",
          text: "",
          callId: "call-job-status",
          argumentsJSON: JSON.stringify({ target: olderDelegateId }),
          output: JSON.stringify({
            id: olderDelegateId,
            type: "delegate",
            status: "completed",
            transcript_ref: "local:child-status-older",
          }),
          raw: {
            id: olderDelegateId,
            type: "delegate",
            status: "completed",
            transcript_ref: "local:child-status-older",
          },
          status: "completed",
        },
      ],
    },
  ];

  render(
    <TranscriptBody
      model={model}
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
      surface="preview"
      sessionRef={sessionRef}
      disclosureScope="review:paged-job-status"
    />,
  );

  const trigger = await screen.findByTestId("entity-trigger");
  expect(trigger.textContent).toBe(olderDelegateId);
  const openButton = trigger.parentElement?.querySelector("button");
  if (!openButton) throw new Error("expected inline open control for resolved delegate");
  fireEvent.click(openButton);
  expect(
    workspaceStore
      .getState()
      .panes.some(
        (pane) => pane.type === "session" && (pane.params as { ref?: string }).ref === "local:child-status-older",
      ),
  ).toBe(true);
  expect(cursors).toEqual([undefined, "page-2"]);
});

test("job_list(include_descendants=true) resolves nested finished delegate control via subtree activity while keeping session jobs", async () => {
  const sessionRef = "local:owner-subtree";
  const nestedDelegateId = "dlg_02wMz5TxvEMoJEDTDGOTil";
  const context = { ...activityContext(sessionRef), availability: "retained" as const };
  const jobScopes: Array<string | undefined> = [];
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ scope }) => ({ ...activitySummary(sessionRef, scope), context }));
  client.on("evener/thread/jobs/list", ({ scope }) => {
    jobScopes.push(scope);
    return {
      context,
      scope: scope ?? "session",
      jobs: [],
      page: { complete: true, issues: [] },
    };
  });
  client.on("evener/thread/delegates/list", ({ scope }) => {
    const direct = activityDelegate({
      delegateId: "dlg_direct_parent",
      ownerRef: sessionRef,
      rootRef: sessionRef,
      childRef: "local:child-direct",
      status: "completed",
      outcome: "done",
      terminal: true,
    });
    const nested = activityDelegate({
      delegateId: nestedDelegateId,
      ownerRef: "local:child-direct",
      rootRef: sessionRef,
      parentDelegateId: "dlg_direct_parent",
      childRef: "local:grandchild-nested",
      status: "completed",
      outcome: "done",
      terminal: true,
    });
    return {
      context,
      scope: scope ?? "session",
      delegates: scope === "subtree" ? [direct, nested] : [direct],
      page: { complete: true, issues: [] },
    };
  });
  connectionStore.setState({ client, state: "ready" });

  const model = seedCurrentDelegate(sessionRef, "dlg_direct_parent", "done");
  model.delegates = undefined;
  model.turns = [
    {
      id: "turn-job-list",
      status: "completed",
      items: [
        {
          id: "item-job-list",
          turnId: "turn-job-list",
          type: "commandExecution",
          toolName: "job_list",
          text: "",
          callId: "call-job-list",
          argumentsJSON: JSON.stringify({ include_descendants: true }),
          raw: {
            items: [{ id: nestedDelegateId, type: "delegate", status: "completed" }],
            total: 1,
          },
          status: "completed",
        },
      ],
    },
  ];

  render(
    <TranscriptBody
      model={model}
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
      surface="preview"
      sessionRef={sessionRef}
      disclosureScope="review:nested-job-list"
    />,
  );

  const toggle = screen.getByTestId("tool-row").querySelector("button[aria-controls]");
  if (!toggle) throw new Error("job_list disclosure missing");
  fireEvent.click(toggle);

  const trigger = await screen.findByTestId("entity-trigger");
  expect(trigger.textContent).toBe(nestedDelegateId);
  const openButton = trigger.parentElement?.querySelector("button");
  if (!openButton) throw new Error("expected inline open control for nested delegate");
  fireEvent.click(openButton);
  expect(
    workspaceStore
      .getState()
      .panes.some(
        (pane) => pane.type === "session" && (pane.params as { ref?: string }).ref === "local:grandchild-nested",
      ),
  ).toBe(true);
  expect(jobScopes).toEqual(["session"]);
});

test("opening a woken nested delegate preserves its settled immediate parent when outline diagnostics omits the parent", async () => {
  const sessionRef = "local:owner-woken-nested";
  const parentDelegateId = "dlg_settled_parent";
  const nestedDelegateId = "dlg_034HQ2kSDXfKFq1mm3idL1";
  const rootLiveDelegateId = "dlg_02wMz5TxvEMoJEDTDGOTil";
  const parentChildRef = "local:child-settled-parent";
  const nestedChildRef = "local:grandchild-woken";
  const rootLiveChildRef = "local:child-root-live";
  const context = { ...activityContext(sessionRef), availability: "live" as const };
  const cursors: Array<string | undefined> = [];
  let releaseActivity: (() => void) | undefined;
  const activityGate = new Promise<void>((resolve) => {
    releaseActivity = resolve;
  });
  const client = activityClient();
  client.on("evener/thread/activity/read", async ({ scope }) => {
    await activityGate;
    return { ...activitySummary(sessionRef, scope), context };
  });
  client.on("evener/thread/jobs/list", async ({ scope }) => {
    await activityGate;
    return {
      context,
      scope: scope ?? "session",
      jobs: [],
      page: { complete: true, issues: [] },
    };
  });
  client.on("evener/thread/delegates/list", async ({ scope, cursor }) => {
    cursors.push(cursor);
    await activityGate;
    if (!cursor) {
      return {
        context,
        scope: scope ?? "subtree",
        delegates: [
          activityDelegate({
            delegateId: "dlg_page1_other",
            ownerRef: sessionRef,
            rootRef: sessionRef,
            childRef: "local:child-page1-other",
            status: "completed",
            outcome: "done",
            terminal: true,
          }),
        ],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    const parent = activityDelegate({
      delegateId: parentDelegateId,
      ownerRef: sessionRef,
      rootRef: sessionRef,
      childRef: parentChildRef,
      status: "completed",
      outcome: "done",
      terminal: true,
    });
    const nested = activityDelegate({
      delegateId: nestedDelegateId,
      ownerRef: parentChildRef,
      rootRef: sessionRef,
      parentDelegateId,
      childRef: nestedChildRef,
      status: "running",
      terminal: false,
      runGeneration: 2,
      projectionRevision: 5,
    });
    return {
      context,
      scope: scope ?? "subtree",
      delegates: scope === "subtree" ? [parent, nested] : [parent],
      page: { complete: true, issues: [] },
    };
  });
  connectionStore.setState({ client, state: "ready" });

  const model = seedCurrentDelegate(sessionRef, parentDelegateId, "done");
  // Outline diagnostics keeps running delegates (one root-owned, one nested) and omits the settled parent.
  model.delegates = [
    {
      runGeneration: 1,
      delegateId: rootLiveDelegateId,
      ownerSessionId: "owner-woken-nested",
      rootSessionId: "owner-woken-nested",
      childSessionId: "child-root-live",
      transcriptRef: rootLiveChildRef,
      type: "delegate",
      lifecycle: "running",
      phase: "running",
      status: "running",
      terminal: false,
      resumable: true,
      needsAttention: false,
      projectionRevision: 2,
    },
    {
      runGeneration: 2,
      delegateId: nestedDelegateId,
      parentDelegateId,
      ownerSessionId: "child-settled-parent",
      rootSessionId: "owner-woken-nested",
      childSessionId: "grandchild-woken",
      transcriptRef: nestedChildRef,
      type: "delegate",
      lifecycle: "running",
      phase: "running",
      status: "running",
      terminal: false,
      resumable: true,
      needsAttention: false,
      projectionRevision: 6,
    },
  ];
  model.turns = [
    {
      id: "turn-nested-inline",
      status: "completed",
      items: [
        {
          id: "item-nested-inline",
          turnId: "turn-nested-inline",
          type: "agentMessage",
          text: `Inspect root delegate ${rootLiveDelegateId} and nested delegate ${nestedDelegateId}.`,
          status: "completed",
        },
      ],
    },
  ];

  render(
    <TranscriptBody
      model={model}
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
      surface="preview"
      sessionRef={sessionRef}
      disclosureScope="review:woken-nested-open"
    />,
  );

  // While initial activity responses are still pending, the root-owned delegate
  // is immediately interactive, while the nested delegate with an omitted parent
  // stays unlinked instead of prematurely attaching to the workspace root.
  await waitFor(() => expect(cursors).toEqual([undefined]));
  const delegateLinks = () => screen.getAllByRole("link").filter((link) => link.dataset.entityLink === "agent");
  expect(delegateLinks().map((link) => link.getAttribute("href"))).toEqual([`agent:${rootLiveDelegateId}`]);

  releaseActivity?.();

  await waitFor(() => expect(cursors).toEqual([undefined, "page-2"]));
  await waitFor(() => expect(sessionActivitySnapshot(client, sessionRef, "subtree")?.delegates.rows).toHaveLength(3));
  const nestedLink = await waitFor(() => {
    const link = delegateLinks().find((candidate) => candidate.getAttribute("href") === `agent:${nestedDelegateId}`);
    if (!link) throw new Error("expected a link to the woken nested delegate");
    return link;
  });
  fireEvent.click(nestedLink);

  const nestedPane = workspaceStore
    .getState()
    .panes.find((pane) => pane.type === "session" && (pane.params as { ref?: string }).ref === nestedChildRef);
  if (!nestedPane) throw new Error("expected woken nested delegate session pane");
  expect(conversationOpenParentRef(nestedPane)).toBe(parentChildRef);
});

test("post-Clear workspace resolves finished delegate card and controls under replacement session ownerRef", async () => {
  const workspaceRef = "local:ws_original";
  const replacementSessionId = "sess_replacement";
  const replacementRef = `local:${replacementSessionId}`;
  const directDelegateId = "dlg_02wMz5TxvEMoJEDTDGOTil";
  const nestedDelegateId = "dlg_034HQ2kSDXfKFq1mm3idL1";
  const context = {
    ...activityContext(replacementRef),
    sessionId: replacementSessionId,
    rootRef: replacementRef,
    availability: "live" as const,
  };
  const delegateRefsAsked: string[] = [];
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ scope }) => ({
    ...activitySummary(replacementRef, scope),
    context,
  }));
  client.on("evener/thread/jobs/list", ({ scope }) => ({
    context,
    scope: scope ?? "session",
    jobs: [],
    page: { complete: true, issues: [] },
  }));
  client.on("evener/thread/delegates/list", ({ ref, scope }) => {
    delegateRefsAsked.push(ref);
    return {
      context,
      scope: scope ?? "session",
      delegates: [
        activityDelegate({
          delegateId: directDelegateId,
          ownerRef: replacementRef,
          rootRef: replacementRef,
          childRef: "local:child-after-clear",
          status: "completed",
          outcome: "done",
          terminal: true,
        }),
        activityDelegate({
          delegateId: nestedDelegateId,
          ownerRef: "local:child-after-clear",
          rootRef: replacementRef,
          parentDelegateId: directDelegateId,
          childRef: "local:grandchild-after-clear",
          status: "completed",
          outcome: "done",
          terminal: true,
        }),
      ],
      page: { complete: true, issues: [] },
    };
  });
  connectionStore.setState({ client, state: "ready" });

  const model = seedCurrentDelegate(workspaceRef, directDelegateId, "done");
  model.delegates = undefined;
  model.threadId = replacementSessionId;
  model.imageSessionId = replacementSessionId;
  model.turns = [
    {
      id: "turn-after-clear",
      status: "completed",
      items: [
        {
          id: "item-delegate-after-clear",
          turnId: "turn-after-clear",
          type: "commandExecution",
          toolName: "delegate",
          text: "",
          callId: "call-after-clear",
          output: JSON.stringify({
            delegate_id: directDelegateId,
            status: "running",
            transcript_ref: "local:child-after-clear",
          }),
          status: "completed",
        },
        {
          id: "item-job-status-after-clear",
          turnId: "turn-after-clear",
          type: "commandExecution",
          toolName: "job_status",
          text: "",
          callId: "call-job-status-after-clear",
          argumentsJSON: JSON.stringify({ target: directDelegateId }),
          output: JSON.stringify({
            id: directDelegateId,
            type: "delegate",
            status: "completed",
            transcript_ref: "local:child-after-clear",
          }),
          raw: {
            id: directDelegateId,
            type: "delegate",
            status: "completed",
            transcript_ref: "local:child-after-clear",
          },
          status: "completed",
        },
        {
          id: "item-job-status-nested-after-clear",
          turnId: "turn-after-clear",
          type: "commandExecution",
          toolName: "job_status",
          text: "",
          callId: "call-job-status-nested-after-clear",
          argumentsJSON: JSON.stringify({ target: nestedDelegateId }),
          output: JSON.stringify({ id: nestedDelegateId, type: "delegate", status: "completed" }),
          status: "completed",
        },
      ],
    },
  ];
  // Seat the cleared workspace in the main pane under its original link so
  // inline Open exercises real AppShell parent-chain matching.
  const mainId = workspaceStore.getState().openPane("session", { ref: workspaceRef });

  render(
    <TranscriptBody
      model={model}
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
      surface="preview"
      sessionRef={workspaceRef}
      disclosureScope="review:post-clear-owner"
    />,
  );

  await waitFor(() => expect(screen.getByTestId("delegate-status-word").getAttribute("data-kind")).toBe("done"));
  const bodyId = screen.getByTestId("tool-call-body").id;
  const toggle = document.querySelector(`button[aria-controls="${bodyId}"]`);
  if (!toggle) throw new Error("delegate disclosure missing");
  fireEvent.click(toggle);
  expect(screen.getByTestId("delegate-lifecycle").getAttribute("data-kind")).toBe("done");
  expect(delegateRefsAsked).toEqual([workspaceRef]);

  // Inline Open for a direct child of the cleared workspace records the
  // original workspace routing ref as parent so route reconciliation keeps
  // the child focused beside the main workspace.
  const triggers = await screen.findAllByTestId("entity-trigger");
  const directTrigger = triggers.find((el) => el.textContent === directDelegateId);
  const directOpen = directTrigger?.parentElement?.querySelector("button");
  if (!directOpen) throw new Error("expected inline open control for post-Clear direct delegate");
  fireEvent.click(directOpen);
  const directPane = workspaceStore
    .getState()
    .panes.find(
      (pane) => pane.type === "session" && (pane.params as { ref?: string }).ref === "local:child-after-clear",
    );
  if (!directPane) throw new Error("expected direct child session pane");
  expect(workspaceStore.getState().mainPane()?.id).toBe(mainId);
  expect(workspaceStore.getState().focusedPaneId).toBe(directPane.id);
  expect(conversationOpenParentRef(directPane)).toBe(workspaceRef);
  expect(conversationContextIncludes(conversationOpenParentRef(directPane) ?? "", workspaceRef)).toBe(true);

  // Nested delegates preserve their actual parent ref rather than rewriting it
  // to the workspace routing ref.
  const nestedTrigger = triggers.find((el) => el.textContent === nestedDelegateId);
  const nestedOpen = nestedTrigger?.parentElement?.querySelector("button");
  if (!nestedOpen) throw new Error("expected inline open control for post-Clear nested delegate");
  fireEvent.click(nestedOpen);
  const nestedPane = workspaceStore
    .getState()
    .panes.find(
      (pane) => pane.type === "session" && (pane.params as { ref?: string }).ref === "local:grandchild-after-clear",
    );
  if (!nestedPane) throw new Error("expected nested child session pane");
  expect(conversationOpenParentRef(nestedPane)).toBe("local:child-after-clear");
});

test("find_session_transcripts query summary resolves inline delegate control beyond page 1", async () => {
  const sessionRef = "local:owner-find-sessions";
  const olderDelegateId = "dlg_02wMz5TxvEMoJEDTDGOTil";
  const context = { ...activityContext(sessionRef), availability: "retained" as const };
  const cursors: Array<string | undefined> = [];
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ scope }) => ({ ...activitySummary(sessionRef, scope), context }));
  client.on("evener/thread/jobs/list", ({ scope }) => ({
    context,
    scope: scope ?? "session",
    jobs: [],
    page: { complete: true, issues: [] },
  }));
  client.on("evener/thread/delegates/list", ({ scope, cursor }) => {
    cursors.push(cursor);
    if (!cursor) {
      return {
        context,
        scope: scope ?? "subtree",
        delegates: [
          activityDelegate({
            delegateId: "dlg_newest",
            ownerRef: sessionRef,
            rootRef: sessionRef,
            childRef: "local:child-newest",
            status: "completed",
            outcome: "done",
            terminal: true,
          }),
        ],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    return {
      context,
      scope: scope ?? "subtree",
      delegates: [
        activityDelegate({
          delegateId: olderDelegateId,
          ownerRef: sessionRef,
          rootRef: sessionRef,
          childRef: "local:child-found",
          status: "completed",
          outcome: "done",
          terminal: true,
        }),
      ],
      page: { complete: true, issues: [] },
    };
  });
  connectionStore.setState({ client, state: "ready" });

  const model = seedCurrentDelegate(sessionRef, "dlg_newest", "done");
  model.delegates = undefined;
  model.turns = [
    {
      id: "turn-find",
      status: "completed",
      items: [
        {
          id: "item-find-sessions",
          turnId: "turn-find",
          type: "commandExecution",
          toolName: "find_session_transcripts",
          text: "",
          callId: "call-find-sessions",
          argumentsJSON: JSON.stringify({ query: olderDelegateId }),
          output: "No matching sessions (scope: project).",
          status: "completed",
        },
      ],
    },
  ];

  render(
    <TranscriptBody
      model={model}
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
      surface="preview"
      sessionRef={sessionRef}
      disclosureScope="review:find-sessions-delegate"
    />,
  );

  const trigger = await screen.findByTestId("entity-trigger");
  expect(trigger.textContent).toBe(olderDelegateId);
  expect(cursors).toEqual([undefined, "page-2"]);
});

test("delegate ids inside markdown code blocks or closed disclosures do not advance delegate pagination until mounted", async () => {
  const sessionRef = "local:owner-mounted-only";
  const codeDelegateId = "dlg_02wMz5TxvEMoJEDTDGOTil";
  const context = { ...activityContext(sessionRef), availability: "retained" as const };
  const cursors: Array<string | undefined> = [];
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ scope }) => ({ ...activitySummary(sessionRef, scope), context }));
  client.on("evener/thread/jobs/list", ({ scope }) => ({
    context,
    scope: scope ?? "session",
    jobs: [],
    page: { complete: true, issues: [] },
  }));
  client.on("evener/thread/delegates/list", ({ scope, cursor }) => {
    cursors.push(cursor);
    if (!cursor) {
      return {
        context,
        scope: scope ?? "subtree",
        delegates: [
          activityDelegate({
            delegateId: "dlg_newest",
            ownerRef: sessionRef,
            rootRef: sessionRef,
            childRef: "local:child-newest",
            status: "completed",
            outcome: "done",
            terminal: true,
          }),
        ],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    return {
      context,
      scope: scope ?? "subtree",
      delegates: [
        activityDelegate({
          delegateId: codeDelegateId,
          ownerRef: sessionRef,
          rootRef: sessionRef,
          childRef: "local:child-closed",
          status: "completed",
          outcome: "done",
          terminal: true,
        }),
      ],
      page: { complete: true, issues: [] },
    };
  });
  connectionStore.setState({ client, state: "ready" });

  const model = seedCurrentDelegate(sessionRef, "dlg_newest", "done");
  model.delegates = undefined;
  model.turns = [
    {
      id: "turn-unmounted",
      status: "completed",
      items: [
        {
          id: "item-code-msg",
          turnId: "turn-unmounted",
          type: "agentMessage",
          text: `Look at \`${codeDelegateId}\` inside inline code.`,
          status: "completed",
        },
        {
          id: "item-closed-list",
          turnId: "turn-unmounted",
          type: "commandExecution",
          toolName: "job_list",
          text: "",
          callId: "call-closed-list",
          raw: { items: [{ id: codeDelegateId, type: "delegate", status: "completed" }], total: 1 },
          status: "completed",
        },
      ],
    },
  ];

  render(
    <TranscriptBody
      model={model}
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
      surface="preview"
      sessionRef={sessionRef}
      disclosureScope="review:mounted-only-demand"
    />,
  );

  await waitFor(() => expect(sessionActivitySnapshot(client, sessionRef, "subtree")?.delegates.rows).toHaveLength(1));
  expect(cursors).toEqual([undefined]);

  // Opening the job_list disclosure mounts the EntityRef and advances to page 2.
  const toggle = screen.getByTestId("tool-row").querySelector("button[aria-controls]");
  if (!toggle) throw new Error("job_list disclosure missing");
  fireEvent.click(toggle);
  const trigger = await screen.findByTestId("entity-trigger");
  expect(trigger.textContent).toBe(codeDelegateId);
  expect(cursors).toEqual([undefined, "page-2"]);
});
