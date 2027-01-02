import type { ActivityDelegate, ActivityJob, ActivityTree, ItemModel, TurnModel } from "@evener/appwire-client";
import {
  buildEntityView,
  type EntityView,
  findEntityView,
  formatByteCount,
  jobStatusDisplay,
} from "@evener/appwire-client";
import { connectJobOutputPeer } from "@evener/appwire-client/testing/jobOutputPeer";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { accessibleName } from "../../../accessibleNameTestUtils";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { navigationStore } from "../../../stores/navigation/store";
import { TranscriptRenderProvider } from "../../../transcriptDisplay/renderContext";
import { EntityRef } from "./EntityRef";
import { type ProtectedSpan, segmentEntityIds } from "./entitySegments";
import { delegateView, SUMMARY_ENTITY_JOB } from "./entityView.testFixture";

beforeAll(async () => {
  await import("../");
});

beforeEach(() => {
  resetWorkspaceStoreForTests();
  navigationStore.setState({ resources: new Map() });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  resetConnectionStoreForTests();
});

function advance(ms: number) {
  act(() => {
    vi.advanceTimersByTime(ms);
  });
}

function jobView(
  id = "job_x",
  description = "Compile the frontend",
  state: { stale?: boolean; ended?: boolean } = {},
  overrides: Partial<ActivityJob> = {},
): EntityView {
  const job: ActivityJob = {
    ownerSessionId: "s",
    ownerRef: "local:s",
    type: "shell",
    status: "completed",
    outcome: "success",
    terminal: true,
    background: false,
    hasOutput: true,
    description,
    command: "npm run build",
    startedAt: "2026-09-13T20:00:00Z",
    endedAt: "2026-09-13T20:00:01Z",
    exitCode: 0,
    outputBytes: 12,
    ...overrides,
    jobId: id,
  };
  const tree: ActivityTree = {
    revision: 1,
    root: {
      kind: "session",
      sessionId: "s",
      ref: "local:s",
      label: "root",
      aggregate: "completed",
      counts: { active: 0, failed: 0, completed: 1, complete: true },
      entries: [{ kind: "shell", job }],
      branch: {},
    },
  };
  const entities = buildEntityView({
    sessionRef: "local:s",
    tree,
    turns: [],
    stale: state.stale ?? false,
    ended: state.ended ?? false,
  });
  const view = findEntityView(entities, "job", id, job.ownerRef);
  if (!view) throw new Error("expected job fixture to resolve");
  return view;
}

function watchView(
  id = "watch_x",
  raw: Record<string, unknown> = {
    watch_id: id,
    watching: true,
    source: "job_x",
    condition: "output_match: ready",
    deliveries: 2,
  },
): EntityView {
  const item: ItemModel = {
    id: "watch-item",
    turnId: "turn-1",
    position: { entry: 1, item: 1 },
    type: "commandExecution",
    text: "",
    toolName: "job_watch",
    argumentsJSON: '{"operation":"inspect","watch_id":"watch_x"}',
    output: "",
    raw,
    status: "completed",
  };
  const turns: TurnModel[] = [{ id: "turn-1", status: "completed", items: [item] }];
  const view = findEntityView(
    buildEntityView({ sessionRef: "local:s", turns, stale: false, ended: false }),
    "watch",
    id,
    "local:s",
  );
  if (!view) throw new Error("expected watch fixture to resolve");
  return view;
}

// A card's fact value by its field, or null when the card omits it. The
// field marks the value, which sits in its row's dd beside the row's dt.
function cardField(card: HTMLElement, field: string): HTMLElement | null {
  return card.querySelector(`[data-field="${field}"]`);
}

// The open card's status word.
function cardStatus(): HTMLElement | null {
  return screen.getByRole("tooltip").querySelector('[class*="status"]');
}

function focusCard() {
  fireEvent.focus(screen.getByTestId("entity-trigger"));
  advance(300);
  return screen.getByRole("tooltip");
}

test("unresolved renders plain text", () => {
  render(<EntityRef view={undefined} id="dlg_missing" />);

  expect(screen.getByText("dlg_missing")).toBeTruthy();
  expect(screen.queryByTestId("entity-trigger")).toBeNull();
  expect(screen.queryByRole("button")).toBeNull();
  expect(screen.queryByRole("tooltip")).toBeNull();
});

test("navigable renders exactly one OpenButton that opens the pane", () => {
  render(<EntityRef view={jobView()} id="job_x" />);

  const buttons = screen.getAllByRole("button");
  expect(buttons).toHaveLength(1);
  fireEvent.click(buttons[0]!);

  const transcriptPanes = workspaceStore.getState().panes.filter((pane) => pane.type === "transcript");
  expect(transcriptPanes).toHaveLength(1);
  expect(transcriptPanes[0]).toMatchObject({
    type: "transcript",
    params: { ref: "job:job_x", parentRef: "local:s" },
  });
});

test("EntityRef reuses an already-open exact transcript pane", () => {
  const workspace = workspaceStore.getState();
  const owner = workspace.openPane("session", { ref: "local:s" });
  const exact = workspace.openPane("transcript", { ref: "job:job_x", parentRef: "local:s" });
  const unrelated = workspace.openPane("transcript", { ref: "local:other" });
  workspace.focusPane(unrelated);
  render(<EntityRef view={jobView()} id="job_x" />);

  fireEvent.click(screen.getByRole("button", { name: "Open job log" }));

  const transcriptPanes = workspaceStore
    .getState()
    .panes.filter((pane) => pane.type === "transcript" && (pane.params as { ref?: unknown }).ref === "job:job_x");
  expect(transcriptPanes).toHaveLength(1);
  expect(transcriptPanes[0]?.id).toBe(exact);
  expect(workspaceStore.getState().mainPane()?.id).toBe(owner);
  expect(workspaceStore.getState().focusedPaneId).toBe(exact);
  expect(workspaceStore.getState().panes.some((pane) => pane.id === unrelated)).toBe(true);
});

test("delegate renders exactly one OpenButton for its open target", () => {
  render(<EntityRef view={delegateView()} id="dlg_x" />);

  expect(screen.getAllByRole("button", { name: "Open delegate transcript" })).toHaveLength(1);
});

test("triggerOnly keeps the resolved hover-card trigger and omits its OpenButton", () => {
  vi.useFakeTimers();
  render(<EntityRef view={delegateView()} id="dlg_x" triggerOnly />);

  expect(screen.getByTestId("entity-trigger").tabIndex).toBe(0);
  expect(screen.queryByRole("button")).toBeNull();
  expect(focusCard().querySelector('[data-entity-kind="delegate"]')).not.toBeNull();
});

test("embedded keeps the resolved hover card while omitting the trigger tab stop", () => {
  vi.useFakeTimers();
  render(<EntityRef view={watchView()} id="watch_x" embedded />);

  const trigger = screen.getByTestId("entity-trigger");
  expect(trigger.getAttribute("tabindex")).toBeNull();
  expect(screen.queryByRole("button")).toBeNull();
  fireEvent.mouseEnter(trigger);
  advance(300);
  expect(screen.getByRole("tooltip").querySelector('[data-entity-kind="watch"]')).not.toBeNull();
});

test("the id trigger does not navigate", () => {
  render(<EntityRef view={jobView()} id="job_x" />);

  fireEvent.click(screen.getByTestId("entity-trigger"));
  expect(workspaceStore.getState().panes).toEqual([]);
});

// data-entity-kind is invisible to a screen reader: the card's kind label is
// what tells it a job from a delegate from a watch.
test("each entity card reads its kind aloud, distinctly", () => {
  vi.useFakeTimers();
  const views = [
    { view: jobView("job_k", "Kind check"), id: "job_k" },
    { view: delegateView(), id: "dlg_x" },
    { view: watchView(), id: "watch_x" },
  ];
  const labels = views.map(({ view, id }) => {
    const { unmount } = render(<EntityRef view={view} id={id} />);
    const card = focusCard();
    // The kind label (an Eyebrow) leads the card's head row.
    const kind = card.querySelector("[data-entity-kind]")?.firstElementChild?.firstElementChild;
    if (!kind) throw new Error("card has no kind label");
    // The label is plain content, so it is heard as part of the tooltip's
    // computed name: hidden or display:none label text drops out of it.
    const label = kind.textContent?.trim() ?? "";
    expect(label).not.toBe("");
    expect(accessibleName(card)).toContain(label);
    unmount();
    return label;
  });
  expect(new Set(labels).size).toBe(labels.length);
});

test("watch renders a card trigger with no OpenButton", () => {
  vi.useFakeTimers();
  render(<EntityRef view={watchView()} id="watch_x" />);

  expect(screen.getByTestId("entity-trigger").tabIndex).toBe(0);
  expect(screen.queryByRole("button")).toBeNull();
  const card = focusCard();
  expect(card.textContent).toContain("watching");
  expect(card.textContent).toContain("ready");
  expect(card.textContent).toContain("2 deliveries");
  expect(card.textContent).toContain("job_x");
  expect(card.textContent).toContain("last-known");
});

test("watch card renders a trigger and its note separately", () => {
  vi.useFakeTimers();
  render(
    <EntityRef
      view={watchView("watch_noted", {
        watch_id: "watch_noted",
        watching: true,
        source: "job_x",
        condition: "output_match: ready; note: Preserve the release context",
        note: "Preserve the release context",
      })}
      id="watch_noted"
    />,
  );

  const card = focusCard();
  // The card words its trigger through the shared composer, so a pattern reads
  // exactly as it does in a watch list row: quoted, with no label of its own.
  // The summary is the pattern itself in one pair of quotes: no label, no grammar.
  const summary = card.querySelector('[data-entity-kind="watch"] > [class*="summary"]')?.textContent ?? "";
  expect(summary.slice(1, -1)).toBe("ready");
  expect(summary.at(0)).toMatch(/\W/);
  expect(summary.at(-1)).toMatch(/\W/);
  const note = cardField(card, "note");
  expect(note?.closest("dd")?.parentElement?.querySelector("dt")).not.toBeNull();
  expect(note?.textContent).toBe("Preserve the release context");
  // A watch's note is user-authored free text of unbounded length, and the
  // card is its read surface: the fact value wraps in full rather than
  // truncating to one line.
  expect(note?.closest("dd")?.className).toContain("wrap");
});

test("note-only watch card renders note content without raw condition grammar", () => {
  vi.useFakeTimers();
  render(
    <EntityRef
      view={watchView("watch_note_only", {
        watch_id: "watch_note_only",
        watching: true,
        source: "job_x",
        condition: "note: Follow up after the release",
      })}
      id="watch_note_only"
    />,
  );

  const card = focusCard();
  expect(within(card).getByText("Follow up after the release")).toBeTruthy();
  expect(card.textContent).not.toContain("note: Follow up after the release");
});

test("watch card without a trigger or note has no summary content", () => {
  vi.useFakeTimers();
  const id = "watch_empty";
  render(
    <EntityRef
      view={watchView(id, {
        watch_id: id,
        watching: true,
        source: "job_x",
      })}
      id={id}
    />,
  );

  const card = focusCard();
  expect(cardField(card, "id")?.textContent).toBe(id);
  expect(card.querySelector('[data-entity-kind="watch"] > [class*="summary"]')).toBeNull();
  expect(cardField(card, "note")).toBeNull();
});

test("wildcard watch card renders any event with the watch-list cadence wording", () => {
  vi.useFakeTimers();
  render(
    <EntityRef
      view={watchView("watch_wildcard", {
        watch_id: "watch_wildcard",
        watching: true,
        source: "job_x",
        condition: "events: [*] every 3",
      })}
      id="watch_wildcard"
    />,
  );

  expect(focusCard().textContent).toContain("any event (every 3)");
});

test("shows the card after the shared focus delay, describes both controls, and hides immediately", () => {
  vi.useFakeTimers();
  render(<EntityRef view={jobView()} id="job_x" />);
  const trigger = screen.getByTestId("entity-trigger");
  const openButton = screen.getByRole("button", { name: "Open job log" });

  expect(trigger.getAttribute("aria-describedby")).toBeNull();
  expect(openButton.getAttribute("aria-describedby")).toBeNull();
  fireEvent.focus(trigger);
  expect(screen.queryByRole("tooltip")).toBeNull();
  advance(299);
  expect(screen.queryByRole("tooltip")).toBeNull();
  advance(1);

  const card = screen.getByRole("tooltip");
  expect(card.parentElement).toBe(document.body);
  expect(trigger.getAttribute("aria-describedby")).toBe(card.id);
  expect(openButton.getAttribute("aria-describedby")).toBe(card.id);
  expect(card.querySelector("button, a, input, select, textarea, [tabindex]")).toBeNull();

  fireEvent.blur(trigger, { relatedTarget: openButton });
  fireEvent.focus(openButton, { relatedTarget: trigger });
  expect(screen.getByRole("tooltip")).toBe(card);
  expect(openButton.getAttribute("aria-describedby")).toBe(card.id);

  fireEvent.blur(openButton);
  expect(screen.queryByRole("tooltip")).toBeNull();
  expect(trigger.getAttribute("aria-describedby")).toBeNull();
  expect(openButton.getAttribute("aria-describedby")).toBeNull();
});

test("focusing the OpenButton reveals the entity card after the shared delay", () => {
  vi.useFakeTimers();
  render(<EntityRef view={jobView()} id="job_x" />);

  fireEvent.focus(screen.getByRole("button", { name: "Open job log" }));
  expect(screen.queryByRole("tooltip")).toBeNull();
  advance(299);
  expect(screen.queryByRole("tooltip")).toBeNull();
  advance(1);

  expect(screen.getByRole("tooltip").textContent).toContain("Compile the frontend");
});

test("job card states an exited-nonzero run as Command failed", () => {
  vi.useFakeTimers();
  const view = jobView(
    "job_cen",
    "Compile the frontend",
    {},
    {
      status: "command_exited_nonzero",
      outcome: "failure",
      exitCode: 2,
    },
  );
  render(<EntityRef view={view} id="job_cen" />);

  fireEvent.focus(screen.getByTestId("entity-trigger"));
  advance(300);

  const status = cardStatus();
  expect(status?.getAttribute("data-state")).toBe("failed");
  expect(status?.textContent).toBe(jobStatusDisplay("command_exited_nonzero"));
  expect(status?.textContent).not.toBe("command_exited_nonzero");
});

test("job card states a signal-killed run as Command killed", () => {
  vi.useFakeTimers();
  const view = jobView(
    "job_kil",
    "Compile the frontend",
    {},
    {
      status: "command_killed",
      outcome: "failure",
    },
  );
  render(<EntityRef view={view} id="job_kil" />);

  fireEvent.focus(screen.getByTestId("entity-trigger"));
  advance(300);

  const status = cardStatus();
  expect(status?.getAttribute("data-state")).toBe("failed");
  expect(status?.textContent).toBe(jobStatusDisplay("command_killed"));
  expect(status?.textContent).not.toBe("command_killed");
});

test("job card joins a legacy failed record to the display word by its reason", () => {
  vi.useFakeTimers();
  const view = jobView(
    "job_legacy",
    "Compile the frontend",
    {},
    {
      status: "failed",
      outcome: "failure",
      reason: "exit_nonzero",
      exitCode: 2,
    },
  );
  render(<EntityRef view={view} id="job_legacy" />);

  fireEvent.focus(screen.getByTestId("entity-trigger"));
  advance(300);

  // The reason picks the word, not the bare "failed" status.
  expect(cardStatus()?.textContent).toBe(jobStatusDisplay("failed", "exit_nonzero"));
  expect(cardStatus()?.textContent).not.toBe(jobStatusDisplay("failed"));
});

test("job card pretty-prints a bounded command excerpt with an omission line", () => {
  vi.useFakeTimers();
  const command = [
    "step-a",
    "step-b",
    "step-c",
    "step-d",
    "step-e",
    "step-f",
    "step-g",
    "step-h",
    "step-i",
    "step-j",
  ].join("\n");
  render(<EntityRef view={jobView("job_excerpt", "Long build", {}, { command })} id="job_excerpt" />);

  const card = focusCard();
  const text = card.textContent ?? "";
  expect(text).toContain("step-a");
  expect(text).toContain("step-h");
  expect(text).toContain("⋯ 2 more lines");
  expect(text).not.toContain("step-i");
  // The excerpt carries the block's token styling but not its copy control:
  // the bubble stays non-interactive.
  expect(card.querySelector("button")).toBeNull();
  expect(card.querySelector('[data-shell-token-kind="command"]')).not.toBeNull();
});

test("a job card's fact labels read stacked over their values", () => {
  vi.useFakeTimers();
  render(<EntityRef view={jobView("job_stacked", "Long build")} id="job_stacked" />);

  const card = focusCard();
  // A job's facts are wide multi-line reads (a pretty-printed command, a live
  // tail): a left label column spends the card's width on the label instead of
  // the fact, so the fact list stacks each label over its value.
  expect(card.querySelector("dl")?.className).toContain("stackedList");
});

async function tailCardView(
  id: string,
  overrides: Partial<ActivityJob>,
): Promise<{ view: EntityView; peer: Awaited<ReturnType<typeof connectJobOutputPeer>>["peer"] }> {
  const { client, peer } = await connectJobOutputPeer();
  connectionStore.setState({ state: "ready", client });
  return { view: jobView(id, "Compile the frontend", {}, overrides), peer };
}

const TAIL_PAGE_LINES =
  "LANE 1/3: codex-jesse-fsck.com/gpt-6.2-sol (30 trials)\n[trial 1/5] arm=A task=git-bisect PASS (38s)\n[trial 2/5] arm=B task=git-bisect PASS (41s)\n[trial 3/5] arm=A task=git-bisect running…\n";

test("a live job card fetches the latest tail and keeps the open-log trigger", async () => {
  const { view, peer } = await tailCardView("job_tail_live", {
    status: "running",
    outcome: undefined,
    terminal: false,
    endedAt: undefined,
    exitCode: undefined,
  });
  vi.useFakeTimers();
  render(<EntityRef view={view} id="job_tail_live" />);

  fireEvent.focus(screen.getByTestId("entity-trigger"));
  advance(300);
  const output = await peer.request("evener/jobs/output");
  peer.reply(output, {
    offsetBytes: 0,
    bytesReturned: 190,
    totalBytes: 190,
    retainedStartBytes: 0,
    encoding: "utf8",
    data: TAIL_PAGE_LINES,
    job: {
      jobId: "job_tail_live",
      ownerSessionId: "s",
      ownerRef: "local:s",
      type: "shell",
      status: "running",
      terminal: false,
      background: true,
      hasOutput: true,
      description: "Compile the frontend",
      command: "npm run build",
      startedAt: "2026-09-13T20:00:00Z",
      outputBytes: 190,
    },
  });
  await act(async () => {});

  const card = screen.getByRole("tooltip");
  const tail = card.querySelector('[data-field="tail"]');
  expect(tail).not.toBeNull();
  expect(tail?.textContent).toContain("[trial 3/5] arm=A task=git-bisect running…");
  expect(tail?.textContent).not.toContain("LANE 1/3");
  // The tail is a preview, not the full read: the open-log affordance stays
  // on the trigger.
  expect(screen.getByRole("button", { name: "Open job log" })).toBeTruthy();
});

test("a settled job card fetches the final tail too", async () => {
  const { view, peer } = await tailCardView("job_tail_done", {});
  vi.useFakeTimers();
  render(<EntityRef view={view} id="job_tail_done" />);

  fireEvent.focus(screen.getByTestId("entity-trigger"));
  advance(300);
  const output = await peer.request("evener/jobs/output");
  peer.reply(output, {
    offsetBytes: 0,
    bytesReturned: 190,
    totalBytes: 190,
    retainedStartBytes: 0,
    encoding: "utf8",
    data: TAIL_PAGE_LINES,
    job: undefined,
  });
  await act(async () => {});

  expect(screen.getByRole("tooltip").querySelector('[data-field="tail"]')).not.toBeNull();
});

test("a failed tail read falls back to the entity-view row's byte count", async () => {
  const { view, peer } = await tailCardView("job_tail_fail", {});
  vi.useFakeTimers();
  render(<EntityRef view={view} id="job_tail_fail" />);

  fireEvent.focus(screen.getByTestId("entity-trigger"));
  advance(300);
  const output = await peer.request("evener/jobs/output");
  peer.fail(output, "read failed");
  await act(async () => {});

  const card = screen.getByRole("tooltip");
  expect(card.querySelector('[data-field="tail"]')).toBeNull();
  // The byte count rides the caption line when no tail renders.
  expect(cardField(card, "meta")?.textContent).toContain(formatByteCount(12));
});

test("an open job card repeats a failed tail read until it lands", async () => {
  const { view, peer } = await tailCardView("job_tail_retry", {});
  vi.useFakeTimers();
  render(<EntityRef view={view} id="job_tail_retry" />);

  fireEvent.focus(screen.getByTestId("entity-trigger"));
  advance(300);
  peer.fail(await peer.request("evener/jobs/output"), "read failed");
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(peer.requests("evener/jobs/output")).toHaveLength(1);

  await act(() => vi.advanceTimersByTimeAsync(5_000));
  peer.reply(await peer.request("evener/jobs/output", 1), {
    offsetBytes: 0,
    bytesReturned: 190,
    totalBytes: 190,
    retainedStartBytes: 0,
    encoding: "utf8",
    data: TAIL_PAGE_LINES,
    job: undefined,
  });
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(screen.getByRole("tooltip").querySelector('[data-field="tail"]')).not.toBeNull();
});

test("a job with no intent, task, or command names itself by its compact handle", () => {
  vi.useFakeTimers();
  render(
    <EntityRef
      view={jobView("job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5", "   ", {}, { command: "" })}
      id="job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5"
    />,
  );

  expect(focusCard().querySelector('[data-entity-kind="job"] > [class*="summary"]')?.textContent).toBe(
    "job MVM479l0rYd5",
  );
});

test("the card states the tail read's settlement over the entity row's older status", async () => {
  const { view, peer } = await tailCardView("job_tail_settled_over_row", {
    status: "running",
    outcome: undefined,
    terminal: false,
    endedAt: undefined,
    exitCode: undefined,
  });
  vi.useFakeTimers();
  render(<EntityRef view={view} id="job_tail_settled_over_row" />);

  fireEvent.focus(screen.getByTestId("entity-trigger"));
  advance(300);
  const output = await peer.request("evener/jobs/output");
  peer.reply(output, {
    offsetBytes: 0,
    bytesReturned: 190,
    totalBytes: 190,
    retainedStartBytes: 0,
    encoding: "utf8",
    data: TAIL_PAGE_LINES,
    job: {
      jobId: "job_tail_settled_over_row",
      ownerSessionId: "s",
      ownerRef: "local:s",
      type: "shell",
      status: "command_exited_nonzero",
      terminal: true,
      background: true,
      hasOutput: true,
      description: "Compile the frontend",
      command: "npm run build",
      startedAt: "2026-09-13T20:00:00Z",
      endedAt: "2026-09-13T20:01:00Z",
      exitCode: 1,
      outputBytes: 190,
    },
  });
  await act(async () => {});

  // One resolved projection: the head's status word and the caption's exit
  // fact agree — the card never says running over its own failed exit code.
  const status = cardStatus()?.textContent ?? "";
  expect(status).not.toContain("running");
  const card = screen.getByRole("tooltip");
  expect(cardField(card, "meta")?.textContent).toContain("exit 1");
});

test("a one-line chain that formats wide renders through the bounded block", () => {
  vi.useFakeTimers();
  const chain = "step-a && step-b && step-c";
  render(<EntityRef view={jobView("job_chain", chain, {}, { command: chain, description: chain })} id="job_chain" />);

  // The formatter splits the chain across lines; the card never shows it as
  // one raw unbounded summary line.
  expect(cardField(focusCard(), "command")).not.toBeNull();
});

test("a description that merely repeats the command is not the card's intent", () => {
  vi.useFakeTimers();
  const command = "echo one && echo two\necho three";
  render(
    <EntityRef
      view={jobView("job_repeated_command", command, {}, { command, description: command })}
      id="job_repeated_command"
    />,
  );

  const card = focusCard();
  const summary = card.querySelector('[data-entity-kind="job"] > [class*="summary"]');
  // The command's first FORMATTED line names the work: the summary never
  // restates the whole raw command, and the bounded block owns the full text.
  expect(summary?.textContent).toContain("echo one");
  expect(summary?.textContent).not.toContain("echo three");
  expect(cardField(card, "command")?.textContent).toContain("echo three");
});

test("falls back to the shared render-context entity map", () => {
  vi.useFakeTimers();
  const view = jobView("job_context", "From context");
  render(
    <TranscriptRenderProvider sessionRef="local:s" entities={new Map([[view.id, view]])}>
      <EntityRef kind="job" id="job_context" />
    </TranscriptRenderProvider>,
  );

  expect(screen.getAllByRole("button", { name: "Open job log" })).toHaveLength(1);
  expect(focusCard().textContent).toContain("From context");
});

test("an explicit view takes precedence over the context entity map", () => {
  vi.useFakeTimers();
  const explicit = jobView("job_same", "Explicit view");
  const contextual = jobView("job_same", "Context view");
  render(
    <TranscriptRenderProvider sessionRef="local:s" entities={new Map([[contextual.id, contextual]])}>
      <EntityRef id="job_same" view={explicit} />
    </TranscriptRenderProvider>,
  );

  const text = focusCard().textContent;
  expect(text).toContain("Explicit view");
  expect(text).not.toContain("Context view");
});

test("job card carries normalized detail plus a stale caption", () => {
  vi.useFakeTimers();
  render(<EntityRef view={jobView("job_old", "Archived compile", { stale: true })} id="job_old" />);

  const card = focusCard();
  const text = card.textContent;
  expect(text).toContain("completed");
  expect(text).toContain("npm run build");
  // The small facts sit on one caption line, not a stack of label rows.
  const meta = cardField(card, "meta");
  expect(meta?.textContent).toContain("shell");
  expect(meta?.textContent).toContain(formatByteCount(12));
  expect(cardField(card, "exit")).toBeNull();
  expect(cardField(card, "output")).toBeNull();
  expect(text).toContain("stale");
});

// The summary reads the description through the shared stated-intent rule, so
// a whitespace-only description is absence, not an empty detail line: the
// summary falls to the job's task, then its command.
test("a whitespace-only job description leaves the card summary to the task, then the command", () => {
  vi.useFakeTimers();
  const cases = [
    { id: "job_ws_task", overrides: { task: "Restore the release notes" }, summary: "Restore the release notes" },
    { id: "job_ws_command", overrides: {}, summary: "npm run build" },
  ];
  for (const { id, overrides, summary } of cases) {
    const { unmount } = render(<EntityRef view={jobView(id, "   ", {}, overrides)} id={id} />);
    expect(focusCard().querySelector('[data-entity-kind="job"] > [class*="summary"]')?.textContent).toBe(summary);
    unmount();
  }
});

test("a padded job description renders trimmed as the card summary", () => {
  vi.useFakeTimers();
  render(<EntityRef view={jobView("job_padded", "  Restore the release notes  ")} id="job_padded" />);

  expect(focusCard().querySelector('[data-entity-kind="job"] > [class*="summary"]')?.textContent).toBe(
    "Restore the release notes",
  );
});

test("delegate card carries status, mandate, agent/model, duration, and usage", () => {
  vi.useFakeTimers();
  render(<EntityRef view={delegateView()} id="dlg_x" />);

  const card = focusCard();
  const text = card.textContent;
  expect(text).toContain("running");
  expect(text).toContain("Review the first line");
  expect(text).toContain("reviewer");
  expect(text).toContain("gpt-test");
  expect(text).toContain("2s");
  expect(text).toContain("↑1.2K ↓300");
  // Stacking is the job card's read: a delegate's facts are short one-liners,
  // so its fact list keeps the compact side-by-side layout.
  expect(card.querySelector("dl")?.className).not.toContain("stackedList");
});

// A blank resolvedModel is absence, not a model name: the card falls through
// to the next name the projection carries.
test("delegate card skips a blank resolved model", () => {
  vi.useFakeTimers();
  render(
    <EntityRef
      view={delegateView("dlg_blank_model", {}, { resolvedModel: "  ", model: "fallback-model" })}
      id="dlg_blank_model"
    />,
  );

  expect(focusCard().textContent).toContain("fallback-model");
});

test("an ended running job shows ended without a live indicator or stale caption", () => {
  vi.useFakeTimers();
  render(
    <EntityRef
      view={jobView(
        "job_ended",
        "Retained job",
        { stale: true, ended: true },
        { status: "running", outcome: undefined, terminal: false, endedAt: undefined, exitCode: undefined },
      )}
      id="job_ended"
    />,
  );

  const card = focusCard();
  expect(card.textContent).toContain("ended");
  expect(card.textContent).not.toContain("stale");
  expect(card.textContent?.toLowerCase()).not.toContain("running");
  expect(card.querySelector('[data-state="running"]')).toBeNull();
});

test("a stale running job shows stale without a live indicator", () => {
  vi.useFakeTimers();
  render(
    <EntityRef
      view={jobView(
        "job_stale",
        "Retained job",
        { stale: true },
        { status: "running", outcome: undefined, terminal: false, endedAt: undefined, exitCode: undefined },
      )}
      id="job_stale"
    />,
  );

  const card = focusCard();
  expect(card.textContent).toContain("stale");
  expect(card.textContent?.toLowerCase()).not.toContain("running");
  expect(card.querySelector('[data-state="running"]')).toBeNull();
});

test("an ended delegate suppresses retained running and quiet indicators", () => {
  vi.useFakeTimers();
  render(
    <EntityRef
      view={delegateView("dlg_ended", { ended: true }, { status: "running", runningForMs: 9_000, quietForMs: 4_000 })}
      id="dlg_ended"
    />,
  );

  const text = focusCard().textContent?.toLowerCase();
  expect(text).toContain("ended");
  expect(text).not.toContain("stale");
  expect(text).not.toContain("running");
  expect(text).not.toContain("quiet");
});

test.each([
  ["missing", { watch_id: "watch_missing", watching: false }],
  ["ended", { watch_id: "watch_missing", watching: false, end_reason: "cleared" }],
])("a source-less %s watch does not claim this session as its source", (_state, raw) => {
  vi.useFakeTimers();
  render(<EntityRef view={watchView("watch_missing", raw)} id="watch_missing" />);

  expect(cardField(focusCard(), "source")).toBeNull();
});

test("partial supplied usage renders without inventing absent counters", () => {
  vi.useFakeTimers();
  render(<EntityRef view={delegateView("dlg_partial", {}, { usage: { outputTokens: 300 } })} id="dlg_partial" />);
  const card = focusCard();
  expect(card.textContent).toContain("↓300");
  expect(card.textContent).not.toContain("↑0");
});

test("context owner selects the authoritative action among identical logical IDs on different sources", () => {
  const id = "job_02wMz5TxvEMoJEDTDGOTil_000000000123";
  const own = jobView(id, "selected", {}, { ownerRef: "local:s", transcriptRef: "job:own" });
  const other = jobView(id, "other", {}, { ownerRef: "remote:other", transcriptRef: "job:other" });
  render(
    <TranscriptRenderProvider
      sessionRef="local:s"
      entities={
        new Map([
          [own.id, own],
          [other.id, other],
        ])
      }
    >
      <EntityRef id={id} />
    </TranscriptRenderProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Open job log" }));
  expect(workspaceStore.getState().panes.filter((p) => p.type === "transcript")).toEqual([
    expect.objectContaining({ params: { ref: "job:own", parentRef: "local:s" } }),
  ]);
});

test("ambiguous delegate evidence for one owner leaves the logical ID without an action", () => {
  const id = "dlg_034HQ2kSDXfKFq1mm3idL1";
  const first = delegateView(id, {}, { transcriptRef: "remote:first" }),
    second = delegateView(id, {}, { transcriptRef: "remote:second" });
  render(
    <TranscriptRenderProvider
      sessionRef="local:s"
      entities={
        new Map([
          [first.id, first],
          [second.id, second],
        ])
      }
    >
      <EntityRef id={id} />
    </TranscriptRenderProvider>,
  );
  expect(screen.getByText(id)).toBeTruthy();
  expect(screen.queryByTestId("entity-trigger")).toBeNull();
  expect(screen.queryByRole("button")).toBeNull();
});

function delegateActivityView(id = "dlg_activity", overrides: Partial<ActivityDelegate> = {}): EntityView {
  const delegate: ActivityDelegate = {
    ownerSessionId: "s",
    ownerRef: "local:s",
    childSessionId: "child",
    childRef: "local:child",
    transcriptRef: "local:child",
    type: "delegate",
    status: "idle",
    outcome: "completed",
    terminal: true,
    task: "Review the activity timing",
    runStartedAt: "2026-09-28T20:00:00Z",
    runEndedAt: "2026-09-28T20:00:30Z",
    ...overrides,
    delegateId: id,
    branch: {},
  };
  const tree: ActivityTree = {
    revision: 1,
    root: {
      kind: "session",
      sessionId: "s",
      ref: "local:s",
      label: "root",
      aggregate: "completed",
      counts: { active: 0, failed: 0, completed: 1, complete: true },
      entries: [{ kind: "delegate", delegate }],
      branch: {},
    },
  };
  const view = findEntityView(
    buildEntityView({ sessionRef: "local:s", tree, turns: [], stale: false, ended: false }),
    "delegate",
    id,
    "local:s",
  );
  if (!view) throw new Error("expected delegate activity fixture to resolve");
  return view;
}

test("settled delegate activity row derives duration from run timestamps without durationMs", () => {
  vi.useFakeTimers();
  render(<EntityRef view={delegateActivityView("dlg_settled")} id="dlg_settled" />);

  const card = focusCard();
  expect(cardField(card, "duration")?.textContent).toBe("30s");
  expect(cardField(card, "running")).toBeNull();
  expect(cardField(card, "quiet")).toBeNull();
});

test("settled delegate activity row with zero elapsed timestamps shows a zero duration", () => {
  vi.useFakeTimers();
  render(
    <EntityRef
      view={delegateActivityView("dlg_zero", {
        runStartedAt: "2026-09-28T20:00:00Z",
        runEndedAt: "2026-09-28T20:00:00Z",
      })}
      id="dlg_zero"
    />,
  );

  expect(cardField(focusCard(), "duration")?.textContent).toBe("0s");
});

// --- segmentEntityIds protected spans --------------------------------------

function seg(text: string, protect?: ProtectedSpan): string[] {
  return segmentEntityIds(text, protect).map((s) => (s.kind === "entity" ? `<${s.id}>` : s.text));
}

test.each([
  {
    name: "without protection, an id inside a URL segments like any other id",
    text: `Read https://x/jobs/${SUMMARY_ENTITY_JOB}/log`,
    protect: undefined,
    expected: ["Read https://x/jobs/", `<${SUMMARY_ENTITY_JOB}>`, "/log"],
  },
  {
    name: "an id overlapping the protected span stays part of the surrounding text run",
    text: `Read ${SUMMARY_ENTITY_JOB} done`,
    protect: { start: "Read ".length + 2, end: "Read ".length + 10 },
    expected: [`Read ${SUMMARY_ENTITY_JOB} done`],
  },
  {
    name: "a span covering a whole URL keeps the URL one text segment",
    text: `Read https://x/jobs/${SUMMARY_ENTITY_JOB}/log · 200`,
    protect: { start: "Read ".length, end: `Read https://x/jobs/${SUMMARY_ENTITY_JOB}/log`.length },
    expected: [`Read https://x/jobs/${SUMMARY_ENTITY_JOB}/log · 200`],
  },
  {
    name: "ids adjacent to the protected span still segment: touching edges is not overlap",
    text: `${SUMMARY_ENTITY_JOB} and ${SUMMARY_ENTITY_JOB}`,
    protect: { start: 0, end: SUMMARY_ENTITY_JOB.length },
    expected: [`${SUMMARY_ENTITY_JOB} and `, `<${SUMMARY_ENTITY_JOB}>`],
  },
])("segmentEntityIds: $name", ({ text, protect, expected }) => {
  expect(seg(text, protect)).toEqual(expected);
});
