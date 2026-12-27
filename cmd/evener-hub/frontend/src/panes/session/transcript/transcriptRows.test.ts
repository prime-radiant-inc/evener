import type { ItemModel, ThreadModel, TranscriptProjection, TurnModel } from "@evener/appwire-client";
import { createTranscriptProjector, makeTranscriptDisplayConfig, projectThread } from "@evener/appwire-client";
import { notificationWireItem } from "@evener/appwire-client/testing/notificationWireFixtures";
import { describe, expect, test } from "vitest";
import "./tools";
import {
  createTranscriptAnchorPlanner,
  createTranscriptRowPlanner,
  type TranscriptAnchorEntry,
  type TranscriptBodyRow,
  transcriptAnchorEntriesForRows,
  transcriptEligibleDisclosureIdsForRows,
  transcriptFirstRowIndexForTurn,
  transcriptFullBaselineDisclosureIdsForRows,
  transcriptRowsForProjection,
  transcriptSeenDividerRowIndex,
  transcriptSourceTurnRowIndexesForRows,
} from "./transcriptRows";

const BASE_THREAD = {
  ref: "session:rows",
  threadId: "thread:rows",
  name: "rows",
  status: { type: "idle" },
  modelProvider: "test",
  model: "test-model",
  askPending: false,
  pendingEscalations: [],
} as unknown as Omit<ThreadModel, "turns">;

function item(id: string, type: string, overrides: Partial<ItemModel> = {}): ItemModel {
  return { id, turnId: "turn_1", type, text: "", status: "completed", ...overrides };
}

function readCall(id: string, turnId: string, overrides: Partial<ItemModel> = {}): ItemModel {
  return item(id, "commandExecution", {
    turnId,
    toolName: "read_file",
    description: "Read a file",
    argumentsJSON: JSON.stringify({ path: `${id}.ts` }),
    output: "contents",
    ...overrides,
  });
}

function turn(id: string, items: ItemModel[], overrides: Partial<TurnModel> = {}): TurnModel {
  return { id, status: "completed", items: items.map((entry) => ({ ...entry, turnId: id })), ...overrides };
}

function threadWith(turns: TurnModel[]): ThreadModel {
  return { ...BASE_THREAD, turns } as unknown as ThreadModel;
}

function preset(level: "chat" | "intent" | "tools" | "activity" | "full", advanced: Record<string, unknown> = {}) {
  return makeTranscriptDisplayConfig({ kind: "preset", level }, { systemEvents: true, ...advanced });
}

let turnSequence = 0;
function rowId(prefix: string): string {
  turnSequence += 1;
  return `${prefix}-${turnSequence}`;
}

function countReads<T extends object>(target: T, key: keyof T, counter: { reads: number }) {
  const value = target[key];
  Object.defineProperty(target, key, {
    configurable: true,
    get() {
      counter.reads += 1;
      return value;
    },
  });
}

describe("transcriptRowsForProjection item rows", () => {
  test("flattens a multi-item turn into item rows and one folded tool run", () => {
    const first = readCall(rowId("read"), "turn_1");
    const second = readCall(rowId("read"), "turn_1");
    const third = readCall(rowId("read"), "turn_1");
    const model = threadWith([
      turn("turn_1", [
        item("user_1", "userMessage", { text: "please read" }),
        first,
        second,
        third,
        item("agent_1", "agentMessage", { text: "read them" }),
      ]),
    ]);

    const projection = projectThread(model, preset("tools"));
    const rows = transcriptRowsForProjection(projection);

    expect(rows.map((row) => row.kind)).toEqual(["item", "toolRun", "item"]);

    const run = rows[1];
    expect(run?.kind).toBe("toolRun");
    if (run?.kind !== "toolRun") throw new Error("expected a folded tool run");
    expect(run.id).toBe(`run:${first.id}`);
    expect(run.run.entries.map((entry) => entry.item.id)).toEqual([first.id, second.id, third.id]);
    expect(run.toolCardPosition).toBe("only");

    // The footer exists only when its separator has something to show.
    const metaRows = transcriptRowsForProjection(
      projectThread(
        threadWith([
          turn(
            "turn_1",
            [
              item("user_1", "userMessage", { text: "please read" }),
              first,
              second,
              third,
              item("agent_1", "agentMessage", { text: "read them" }),
            ],
            { durationMs: 1234 },
          ),
        ]),
        preset("tools", { roundTimings: true }),
      ),
    );
    const footer = metaRows.at(-1);
    expect(footer?.kind).toBe("turnFooter");
    if (footer?.kind !== "turnFooter") throw new Error("expected a turn footer");
    expect(footer.id).toBe("turn-footer:turn_1");
    expect(footer.showTurnSeparator).toBe(true);
    expect(footer.showFailureEndCap).toBe(false);
  });

  test("filters a suppressed task_list view and empty replies while keeping adjacent tool-card positions", () => {
    const readA = readCall(rowId("read"), "turn_1");
    const view = item(rowId("task"), "commandExecution", {
      turnId: "turn_1",
      toolName: "task_list",
      argumentsJSON: JSON.stringify({ action: "view" }),
      status: "completed",
    });
    const readB = readCall(rowId("read"), "turn_1");
    const emptyReply = item(rowId("empty"), "agentMessage", { turnId: "turn_1", text: "" });
    const readC = readCall(rowId("read"), "turn_1");
    const model = threadWith([turn("turn_1", [readA, view, readB, emptyReply, readC])]);

    const projection = projectThread(model, preset("tools"));
    const rows = transcriptRowsForProjection(projection);

    const itemRows = rows.filter((row) => row.kind === "item");
    expect(itemRows.map((row) => (row.kind === "item" ? row.item.id : ""))).toEqual([readA.id, readB.id, readC.id]);
    expect(itemRows.map((row) => (row.kind === "item" ? row.toolCardPosition : undefined))).toEqual([
      "first",
      "last",
      "only",
    ]);
    expect(rows.some((row) => row.kind === "item" && row.item.id === view.id)).toBe(false);
    expect(rows.some((row) => row.kind === "item" && row.item.id === emptyReply.id)).toBe(false);
  });

  test("keeps a live empty thought's row and drops a settled empty thought's row", () => {
    const liveThought = item(rowId("live-thought"), "reasoning", {
      turnId: "turn_1",
      status: "inProgress",
      reasoningSummaries: [],
    });
    const liveModel = threadWith([turn("turn_1", [liveThought], { status: "inProgress" })]);
    const liveRows = transcriptRowsForProjection(projectThread(liveModel, preset("intent")));
    expect(liveRows.some((row) => row.kind === "item" && row.item.id === liveThought.id)).toBe(true);

    const settledThought = item(rowId("settled-thought"), "reasoning", {
      turnId: "turn_2",
      status: "completed",
      reasoningSummaries: [],
    });
    const settledModel = threadWith([turn("turn_2", [settledThought])]);
    const settledRows = transcriptRowsForProjection(projectThread(settledModel, preset("intent")));
    expect(settledRows.some((row) => row.kind === "item" && row.item.id === settledThought.id)).toBe(false);
  });

  test("keeps a settled body-omitted thought's row so its disclosure can hydrate", () => {
    const omittedThought = item(rowId("omitted-thought"), "reasoning", {
      turnId: "turn_3",
      status: "completed",
      reasoningSummaries: [],
      bodyOmitted: true,
      outlineMeta: { thoughtPreview: "Pondered the seam" },
    });
    const model = threadWith([turn("turn_3", [omittedThought])]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    expect(rows.some((row) => row.kind === "item" && row.item.id === omittedThought.id)).toBe(true);
  });

  test("keeps a settled body-omitted reply's row so it can hydrate", () => {
    const omittedReply = item(rowId("omitted-reply"), "agentMessage", {
      turnId: "turn_4",
      status: "completed",
      text: "",
      bodyOmitted: true,
    });
    const model = threadWith([turn("turn_4", [omittedReply])]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("chat")));

    expect(rows.some((row) => row.kind === "item" && row.item.id === omittedReply.id)).toBe(true);
  });
});

describe("createTranscriptAnchorPlanner anchor reuse", () => {
  interface AnchorFrame {
    readonly rows: readonly TranscriptBodyRow[];
    readonly anchors: readonly TranscriptAnchorEntry[];
  }

  function planAnchorFrames(
    config: ReturnType<typeof preset>,
    frames: readonly { readonly turns: readonly TurnModel[]; readonly divider?: string }[],
  ): AnchorFrame[] {
    const projector = createTranscriptProjector();
    const planRows = createTranscriptRowPlanner();
    const planAnchors = createTranscriptAnchorPlanner();
    return frames.map(({ turns, divider }) => {
      const projection = projector.project(threadWith([...turns]), config);
      const rows = planRows(projection, divider);
      const anchors = planAnchors(rows);
      expect(anchors).toEqual(transcriptAnchorEntriesForRows(rows));
      return { rows, anchors };
    });
  }

  function frameAt(frames: readonly AnchorFrame[], index: number): AnchorFrame {
    const frame = frames[index];
    if (frame === undefined) throw new Error("expected an anchor frame");
    return frame;
  }

  test.each(["item", "quietYieldGroup"])("a text delta reuses anchors without rereading a retained %s", (kind) => {
    const history = [
      turn("turn_1", [
        item("prompt_1", "systemMessage", { eventKind: "system_prompt", text: "session prompt" }),
        item("user_1", "userMessage", { text: "start" }),
        item("reply_1", "agentMessage", { text: "settled", transcriptKey: "recorded-1" }),
      ]),
    ];
    if (kind === "quietYieldGroup") {
      const quietYield = (id: string) => item(id, "systemMessage", { eventKind: "quiet_yield", text: "" });
      history.unshift(turn("turn_q1", [quietYield("quiet_1")]), turn("turn_q2", [quietYield("quiet_2")]));
    }
    const streamingTurn = (pendingText: string[]) =>
      turn("turn_2", [item("tail_1", "agentMessage", { status: "inProgress", pendingText })], {
        status: "inProgress",
      });
    const config = preset("chat", { promptEvents: false });
    const projector = createTranscriptProjector();
    const planRows = createTranscriptRowPlanner();
    const projection = projector.project(threadWith([...history, streamingTurn(["streaming"])]), config);
    const rows = planRows(projection);
    const plan = createTranscriptAnchorPlanner();
    const first = plan(rows);
    const changedProjection = projector.project(threadWith([...history, streamingTurn(["streaming more"])]), config);
    const changedRows = planRows(changedProjection);
    const reference = transcriptAnchorEntriesForRows(changedRows);

    const counter = { reads: 0 };
    expect(changedRows[0]?.kind).toBe(kind);
    for (const row of changedRows) {
      if (row.kind === "quietYieldGroup") {
        expect(row.entries).toHaveLength(2);
        for (const entry of row.entries) countReads(entry, "sourceIndex", counter);
      }
      if (row.kind !== "item" || row.item.id === "tail_1") continue;
      const historical = row.entry.item;
      countReads(row, "entry", counter);
      countReads(historical, "id", counter);
      countReads(historical, "transcriptKey", counter);
    }
    counter.reads = 0;
    const next = plan(changedRows);
    expect(counter.reads).toBe(0);
    expect(next).toBe(first);
    expect(next).toEqual(reference);
  });

  test("rebuilds anchors for a same-count row reorder", () => {
    const first = turn("turn_1", [item("user_1", "userMessage", { text: "one" })]);
    const second = turn("turn_2", [item("user_2", "userMessage", { text: "two" })]);
    const frames = planAnchorFrames(preset("chat"), [{ turns: [first, second] }, { turns: [second, first] }]);
    const before = frameAt(frames, 0);
    const after = frameAt(frames, 1);

    expect(after.rows.map((row) => (row.kind === "item" ? row.item.id : ""))).toEqual(["user_2", "user_1"]);
    expect(after.anchors).not.toBe(before.anchors);
  });

  test("rebuilds anchors when a row's source identity changes", () => {
    const keyed = item("agent_1", "agentMessage", { transcriptKey: "key-one", text: "answer" });
    const keyChanged = item("agent_1", "agentMessage", { transcriptKey: "key-two", text: "answer" });
    const idChanged = item("agent_2", "agentMessage", { transcriptKey: "key-two", text: "answer" });
    const frames = planAnchorFrames(preset("chat"), [
      { turns: [turn("turn_1", [keyed])] },
      { turns: [turn("turn_1", [keyChanged])] },
      { turns: [turn("turn_1", [idChanged])] },
    ]);
    const before = frameAt(frames, 0);
    const afterKey = frameAt(frames, 1);
    const afterId = frameAt(frames, 2);

    expect(before.anchors.map((anchor) => anchor.id)).toEqual(["key-one"]);
    expect(afterKey.anchors.map((anchor) => anchor.id)).toEqual(["key-two"]);
    expect(afterId.anchors.map((anchor) => anchor.sourceItemId)).toEqual(["agent_2"]);
    expect(afterKey.anchors).not.toBe(before.anchors);
    expect(afterId.anchors).not.toBe(afterKey.anchors);
  });

  test("rebuilds anchors when rows regroup without changing the row count", () => {
    const lead = turn("turn_1", [readCall("call_1", "turn_1")]);
    const tail = turn("turn_2", [readCall("call_2", "turn_2")]);
    const frames = planAnchorFrames(preset("intent"), [{ turns: [lead] }, { turns: [lead, tail] }]);
    const alone = frameAt(frames, 0);
    const grouped = frameAt(frames, 1);

    expect(alone.rows.map((row) => row.kind)).toEqual(["intentGroup"]);
    expect(grouped.rows.map((row) => row.kind)).toEqual(["intentGroup"]);
    expect(alone.anchors).toHaveLength(1);
    expect(grouped.anchors).toHaveLength(2);
    expect(grouped.anchors).not.toBe(alone.anchors);
  });

  test("rebuilds anchors when a seen divider inserts or moves between rows", () => {
    const turns = [
      turn("turn_1", [item("user_1", "userMessage", { text: "one" })]),
      turn("turn_2", [
        item("user_2", "userMessage", { text: "two" }),
        item("agent_2", "agentMessage", { text: "answer" }),
      ]),
    ];
    const frames = planAnchorFrames(preset("chat"), [
      { turns },
      { turns, divider: "turn_2" },
      { turns, divider: "turn_1" },
    ]);
    const plain = frameAt(frames, 0);
    const inserted = frameAt(frames, 1);
    const moved = frameAt(frames, 2);

    expect(inserted.rows.map((row) => row.kind)).toEqual(["item", "item", "seenDivider", "item"]);
    expect(plain.anchors.find((anchor) => anchor.id === "agent_2")?.index).toBe(2);
    expect(inserted.anchors.find((anchor) => anchor.id === "agent_2")?.index).toBe(3);
    expect(moved.anchors.find((anchor) => anchor.id === "user_2")?.index).toBe(2);
    expect(inserted.anchors).not.toBe(plain.anchors);
    expect(moved.anchors).not.toBe(inserted.anchors);
  });
});

describe("transcriptRowsForProjection action groups", () => {
  const thought = (id: string, overrides: Partial<ItemModel> = {}) =>
    item(id, "reasoning", { reasoningSummaries: [["a thought"]], ...overrides });

  test("lists adjacent thoughts inside one action group, uncounted and in order", () => {
    const model = threadWith([
      turn("turn_1", [
        thought("first-thought"),
        readCall("call_1", "turn_1"),
        thought("middle-thought"),
        readCall("call_2", "turn_1"),
        thought("last-thought"),
      ]),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup"]);
    const group = rows[0];
    if (group?.kind !== "intentGroup") throw new Error("expected a coalesced action group");
    // The group is keyed by its first call, not a thought that preceded it.
    expect(group.id).toBe("intent-group:intent:call_1");
    expect(group.entries.map((entry) => entry.kind)).toEqual(["thinking", "intent", "thinking", "intent", "thinking"]);
    expect(group.entries.map((entry) => entry.item.id)).toEqual([
      "first-thought",
      "call_1",
      "middle-thought",
      "call_2",
      "last-thought",
    ]);
  });

  test("leaves a thought with no action in its stretch as its own row", () => {
    const model = threadWith([
      turn("turn_1", [thought("only-thought")]),
      turn("turn_2", [item("reply", "agentMessage", { text: "done" }), thought("after-reply")]),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    expect(rows.map((row) => row.kind)).toEqual(["item", "item", "item"]);
    expect(rows.map((row) => (row.kind === "item" ? row.item.id : null))).toEqual([
      "only-thought",
      "reply",
      "after-reply",
    ]);
  });

  test("a reply ends the stretch so a following thought joins only the next action group", () => {
    const model = threadWith([
      turn("turn_1", [
        readCall("call_1", "turn_1"),
        item("reply", "agentMessage", { text: "between" }),
        thought("later-thought"),
        readCall("call_2", "turn_1"),
      ]),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup", "item", "intentGroup"]);
    const second = rows[2];
    if (second?.kind !== "intentGroup") throw new Error("expected a second action group");
    expect(second.id).toBe("intent-group:intent:call_2");
    expect(second.entries.map((entry) => entry.item.id)).toEqual(["later-thought", "call_2"]);
  });

  test("keeps a failed thought inside the action group as a redacted critical row", () => {
    const failedThought = thought("failed-thought", { status: "failed", error: "cut short" });
    const model = threadWith([turn("turn_1", [readCall("call_1", "turn_1"), failedThought])]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup"]);
    const group = rows[0];
    if (group?.kind !== "intentGroup") throw new Error("expected a coalesced action group");
    expect(group.entries.map((entry) => entry.kind)).toEqual(["intent", "critical"]);
    const failed = group.entries[1];
    if (failed?.kind !== "critical") throw new Error("expected a critical thought entry");
    expect(failed.redacted).toBe(true);
  });

  test("an empty settled thought neither joins nor breaks the action stretch", () => {
    const emptyThought = item("empty-thought", "reasoning", { reasoningSummaries: [] });
    const model = threadWith([
      turn("turn_1", [readCall("call_1", "turn_1"), emptyThought, readCall("call_2", "turn_1")]),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup"]);
    const group = rows[0];
    if (group?.kind !== "intentGroup") throw new Error("expected a coalesced action group");
    expect(group.entries.map((entry) => entry.item.id)).toEqual(["call_1", "call_2"]);
  });

  test("a trailing empty thought does not hide a cross-turn group's separator ownership", () => {
    const emptyThought = item("empty-thought", "reasoning", { reasoningSummaries: [] });
    const model = threadWith([
      turn("turn_1", [readCall("call_1", "turn_1"), emptyThought], { durationMs: 1000 }),
      turn("turn_2", [readCall("call_2", "turn_2")], { durationMs: 1000 }),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent", { roundTimings: true })));

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup", "turnFooter"]);
    const group = rows[0];
    if (group?.kind !== "intentGroup") throw new Error("expected a coalesced action group");
    expect(group.entries.map((entry) => entry.item.id)).toEqual(["call_1", "call_2"]);
    const footer = rows[1];
    if (footer?.kind !== "turnFooter") throw new Error("expected the final turn's footer");
    expect(footer.id).toBe("turn-footer:turn_2");
    expect(footer.showTurnSeparator).toBe(true);
  });

  test("appending an action keeps earlier group members without rereading their IDs", () => {
    const projector = createTranscriptProjector();
    const plan = createTranscriptRowPlanner();
    const calls = ["first", "middle", "last"].map((id) => readCall(id, "turn_1"));
    const project = (items: ItemModel[]) =>
      projector.project(threadWith([{ id: "turn_1", status: "inProgress", items }]), preset("intent"));
    const [initial] = plan(project(calls));
    if (initial?.kind !== "intentGroup") throw new Error("missing initial action group");
    const middle = initial.entries[1];
    if (!middle) throw new Error("missing middle action");
    const appended = project([...calls, readCall("next", "turn_1")]);
    expect(appended.turns[0]?.entries[1]).toBe(middle);
    const counter = { reads: 0 };
    countReads(middle, "id", counter);

    const rows = plan(appended);
    expect(rows).toHaveLength(1);
    const [group] = rows;
    if (group?.kind !== "intentGroup") throw new Error("missing appended action group");
    expect(group.id).toBe(initial.id);
    expect(group.entries.map((entry) => entry.item.id)).toEqual(["first", "middle", "last", "next"]);
    expect(counter.reads).toBe(0);
  });

  test("a growing intent group only rechecks suppression for changed calls", () => {
    let reads = 0;
    const view = {
      ...item("task", "commandExecution", { argumentsJSON: JSON.stringify({ action: "view" }) }),
      get toolName() {
        reads++;
        return "task_list";
      },
    };
    const call = readCall("call", "turn_1");
    const later = readCall("later", "turn_1");
    const project = (items: ItemModel[]) =>
      projectThread(threadWith([{ id: "turn_1", status: "inProgress", items }]), preset("intent"));
    const initial = project([view, call]);
    const appended = project([view, call, later]);
    const changed = project([readCall(view.id, "turn_1"), call, later]);
    const plan = createTranscriptRowPlanner();
    const members = (projection: TranscriptProjection) => {
      const [group] = plan(projection);
      if (group?.kind !== "intentGroup") throw new Error("missing action group");
      return group.entries.map((entry) => entry.item.id);
    };
    reads = 0;
    expect(members(initial)).toEqual([call.id]);
    expect(reads).toBeGreaterThan(0);
    reads = 0;
    expect(members(appended)).toEqual([call.id, later.id]);
    expect(members(changed)).toEqual([view.id, call.id, later.id]);
    expect(reads).toBe(0);
  });

  test("a suppressed call does not form a ghost action group or swallow an adjacent thought", () => {
    const thought = item("thought", "reasoning", { reasoningSummaries: [["a thought"]] });
    const view = item("task_view", "commandExecution", {
      toolName: "task_list",
      argumentsJSON: JSON.stringify({ action: "view" }),
    });
    const rows = transcriptRowsForProjection(
      projectThread(threadWith([turn("turn_1", [thought, view])]), preset("intent")),
    );

    expect(rows.map((row) => row.kind)).toEqual(["item"]);
    const row = rows[0];
    if (row?.kind !== "item") throw new Error("expected the thought as a standalone row");
    expect(row.item.id).toBe("thought");
  });

  test("a suppressed call stays out of an action group named by the next action", () => {
    const view = item("task_view", "commandExecution", {
      toolName: "task_list",
      argumentsJSON: JSON.stringify({ action: "view" }),
    });
    const thought = item("thought", "reasoning", { reasoningSummaries: [["a thought"]] });
    const call = readCall("call_1", "turn_1");
    const rows = transcriptRowsForProjection(
      projectThread(threadWith([turn("turn_1", [view, thought, call])]), preset("intent")),
    );

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup"]);
    const group = rows[0];
    if (group?.kind !== "intentGroup") throw new Error("expected an action group");
    expect(group.id).toBe("intent-group:intent:call_1");
    expect(group.entries.map((entry) => entry.item.id)).toEqual(["thought", "call_1"]);
  });

  test("a thought in a coalesced quiet wake does not strand an action group starting there", () => {
    const quiet = (id: string) => item(id, "systemMessage", { eventKind: "quiet_yield", text: "" });
    const thought = item("thought", "reasoning", { reasoningSummaries: [["a thought"]] });
    const model = threadWith([
      turn("turn_1", [quiet("quiet_1")]),
      turn("turn_2", [quiet("quiet_2"), thought]),
      turn("turn_3", [readCall("call_1", "turn_3")]),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    expect(rows.map((row) => row.kind)).toEqual(["quietYieldGroup", "intentGroup"]);
    const group = rows[1];
    if (group?.kind !== "intentGroup") throw new Error("expected the call's action group");
    expect(group.id).toBe("intent-group:intent:call_1");
    expect(group.entries.map((entry) => entry.item.id)).toEqual(["call_1"]);
  });

  test.each([
    [
      "a suppressed call",
      item("ignored", "commandExecution", {
        toolName: "task_list",
        argumentsJSON: JSON.stringify({ action: "view" }),
      }),
    ],
    ["an empty settled thought", item("ignored", "reasoning", { reasoningSummaries: [] })],
  ])("an intermediate turn holding only %s does not emit an extra separator", (_name, ignored) => {
    const model = threadWith([
      turn("turn_0", [readCall("call_1", "turn_0")], { durationMs: 1000 }),
      turn("turn_1", [ignored], { durationMs: 1000 }),
      turn("turn_2", [readCall("call_2", "turn_2")], { durationMs: 1000 }),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent", { roundTimings: true })));

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup", "turnFooter"]);
    const footer = rows[1];
    if (footer?.kind !== "turnFooter") throw new Error("expected the final turn's footer");
    expect(footer.id).toBe("turn-footer:turn_2");
    expect(footer.showTurnSeparator).toBe(true);
  });

  test("a hidden-steering turn does not split the action group around it", () => {
    const model = threadWith([
      turn("turn_1", [readCall("call_1", "turn_1")]),
      turn("turn_hidden", [item("steer_hidden", "steering", { steeringKind: "notification", text: "tick" })]),
      turn("turn_2", [readCall("call_2", "turn_2")]),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("chat")));

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup"]);
    const group = rows[0];
    if (group?.kind !== "intentGroup") throw new Error("expected one action group");
    expect(group.entries.map((entry) => entry.item.id)).toEqual(["call_1", "call_2"]);
  });

  test("a growing turn rechecks a notification only when the item changes", () => {
    let reads = 0;
    const completed = notificationWireItem("job-shell-completed");
    const notice = {
      ...item("notice", "steering", { steeringKind: completed.steeringKind }),
      get text() {
        reads++;
        return completed.text ?? "";
      },
    };
    const failed = item(notice.id, "steering", {
      steeringKind: completed.steeringKind,
      text: notificationWireItem("job-shell-failed").text ?? "",
    });
    const quiet = item("yield", "systemMessage", { eventKind: "quiet_yield" });
    const previous = turn("turn_0", [item("earlier", "systemMessage", { eventKind: "quiet_yield" })]);
    const project = (items: ItemModel[]) =>
      projectThread(threadWith([previous, { id: "turn_1", status: "inProgress", items }]), preset("tools"));
    const initial = project([notice]);
    const reply = item("reply", "agentMessage", { status: "inProgress", pendingText: ["streaming"] });
    const appended = project([notice, reply]);
    const grouped = project([notice, quiet]);
    const changed = project([failed, quiet]);
    const plan = createTranscriptRowPlanner();
    const visibleItems = (projection: TranscriptProjection) =>
      plan(projection).flatMap((row) => (row.kind === "item" ? [row.item] : []));
    expect(visibleItems(initial)).toContain(notice);
    reads = 0;
    expect(visibleItems(appended)).toContain(reply);
    expect(plan(grouped).map((row) => row.kind)).toEqual(["quietYieldGroup"]);
    expect(visibleItems(changed)).toContain(failed);
    expect(reads).toBe(0);
  });

  test("a coalesced quiet wake keeps a preceding thought in the action group and out of the quiet group", () => {
    const thought = item("thought", "reasoning", { reasoningSummaries: [["a thought"]] });
    const quiet = (id: string) => item(id, "systemMessage", { eventKind: "quiet_yield", text: "" });
    const model = threadWith([
      turn("turn_0", [readCall("call_1", "turn_0")]),
      turn("turn_1", [thought, quiet("quiet_1")]),
      turn("turn_2", [quiet("quiet_2")]),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup", "quietYieldGroup"]);
    const group = rows[0];
    const quietGroup = rows[1];
    if (group?.kind !== "intentGroup" || quietGroup?.kind !== "quietYieldGroup") {
      throw new Error("expected an action group followed by a quiet group");
    }
    expect(group.entries.map((entry) => entry.item.id)).toEqual(["call_1", "thought"]);
    expect(quietGroup.entries.map((entry) => entry.item.id)).toEqual(["quiet_1", "quiet_2"]);
  });

  test("a lone quiet wake keeps a thought before its yield in the preceding action group", () => {
    const thought = item("thought", "reasoning", { reasoningSummaries: [["a thought"]] });
    const quiet = item("quiet_1", "systemMessage", { eventKind: "quiet_yield", text: "" });
    const model = threadWith([
      turn("turn_0", [readCall("call_1", "turn_0")]),
      turn("turn_1", [thought, quiet]),
      turn("turn_2", [readCall("call_2", "turn_2")]),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    const groups = rows.filter((row) => row.kind === "intentGroup");
    expect(groups.map((group) => group.entries.map((entry) => entry.item.id))).toEqual([
      ["call_1", "thought"],
      ["call_2"],
    ]);
  });

  test("a lone quiet wake keeps a thought after its yield in the following action group", () => {
    const thought = item("thought", "reasoning", { reasoningSummaries: [["a thought"]] });
    const quiet = item("quiet_1", "systemMessage", { eventKind: "quiet_yield", text: "" });
    const model = threadWith([
      turn("turn_0", [readCall("call_1", "turn_0")]),
      turn("turn_1", [quiet, thought]),
      turn("turn_2", [readCall("call_2", "turn_2")]),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("intent")));

    const groups = rows.filter((row) => row.kind === "intentGroup");
    expect(groups.map((group) => group.entries.map((entry) => entry.item.id))).toEqual([
      ["call_1"],
      ["thought", "call_2"],
    ]);
  });

  test.each(["intent", "tools"] as const)(
    "suppressed actions do not break quiet-wake coalescing at %s preset",
    (level) => {
      const quiet = (id: string) => item(id, "systemMessage", { eventKind: "quiet_yield", text: "" });
      const view = item("task_view", "commandExecution", {
        toolName: "task_list",
        argumentsJSON: JSON.stringify({ action: "view" }),
      });
      const model = threadWith([
        turn("turn_1", [quiet("quiet_1")]),
        turn("turn_2", [view, quiet("quiet_2")]),
        turn("turn_3", [quiet("quiet_3")]),
      ]);
      const rows = transcriptRowsForProjection(projectThread(model, preset(level)));

      expect(rows.map((row) => row.kind)).toEqual(["quietYieldGroup"]);
      const group = rows[0];
      if (group?.kind !== "quietYieldGroup") throw new Error("expected a coalesced quiet-yield group");
      expect(group.sourceTurnIds).toEqual(["turn_1", "turn_2", "turn_3"]);
      expect(group.quietCount).toBe(3);
      expect(group.entries.map((entry) => entry.item.id)).toEqual(["quiet_1", "quiet_2", "quiet_3"]);
    },
  );
});

describe("transcriptRowsForProjection quiet yield groups", () => {
  function watchUserTurn(): TurnModel {
    return turn("turn_u", [item("u1", "userMessage", { text: "watch" })]);
  }

  test.each(["chat", "intent", "tools", "activity", "full"] as const)(
    "folds consecutive notification-bearing quiet wakes into one group at %s preset",
    (level) => {
      const notificationWake = (id: string, jobId: string) =>
        turn(id, [
          item(`steer_${id}`, "steering", {
            steeringKind: "notification",
            text: `<job-notification job_id="${jobId}" event="progress" job_type="shell" status="running">\nworking\n</job-notification>`,
          }),
          { id: `qy_${id}`, turnId: id, type: "systemMessage", text: "quiet-sentinel", eventKind: "quiet_yield" },
        ]);
      const model = threadWith([
        watchUserTurn(),
        notificationWake("turn_w1", "job_1"),
        notificationWake("turn_w2", "job_2"),
      ]);

      const rows = transcriptRowsForProjection(projectThread(model, preset(level, { systemEvents: false })));
      expect(rows.at(-1)?.kind).toBe("quietYieldGroup");
      const last = rows.at(-1);
      if (last?.kind !== "quietYieldGroup") throw new Error("expected a quiet-yield group");
      expect(last.sourceTurnIds).toEqual(["turn_w1", "turn_w2"]);
      expect(last.quietCount).toBe(2);
    },
  );

  test.each(["intent", "tools", "activity", "full"] as const)(
    "breaks quiet yield grouping on a failed job notification while grouping routine wakes at %s preset",
    (level) => {
      const completedNotif = notificationWireItem("job-shell-completed");
      const failedNotif = notificationWireItem("job-shell-failed");
      const watchNotif = notificationWireItem("job-watch-send");
      const wake = (id: string, notif: typeof completedNotif, suffix: string): TurnModel =>
        turn(id, [
          item(`steer_${id}_${suffix}`, "steering", {
            steeringKind: notif.steeringKind,
            text: notif.text ?? "",
          }),
          {
            id: `qy_${id}_${suffix}`,
            turnId: id,
            type: "systemMessage",
            text: "quiet-sentinel",
            eventKind: "quiet_yield",
          },
        ]);
      const model = threadWith([
        watchUserTurn(),
        wake("turn_fail", failedNotif, "f"),
        wake("turn_ok1", completedNotif, "1"),
        wake("turn_ok2", watchNotif, "2"),
      ]);

      const rows = transcriptRowsForProjection(projectThread(model, preset(level, { systemEvents: false })));
      // The failed wake is rendered outside the group, before it.
      expect(rows.filter((row) => row.kind === "item" && row.entry.turnId === "turn_fail")).not.toHaveLength(0);
      expect(rows.at(-1)?.kind).toBe("quietYieldGroup");
      const last = rows.at(-1);
      if (last?.kind !== "quietYieldGroup") throw new Error("expected a quiet-yield group");
      expect(last.sourceTurnIds).toEqual(["turn_ok1", "turn_ok2"]);
      expect(last.quietCount).toBe(2);
    },
  );

  test.each(["intent", "tools", "activity", "full"] as const)(
    "folds settled healthy reasoning into a quiet group while breaking on live or failed reasoning at %s preset",
    (level) => {
      const settledWake = (id: string, thought: string): TurnModel =>
        turn(id, [
          item(`reason_${id}`, "reasoning", { text: "", reasoningSummaries: [[thought]] }),
          { id: `qy_${id}`, turnId: id, type: "systemMessage", text: "quiet-sentinel", eventKind: "quiet_yield" },
        ]);
      const model = threadWith([
        watchUserTurn(),
        settledWake("turn_r1", "thought-wake-1"),
        settledWake("turn_r2", "thought-wake-2"),
      ]);

      const rows = transcriptRowsForProjection(projectThread(model, preset(level, { systemEvents: false })));
      expect(rows.at(-1)?.kind).toBe("quietYieldGroup");
      const last = rows.at(-1);
      if (last?.kind !== "quietYieldGroup") throw new Error("expected a quiet-yield group");
      expect(last.sourceTurnIds).toEqual(["turn_r1", "turn_r2"]);
      expect(last.quietCount).toBe(2);

      // Failed or live reasoning breaks the quiet group.
      const brokenModel = threadWith([
        ...model.turns,
        turn(
          "turn_failed_r",
          [
            item("reason_fail", "reasoning", {
              text: "",
              reasoningSummaries: [["failed-thought"]],
              status: "failed",
            }),
          ],
          { status: "failed" },
        ),
        turn(
          "turn_live_r",
          [
            {
              id: "qy_pre",
              turnId: "turn_live_r",
              type: "systemMessage",
              text: "quiet-sentinel",
              eventKind: "quiet_yield",
            },
            item("reason_live", "reasoning", {
              text: "",
              reasoningSummaries: [["live-thought"]],
              status: "inProgress",
            }),
          ],
          { status: "inProgress" },
        ),
      ]);
      const brokenRows = transcriptRowsForProjection(
        projectThread(brokenModel, preset(level, { systemEvents: false })),
      );
      const brokenGroups = brokenRows.flatMap((row, index) => (row.kind === "quietYieldGroup" ? [index] : []));
      expect(brokenGroups).toHaveLength(1);
      // The failed thought and the live one are ordinary rows after the group.
      expect(brokenRows.some((row) => row.kind === "item" && row.entry.turnId === "turn_failed_r")).toBe(true);
      expect(brokenRows.some((row) => row.kind === "item" && row.entry.turnId === "turn_live_r")).toBe(true);
    },
  );
});

describe("transcriptRowsForProjection system groups", () => {
  test("groups three consecutive joinable system messages under the leader's stable key", () => {
    const notice = (id: string, transcriptKey: string) =>
      item(id, "systemMessage", { turnId: "turn_1", transcriptKey, text: `${id} happened`, eventKind: "environment" });
    const first = notice(rowId("system"), "key-system-1");
    const second = notice(rowId("system"), "key-system-2");
    const third = notice(rowId("system"), "key-system-3");
    let projection = projectThread(threadWith([turn("turn_1", [first, second, third])]), preset("full"));
    let rows = transcriptRowsForProjection(projection);

    expect(rows.map((row) => row.kind)).toEqual(["systemGroup"]);
    const group = rows[0];
    expect(group?.kind).toBe("systemGroup");
    if (group?.kind !== "systemGroup") throw new Error("expected a system group");
    expect(group.id).toBe(`system-group:${first.transcriptKey}`);
    expect(group.disclosureKey).toBe(first.transcriptKey);
    expect(group.items.map((entry) => entry.id)).toEqual([first.id, second.id, third.id]);

    // Below three members the notices stay individual item rows.
    projection = projectThread(threadWith([turn("turn_1", [first, second])]), preset("full"));
    rows = transcriptRowsForProjection(projection);
    expect(rows.map((row) => row.kind)).toEqual(["item", "item"]);
  });

  test("groups visible notices over the displayed turn, never a hidden prompt", () => {
    const prompt = item("prompt", "systemMessage", {
      turnId: "turn_1",
      eventKind: "system_prompt",
      text: "session prompt",
    });
    const firstNotice = item(rowId("system"), "systemMessage", {
      turnId: "turn_1",
      transcriptKey: "key-env-1",
      eventKind: "environment",
      text: "first environment",
    });
    const secondNotice = item(rowId("system"), "systemMessage", {
      turnId: "turn_1",
      transcriptKey: "key-env-2",
      eventKind: "environment",
      text: "second environment",
    });

    const leading = projectThread(
      threadWith([turn("turn_1", [prompt, firstNotice, secondNotice])]),
      preset("full", { promptEvents: false }),
    );
    expect(leading.turns[0]?.visibleItems.some((visible) => visible.id === prompt.id)).toBe(false);
    const leadingRows = transcriptRowsForProjection(leading);
    expect(leadingRows.map((row) => row.kind)).toEqual(["item", "item"]);
    expect(leadingRows.flatMap((row) => (row.kind === "item" ? [row.item.id] : []))).toEqual([
      firstNotice.id,
      secondNotice.id,
    ]);

    const trailing = projectThread(
      threadWith([turn("turn_1", [firstNotice, secondNotice, prompt])]),
      preset("full", { promptEvents: false }),
    );
    expect(trailing.turns[0]?.visibleItems.some((visible) => visible.id === prompt.id)).toBe(false);
    const trailingRows = transcriptRowsForProjection(trailing);
    expect(trailingRows.some((row) => row.kind === "systemGroup")).toBe(false);
    expect(trailingRows.flatMap((row) => (row.kind === "item" ? [row.item.id] : []))).toEqual([
      firstNotice.id,
      secondNotice.id,
    ]);
  });

  test("absorbs a critical tool-repair notice into the run's group row", () => {
    const notice = (id: string, transcriptKey: string, eventKind: string, text: string) =>
      item(id, "systemMessage", { turnId: "turn_1", transcriptKey, text, eventKind });
    const first = notice(rowId("system"), "key-repair-1", "environment", "first environment");
    const repair = notice(rowId("system"), "key-repair-2", "tool_repair", "repaired a call");
    const third = notice(rowId("system"), "key-repair-3", "environment", "third environment");
    const projection = projectThread(threadWith([turn("turn_1", [first, repair, third])]), preset("full"));
    const rows = transcriptRowsForProjection(projection);

    // SystemNoticeItem absorbs the repair notice into the group and renders
    // nothing on a row of its own, so the row list must not reserve one.
    expect(rows.map((row) => row.kind)).toEqual(["systemGroup"]);
    const group = rows[0];
    if (group?.kind !== "systemGroup") throw new Error("expected a system group");
    expect(group.entries.map((entry) => entry.item.id)).toEqual([first.id, repair.id, third.id]);
  });
});

describe("transcriptRowsForProjection turn footers", () => {
  test("carries the failure end cap on a failed turn's footer even when its separator is hidden", () => {
    const model = threadWith([
      turn("turn_1", [item("user_1", "userMessage", { text: "go" })], {
        status: "failed",
        error: { message: "the provider exploded" },
      }),
    ]);
    const rows = transcriptRowsForProjection(projectThread(model, preset("chat")));
    const footer = rows.find((row) => row.kind === "turnFooter");
    expect(footer?.kind).toBe("turnFooter");
    if (footer?.kind !== "turnFooter") throw new Error("expected a turn footer");
    expect(footer.showFailureEndCap).toBe(true);
    expect(footer.showTurnSeparator).toBe(false);

    const withMeta = transcriptRowsForProjection(
      projectThread(
        threadWith([
          turn("turn_1", [item("user_1", "userMessage", { text: "go" })], {
            status: "failed",
            error: { message: "the provider exploded" },
            durationMs: 12,
          }),
        ]),
        preset("chat", { roundTimings: true }),
      ),
    );
    const metaFooter = withMeta.find((row) => row.kind === "turnFooter");
    expect(metaFooter?.kind === "turnFooter" && metaFooter.showTurnSeparator).toBe(true);
  });
});

describe("transcriptRowsForProjection seen divider", () => {
  test("sits immediately before the boundary turn's first non-user row", () => {
    const model = threadWith([
      turn("turn_1", [
        item("user_1", "userMessage", { text: "hello" }),
        item("agent_1", "agentMessage", { text: "hi" }),
      ]),
      turn("turn_2", [
        item("user_2", "userMessage", { text: "new question" }),
        item("agent_2", "agentMessage", { text: "new answer" }),
      ]),
    ]);
    const projection = projectThread(model, preset("chat"));
    const rows = transcriptRowsForProjection(projection, "turn_2");

    const dividerIndex = rows.findIndex((row) => row.kind === "seenDivider");
    const divider = rows[dividerIndex];
    expect(divider?.kind).toBe("seenDivider");
    if (divider?.kind !== "seenDivider") throw new Error("expected a seen divider");
    expect(divider.id).toBe("seen-divider:turn_2");
    expect(divider.turnId).toBe("turn_2");
    const before = rows[dividerIndex - 1];
    const after = rows[dividerIndex + 1];
    expect(before?.kind === "item" && before.item.id === "user_2").toBe(true);
    expect(after?.kind === "item" && after.item.id === "agent_2").toBe(true);
  });

  test("sits after the boundary turn's last user row when its non-user rows render nothing", () => {
    const model = threadWith([
      turn("turn_1", [item("user_1", "userMessage", { text: "hello" })]),
      turn("turn_2", [
        item("user_2a", "userMessage", { text: "one" }),
        item("user_2b", "userMessage", { text: "two" }),
        item("empty_2", "agentMessage", { text: "" }),
      ]),
    ]);
    const projection = projectThread(model, preset("chat"));
    const rows = transcriptRowsForProjection(projection, "turn_2");

    const dividerIndex = rows.findIndex((row) => row.kind === "seenDivider");
    expect(dividerIndex).toBeGreaterThan(0);
    const before = rows[dividerIndex - 1];
    const after = rows[dividerIndex + 1];
    expect(before?.kind === "item" && before.item.id === "user_2b").toBe(true);
    expect(after).toBeUndefined();
    expect(transcriptSeenDividerRowIndex(rows, "turn_2")).toBe(dividerIndex);
    expect(transcriptSeenDividerRowIndex(rows, "turn_1")).toBe(-1);
    expect(transcriptSeenDividerRowIndex(rows, undefined)).toBe(-1);
  });

  test("keeps each lone quiet wake as its own rows, split at the boundary turn", () => {
    const quiet = (id: string) => item(id, "systemMessage", { eventKind: "quiet_yield", text: "" });
    const model = threadWith([turn("turn_1", [quiet("quiet_1")]), turn("turn_2", [quiet("quiet_2")])]);
    const projection = projectThread(model, preset("chat"));
    const rows = transcriptRowsForProjection(projection, "turn_2");

    // A lone wake never coalesces: it renders as the turn's own item.
    expect(rows.map((row) => row.kind)).toEqual(["item", "seenDivider", "item"]);
    const firstItem = rows[0];
    const secondItem = rows[2];
    expect(firstItem?.kind === "item" && firstItem.item.id).toBe("quiet_1");
    expect(secondItem?.kind === "item" && secondItem.item.id).toBe("quiet_2");
  });

  test("splits a quiet-yield group when the boundary turn is a hidden empty turn between quiet turns", () => {
    const quiet = (id: string) => item(id, "systemMessage", { eventKind: "quiet_yield", text: "" });
    const model = threadWith([
      turn("turn_1", [quiet("quiet_1")]),
      turn("turn_2", []),
      turn("turn_3", [quiet("quiet_3")]),
    ]);
    const projection = projectThread(model, preset("chat"));
    const rows = transcriptRowsForProjection(projection, "turn_2");

    expect(rows.map((row) => row.kind)).toEqual(["item", "seenDivider", "item"]);
    expect(transcriptFirstRowIndexForTurn(rows, "turn_2")).toBe(-1);
  });

  test("does not emit rows for a hidden empty turn when the boundary lands on the quiet turn after it", () => {
    const quiet = (id: string) => item(id, "systemMessage", { eventKind: "quiet_yield", text: "" });
    const model = threadWith([
      turn("turn_1", [quiet("quiet_1")]),
      turn("turn_2", []),
      turn("turn_3", [quiet("quiet_3")]),
    ]);
    const projection = projectThread(model, preset("chat"));
    const rows = transcriptRowsForProjection(projection, "turn_3");

    const ids = rows.map((row) => row.id);
    expect(new Set(ids).size).toBe(ids.length);
    expect(rows.map((row) => row.kind)).toEqual(["item", "seenDivider", "item"]);
    expect(transcriptFirstRowIndexForTurn(rows, "turn_3")).toBe(2);
  });

  test("leaves a trailing empty turn after a quiet run with no rows of its own", () => {
    const quiet = (id: string) => item(id, "systemMessage", { eventKind: "quiet_yield", text: "" });
    const model = threadWith([
      turn("turn_1", [quiet("quiet_1")]),
      turn("turn_2", [quiet("quiet_2")]),
      turn("turn_3", []),
    ]);
    const projection = projectThread(model, preset("chat"));
    const rows = transcriptRowsForProjection(projection);

    expect(rows.map((row) => row.kind)).toEqual(["quietYieldGroup"]);
    expect(transcriptFirstRowIndexForTurn(rows, "turn_3")).toBe(-1);
    expect(transcriptSourceTurnRowIndexesForRows(rows).get("turn_3")).toBeUndefined();
  });

  test("splits a cross-turn intent group at the boundary turn", () => {
    const action = (id: string) =>
      item(id, "commandExecution", {
        toolName: "read_file",
        description: "Read a file",
        argumentsJSON: JSON.stringify({ path: `${id}.ts` }),
        output: "contents",
      });
    const model = threadWith([turn("turn_1", [action("call_1")]), turn("turn_2", [action("call_2")])]);
    const projection = projectThread(model, preset("intent"));
    const rows = transcriptRowsForProjection(projection, "turn_2");

    expect(rows.map((row) => row.kind)).toEqual(["intentGroup", "seenDivider", "intentGroup"]);
    const firstGroup = rows[0];
    const secondGroup = rows[2];
    if (firstGroup?.kind !== "intentGroup" || secondGroup?.kind !== "intentGroup") {
      throw new Error("expected two intent groups");
    }
    expect(firstGroup.sourceTurnIds).toEqual(["turn_1"]);
    expect(secondGroup.sourceTurnIds).toEqual(["turn_2"]);
  });
});

describe("transcript row indexes and disclosure ids", () => {
  test("maps each turn to its last row", () => {
    const model = threadWith([
      turn("turn_1", [item("user_1", "userMessage", { text: "one" })]),
      turn("turn_2", [item("user_2", "userMessage", { text: "two" })]),
    ]);
    const projection = projectThread(model, preset("chat"));
    const rows = transcriptRowsForProjection(projection);
    const indexes = transcriptSourceTurnRowIndexesForRows(rows);

    expect(indexes.get("turn_1")).toBe(0);
    expect(indexes.get("turn_2")).toBe(1);
    expect(rows[indexes.get("turn_1") ?? -1]?.kind).toBe("item");
    expect(transcriptFirstRowIndexForTurn(rows, "turn_2")).toBe(1);
    expect(transcriptFirstRowIndexForTurn(rows, "turn_missing")).toBe(-1);
  });

  test("names disclosure ids by immutable recorded identity, never a transferable round key", () => {
    const user = item("user_1", "userMessage", { text: "go" });
    const thought = item("thought_1", "reasoning", {
      turnId: "turn_1",
      transcriptKey: "key-thought",
      roundId: "r1",
      reasoningSummaries: [["a thought"]],
      status: "completed",
    });
    const call = readCall("call_1", "turn_1", { transcriptKey: "key-call" });
    const reply = item("reply_1", "agentMessage", { turnId: "turn_1", transcriptKey: "key-reply", text: "done" });
    const model = threadWith([turn("turn_1", [user, thought, call, reply])]);

    const projection = projectThread(model, preset("full"));
    const rows = transcriptRowsForProjection(projection);
    const ids = transcriptEligibleDisclosureIdsForRows(rows, projection);

    expect(ids).toContain("key-thought");
    expect(ids).toContain("key-call");
    expect(ids).toContain(`summary:${call.id}`);
    expect(ids.some((id) => id.startsWith("round:"))).toBe(false);

    const anchors = transcriptAnchorEntriesForRows(rows);
    const thoughtAnchor = anchors.find((anchor) => anchor.id === "key-thought");
    expect(thoughtAnchor?.isMessage).toBe(false);
    const replyAnchor = anchors.find((anchor) => anchor.id === "key-reply");
    expect(replyAnchor?.isMessage).toBe(true);
  });

  test("anchors a folded tool run once and its members together, and names the run's disclosure", () => {
    const calls = [
      readCall("run_a", "turn_1", { transcriptKey: "key-run-a" }),
      readCall("run_b", "turn_1"),
      readCall("run_c", "turn_1"),
    ];
    const model = threadWith([turn("turn_1", calls)]);
    const projection = projectThread(model, preset("tools"));
    const rows = transcriptRowsForProjection(projection);
    const ids = transcriptEligibleDisclosureIdsForRows(rows, projection);
    const anchors = transcriptAnchorEntriesForRows(rows);

    const runRow = rows.find((row) => row.kind === "toolRun");
    expect(runRow?.kind).toBe("toolRun");
    if (runRow?.kind !== "toolRun") throw new Error("expected a folded tool run");
    expect(ids).toContain(runRow.id);
    // A member's body and summary are keyed by the item id its renderer uses,
    // which a transcript key can differ from.
    expect(ids).toContain("key-run-a");
    expect(ids).toContain("run_a");
    expect(ids).toContain("summary:run_a");

    const runAnchors = anchors.filter((anchor) => anchor.id === runRow.id);
    expect(runAnchors).toHaveLength(1);
    expect(runAnchors[0]?.members).toEqual(["key-run-a", "run_a", "run_b", "run_c"]);
  });

  test("an intent group contributes no inventory ids, so the closed baseline cannot shut it", () => {
    const calls = [readCall("intent_a", "turn_1"), readCall("intent_b", "turn_1")];
    const model = threadWith([turn("turn_1", calls)]);
    const projection = projectThread(model, preset("intent"));
    const rows = transcriptRowsForProjection(projection);
    const ids = transcriptEligibleDisclosureIdsForRows(rows, projection);

    const group = rows.find((row) => row.kind === "intentGroup");
    if (group?.kind !== "intentGroup") throw new Error("expected a coalesced intent group");
    // Leaving Full establishes a closed baseline over the inventory, and an id
    // in it overrides the Intent preset's open default. Full renders these
    // actions as plain tool rows, so the group owns no Full baseline reset.
    expect(ids).not.toContain(group.id);
    expect(ids).not.toContain("intent_a");
    expect(ids).not.toContain("intent_b");
  });

  test("a quiet-yield group's members join Full's open baseline and not the closed one", () => {
    const thought = item("thought_1", "reasoning", {
      reasoningSummaries: [["Checking whether the build is still running."]],
    });
    const quietA = item("quiet_1", "systemMessage", { eventKind: "quiet_yield" });
    const quietB = item("quiet_2", "systemMessage", { eventKind: "quiet_yield" });
    const model = threadWith([turn("turn_1", [thought, quietA]), turn("turn_2", [quietB])]);
    const projection = projectThread(model, preset("full"));
    const rows = transcriptRowsForProjection(projection);
    const group = rows.find((row) => row.kind === "quietYieldGroup");
    if (group?.kind !== "quietYieldGroup") throw new Error("expected a coalesced quiet-yield group");

    const inventory = transcriptEligibleDisclosureIdsForRows(rows, projection);
    const openOnly = transcriptFullBaselineDisclosureIdsForRows(rows, projection);

    // The closed baseline is exactly the row inventory. A member in it would
    // shut a thought whose own preset reopens it when Full is left.
    expect(inventory).not.toContain("thought_1");
    expect(inventory).not.toContain("quiet_1");
    // Full's open baseline reaches the members the group's own disclosure
    // hides from the inventory.
    expect(openOnly).toContain("thought_1");
    expect(openOnly).not.toContain(group.id);
  });
});

describe("createTranscriptRowPlanner row reuse", () => {
  const quietYield = (id: string) => item(id, "systemMessage", { eventKind: "quiet_yield", text: "" });
  const groupIds = (row: TranscriptBodyRow | undefined): string[] =>
    row?.kind === "intentGroup" || row?.kind === "quietYieldGroup" ? row.entries.map((entry) => entry.item.id) : [];

  function expectMatchesFreshRows(
    rows: readonly TranscriptBodyRow[],
    projection: TranscriptProjection,
    showSeenDividerTurnId?: string,
  ): void {
    expect(rows).toEqual(transcriptRowsForProjection(projection, showSeenDividerTurnId));
  }

  interface TransitionStep {
    readonly turns: readonly TurnModel[];
    readonly kinds: readonly TranscriptBodyRow["kind"][];
    readonly divider?: string;
    readonly stable?: readonly [currentIndex: number, previousIndex: number][];
    readonly check?: (rows: readonly TranscriptBodyRow[], projection: TranscriptProjection) => void;
  }

  const step = (
    turns: readonly TurnModel[],
    kinds: readonly TranscriptBodyRow["kind"][],
    extra: Pick<TransitionStep, "divider" | "stable" | "check"> = {},
  ): TransitionStep => ({ turns, kinds, ...extra });

  function runTransitions(config: ReturnType<typeof preset>, steps: readonly TransitionStep[]): void {
    const projector = createTranscriptProjector();
    const plan = createTranscriptRowPlanner();
    let previous: readonly TranscriptBodyRow[] = [];
    for (const current of steps) {
      const projection = projector.project(threadWith([...current.turns]), config);
      const rows = plan(projection, current.divider);
      expectMatchesFreshRows(rows, projection, current.divider);
      expect(rows.map((row) => row.kind)).toEqual(current.kinds);
      for (const [now, before] of current.stable ?? []) {
        expect(rows.at(now)).toBe(previous.at(before));
      }
      current.check?.(rows, projection);
      previous = rows;
    }
  }

  test.each<{ name: string; config: ReturnType<typeof preset>; steps: () => readonly TransitionStep[] }>([
    {
      name: "streaming a tail turn",
      config: preset("chat", { promptEvents: false }),
      steps: () => {
        const firstTurn = turn("turn_1", [
          item("prompt_1", "systemMessage", { eventKind: "system_prompt", text: "session prompt" }),
          item("user_1", "userMessage", { text: "start" }),
          item("reply_1", "agentMessage", { text: "settled" }),
        ]);
        const streamingTurn = turn(
          "turn_2",
          [item("tail_1", "agentMessage", { status: "inProgress", pendingText: ["streaming"] })],
          { status: "inProgress" },
        );
        const settledTurn = turn("turn_2", [
          item("tail_1", "agentMessage", { text: "streamed answer", status: "completed" }),
        ]);
        return [
          step([firstTurn, streamingTurn], ["item", "item", "item"]),
          step([firstTurn, settledTurn], ["item", "item", "item"], {
            stable: [
              [0, 0],
              [1, 1],
            ],
            check: (rows, projection) => {
              expect(rows[2]?.kind === "item" ? rows[2].item : undefined).toBe(projection.turns[1]?.entries[0]?.item);
              expect(rows[2]?.kind === "item" ? rows[2].item.text : undefined).toBe("streamed answer");
            },
          }),
        ];
      },
    },
    {
      name: "joining and splitting a cross-turn action group",
      config: preset("intent"),
      steps: () => {
        const lead = turn("turn_1", [readCall("call_1", "turn_1")]);
        const messageTail = (text: string) => turn("turn_2", [item("tail", "agentMessage", { text })]);
        const callTail = (output?: string) =>
          turn("turn_2", [readCall("tail", "turn_2", output === undefined ? {} : { output })]);
        return [
          step([lead, messageTail("between")], ["intentGroup", "item"]),
          step([lead, messageTail("edited between")], ["intentGroup", "item"], {
            stable: [[0, 0]],
          }),
          step([lead, callTail()], ["intentGroup"], {
            check: (rows) => expect(groupIds(rows[0])).toEqual(["call_1", "tail"]),
          }),
          step([lead, callTail("updated output")], ["intentGroup"], {
            check: (rows, projection) =>
              expect(rows[0]?.kind === "intentGroup" ? rows[0].entries[1]?.item : undefined).toBe(
                projection.turns[1]?.entries[0]?.item,
              ),
          }),
          step([lead, messageTail("done")], ["intentGroup", "item"]),
        ];
      },
    },
    {
      name: "splitting a cross-turn group when a hidden middle turn becomes visible",
      config: preset("intent", { promptEvents: false }),
      steps: () => {
        const lead = turn("turn_0", [item("lead", "userMessage", { text: "lead" })]);
        const firstCall = turn("turn_1", [readCall("call_1", "turn_1")]);
        const hidden = turn("turn_2", [
          item("middle", "systemMessage", { eventKind: "system_prompt", text: "prompt" }),
        ]);
        const lastCall = turn("turn_3", [readCall("call_2", "turn_3")]);
        const visible = turn("turn_2", [item("middle", "agentMessage", { text: "now visible" })]);
        return [
          step([lead, firstCall, hidden, lastCall], ["item", "intentGroup"], {
            check: (rows) => expect(groupIds(rows[1])).toEqual(["call_1", "call_2"]),
          }),
          step([lead, firstCall, visible, lastCall], ["item", "intentGroup", "item", "intentGroup"], {
            stable: [[0, 0]],
          }),
        ];
      },
    },
    {
      name: "re-grouping quiet turns and a thought boundary",
      config: preset("intent"),
      steps: () => {
        const lead = turn("turn_0", [item("lead", "userMessage", { text: "lead" })]);
        const quietTurn = turn("turn_1", [quietYield("quiet_1")]);
        const thoughtTurn = turn("turn_2", [
          quietYield("quiet_2"),
          item("thought_2", "reasoning", { reasoningSummaries: [["a thought"]] }),
        ]);
        const callTurn = turn("turn_3", [readCall("call_3", "turn_3")]);
        const visibleTurn = turn("turn_1", [item("quiet_1", "agentMessage", { text: "visible" })]);
        const quietCallTurn = turn("turn_3", [quietYield("call_3")]);
        return [
          step([lead, quietTurn, thoughtTurn, callTurn], ["item", "quietYieldGroup", "intentGroup"], {
            check: (rows) => expect(groupIds(rows[1])).toEqual(["quiet_1", "quiet_2", "thought_2"]),
          }),
          step([lead, visibleTurn, thoughtTurn, callTurn], ["item", "item", "item", "intentGroup"], {
            stable: [[0, 0]],
            check: (rows) => expect(groupIds(rows[3])).toEqual(["thought_2", "call_3"]),
          }),
          step([lead, quietTurn, thoughtTurn, quietCallTurn], ["item", "quietYieldGroup"], {
            stable: [[0, 0]],
            check: (rows) => {
              const group = rows[1];
              expect(group?.kind === "quietYieldGroup" ? group.sourceTurnIds : []).toEqual([
                "turn_1",
                "turn_2",
                "turn_3",
              ]);
              expect(group?.kind === "quietYieldGroup" ? group.separatorTurn : undefined).toBe(quietCallTurn);
            },
          }),
        ];
      },
    },
    {
      name: "moving a seen divider across a cross-turn action group",
      config: preset("intent"),
      steps: () => {
        const turns = [
          turn("turn_1", [readCall("call_1", "turn_1")]),
          turn("turn_2", [readCall("call_2", "turn_2")]),
          turn("turn_3", [item("tail", "agentMessage", { text: "done" })]),
        ];
        return [
          step(turns, ["intentGroup", "item"]),
          step(turns, ["intentGroup", "seenDivider", "intentGroup", "item"], {
            divider: "turn_2",
            stable: [[-1, -1]],
          }),
          step(turns, ["intentGroup", "item"], {
            stable: [[-1, -1]],
          }),
        ];
      },
    },
    {
      name: "hydrating and retrying changed turns",
      config: preset("full"),
      steps: () => {
        const lead = turn("turn_1", [item("user_1", "userMessage", { text: "hello" })]);
        const omitted = turn("turn_2", [
          item("thought_2", "reasoning", {
            transcriptKey: "key-thought-2",
            reasoningSummaries: [],
            bodyOmitted: true,
            outlineMeta: { thoughtPreview: "A preview" },
          }),
        ]);
        const failed = turn("turn_3", [item("user_3", "userMessage", { text: "retry me" })], {
          status: "failed",
          error: { message: "provider failed" },
        });
        const tail = turn("turn_4", [item("reply_4", "agentMessage", { text: "waiting" })]);
        const hydrated = turn("turn_2", [
          item("thought_2", "reasoning", {
            transcriptKey: "key-thought-2",
            reasoningSummaries: [["Full thought body"]],
            bodyOmitted: false,
          }),
        ]);
        const retried = turn("turn_3", failed.items, { status: "completed" });
        return [
          step([lead, omitted, failed, tail], ["item", "item", "item", "turnFooter", "item"], {
            check: (rows) => expect(rows[3]?.kind === "turnFooter" ? rows[3].showFailureEndCap : undefined).toBe(true),
          }),
          step([lead, hydrated, retried, tail], ["item", "item", "item", "item"], {
            stable: [
              [0, 0],
              [3, 4],
            ],
            check: (rows, projection) => {
              expect(rows[1]?.kind === "item" ? rows[1].item : undefined).toBe(projection.turns[1]?.entries[0]?.item);
              expect(rows[1]?.kind === "item" ? rows[1].item.bodyOmitted : undefined).not.toBe(true);
              expect(rows[2]?.kind === "item" ? rows[2].item : undefined).toBe(projection.turns[2]?.entries[0]?.item);
              const anchor = transcriptAnchorEntriesForRows(rows).find((entry) => entry.id === "key-thought-2");
              expect(anchor?.sourceItemId).toBe("thought_2");
              expect(transcriptEligibleDisclosureIdsForRows(rows, projection)).toContain("key-thought-2");
            },
          }),
        ];
      },
    },
  ])("$name matches fresh derivation and keeps independent rows stable", ({ config, steps }) => {
    runTransitions(config, steps());
  });

  test("reuses rows for equal metadata values and replans metadata-sensitive rows", () => {
    const timingsProjection = projectThread(
      threadWith([
        turn("turn_1", [item("user_1", "userMessage", { text: "hello" })], { durationMs: 1500 }),
        turn("turn_2", [item("reply_2", "agentMessage", { text: "done" })], { durationMs: 2500 }),
      ]),
      preset("chat"),
    );
    const plan = createTranscriptRowPlanner();
    const initial = plan(timingsProjection);
    expect(initial.map((row) => row.kind)).toEqual(["item", "item"]);
    const cloned = { ...timingsProjection, metadata: { ...timingsProjection.metadata } };
    const clonedRows = plan(cloned);
    expect(clonedRows[0]).toBe(initial[0]);
    expectMatchesFreshRows(clonedRows, cloned);
    const timed = { ...timingsProjection, metadata: { ...timingsProjection.metadata, roundTimings: true } };
    const timedRows = plan(timed);
    expect(timedRows.map((row) => row.kind)).toEqual(["item", "turnFooter", "item", "turnFooter"]);
    expect(timedRows[0]).not.toBe(initial[0]);
    expectMatchesFreshRows(timedRows, timed);

    const groupedProjection = projectThread(
      threadWith([
        turn("turn_1", [
          item("system_1", "systemMessage", { transcriptKey: "key-1", eventKind: "environment", text: "one" }),
          item("system_2", "systemMessage", {
            transcriptKey: "key-2",
            eventKind: "hook_completed",
            exitCode: 1,
            text: "two",
          }),
          item("system_3", "systemMessage", { transcriptKey: "key-3", eventKind: "environment", text: "three" }),
        ]),
      ]),
      preset("full", { hookExits: "all" }),
    );
    const hookPlan = createTranscriptRowPlanner();
    const groupedRows = hookPlan(groupedProjection);
    expect(groupedRows.map((row) => row.kind)).toEqual(["systemGroup"]);
    const compact: TranscriptProjection = {
      ...groupedProjection,
      metadata: { ...groupedProjection.metadata, hookExits: "none" },
    };
    const splitRows = hookPlan(compact);
    expect(splitRows.map((row) => row.kind)).toEqual(["item", "item", "item"]);
    expect(splitRows[0]).not.toBe(groupedRows[0]);
    expectMatchesFreshRows(splitRows, compact);
  });
});
