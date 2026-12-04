import { makeTranscriptDisplayConfig, type ThreadModel } from "@evener/appwire-client";
import {
  subagentResumedDelegatesResponse,
  subagentWireStep,
} from "@evener/appwire-client/testing/subagentWireFixtures";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeAll, expect, test } from "vitest";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { sessionActivitySnapshot } from "../../../stores/sessionActivity";
import {
  activityClient,
  activityContext,
  activityDelegate,
  activitySummary,
} from "../../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests } from "../../../stores/threads";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { TranscriptBody } from "./TranscriptBody";
import { seedCurrentDelegate } from "./tools/currentDelegate.testFixture";
import { currentDelegate, resetSubagentModuleStoreForTests } from "./tools/subagentModuleStore";
import { useEntityView } from "./useEntityView";

function SelectedSnapshot({ model }: { model: ThreadModel }) {
  const entities = useEntityView(model.ref, model);
  const selected = currentDelegate("dlg_reported", model.ref, model, entities, "local:child-dlg_reported");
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
    client.on("evener/thread/delegates/list", () => ({ ...response, scope: "session" }));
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
      expect(sessionActivitySnapshot(client, model.ref, "session")?.delegates.rows).toHaveLength(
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
