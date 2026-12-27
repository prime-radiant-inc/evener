import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createElement, Fragment, lazy } from "react";
import { afterAll, afterEach, beforeEach, expect, test, vi } from "vitest";
import { resetDisclosureStoreForTests } from "../../../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { hoverForTooltip } from "../../../../widgets/tooltip/tooltipTestUtils";
import visuallyHiddenStyles from "../../../../widgets/visuallyhidden/visuallyhidden.module.css";
import { ToolCallItem } from "../ToolCallItem";
import { toolRendererFor } from "../toolRenderers";
import { seedCurrentDelegate } from "./currentDelegate.testFixture";
import {
  classifyJobStatus,
  delegateOutputHasCard,
  deriveQuotes,
  resolveRowKey,
  rowFromDelegateItem,
} from "./subagentModule";
import { resetSubagentModuleStoreForTests } from "./subagentModuleStore";
import "./subagentModule";
import type { EvenerDelegateInfo } from "@evener/appwire-client";
import {
  AppwireClient,
  type ItemModel,
  SYSTEM_PRELUDE_TURN_ID,
  type ThreadModel,
  type TurnModel,
} from "@evener/appwire-client";
import { FakeClient, type RequestHandler } from "@evener/appwire-client/testing/fakeClient";
import { FakeSocket } from "@evener/appwire-client/testing/fakeSocket";
import type { DockviewApi } from "dockview-core";
import { ActivityBoundaryObserver } from "../../../../shell/activitybar/activityPagingTestUtils";
import { registerPaneForTests } from "../../../../shell/paneRegistry";
import { registerDockviewApi, resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../../../stores/connection";
import { resetThreadsStoreForTests, threadsStore } from "../../../../stores/threads";
import { SessionNowContext } from "../../liveness";

const VISUALLY_HIDDEN = requireClass(
  visuallyHiddenStyles.visuallyHidden,
  "visuallyhidden.module.css",
  "visuallyHidden",
);

// What a card tells a screen reader beyond its aria-hidden glyph: its
// visually hidden lines, which delegate it is and then its status.
function announced(row: HTMLElement): { delegate?: string; status?: string } {
  const [delegate, status] = [...row.querySelectorAll(`:scope > .${VISUALLY_HIDDEN}`)].map(
    (line) => line.textContent ?? "",
  );
  return { delegate, status };
}

// A minimal, test-only "session" pane registration - real registerPane/
// paneFor/openPane machinery, just without pulling in the actual
// panes/session module (a heavier, T1-owned dependency this test doesn't
// need: it only asserts openPane was called correctly, never that a real
// SessionPane renders).
afterAll(
  registerPaneForTests({
    id: "session",
    title: () => "test session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  }),
);

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
});

afterEach(() => {
  cleanup();
  resetSubagentModuleStoreForTests();
  resetDisclosureStoreForTests();
  resetWorkspaceStoreForTests();
  registerDockviewApi(null); // never leak a fake dockview host to another test
});

// A minimal DockviewApi stand-in: openBeside only asks "is there a host at all"
// (non-null) to decide split-vs-plain-open, so a bare object suffices (mirrors
// shell/paneActions.test.ts's own fakeApi).
function fakeApi(): DockviewApi {
  return {} as unknown as DockviewApi;
}

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

function delegateItem(overrides: Partial<ItemModel> = {}): ItemModel {
  return item({ toolName: "delegate", ...overrides });
}

// Several tests read the expanded recent-activity region; one helper keeps
// the click-through in step with the button's label.
async function openRecentActivity(user: ReturnType<typeof userEvent.setup>, row: HTMLElement) {
  await user.click(within(row).getByRole("button", { name: /show recent activity/i }));
  await within(row).findByTestId("subagent-quotes");
}

// --- classifyJobStatus / resolveRowKey (pure, unit-level) -----------------

test("classifyJobStatus: failed family", () => {
  // The command-outcome statuses are failures too: the run's supervised
  // command broke, so the row must read as failed, never unknown.
  for (const s of ["failed", "errored", "error", "exhausted", "command_exited_nonzero", "command_killed"])
    expect(classifyJobStatus(s)).toBe("failed");
});

test("classifyJobStatus: done family (a clean completion, not a stop/cancel)", () => {
  for (const s of ["completed", "done", "succeeded"]) expect(classifyJobStatus(s)).toBe("done");
});

// 3zf8: cancelled/stopped must not fold into "done" (nor "failed" - nothing
// broke) - they get their own distinct kind so a deliberately-killed child
// never renders byte-identical to one that finished cleanly.
test("classifyJobStatus: stopped family (cancelled/stopped are their own kind, not done and not failed)", () => {
  for (const s of ["cancelled", "stopped"]) expect(classifyJobStatus(s)).toBe("stopped");
});

test("classifyJobStatus: literal unknown maps to unknown", () => {
  expect(classifyJobStatus("unknown")).toBe("unknown");
});

test("classifyJobStatus: only known running input means running", () => {
  expect(classifyJobStatus("running")).toBe("running");
  expect(classifyJobStatus(undefined)).toBe("unknown");
  expect(classifyJobStatus("unrecognized-status")).toBe("unknown");
});

test.each([undefined, "inProgress"])(
  "a genuinely in-flight launch still renders running without lifecycle output (%s)",
  (status) => {
    const turn: TurnModel = { id: "launch", status: "inProgress", items: [] };
    const launch = delegateItem({ turnId: turn.id, status, output: "" });
    render(<ToolCallItem item={launch} turn={turn} live={true} />);
    expect(document.querySelector('[role="img"][data-state="working"]')).not.toBeNull();
    expect(screen.getByTestId("subagent-row").dataset.kind).toBe("running");
  },
);

test("unknown lifecycle is unavailable, never a human question, even collapsed", async () => {
  const turn: TurnModel = { id: "unknown", status: "completed", items: [] };
  const unknown = delegateItem({
    turnId: turn.id,
    output: JSON.stringify({ delegate_id: "dlg_unknown", status: "unknown" }),
  });
  const user = userEvent.setup();
  render(<ToolCallItem item={unknown} turn={turn} live={false} />);
  expect(document.querySelector('[role="img"][data-state="needs-you"]')).toBeNull();
  // Expanded at settle: the card's merged status line carries the word.
  const row = screen.getByTestId("subagent-row");
  expect(within(row).getByTestId("delegate-status-word").dataset.kind).toBe("unknown");
  expect(screen.queryByTestId("delegate-lifecycle")).toBeNull();
  await user.click(screen.getByTestId("tool-row").querySelector("button[aria-expanded]")!);
  expect(screen.queryByTestId("subagent-row")).toBeNull();
  expect(document.querySelector('[role="img"][data-state="needs-you"]')).toBeNull();
  expect(screen.getByTestId("delegate-lifecycle").dataset.kind).toBe("unknown");
});

test("resolveRowKey: prefers delegateId, then the fallback", () => {
  expect(resolveRowKey("dlg_1", "call_1")).toBe(resolveRowKey("dlg_1", "call_2"));
  expect(resolveRowKey(undefined, "call_1")).toBe("call:call_1");
  expect(resolveRowKey(undefined, "call_1")).not.toBe(resolveRowKey("dlg_1", "call_1"));
  // The per-kind prefix is what stops a delegate id colliding with an unrelated
  // call id that happens to be the same raw string.
  expect(resolveRowKey("x", "f")).not.toBe(resolveRowKey(undefined, "x"));
});

test("rowFromDelegateItem uses stable delegate_id and rejects activation-only job_id", () => {
  const stable = rowFromDelegateItem(
    delegateItem({
      callId: "call_stable",
      argumentsJSON: JSON.stringify({ prompt: "inspect" }),
      output: JSON.stringify({
        delegate_id: "dlg_stable",
        status: "running",
        transcript_ref: "local:sess_child",
      }),
    }),
  );
  expect(stable).toMatchObject({
    rowKey: "dlg:dlg_stable",
    row: { delegateId: "dlg_stable", transcriptRef: "local:sess_child" },
  });
  expect(stable?.row).not.toHaveProperty("jobId");

  expect(
    rowFromDelegateItem(
      delegateItem({
        callId: "call_legacy",
        argumentsJSON: JSON.stringify({ prompt: "legacy" }),
        output: JSON.stringify({ job_id: "job_legacy", status: "running" }),
      }),
    ),
  ).toBeNull();
});

test("an empty delegate_id counts as absent - no card, the standalone status line stays", () => {
  // str() returns the empty string for "", so the card gate must test
  // truthiness, not just presence: a receipt with an empty id is
  // activation-only, exactly like one with no id at all.
  expect(delegateOutputHasCard({ delegate_id: "" })).toBe(false);
  expect(
    rowFromDelegateItem(delegateItem({ output: JSON.stringify({ delegate_id: "", status: "running" }) })),
  ).toBeNull();
  expect(delegateOutputHasCard({ delegate_id: "dlg_1" })).toBe(true);
  expect(delegateOutputHasCard(undefined)).toBe(true);
});

// --- delegate descriptor: summary ----------------------------------------

test("delegate: summary is the human description", () => {
  const d = toolRendererFor("delegate");
  const args = JSON.stringify({ prompt: "Run the full test suite and report back" });
  expect(d.summary(delegateItem({ description: "Testing delegation", argumentsJSON: args }))).toBe(
    "Testing delegation",
  );
});

test("delegate: delegated task text is not used for the row summary", () => {
  const d = toolRendererFor("delegate");
  const longTask = "x".repeat(100);
  const args = JSON.stringify({ prompt: longTask });
  expect(d.summary(delegateItem({ description: "Testing delegation", argumentsJSON: args }))).toBe(
    "Testing delegation",
  );
});

test("two delegate ToolCallItems each retain their own card and open action", () => {
  const turn: TurnModel = { id: "turn_two_delegates", status: "completed", items: [] };
  const first = delegateItem({
    id: "d1",
    turnId: turn.id,
    callId: "call_d1",
    description: "first delegate",
    argumentsJSON: JSON.stringify({ prompt: "first child" }),
    output: JSON.stringify({ delegate_id: "dlg_1", status: "running", transcript_ref: "ref_child_1" }),
  });
  const second = delegateItem({
    id: "d2",
    turnId: turn.id,
    callId: "call_d2",
    description: "second delegate",
    argumentsJSON: JSON.stringify({ prompt: "second child" }),
    output: JSON.stringify({ delegate_id: "dlg_2", status: "running", transcript_ref: "ref_child_2" }),
  });
  render(
    <>
      <ToolCallItem item={first} turn={turn} live={false} sessionRef="ref_parent" />
      <ToolCallItem item={second} turn={turn} live={false} sessionRef="ref_parent" />
    </>,
  );

  const toolRows = screen.getAllByTestId("tool-call-item");
  expect(toolRows).toHaveLength(2);
  expect(within(toolRows[0]!).getAllByTestId("subagent-row")).toHaveLength(1);
  expect(within(toolRows[1]!).getAllByTestId("subagent-row")).toHaveLength(1);
  expect(within(toolRows[0]!).getByRole("button", { name: "Open conversation" })).toBeTruthy();
  expect(within(toolRows[1]!).getByRole("button", { name: "Open conversation" })).toBeTruthy();
});

test("a completed launch can have a running child owned by the current stable projection", () => {
  threadsStore.setState({
    threads: new Map([
      [
        "parent",
        {
          delegates: [{ delegateId: "dlg_current", status: "running", outcome: "completed", terminal: false }],
        } as ThreadModel,
      ],
    ]),
  });
  const turn: TurnModel = { id: "current", status: "completed", items: [] };
  const item: ItemModel = {
    id: "launch",
    turnId: turn.id,
    type: "commandExecution",
    toolName: "delegate",
    text: "",
    status: "completed",
    output: JSON.stringify({ delegate_id: "dlg_current", status: "completed" }),
  };
  render(createElement(ToolCallItem, { item, turn, live: false, sessionRef: "parent" }));
  expect(screen.getByTestId("subagent-row").dataset.kind).toBe("running");
  expect(screen.getByRole("img", { name: "Working" })).toBeTruthy();
});

test("delegate cards with the same ids read stable status only from their own session", () => {
  const done = {
    delegateId: "dlg_shared",
    status: "idle",
    outcome: "completed",
    terminal: true,
    projectionRevision: 1,
  } as EvenerDelegateInfo;
  const failed = {
    delegateId: "dlg_shared",
    status: "idle",
    outcome: "failed",
    terminal: true,
    projectionRevision: 1,
  } as EvenerDelegateInfo;
  threadsStore.setState((state) => ({
    threads: new Map(state.threads)
      .set("session_a", { delegates: [done] } as ThreadModel)
      .set("session_b", { delegates: [failed] } as ThreadModel),
  }));

  const turn: TurnModel = { id: "turn_shared", status: "completed", items: [] };
  const delegate: ItemModel = {
    id: "item_a",
    turnId: turn.id,
    type: "commandExecution",
    toolName: "delegate",
    callId: "call_a",
    text: "",
    description: "Shared delegate",
    argumentsJSON: JSON.stringify({ prompt: "shared task" }),
    output: JSON.stringify({ delegate_id: "dlg_shared", status: "running" }),
  };
  render(
    createElement(
      Fragment,
      null,
      createElement(ToolCallItem, { item: delegate, turn, live: false, sessionRef: "session_a" }),
      createElement(ToolCallItem, {
        item: { ...delegate, id: "item_b", callId: "call_b" },
        turn,
        live: false,
        sessionRef: "session_b",
      }),
    ),
  );

  const [cardA, cardB] = screen.getAllByTestId("subagent-row");
  expect(within(cardA!).getByText("Status: done")).toBeTruthy();
  expect(within(cardB!).getByText("Status: failed")).toBeTruthy();
});

// --- row content ----------------------------------------------------------

// Approved editorial specification §Delegates: invocation timestamps are not
// child runtime. Stable projection timing is tested independently below.
test("a settled delegate never presents the launch-call duration as child runtime", () => {
  const d = toolRendererFor("delegate");
  const Body = d.body!;
  const startedMs = 1_700_000_000_000; // 2023-11-14T22:13:20Z — a realistic epoch-ms
  const settled = delegateItem({
    id: "d_done",
    callId: "call_done",
    argumentsJSON: JSON.stringify({ prompt: "did the thing" }),
    output: JSON.stringify({ delegate_id: "job_d", status: "completed", transcript_ref: "ref_d" }),
    startedAt: new Date(startedMs).toISOString(),
    completedAt: new Date(startedMs + 12_000).toISOString(),
  });
  render(<Body item={settled} live={false} />);
  const row = screen.getByTestId("subagent-row");
  expect(within(row).getByTestId("subagent-stats").dataset.clockMs).toBeUndefined();
});

test("a failed card carries the danger rail itself - there is no module chrome to average it away", () => {
  const d = toolRendererFor("delegate");
  const Body = d.body!;
  const failed = delegateItem({
    id: "d_fail",
    callId: "call_fail",
    argumentsJSON: JSON.stringify({ prompt: "will fail" }),
    output: JSON.stringify({ delegate_id: "job_f", status: "failed", transcript_ref: "ref_f", reason: "build error" }),
  });
  seedCurrentDelegate("ref_current", "job_f", "failed", "build error", { transcriptRef: "ref_f" });
  render(<Body item={failed} live={false} sessionRef="ref_current" />);
  const row = screen.getByTestId("subagent-row");
  expect(row.dataset.kind).toBe("failed");
  // The folded quote IS the failure reason, verbatim, ✕-marked - the exception
  // earns the explanation without a click.
  expect(within(row).getByTestId("subagent-quote").textContent).toBe("✕ build error");
});

// The hub's reason is a code; a failed card leads with the run's cause, else
// the code in words (#3327).
test.each([
  ["failed", { error: "provider returned 500" }, "✕ provider returned 500"],
  ["runtime_lost", {}, "✕ runtime lost"],
])("a failed card with reason %s says the ending in words", (reason, overrides, quote) => {
  const d = toolRendererFor("delegate");
  const Body = d.body!;
  const failed = delegateItem({
    id: "d_fail",
    callId: "call_fail",
    argumentsJSON: JSON.stringify({ prompt: "will fail" }),
    output: JSON.stringify({ delegate_id: "job_f", status: "failed", transcript_ref: "ref_f", reason }),
  });
  seedCurrentDelegate("ref_current", "job_f", "failed", reason, { ...overrides, transcriptRef: "ref_f" });
  render(<Body item={failed} live={false} sessionRef="ref_current" />);
  expect(within(screen.getByTestId("subagent-row")).getByTestId("subagent-quote").textContent).toBe(quote);
});

// With no stable delegate to read, the card and its launch receipt read the
// tool output's reason, a code too: both say it in words, never snake_case
// (#3375 review).
test("a failed card with no stable delegate says the tool output's reason code in words", () => {
  const d = toolRendererFor("delegate");
  const Body = d.body!;
  const failed = delegateItem({
    id: "d_fail_raw",
    callId: "call_fail_raw",
    argumentsJSON: JSON.stringify({ prompt: "will fail" }),
    output: JSON.stringify({
      delegate_id: "job_raw",
      status: "failed",
      transcript_ref: "ref_raw",
      reason: "runtime_lost",
    }),
  });
  render(<Body item={failed} live={false} />);
  const row = screen.getByTestId("subagent-row");
  expect(within(row).getByTestId("subagent-quote").textContent).toContain("runtime lost");
  expect(row.textContent).not.toContain("runtime_lost");
});

// 3zf8: a child deliberately killed with job_stop (or reconciled to
// stopped/runtime_lost after a hub restart - agent/internal/jobstore/
// reconcile.go) must never render byte-identical to one that finished its
// task cleanly - same glyph, same tone, same label was the exact defect.
// Nothing broke, so it's still not "failed", but it is not "done" either.
test("3zf8: a cancelled child gets its own distinct stopped kind", () => {
  const d = toolRendererFor("delegate");
  const Body = d.body!;
  const stopped = delegateItem({
    id: "d_stopped",
    callId: "call_stopped",
    argumentsJSON: JSON.stringify({ prompt: "misbehaving, killed" }),
    output: JSON.stringify({ delegate_id: "job_stopped", status: "cancelled", transcript_ref: "ref_stopped" }),
  });
  seedCurrentDelegate("ref_current", "job_stopped", "cancelled", undefined, { transcriptRef: "ref_stopped" });
  render(<Body item={stopped} live={false} sessionRef="ref_current" />);
  const row = screen.getByTestId("subagent-row");
  expect(row.dataset.kind).toBe("stopped");
  // The card is headless - no tag, no task text inside; identity lives on the
  // delegate's own tool row.
  expect(within(row).queryByTestId("subagent-tag")).toBeNull();
});

// --- open-transcript action -----------------------------------------------

function delegateWithTranscriptRef(ref: string): ItemModel {
  return delegateItem({
    id: "d_ref",
    callId: "call_ref",
    argumentsJSON: JSON.stringify({ prompt: "has a transcript" }),
    output: JSON.stringify({ delegate_id: "job_ref", status: "running", transcript_ref: ref }),
  });
}

test("opening the conversation takes the plain full-screen main slot (mobile / no dockview host)", async () => {
  registerDockviewApi(null); // StackHost registers no api - the mobile signal
  const user = userEvent.setup();
  const turn: TurnModel = { id: "turn_open_mobile", status: "completed", items: [] };
  render(
    <ToolCallItem
      item={{ ...delegateWithTranscriptRef("ref_child_open"), turnId: turn.id }}
      turn={turn}
      live={false}
    />,
  );
  const button = screen.getByRole("button", { name: "Open conversation" });
  expect(button.textContent).toBe(""); // the one icon-only form: no visible words
  expect(button.querySelector("svg")).toBeTruthy();
  expect(button.getAttribute("aria-label")).toBeTruthy();
  await user.click(button);
  const panes = workspaceStore.getState().panes;
  // The row opens the child's live conversation pane - the read-only
  // transcript surface no longer exists - against the child's own ref.
  const opened = panes.find((p) => p.type === "session");
  expect(opened?.params).toEqual({ ref: "ref_child_open" });
  // Slots are desktop geometry; StackHost has no groups and shows the focused
  // pane full-screen, so the first-pane-takes-main rule is all that applies.
  expect(opened?.slot).toBe("main");
  // The read-only pane is gone from the product: nothing opens one.
  expect(panes.some((p) => p.type === "transcript")).toBe(false);
});

test("opening the conversation lands in the secondary group, not the main one (desktop host present)", async () => {
  registerDockviewApi(fakeApi());
  // The main slot already holds the pane being read.
  workspaceStore.getState().openPane("session", { ref: "ref_parent_view" });
  const user = userEvent.setup();
  const turn: TurnModel = { id: "turn_open_desktop", status: "completed", items: [] };
  render(
    <ToolCallItem
      item={{ ...delegateWithTranscriptRef("ref_child_open"), turnId: turn.id }}
      turn={turn}
      live={false}
    />,
  );
  await user.click(screen.getByRole("button", { name: /open conversation/i }));
  const opened = workspaceStore
    .getState()
    .panes.find((p) => p.type === "session" && (p.params as { ref?: unknown }).ref === "ref_child_open");
  expect(opened?.params).toEqual({ ref: "ref_child_open" });
  // The main slot already holds the pane being read, so this lands beside it
  // rather than replacing it - which is what "open conversation" means here.
  expect(opened?.slot).toBe("secondary");
});

test("kata 0pzz: opening the conversation keeps the enclosing session as the reader's return target", async () => {
  registerDockviewApi(fakeApi());
  const user = userEvent.setup();
  const turn: TurnModel = { id: "turn_open_parentref", status: "completed", items: [] };
  render(
    <ToolCallItem
      item={{ ...delegateWithTranscriptRef("ref_child_open"), turnId: turn.id }}
      turn={turn}
      live={false}
      sessionRef="ref_parent_session"
    />,
  );
  await user.click(screen.getByRole("button", { name: /open conversation/i }));
  // The conversation pane no longer carries a parentRef param; the return path
  // lives in the workspace instead: with no main pane to destroy, the funnel
  // places the enclosing session in main and the child opens beside it, so
  // the reader always has the enclosing session to go back to.
  const opened = workspaceStore
    .getState()
    .panes.find((p) => p.type === "session" && (p.params as { ref?: unknown }).ref === "ref_child_open");
  expect(opened?.params).toEqual({ ref: "ref_child_open" });
  expect(workspaceStore.getState().mainPane()).toMatchObject({
    type: "session",
    params: { ref: "ref_parent_session" },
  });
  expect(opened?.slot).toBe("secondary");
});

test("kata 0pzz: with no enclosing session ref available the conversation still opens (no crash)", async () => {
  registerDockviewApi(fakeApi());
  const user = userEvent.setup();
  const turn: TurnModel = { id: "turn_open_noparent", status: "completed", items: [] };
  render(
    <ToolCallItem
      item={{ ...delegateWithTranscriptRef("ref_child_open"), turnId: turn.id }}
      turn={turn}
      live={false}
    />,
  );
  await user.click(screen.getByRole("button", { name: /open conversation/i }));
  const opened = workspaceStore.getState().panes.find((p) => p.type === "session");
  expect(opened?.params).toEqual({ ref: "ref_child_open" });
});

test("no open-conversation button when the row has no transcriptRef yet", () => {
  const noRef = delegateItem({
    id: "d_noref",
    callId: "call_noref",
    argumentsJSON: JSON.stringify({ prompt: "no ref yet" }),
    output: "",
  });
  const turn: TurnModel = { id: "turn_noref", status: "completed", items: [] };
  render(<ToolCallItem item={{ ...noRef, turnId: turn.id }} turn={turn} live={false} />);
  expect(screen.queryByRole("button", { name: /open conversation/i })).toBeNull();
});

// yt2q §4.4: the child-transcript link must be available while the subagent is
// still RUNNING, not gated on the child being done - the opened pane watches
// the live child thread.
test("a still-running row (with a transcriptRef) offers Open conversation, not gated on the child being done", () => {
  const running = delegateItem({
    id: "d_run_link",
    callId: "call_run_link",
    argumentsJSON: JSON.stringify({ prompt: "still running" }),
    output: JSON.stringify({ delegate_id: "job_rl", status: "running", transcript_ref: "ref_run_link" }),
  });
  const turn: TurnModel = { id: "turn_run_link", status: "inProgress", items: [] };
  render(<ToolCallItem item={{ ...running, turnId: turn.id }} turn={turn} live={true} />);
  const tool = screen.getByTestId("tool-call-item");
  expect(tool.querySelector('[role="img"][data-state="working"]')).not.toBeNull(); // genuinely still running
  expect(within(tool).getByRole("button", { name: /open conversation/i })).toBeTruthy();
});

// --- expanded card: disclosure + Mandate / Activity / Summary (qb8e, tv5k) -

// A child thread/read that carries a real Activity feed (two tool-call items
// with a `description` intent) plus a final agentMessage summary - but ONLY
// when the caller asked for turns. A lean (includeTurns:false) read returns
// none, so a passing Activity/Summary assertion proves the expanded card's
// watch upgraded to { includeTurns: true } (Task 9's Option B), not that the
// lean row-dot watch happened to carry them.
function childThreadRead(params: unknown, childStatus: string) {
  const includeTurns = (params as { includeTurns: boolean }).includeTurns;
  return {
    thread: {
      id: "thr_child",
      sessionId: "sess_child",
      preview: "",
      ephemeral: false,
      modelProvider: "anthropic/claude-sonnet-4-5",
      createdAt: 1000,
      updatedAt: 1000,
      status: { type: childStatus },
      cwd: "/tmp",
      cliVersion: "1.0.0",
      source: "evener",
      evener: { ref: (params as { ref: string }).ref, capabilities: {} as never, queue: { revision: 0 } },
      turns: includeTurns
        ? [
            {
              id: "turn_c1",
              status: "completed",
              itemsView: "full",
              items: [
                {
                  id: "item_act_1",
                  turnId: "turn_c1",
                  type: "commandExecution",
                  toolName: "shell",
                  callId: "ca1",
                  description: "step one",
                  status: "completed",
                },
                {
                  id: "item_act_2",
                  turnId: "turn_c1",
                  type: "commandExecution",
                  toolName: "shell",
                  callId: "ca2",
                  description: "step two",
                  status: "completed",
                },
                {
                  // A whitespace-only description is ABSENCE, not a step - the
                  // same rule the main transcript's tool row applies
                  // (ToolRow.tsx's statedIntentOf, shared by both surfaces).
                  // A truthiness filter here would count it and the two
                  // surfaces would disagree about whether it exists.
                  id: "item_act_blank",
                  turnId: "turn_c1",
                  type: "commandExecution",
                  toolName: "shell",
                  callId: "ca3",
                  description: "   ",
                  status: "completed",
                },
                { id: "item_msg", turnId: "turn_c1", type: "agentMessage", text: "all done", status: "completed" },
              ],
            },
          ]
        : [],
    },
  };
}

// Mounts a delegate card against one scripted child thread: the card tests
// differ in the child history they serve and the launch receipt they render.
function mountDelegateCard({
  child,
  item,
  now,
}: {
  child: RequestHandler<"thread/read">;
  item: ItemModel;
  now?: number;
}) {
  const fake = new FakeClient("ready");
  fake.on("thread/read", child);
  connectionStore.getState().connect(fake);
  const Body = toolRendererFor("delegate").body!;
  const card = <Body item={item} live={false} />;
  render(now === undefined ? card : <SessionNowContext.Provider value={now}>{card}</SessionNowContext.Provider>);
}

test("mounted delegate cards only watch child history while in view", async () => {
  vi.stubGlobal("IntersectionObserver", ActivityBoundaryObserver);
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://test/rpc", socketFactory: () => socket });
  const requests = (method: string) =>
    socket.sent.map((data) => JSON.parse(data)).filter((msg) => msg.method === method);
  const reads = () => requests("evener/thread/history/read");
  try {
    const ready = client.connect();
    socket.open();
    await ready;
    connectionStore.getState().connect(client);
    const turn: TurnModel = { id: "turn_1", status: "completed", items: [] };
    const children = Array.from({ length: 16 }, (_, i) =>
      delegateItem({
        id: `item_${i}`,
        callId: `call_${i}`,
        output: JSON.stringify({ delegate_id: `dlg_${i}`, status: "running", transcript_ref: `local:child_${i}` }),
      }),
    );
    render(children.map((child) => <ToolCallItem key={child.id} item={child} turn={turn} live={false} />));
    expect(screen.getAllByTestId("subagent-row")).toHaveLength(children.length);
    expect(reads()).toHaveLength(0);

    const last = ActivityBoundaryObserver.latest();
    await act(async () => last.emit(true));
    expect(reads()).toHaveLength(1);
    const [{ id, params }] = reads();
    expect(params).toMatchObject({ ref: "local:child_15", includeTurns: true, subscribe: true });
    const result = { ...childThreadRead(params, "active"), servedFrom: "live-daemon", asOf: new Date(0).toISOString() };
    await act(async () => socket.receive({ id, result }));
    expect(screen.getByTestId("subagent-quote").isConnected).toBe(true);
    const row = screen.getAllByTestId("subagent-row").at(-1)!;
    await openRecentActivity(userEvent.setup(), row);
    const lines = within(row).getAllByRole("listitem");
    expect(lines).toHaveLength(3);
    await act(async () => last.emit(true));
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    const releases = requests("thread/unsubscribe");
    expect(releases.map((msg) => msg.params.ref)).toEqual([params.ref]);
    socket.receive({ id: releases[0].id, result: {} });
    expect(lines.every((line) => line.isConnected)).toBe(true);

    await act(async () => last.emit(false));
    await act(async () => last.emit(true));
    expect(reads()).toHaveLength(1);
    visibility.mockRestore();
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    expect(reads().map((msg) => msg.params.ref)).toEqual([params.ref, params.ref]);
    expect(lines.every((line) => line.isConnected)).toBe(true);
    await act(async () => last.emit(false));
    await act(async () => socket.receive({ id: reads()[1].id, result }));
    expect(requests("thread/unsubscribe")).toHaveLength(2);
    cleanup();
    await act(async () => last.emit(true));
    expect(reads()).toHaveLength(2);
  } finally {
    cleanup();
    client.close();
    ActivityBoundaryObserver.reset();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  }
});

test.each(["running", "completed"])(
  "a historical %s receipt preserves child reports without inventing current body lifecycle",
  async (status) => {
    const receipt = delegateItem({
      output: JSON.stringify({ delegate_id: "dlg_old", status, transcript_ref: "local:old_child" }),
    });
    mountDelegateCard({ child: (params) => childThreadRead(params, "active"), item: receipt });
    const row = screen.getByTestId("subagent-row");
    expect((await within(row).findByTestId("subagent-quote")).textContent).toBe("all done");
    expect(row.dataset.kind).toBe("unknown");
    const user = userEvent.setup();
    await user.click(within(row).getByRole("button", { name: "Show recent activity" }));
    expect(within(row).getByTestId("subagent-receipt").textContent).toContain(`Launch receipt: ${status}`);
    expect(
      within(row)
        .getAllByRole("listitem")
        .map((li) => li.textContent),
    ).toEqual(["step one", "step two", "all done"]);
  },
);

test("a folded card quotes the child's newest own words from the full event stream - verbatim, no quote-mark dressing", async () => {
  const running = delegateItem({
    id: "d_quote",
    callId: "call_quote",
    argumentsJSON: JSON.stringify({ prompt: "audit the reducer" }),
    output: JSON.stringify({ delegate_id: "job_q", status: "running", transcript_ref: "ref_quote_child" }),
  });
  mountDelegateCard({ child: (params) => childThreadRead(params, "active"), item: running });

  const row = screen.getByTestId("subagent-row");
  // The newest child-authored line overall is its final agent message. The
  // card quotes it verbatim: no added quotation marks, no paraphrase.
  const quote = await within(row).findByTestId("subagent-quote");
  expect(quote.textContent).toBe("all done");
  expect(quote.textContent).not.toMatch(/[“”"]/);
  expect(quote.tagName).toBe("EM");
});

test("the folded quote prefers the child's stated intent for its latest tool use, never the action", async () => {
  const child: RequestHandler<"thread/read"> = (params) => {
    const base = childThreadRead(params, "active");
    if ((params as { includeTurns: boolean }).includeTurns) {
      base.thread.turns[0]!.items = [
        {
          id: "item_latest_use",
          turnId: "turn_c1",
          type: "commandExecution",
          toolName: "shell",
          callId: "ca_latest",
          description: "Tracing the hook dispatch path",
          argumentsJSON: JSON.stringify({ command: "rg -n hookDispatch agent/" }),
          status: "completed",
        },
      ] as never;
    }
    return base;
  };

  const running = delegateItem({
    id: "d_intent",
    callId: "call_intent",
    argumentsJSON: JSON.stringify({ prompt: "quote my latest tool use" }),
    output: JSON.stringify({ delegate_id: "job_intent", status: "running", transcript_ref: "ref_intent_child" }),
  });
  mountDelegateCard({ child, item: running });

  const quote = await within(screen.getByTestId("subagent-row")).findByTestId("subagent-quote");
  // The stated intent is the quote - the tool name and the command it ran
  // (the action) never surface on the folded card.
  expect(quote.textContent).toBe("Tracing the hook dispatch path");
  expect(quote.textContent).not.toContain("rg -n");
  expect(quote.textContent).not.toContain("shell");
});

test("expanding a card lists recent quotes - intents plain, messages italic - each with its runtime and timestamp", async () => {
  const child: RequestHandler<"thread/read"> = (params) => {
    const base = childThreadRead(params, "active");
    if ((params as { includeTurns: boolean }).includeTurns) {
      const items = base.thread.turns[0]!.items as { startedAt?: string; completedAt?: string }[];
      // Step one: 6s starting at a fixed local wall-clock moment.
      items[0]!.startedAt = new Date(2026, 7, 20, 9, 41, 2).toISOString();
      items[0]!.completedAt = new Date(2026, 7, 20, 9, 41, 8).toISOString();
    }
    return base;
  };

  const running = delegateItem({
    id: "d_quotes",
    callId: "call_quotes",
    argumentsJSON: JSON.stringify({ prompt: "audit the reducer" }),
    output: JSON.stringify({ delegate_id: "job_qs", status: "running", transcript_ref: "ref_quotes_child" }),
  });
  // A fixed reference instant 70s after the stamped step (same calendar day),
  // so the relative time is deterministic and the absolute stays time-only.
  const stepStart = new Date(2026, 7, 20, 9, 41, 2);
  const fixedNow = new Date(2026, 7, 20, 9, 42, 12).getTime();
  const absStart = new Intl.DateTimeFormat("en", {
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false,
  }).format(stepStart);
  const user = userEvent.setup();
  mountDelegateCard({ child, item: running, now: fixedNow });

  const row = screen.getByTestId("subagent-row");
  await user.click(within(row).getByRole("button", { name: /show recent activity/i }));
  const quotes = await within(row).findByTestId("subagent-quotes");
  const items = within(quotes).getAllByRole("listitem") as HTMLLIElement[];
  // Two real steps plus the final message; the whitespace-only description
  // contributed no quote (the same statedIntentOf rule the old feed used).
  expect(items).toHaveLength(3);
  // The activity feed is a sequence, not an enumeration: no <li> carries an
  // ordinal value attribute, so the "72. 73. …" numbering is gone.
  expect(items.every((li) => li.getAttribute("value") === null)).toBe(true);

  // Each stamped quote shows its per-step runtime and a relative start time
  // (the absolute instant is the <time title> hover), never a wall-clock
  // string in the visible text. absStart mirrors the widget's own formatter,
  // so the assertion is timezone-independent.
  const time0 = items[0]!.querySelector("time");
  expect(time0).not.toBeNull();
  expect(time0!.getAttribute("title")).toBe(absStart);
  expect(items[0]!.textContent).toContain("step one");
  expect(items[0]!.textContent).toContain("6s");
  expect(items[0]!.textContent).toContain("1m ago");
  // Unstamped quotes render no runtime or timestamp segment rather than a guess.
  expect(items[1]!.textContent).toBe("step two");
  expect(items[1]!.querySelector("time")).toBeNull();

  // Expanded activity retains source-specific treatment.
  expect(items[2]!.querySelector("em")?.textContent).toBe("all done");
  expect(items[0]!.querySelector("em")).toBeNull();
});

test("an expanded card with no child activity yet says so instead of rendering an empty list", async () => {
  const Body = toolRendererFor("delegate").body!;
  const running = delegateItem({
    id: "d_empty_quotes",
    callId: "call_empty_quotes",
    argumentsJSON: JSON.stringify({ prompt: "just spawned" }),
    output: JSON.stringify({ delegate_id: "job_eq", status: "running" }),
  });
  const user = userEvent.setup();
  render(<Body item={running} live={false} />);

  const row = screen.getByTestId("subagent-row");
  await user.click(within(row).getByRole("button", { name: /show recent activity/i }));
  const quotes = await within(row).findByTestId("subagent-quotes");
  expect(within(quotes).getByTestId("empty-state").dataset.reason).toBe("unavailable");
  expect(within(quotes).queryAllByRole("listitem")).toHaveLength(0);
});

test("a closed card with no child activity yet says so through the shared empty state", () => {
  const Body = toolRendererFor("delegate").body!;
  const running = delegateItem({
    id: "d_closed_empty_quotes",
    callId: "call_closed_empty_quotes",
    argumentsJSON: JSON.stringify({ prompt: "just spawned" }),
    output: JSON.stringify({ delegate_id: "job_ceq", status: "running", transcript_ref: "ref_closed_empty" }),
  });
  threadsStore.setState((state) => ({
    watchedThreads: new Map(state.watchedThreads).set("ref_closed_empty", { turns: [] } as unknown as ThreadModel),
  }));
  render(<Body item={running} live={false} />);
  const empty = screen.getByTestId("subagent-quotes-empty");
  expect(within(empty).getByTestId("empty-state").dataset.reason).toBe("empty");
});

// mhcf: a child thread/read fixture with MANY intent-bearing steps.
// childThreadRead above hard-codes exactly two real steps - useful for the
// Mandate/Activity/Summary shape, but far too few to exercise a cap. `status`
// is fixed "active" (childRunning: true) so the same fixture also exercises
// the live-step emphasis.
function manyStepsThreadRead(params: unknown, stepCount: number) {
  const includeTurns = (params as { includeTurns: boolean }).includeTurns;
  const items = [];
  for (let n = 1; n <= stepCount; n++) {
    items.push({
      id: `item_step_${n}`,
      turnId: "turn_c1",
      type: "commandExecution",
      toolName: "shell",
      callId: `ca${n}`,
      description: `step ${n}`,
      status: "completed",
    });
  }
  return {
    thread: {
      id: "thr_child",
      sessionId: "sess_child",
      preview: "",
      ephemeral: false,
      modelProvider: "anthropic/claude-sonnet-4-5",
      createdAt: 1000,
      updatedAt: 1000,
      status: { type: "active" },
      cwd: "/tmp",
      cliVersion: "1.0.0",
      source: "evener",
      evener: { ref: (params as { ref: string }).ref, capabilities: {} as never, queue: { revision: 0 } },
      turns: includeTurns ? [{ id: "turn_c1", status: "completed", itemsView: "full", items }] : [],
    },
  };
}

test("mhcf: the Activity feed caps to the 5 most recent steps, not the first 5", async () => {
  const running = delegateItem({
    id: "d_cap",
    callId: "call_cap",
    argumentsJSON: JSON.stringify({ prompt: "long running audit" }),
    output: JSON.stringify({ delegate_id: "job_cap", status: "running", transcript_ref: "ref_cap_child" }),
  });
  const user = userEvent.setup();
  mountDelegateCard({ child: (params) => manyStepsThreadRead(params, 20), item: running });

  const row = screen.getByTestId("subagent-row");
  await user.click(within(row).getByRole("button", { name: /show recent activity/i }));
  const activity = await screen.findByTestId("subagent-quotes");
  expect(within(activity).getAllByRole("listitem")).toHaveLength(5);
  // WHICH five: the most recent (16-20), never the first five.
  for (const n of [16, 17, 18, 19, 20]) expect(within(activity).getByText(`step ${n}`)).toBeTruthy();
  for (const n of [1, 2, 14, 15]) expect(within(activity).queryByText(`step ${n}`)).toBeNull();
});

// A timing annotation is not an action: round_timings items carry an intent-
// like description ("Round timings") that would otherwise flood the feed -
// one per round - and crowd real steps out of the five-slot window. They are
// elided by eventKind, and the remaining steps keep contiguous true ordinals
// (the elided items never counted as steps at all).
test("the Activity feed elides round_timings items and ordinals count only real steps", async () => {
  const child: RequestHandler<"thread/read"> = (params) => {
    const base = manyStepsThreadRead(params, 6);
    const includeTurns = (params as { includeTurns: boolean }).includeTurns;
    if (includeTurns) {
      // Intersperse round_timings items the way the projector emits them:
      // a systemMessage with the round_timings eventKind and a "Round
      // timings" description (internal/appprojector/appwire_projection.go's
      // EventRoundTimings case). The fixture's items array is typed off the
      // tool-call shape manyStepsThreadRead pushes, so widen it for these
      // systemMessage entries.
      (base.thread.turns[0]!.items as object[]).splice(
        2,
        0,
        {
          id: "item_rt_1",
          turnId: "turn_c1",
          type: "systemMessage",
          eventKind: "round_timings",
          description: "Round timings",
          text: "Round 1 total=1.5s llm=1.2s",
          status: "completed",
        },
        {
          id: "item_rt_2",
          turnId: "turn_c1",
          type: "systemMessage",
          eventKind: "round_timings",
          description: "Round timings",
          text: "Round 2 total=1.4s llm=1.1s",
          status: "completed",
        },
      );
    }
    return base;
  };

  const running = delegateItem({
    id: "d_rt",
    callId: "call_rt",
    argumentsJSON: JSON.stringify({ prompt: "timing audit" }),
    output: JSON.stringify({ delegate_id: "job_rt", status: "running", transcript_ref: "ref_rt_child" }),
  });
  const user = userEvent.setup();
  mountDelegateCard({ child, item: running });

  const row = screen.getByTestId("subagent-row");
  await user.click(within(row).getByRole("button", { name: /show recent activity/i }));
  const activity = await screen.findByTestId("subagent-quotes");
  expect(within(activity).queryByText("Round timings")).toBeNull();
  const items = within(activity).getAllByRole("listitem") as HTMLLIElement[];
  // Six real steps, capped to the five most recent (2-6); the two
  // round_timings items never entered the count, so ordinals run 2..6, not
  // 4..8.
  expect(items.map((li) => li.textContent)).toEqual(["step 2", "step 3", "step 4", "step 5", "step 6"]);
  // No ordinals: the feed is unnumbered, so no <li> carries a value attribute.
  expect(items.every((li) => li.getAttribute("value") === null)).toBe(true);
});

test("dr7e: no Job detail section renders when no exhaustion fields are set", async () => {
  const d = toolRendererFor("delegate");
  const Body = d.body!;
  const settled = delegateItem({
    id: "d_noexhaust",
    callId: "call_noexhaust",
    argumentsJSON: JSON.stringify({ prompt: "quick task" }),
    output: JSON.stringify({ delegate_id: "job_noex", status: "completed" }),
  });
  const user = userEvent.setup();
  render(<Body item={settled} live={false} />);

  const row = screen.getByTestId("subagent-row");
  await openRecentActivity(user, row);
  expect(screen.queryByTestId("subagent-job-detail")).toBeNull();
});

// Pins the dropped "Job resumable" line staying dropped, and the exhaustion
// evidence that explains an "Exhausted" lifecycle staying visible.
test("a resumable delegate renders no Job section; exhaustion evidence still renders alone", async () => {
  const Body = toolRendererFor("delegate").body!;
  const user = userEvent.setup();

  // Resumable on the stable projection: the dropped section rendered
  // "Resumable" from exactly this shape.
  seedCurrentDelegate("ref_job", "dlg_job", "running", undefined, { resumable: true });
  const resumable = delegateItem({
    id: "d_job_resumable",
    callId: "call_job_resumable",
    argumentsJSON: JSON.stringify({ prompt: "resumable child" }),
    output: JSON.stringify({ delegate_id: "dlg_job", status: "running", transcript_ref: "local:child" }),
  });
  const { unmount } = render(<Body item={resumable} live={false} sessionRef="ref_job" />);
  let row = screen.getByTestId("subagent-row");
  await openRecentActivity(user, row);
  expect(screen.queryByTestId("subagent-job-detail")).toBeNull();
  unmount();

  // Exhaustion evidence on the launch receipt (no stable projection): the
  // section renders the budget and nothing else.
  const exhausted = delegateItem({
    id: "d_job_exhaustion",
    callId: "call_job_exhaustion",
    argumentsJSON: JSON.stringify({ prompt: "budgeted child" }),
    output: JSON.stringify({
      delegate_id: "dlg_budget",
      status: "exhausted",
      resumable: true,
      exhaustion_budget: "3",
      exhaustion_limit: 3,
    }),
  });
  render(<Body item={exhausted} live={false} />);
  row = screen.getByTestId("subagent-row");
  await openRecentActivity(user, row);
  const detail = within(row).getByTestId("subagent-job-detail");
  expect(within(detail).getByText("Exhaustion budget: 3 of 3")).toBeTruthy();
  // The budget line and its section label, nothing else.
  expect(detail.children).toHaveLength(2);
});

// --- stats line: turns · calls · tokens · clock ------------------------------

test("the stats line counts the child's turns and tool calls from the full-turns watch, excluding the synthetic prelude turn", async () => {
  const child: RequestHandler<"thread/read"> = (params) => {
    const base = childThreadRead(params, "active");
    if ((params as { includeTurns: boolean }).includeTurns) {
      // The system prelude is not a turn the child took.
      base.thread.turns.unshift({
        id: SYSTEM_PRELUDE_TURN_ID,
        status: "completed",
        itemsView: "full",
        items: [],
      } as never);
    }
    return base;
  };

  const running = delegateItem({
    id: "d_counts",
    callId: "call_counts",
    argumentsJSON: JSON.stringify({ prompt: "count my work" }),
    output: JSON.stringify({ delegate_id: "job_counts", status: "running", transcript_ref: "ref_counts_child" }),
  });
  mountDelegateCard({ child, item: running });

  const row = screen.getByTestId("subagent-row");
  const stats = await within(row).findByTestId("subagent-stats");
  // 1 real turn (the prelude excluded), 3 tool calls (the final agent message
  // is not a call; the blank-intent commandExecution still is).
  await waitFor(() => {
    expect(stats.dataset.turns).toBe("1");
    expect(stats.dataset.calls).toBe("3");
  });
});

test("the stats line singularizes a single turn and a single call", async () => {
  const child: RequestHandler<"thread/read"> = (params) => {
    const base = childThreadRead(params, "active");
    if ((params as { includeTurns: boolean }).includeTurns) {
      base.thread.turns = [
        {
          id: "turn_c1",
          status: "inProgress",
          itemsView: "full",
          items: [
            {
              id: "item_only",
              turnId: "turn_c1",
              type: "commandExecution",
              toolName: "shell",
              callId: "only",
              description: "only step",
              status: "running",
            },
          ],
        },
      ] as never;
    }
    return base;
  };

  const running = delegateItem({
    id: "d_single_counts",
    callId: "call_single_counts",
    argumentsJSON: JSON.stringify({ prompt: "count one thing" }),
    output: JSON.stringify({
      delegate_id: "job_single_counts",
      status: "running",
      transcript_ref: "ref_single_counts",
    }),
  });
  mountDelegateCard({ child, item: running });

  const stats = await within(screen.getByTestId("subagent-row")).findByTestId("subagent-stats");
  await waitFor(() => {
    expect(stats.dataset.turns).toBe("1");
    expect(stats.dataset.calls).toBe("1");
  });
});

// The merged-line tests share one fixture: a watched child (1 turn, 3 calls)
// plus a stable running delegate whose current run began 12s before `now`.
function renderRunningStableDelegate(key: string): HTMLElement {
  const fake = new FakeClient("ready");
  fake.on("thread/read", (params) => childThreadRead(params, "active"));
  connectionStore.getState().connect(fake);
  const now = 1_700_000_221_000;
  seedCurrentDelegate(`parent_${key}`, `dlg_${key}`, "running", undefined, {
    runStartedAt: new Date(now - 12_000).toISOString(),
    transcriptRef: `ref_${key}_child`,
  });

  const Body = toolRendererFor("delegate").body!;
  render(
    <SessionNowContext.Provider value={now}>
      <Body
        item={delegateItem({
          id: `d_${key}`,
          callId: `call_${key}`,
          argumentsJSON: JSON.stringify({ prompt: `fixture ${key}` }),
          output: JSON.stringify({
            delegate_id: `dlg_${key}`,
            status: "running",
            transcript_ref: `ref_${key}_child`,
          }),
        })}
        live={false}
        sessionRef={`parent_${key}`}
      />
    </SessionNowContext.Provider>,
  );
  return screen.getByTestId("subagent-row");
}

test("the card's first line carries the lifecycle word together with turns, calls, and the clock", async () => {
  const row = renderRunningStableDelegate("merged");
  const stats = await within(row).findByTestId("subagent-stats");
  // ONE line: the status word leads, and the counts and run clock ride WITH
  // it rather than on a second line below.
  await waitFor(() => {
    expect(within(stats).getByTestId("delegate-status-word").dataset.kind).toBe("running");
    expect(stats.dataset.turns).toBe("1");
    expect(stats.dataset.calls).toBe("3");
    expect(stats.dataset.clockMs).toBe("12000");
  });
  const order = [...stats.querySelectorAll<HTMLElement>('[data-testid="delegate-status-word"], [data-segment]')].map(
    (part) => part.dataset.segment ?? "status",
  );
  expect(order).toEqual(["status", "turns", "calls", "clock"]);
});

test("the stats line's separators are decoration", async () => {
  const row = renderRunningStableDelegate("separators");
  const stats = await within(row).findByTestId("subagent-stats");
  await waitFor(() => expect(stats.dataset.calls).toBe("3"));
  const separators = [...stats.querySelectorAll("[data-separator]")];
  expect(separators.length).toBeGreaterThan(0);
  for (const separator of separators) {
    expect(separator.getAttribute("aria-hidden")).toBe("true");
  }
});

test("the folded latest-tool-use quote renders below the merged status line", async () => {
  const row = renderRunningStableDelegate("below");
  const stats = within(row).getByTestId("subagent-stats");
  const quote = await within(row).findByTestId("subagent-quote");
  expect(stats.compareDocumentPosition(quote) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
});

test("a running receipt without stable run timing does not invent a child clock", () => {
  const Body = toolRendererFor("delegate").body!;
  const now = 1_700_000_221_000;
  const running = delegateItem({
    id: "d_clock",
    callId: "call_clock",
    argumentsJSON: JSON.stringify({ prompt: "timing me" }),
    output: JSON.stringify({ delegate_id: "job_clock", status: "running" }),
    startedAt: new Date(now - 221_000).toISOString(),
  });
  render(
    <SessionNowContext.Provider value={now}>
      <Body item={running} live={false} />
    </SessionNowContext.Provider>,
  );
  const stats = within(screen.getByTestId("subagent-row")).getByTestId("subagent-stats");
  expect(stats.dataset.clockMs).toBeUndefined();
});

test("resumed work keeps its identity and historical report but uses the current run clock", async () => {
  const fake = new FakeClient("ready");
  fake.on("thread/read", (params) => childThreadRead(params, "idle"));
  connectionStore.getState().connect(fake);
  const now = 1_700_000_221_000;
  const stable = {
    delegateId: "dlg_resumed",
    transcriptRef: "child_resumed",
    status: "running",
    outcome: "exhausted",
    terminal: false,
    runStartedAt: new Date(now - 12_000).toISOString(),
  } as EvenerDelegateInfo;
  threadsStore.setState({ threads: new Map([["parent_resumed", { delegates: [stable] } as ThreadModel]]) });
  const turn: TurnModel = { id: "resumed", status: "completed", items: [] };
  render(
    <SessionNowContext.Provider value={now}>
      <ToolCallItem
        item={delegateItem({
          turnId: turn.id,
          startedAt: new Date(now - 221_000).toISOString(),
          output: JSON.stringify({
            delegate_id: stable.delegateId,
            status: "exhausted",
            transcript_ref: "child_resumed",
          }),
        })}
        turn={turn}
        live={false}
        sessionRef="parent_resumed"
      />
    </SessionNowContext.Provider>,
  );
  const row = screen.getByTestId("subagent-row");
  expect(row.dataset.kind).toBe("running");
  // The card is open, so its merged line carries the word - no standalone div.
  const stats = within(row).getByTestId("subagent-stats");
  expect(within(stats).getByTestId("delegate-status-word").dataset.kind).toBe("running");
  expect(screen.queryByTestId("delegate-lifecycle")).toBeNull();
  expect(stats.dataset.clockMs).toBe("12000");
  expect((await within(row).findByTestId("subagent-quote")).textContent).toBe("all done");
});

test("an expanded card owns the status line - the standalone lifecycle div returns only once collapsed", async () => {
  seedCurrentDelegate("ref_own", "dlg_own", "running");
  const user = userEvent.setup();
  const turn: TurnModel = { id: "turn_own", status: "completed", items: [] };
  render(
    <ToolCallItem
      item={delegateItem({
        id: "d_own",
        turnId: turn.id,
        callId: "call_own",
        description: "Owning my status line",
        argumentsJSON: JSON.stringify({ prompt: "run along" }),
        output: JSON.stringify({ delegate_id: "dlg_own", status: "running", transcript_ref: "local:child" }),
      })}
      turn={turn}
      sessionRef="ref_own"
      live={false}
    />,
  );

  // Expanded (the delegate descriptor auto-opens at settle): the card's merged
  // line carries the status word; the standalone div must not duplicate it.
  const row = screen.getByTestId("subagent-row");
  await waitFor(() =>
    expect(within(within(row).getByTestId("subagent-stats")).getByTestId("delegate-status-word").dataset.kind).toBe(
      "running",
    ),
  );
  expect(screen.queryByTestId("delegate-lifecycle")).toBeNull();

  // Collapsed: the card unmounts and the compact standalone line returns.
  const bodyId = screen.getByTestId("tool-call-body").id;
  await user.click(screen.getByTestId("tool-row").querySelector(`button[aria-controls="${bodyId}"]`)!);
  expect(screen.queryByTestId("subagent-row")).toBeNull();
  expect(screen.getByTestId("delegate-lifecycle").dataset.kind).toBe("running");
});

test("an activation-only receipt keeps the standalone lifecycle line even while the body is open", () => {
  const turn: TurnModel = { id: "turn_activation", status: "completed", items: [] };
  render(
    <ToolCallItem
      item={delegateItem({
        id: "d_activation",
        turnId: turn.id,
        callId: "call_activation",
        argumentsJSON: JSON.stringify({ prompt: "legacy activation-only launch" }),
        output: JSON.stringify({ job_id: "job_activation", status: "running" }),
      })}
      turn={turn}
      live={false}
    />,
  );
  // An activation-only result renders no card, so the open body has nothing
  // to carry the status - the standalone line must stay.
  expect(screen.getByTestId("tool-call-body")).toBeTruthy();
  expect(screen.queryByTestId("subagent-row")).toBeNull();
  expect(screen.getByTestId("delegate-lifecycle").dataset.kind).toBe("unknown");
});

// needsAttention is wake-delivery plumbing (rationale at delegateLifecycleLabel)
// and must never surface. The lifecycle word still owns the row while the
// child's own content status flaps underneath.
test("the stable lifecycle owns the card while child content status changes, and attention never surfaces", async () => {
  const fake = new FakeClient("ready");
  fake.on("thread/read", (params) => childThreadRead(params, "active"));
  connectionStore.getState().connect(fake);

  const stable = {
    delegateId: "dlg_attention",
    transcriptRef: "ref_await_child",
    status: "running",
    outcome: "running",
    terminal: false,
    resumable: true,
    needsAttention: true,
    projectionRevision: 1,
  } as EvenerDelegateInfo;
  threadsStore.setState((state) => ({
    threads: new Map(state.threads).set("ref_attention_parent", { delegates: [stable] } as ThreadModel),
  }));

  const turn: TurnModel = { id: "turn_attention", status: "completed", items: [] };
  const running = delegateItem({
    id: "d_await",
    turnId: turn.id,
    callId: "call_await",
    argumentsJSON: JSON.stringify({ prompt: "needs an answer" }),
    output: JSON.stringify({
      delegate_id: stable.delegateId,
      status: "running",
      transcript_ref: "ref_await_child",
    }),
  });
  render(<ToolCallItem item={running} turn={turn} live={false} sessionRef="ref_attention_parent" />);

  const user = userEvent.setup();
  // Expanded: the card's merged status line owns the lifecycle word; a pending
  // wake adds no second status.
  const stats = screen.getByTestId("subagent-stats");
  expect(within(stats).getByTestId("delegate-status-word").dataset.kind).toBe("running");
  expect(stats.getAttribute("data-attention")).toBeNull();
  expect(screen.queryByTestId("delegate-lifecycle")).toBeNull();
  const bodyId = screen.getByTestId("tool-call-body").id;
  const toggle = screen.getByTestId("tool-row").querySelector(`button[aria-controls="${bodyId}"]`)!;
  await user.click(toggle);
  expect(screen.queryByTestId("subagent-row")).toBeNull();
  expect(screen.getByTestId("delegate-lifecycle").dataset.kind).toBe("running");
  await user.click(toggle);
  const row = screen.getByTestId("subagent-row");
  expect(row.dataset.attention).toBeUndefined();
  expect(row.dataset.kind).toBe("running");
  expect(announced(row).status).toMatch(/\brunning$/);
  expect(within(row).getByTestId("subagent-status-glyph").textContent).toBe("●");

  for (const status of ["idle", "awaiting"]) {
    await act(async () => {
      fake.emitNotification({
        method: "thread/status/changed",
        params: { threadId: "thr_child", ref: "ref_await_child", status: { type: status } },
      } as never);
    });
    expect(row.dataset.attention).toBeUndefined();
    expect(row.dataset.kind).toBe("running");
    expect(announced(row).status).toMatch(/\brunning$/);
    expect(within(row).getByTestId("subagent-status-glyph").textContent).toBe("●");
  }

  // The wake clearing changes nothing the reader can see either.
  act(() => {
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set("ref_attention_parent", {
        delegates: [{ ...stable, needsAttention: false, projectionRevision: 2 }],
      } as ThreadModel),
    }));
  });
  expect(row.dataset.attention).toBeUndefined();
  expect(row.dataset.kind).toBe("running");
  expect(announced(row).status).toMatch(/\brunning$/);
  expect(within(row).getByTestId("subagent-status-glyph").textContent).toBe("●");

  await act(async () => {
    fake.emitNotification({
      method: "thread/status/changed",
      params: { threadId: "thr_child", ref: "ref_await_child", status: { type: "active" } },
    } as never);
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set("ref_attention_parent", {
        delegates: [
          {
            ...stable,
            status: "idle",
            outcome: "completed",
            terminal: true,
            needsAttention: false,
            projectionRevision: 3,
          },
        ],
      } as ThreadModel),
    }));
  });
  expect(row.dataset.attention).toBeUndefined();
  expect(row.dataset.kind).toBe("done");
  expect(announced(row).status).toMatch(/\bdone$/);
  expect(within(row).getByTestId("subagent-status-glyph").textContent).toBe("✓");
});

// The status word owns its DOM identity (testid + state attrs) on every
// surface it renders, and both status-line containers carry data-status-line,
// so script-side selectors stay single: one testid finds the word, one
// attribute finds the line, whichever surface is mounted. The NeedsAttention
// flag is plumbing and never reaches the word, even when the projection
// carries it.
test("the status word and status line carry one identity across both surfaces", async () => {
  seedCurrentDelegate("ref_identity", "dlg_identity", "running", undefined, { needsAttention: true });
  const user = userEvent.setup();
  const turn: TurnModel = { id: "identity", status: "completed", items: [] };
  const { container } = render(
    <ToolCallItem
      item={delegateItem({
        id: "d_identity",
        callId: "call_identity",
        turnId: turn.id,
        argumentsJSON: JSON.stringify({ prompt: "identity check" }),
        output: JSON.stringify({ delegate_id: "dlg_identity", status: "running", transcript_ref: "local:child" }),
      })}
      turn={turn}
      sessionRef="ref_identity"
      live={false}
    />,
  );

  // Expanded: the card's merged line is the one status line, and the word
  // inside it carries identity and state.
  const stats = screen.getByTestId("subagent-stats");
  expect(stats.dataset.statusLine).toBe("delegate");
  const word = within(stats).getByTestId("delegate-status-word");
  expect(word.dataset.kind).toBe("running");
  expect(word.dataset.attention).toBeUndefined();
  expect(container.querySelectorAll('[data-status-line="delegate"]')).toHaveLength(1);
  expect(container.querySelectorAll('[data-testid="delegate-status-word"]')).toHaveLength(1);

  // Collapsed: the standalone line takes over; the same two selectors still
  // find exactly one line and one word.
  const bodyId = screen.getByTestId("tool-call-body").id;
  await user.click(screen.getByTestId("tool-row").querySelector(`button[aria-controls="${bodyId}"]`)!);
  const lifecycle = screen.getByTestId("delegate-lifecycle");
  expect(lifecycle.dataset.statusLine).toBe("delegate");
  const standaloneWord = within(lifecycle).getByTestId("delegate-status-word");
  expect(standaloneWord.dataset.kind).toBe("running");
  expect(standaloneWord.dataset.attention).toBeUndefined();
  expect(container.querySelectorAll('[data-status-line="delegate"]')).toHaveLength(1);
  expect(container.querySelectorAll('[data-testid="delegate-status-word"]')).toHaveLength(1);
});
// The card's head (tag + open) duplicated the delegate tool row it sits under.
// Both are gone from the card: the row carries identity and the open control.
test("the card is headless: no tag, no open button inside it", () => {
  const Body = toolRendererFor("delegate").body!;
  const running = delegateItem({
    id: "d_headless",
    callId: "call_headless",
    argumentsJSON: JSON.stringify({ prompt: "identity is above me" }),
    output: JSON.stringify({ delegate_id: "job_headless", status: "running", transcript_ref: "ref_headless" }),
  });
  render(<Body item={running} live={false} />);
  const row = screen.getByTestId("subagent-row");
  expect(within(row).queryByTestId("subagent-tag")).toBeNull();
  expect(within(row).queryByRole("button", { name: /open conversation/i })).toBeNull();
});

test("a headless card exposes hidden identity and status, a visible status shape, and a controlled disclosure", async () => {
  const Body = toolRendererFor("delegate").body!;
  const user = userEvent.setup();
  seedCurrentDelegate("ref_accessible", "dlg_accessible", "completed");
  render(
    <Body
      item={delegateItem({
        id: "d_accessible",
        callId: "call_accessible",
        argumentsJSON: JSON.stringify({ prompt: "accessible child" }),
        output: JSON.stringify({ delegate_id: "dlg_accessible", status: "completed" }),
      })}
      live={false}
      sessionRef="ref_accessible"
    />,
  );

  const row = screen.getByTestId("subagent-row");
  // The row announces which delegate it is and its status, in words a
  // screen reader reads (the visible glyph is aria-hidden).
  expect(announced(row).delegate).toMatch(/\bdlg_accessible$/);
  expect(announced(row).status).toMatch(/\bdone$/);
  const glyph = within(row).getByTestId("subagent-status-glyph");
  expect(glyph.textContent).not.toBe("");
  expect(glyph.getAttribute("aria-hidden")).toBe("true");

  const disclosure = within(row).getByRole("button", { name: /show recent activity/i });
  const regionId = disclosure.getAttribute("aria-controls");
  expect(regionId).toBeTruthy();
  expect(disclosure.getAttribute("aria-expanded")).toBe("false");
  expect(disclosure.hasAttribute("title")).toBe(false);
  expect(hoverForTooltip(disclosure).textContent).toBe(disclosure.getAttribute("aria-label"));
  await user.click(disclosure);
  expect(disclosure.getAttribute("aria-expanded")).toBe("true");
  expect(within(row).getByRole("region").id).toBe(regionId);
});

test("multiple cards schedule no intervals of their own", () => {
  const Body = toolRendererFor("delegate").body!;
  const setIntervalSpy = vi.spyOn(globalThis, "setInterval");
  render(
    <>
      <Body
        item={delegateItem({
          id: "d_clock_a",
          callId: "call_clock_a",
          argumentsJSON: JSON.stringify({ prompt: "clock a" }),
          output: JSON.stringify({ delegate_id: "dlg_clock_a", status: "running" }),
        })}
        live={false}
      />
      <Body
        item={delegateItem({
          id: "d_clock_b",
          callId: "call_clock_b",
          argumentsJSON: JSON.stringify({ prompt: "clock b" }),
          output: JSON.stringify({ delegate_id: "dlg_clock_b", status: "running" }),
        })}
        live={false}
      />
    </>,
  );

  expect(setIntervalSpy).not.toHaveBeenCalled();
  setIntervalSpy.mockRestore();
});

// When only some stats segments have data (counts but no tokens, no clock),
// the line must join what it has - a trailing "·" advertises a segment that
// never came.
test("the stats line joins its present segments - never a dangling separator", async () => {
  const running = delegateItem({
    id: "d_seps",
    callId: "call_seps",
    argumentsJSON: JSON.stringify({ prompt: "counts only, no tokens, no clock" }),
    output: JSON.stringify({ delegate_id: "job_seps", status: "running", transcript_ref: "ref_seps_child" }),
  });
  mountDelegateCard({ child: (params) => childThreadRead(params, "active"), item: running });

  const stats = await within(screen.getByTestId("subagent-row")).findByTestId("subagent-stats");
  await waitFor(() => expect(stats.dataset.calls).toBe("3"));
  expect(stats.textContent).not.toMatch(/·\s*$/);
});

// A historical session read ships its delegates' stable projections inside
// the snapshot (evener.diagnostics.delegates) - terminal kind, reason, usage,
// and the child's real run window (runStartedAt/runEndedAt). The card must
// hydrate from it: without this path a read-back session renders every card
// from the frozen spawn-call output alone (status stuck "running", no tokens,
// and the spawn's seconds posing as the child's runtime).
test("a historical session read hydrates a card's kind, tokens, and clock from the snapshot's stable projection", async () => {
  const fake = new FakeClient("ready");
  const t0 = 1_700_000_000_000;
  fake.on("thread/read", (params) => {
    const p = params as { ref: string; includeTurns?: boolean };
    if (p.ref === "ref_parent_hist") {
      return {
        thread: {
          id: "thr_parent_hist",
          sessionId: "sess_parent_hist",
          preview: "",
          ephemeral: false,
          modelProvider: "anthropic/claude-sonnet-4-5",
          createdAt: 1000,
          updatedAt: 1000,
          status: { type: "closed" },
          cwd: "/tmp",
          cliVersion: "1.0.0",
          source: "evener",
          evener: {
            ref: p.ref,
            capabilities: {} as never,
            queue: { revision: 0 },
            diagnostics: {
              delegates: [
                {
                  runGeneration: 1,
                  delegateId: "dlg_hist",
                  ownerSessionId: "sess_parent_hist",
                  rootSessionId: "sess_parent_hist",
                  childSessionId: "sess_hist_child",
                  transcriptRef: "ref_hist_child",
                  type: "delegate",
                  lifecycle: "idle",
                  phase: "idle",
                  status: "idle",
                  outcome: "completed",
                  terminal: true,
                  resumable: true,
                  needsAttention: false,
                  projectionRevision: 3,
                  // No originTurnId - deliberately. Real stored projections
                  // can lack it (the delegate descriptor records
                  // origin_tool_call_id, and older daemons never recorded a
                  // turn id at all), and the card must still hydrate.
                  runStartedAt: new Date(t0).toISOString(),
                  runEndedAt: new Date(t0 + 22 * 60_000).toISOString(),
                  usage: { inputTokens: 41200, outputTokens: 6100 },
                },
              ],
            },
          },
          turns: [],
        },
      };
    }
    return childThreadRead(params, "closed");
  });
  connectionStore.getState().connect(fake);
  await act(async () => {
    await threadsStore.getState().ensureThread("ref_parent_hist");
  });

  const turn: TurnModel = { id: "turn_hist", status: "completed", items: [] };
  render(
    <ToolCallItem
      item={delegateItem({
        id: "d_hist",
        turnId: turn.id,
        callId: "call_hist",
        argumentsJSON: JSON.stringify({ prompt: "historical child" }),
        output: JSON.stringify({ delegate_id: "dlg_hist", status: "running", transcript_ref: "ref_hist_child" }),
      })}
      turn={turn}
      live={false}
      sessionRef="ref_parent_hist"
    />,
  );

  const row = await screen.findByTestId("subagent-row");
  // Terminal kind, real window, and tokens - all from the read, none from the
  // frozen "running" spawn output.
  await waitFor(() => expect(row.dataset.kind).toBe("done"));
  const stats = within(row).getByTestId("subagent-stats");
  expect([stats.dataset.inputTokens, stats.dataset.outputTokens]).toEqual(["41200", "6100"]);
  expect(stats.dataset.clockMs).toBe("1320000");
});

// A stored projection can carry the run's duration without its timestamps.
// The card shows that duration rather than no clock at all - and never the
// launch call's own seconds.
test("a terminal delegate without a parseable run window shows the projection's duration", () => {
  const now = 1_700_000_221_000;
  const stable = {
    delegateId: "dlg_frozen",
    status: "idle",
    outcome: "completed",
    terminal: true,
    durationMs: 22 * 60_000,
  } as EvenerDelegateInfo;
  threadsStore.setState({ threads: new Map([["parent_frozen", { delegates: [stable] } as ThreadModel]]) });
  const turn: TurnModel = { id: "frozen", status: "completed", items: [] };
  render(
    <SessionNowContext.Provider value={now}>
      <ToolCallItem
        item={delegateItem({
          turnId: turn.id,
          startedAt: new Date(now - 221_000).toISOString(),
          output: JSON.stringify({ delegate_id: stable.delegateId, status: "completed" }),
        })}
        turn={turn}
        live={false}
        sessionRef="parent_frozen"
      />
    </SessionNowContext.Provider>,
  );
  const row = screen.getByTestId("subagent-row");
  expect(row.dataset.kind).toBe("done");
  expect(within(row).getByTestId("subagent-stats").dataset.clockMs).toBe("1320000");
});

// --- live-data lessons (2026-08-20): real delegates exposed three fixture-blind
// spots ---------------------------------------------------------------------

// A final report is markdown: "## Summary\n\nFixed 9 files…". Flattened raw,
// the heading markers are noise in a one-line quote. The quote lands on the
// first substantive plain-text line - skipping blank and heading-only lines,
// stripped of inline emphasis markers.
test("the folded quote of a markdown final report lands on its first substantive line, plain text", async () => {
  const child: RequestHandler<"thread/read"> = (params) => {
    const base = childThreadRead(params, "closed");
    if ((params as { includeTurns: boolean }).includeTurns) {
      base.thread.turns[0]!.items.push({
        id: "item_report",
        turnId: "turn_c1",
        type: "agentMessage",
        text: "## Summary\n\n**Fixed 9 test files** across 9 commits. All tests pass.\n\n## Files Fixed\n\n- a.go\n- b.go",
        status: "completed",
      } as never);
    }
    return base;
  };

  const done = delegateItem({
    id: "d_md_quote",
    callId: "call_md_quote",
    argumentsJSON: JSON.stringify({ prompt: "fix the findings" }),
    output: JSON.stringify({ delegate_id: "job_md", status: "completed", transcript_ref: "ref_md_child" }),
  });
  mountDelegateCard({ child, item: done });

  const quote = await within(screen.getByTestId("subagent-row")).findByTestId("subagent-quote");
  expect(quote.textContent).toBe("Fixed 9 test files across 9 commits. All tests pass.");
});

// A session on a connected host is read through the controller's remote source,
// which moves every child-session handle into the "<host>:" namespace before a
// client sees it (the Go side is covered in appsource's remote_hub_tool_refs_test).
// The launch receipt's transcript_ref and the delegate projection must agree for
// the card to read the child at all; this pins that a controller-qualified pair
// drives both the status word and the child watch, rather than the card
// falling back to "Status unavailable" / "Child activity unavailable".
test("the delegate card watches the projection's controller-qualified child ref", async () => {
  const fake = new FakeClient("ready");
  fake.on("thread/read", (params) => childThreadRead(params, "active"));
  connectionStore.getState().connect(fake);

  const remote = {
    delegateId: "dlg_remote",
    transcriptRef: "host:child",
    status: "running",
    outcome: "running",
    terminal: false,
    resumable: true,
    projectionRevision: 1,
  } as EvenerDelegateInfo;
  threadsStore.setState({
    threads: new Map([["host:parent", { ref: "host:parent", delegates: [remote] } as ThreadModel]]),
  });

  const turn: TurnModel = { id: "turn_remote", status: "completed", items: [] };
  render(
    <ToolCallItem
      item={delegateItem({
        id: "d_remote",
        callId: "call_remote",
        turnId: turn.id,
        argumentsJSON: JSON.stringify({ prompt: "remote child" }),
        output: JSON.stringify({ delegate_id: remote.delegateId, status: "running", transcript_ref: "host:child" }),
      })}
      turn={turn}
      live={false}
      sessionRef="host:parent"
    />,
  );

  const row = screen.getByTestId("subagent-row");
  expect(within(row).getByTestId("delegate-status-word").dataset.kind).toBe("running");
  expect(await within(row).findByTestId("subagent-quote")).toBeTruthy();
  expect(
    fake.calls.filter((call) => call.method === "thread/read").map((call) => (call.params as { ref: string }).ref),
  ).toEqual(["host:child"]);
});

test("rowFromDelegateItem mounts a card from outlineMeta.delegate when output is stripped", () => {
  const item = {
    id: "delegate_item",
    turnId: "turn_1",
    type: "commandExecution",
    toolName: "delegate",
    text: "",
    callId: "call_1",
    bodyOmitted: true,
    outlineMeta: {
      delegate: {
        delegateId: "dlg_outlined",
        transcriptRef: "host:child",
        status: "completed",
        reason: "goal_met",
        promptPreview: "do the thing",
      },
    },
  } as unknown as ItemModel;

  const projected = rowFromDelegateItem(item);
  expect(projected?.row.delegateId).toBe("dlg_outlined");
  expect(projected?.row.transcriptRef).toBe("host:child");
  expect(projected?.row.receiptStatus).toBe("completed");
  expect(projected?.rowKey).toBe(resolveRowKey("dlg_outlined", "call_1"));
});

test("deriveQuotes reads outlineMeta.firstSubstantiveLine for a stripped agent message", () => {
  const item = {
    id: "quoted",
    turnId: "turn_1",
    type: "agentMessage",
    text: "",
    bodyOmitted: true,
    outlineMeta: { firstSubstantiveLine: "Did the thing" },
  } as unknown as ItemModel;

  expect(deriveQuotes([item])).toEqual([{ id: "quoted", text: "Did the thing", msg: true }]);
});

test("deriveQuotes falls back to outlineMeta.firstSubstantiveLine when the preview is only headings", () => {
  const item = {
    id: "quoted_heading",
    turnId: "turn_1",
    type: "agentMessage",
    text: "## Summary\n### Details",
    bodyOmitted: true,
    outlineMeta: { firstSubstantiveLine: "Did the thing" },
  } as unknown as ItemModel;

  expect(deriveQuotes([item])).toEqual([{ id: "quoted_heading", text: "Did the thing", msg: true }]);
});
