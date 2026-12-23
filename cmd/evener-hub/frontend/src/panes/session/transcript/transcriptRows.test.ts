import type { ItemModel, ThreadModel, TranscriptProjection, TurnModel } from "@evener/appwire-client";
import { createTranscriptProjector, makeTranscriptDisplayConfig, projectThread } from "@evener/appwire-client";
import { describe, expect, test } from "vitest";
import "./tools";
import {
  createTranscriptRowPlanner,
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

  function expectMatchesFreshRows(
    rows: readonly TranscriptBodyRow[],
    projection: TranscriptProjection,
    showSeenDividerTurnId?: string,
  ): void {
    expect(rows).toEqual(transcriptRowsForProjection(projection, showSeenDividerTurnId));
  }

  test("keeps independent prior rows stable while the tail streams and exposes updated tail items", () => {
    const config = preset("chat", { promptEvents: false });
    const firstTurn = turn("turn_1", [
      item("prompt_1", "systemMessage", { eventKind: "system_prompt", text: "session prompt" }),
      item("user_1", "userMessage", { text: "start" }),
      item("reply_1", "agentMessage", { text: "settled" }),
    ]);
    const streamingItem = item("tail_1", "agentMessage", {
      turnId: "turn_2",
      text: "",
      status: "inProgress",
      pendingText: ["streaming"],
    });
    const streamingTurn = turn("turn_2", [streamingItem], { status: "inProgress" });
    const projector = createTranscriptProjector();
    const plan = createTranscriptRowPlanner();
    const beforeProjection = projector.project(threadWith([firstTurn, streamingTurn]), config);
    const beforeRows = plan(beforeProjection);

    expect(beforeProjection.turns[0]?.entries.map((entry) => entry.item.id)).toEqual(["user_1", "reply_1"]);
    expect(beforeRows.map((row) => row.kind)).toEqual(["item", "item", "item"]);
    expectMatchesFreshRows(beforeRows, beforeProjection);

    const settledTailItem = item("tail_1", "agentMessage", {
      turnId: "turn_2",
      text: "streamed answer",
      status: "completed",
    });
    const settledTailTurn = turn("turn_2", [settledTailItem]);
    const afterProjection = projector.project(threadWith([firstTurn, settledTailTurn]), config);
    expect(afterProjection.turns[0]).toBe(beforeProjection.turns[0]);
    expect(afterProjection.turns[1]).not.toBe(beforeProjection.turns[1]);

    const afterRows = plan(afterProjection);
    expect(afterRows[0]).toBe(beforeRows[0]);
    expect(afterRows[1]).toBe(beforeRows[1]);
    const tailRow = afterRows[2];
    expect(tailRow?.kind).toBe("item");
    if (tailRow?.kind !== "item") throw new Error("expected a tail item row");
    expect(tailRow.item).toBe(afterProjection.turns[1]?.entries[0]?.item);
    expect(tailRow.item.text).toBe("streamed answer");
    expectMatchesFreshRows(afterRows, afterProjection);
  });

  test("replans a changed turn while keeping its neighbors and updated source item for anchors", () => {
    const config = preset("full");
    const leadTurn = turn("turn_1", [item("user_1", "userMessage", { text: "hello" })]);
    const thoughtTurnBefore = turn("turn_2", [
      item("thought_2", "reasoning", {
        turnId: "turn_2",
        transcriptKey: "key-thought-2",
        status: "completed",
        reasoningSummaries: [],
        bodyOmitted: true,
        outlineMeta: { thoughtPreview: "A preview" },
      }),
    ]);
    const tailTurn = turn("turn_3", [item("reply_3", "agentMessage", { text: "waiting" })]);
    const projector = createTranscriptProjector();
    const plan = createTranscriptRowPlanner();
    const beforeProjection = projector.project(threadWith([leadTurn, thoughtTurnBefore, tailTurn]), config);
    const beforeRows = plan(beforeProjection);

    expect(beforeRows.map((row) => row.kind)).toEqual(["item", "item", "item"]);
    expectMatchesFreshRows(beforeRows, beforeProjection);

    const hydratedTurn = turn("turn_2", [
      item("thought_2", "reasoning", {
        turnId: "turn_2",
        transcriptKey: "key-thought-2",
        status: "completed",
        reasoningSummaries: [["Full thought body"]],
        bodyOmitted: false,
      }),
    ]);
    const afterProjection = projector.project(threadWith([leadTurn, hydratedTurn, tailTurn]), config);
    expect(afterProjection.turns[0]).toBe(beforeProjection.turns[0]);
    expect(afterProjection.turns[2]).toBe(beforeProjection.turns[2]);

    const afterRows = plan(afterProjection);
    expect(afterRows[0]).toBe(beforeRows[0]);
    expect(afterRows[2]).toBe(beforeRows[2]);
    const thoughtRow = afterRows[1];
    expect(thoughtRow?.kind).toBe("item");
    if (thoughtRow?.kind !== "item") throw new Error("expected a hydrated thought row");
    expect(thoughtRow.item).toBe(afterProjection.turns[1]?.entries[0]?.item);
    expect(thoughtRow.item.bodyOmitted).not.toBe(true);
    expect(thoughtRow.item.reasoningSummaries).toEqual([["Full thought body"]]);
    const thoughtAnchor = transcriptAnchorEntriesForRows(afterRows).find((anchor) => anchor.id === "key-thought-2");
    expect(thoughtAnchor?.sourceItemId).toBe("thought_2");
    expect(transcriptEligibleDisclosureIdsForRows(afterRows, afterProjection)).toContain("key-thought-2");
    expectMatchesFreshRows(afterRows, afterProjection);
  });

  test("replans a retried turn so its failure end cap and source state update", () => {
    const config = preset("chat");
    const leadTurn = turn("turn_1", [item("user_1", "userMessage", { text: "go" })]);
    const failedTurn = turn("turn_2", [item("user_2", "userMessage", { text: "retry me" })], {
      status: "failed",
      error: { message: "provider failed" },
    });
    const projector = createTranscriptProjector();
    const plan = createTranscriptRowPlanner();
    const beforeProjection = projector.project(threadWith([leadTurn, failedTurn]), config);
    const beforeRows = plan(beforeProjection);

    expect(beforeRows.map((row) => row.kind)).toEqual(["item", "item", "turnFooter"]);
    const failedFooter = beforeRows[2];
    expect(failedFooter?.kind === "turnFooter" && failedFooter.showFailureEndCap).toBe(true);
    expectMatchesFreshRows(beforeRows, beforeProjection);

    const retriedTurn = turn("turn_2", failedTurn.items, { status: "completed" });
    const afterProjection = projector.project(threadWith([leadTurn, retriedTurn]), config);
    expect(afterProjection.turns[0]).toBe(beforeProjection.turns[0]);
    expect(afterProjection.turns[1]).not.toBe(beforeProjection.turns[1]);

    const afterRows = plan(afterProjection);
    expect(afterRows[0]).toBe(beforeRows[0]);
    expect(afterRows.map((row) => row.kind)).toEqual(["item", "item"]);
    const retriedRow = afterRows[1];
    expect(retriedRow?.kind).toBe("item");
    if (retriedRow?.kind !== "item") throw new Error("expected a retried item row");
    expect(retriedRow.item).toBe(afterProjection.turns[1]?.entries[0]?.item);
    expectMatchesFreshRows(afterRows, afterProjection);
  });

  test("keeps cross-turn action grouping authoritative across tail edits", () => {
    const config = preset("intent");
    const leadTurn = turn("turn_1", [readCall("call_1", "turn_1")]);
    const betweenTurn = turn("turn_2", [item("tail", "agentMessage", { turnId: "turn_2", text: "between" })]);
    const projector = createTranscriptProjector();
    const plan = createTranscriptRowPlanner();
    const firstProjection = projector.project(threadWith([leadTurn, betweenTurn]), config);
    const firstRows = plan(firstProjection);

    expect(firstRows.map((row) => row.kind)).toEqual(["intentGroup", "item"]);
    expectMatchesFreshRows(firstRows, firstProjection);

    const editedTurn = turn("turn_2", [item("tail", "agentMessage", { turnId: "turn_2", text: "edited between" })]);
    const editedProjection = projector.project(threadWith([leadTurn, editedTurn]), config);
    expect(editedProjection.turns[0]).toBe(firstProjection.turns[0]);
    const editedRows = plan(editedProjection);
    expect(editedRows[0]).toBe(firstRows[0]);
    expectMatchesFreshRows(editedRows, editedProjection);

    const joinedTurn = turn("turn_2", [readCall("tail", "turn_2")]);
    const joinedProjection = projector.project(threadWith([leadTurn, joinedTurn]), config);
    expect(joinedProjection.turns[0]).toBe(firstProjection.turns[0]);
    const joinedRows = plan(joinedProjection);
    expect(joinedRows.map((row) => row.kind)).toEqual(["intentGroup"]);
    const joinedGroup = joinedRows[0];
    if (joinedGroup?.kind !== "intentGroup") throw new Error("expected a cross-turn action group");
    expect(joinedGroup.id).toBe("intent-group:intent:call_1");
    expect(joinedGroup.entries.map((entry) => entry.item.id)).toEqual(["call_1", "tail"]);
    expect(joinedGroup.sourceTurnIds).toEqual(["turn_1", "turn_2"]);
    expect(joinedRows[0]).not.toBe(firstRows[0]);
    expectMatchesFreshRows(joinedRows, joinedProjection);

    const retriedTurn = turn("turn_2", [readCall("tail", "turn_2", { output: "updated output" })]);
    const retriedProjection = projector.project(threadWith([leadTurn, retriedTurn]), config);
    expect(retriedProjection.turns[0]).toBe(joinedProjection.turns[0]);
    const retriedRows = plan(retriedProjection);
    const retriedGroup = retriedRows[0];
    if (retriedGroup?.kind !== "intentGroup") throw new Error("expected a cross-turn action group");
    expect(retriedGroup.entries[1]?.item.output).toBe("updated output");
    expectMatchesFreshRows(retriedRows, retriedProjection);

    const splitTurn = turn("turn_2", [item("tail", "agentMessage", { turnId: "turn_2", text: "done" })]);
    const splitProjection = projector.project(threadWith([leadTurn, splitTurn]), config);
    const splitRows = plan(splitProjection);
    expect(splitRows.map((row) => row.kind)).toEqual(["intentGroup", "item"]);
    expectMatchesFreshRows(splitRows, splitProjection);
  });

  test("splits a cross-turn group when a hidden middle turn becomes visible", () => {
    const config = preset("intent", { promptEvents: false });
    const leadTurn = turn("turn_1", [readCall("call_1", "turn_1")]);
    const hiddenTurn = turn("turn_2", [
      item("middle", "systemMessage", { turnId: "turn_2", eventKind: "system_prompt", text: "prompt" }),
    ]);
    const tailTurn = turn("turn_3", [readCall("call_2", "turn_3")]);
    const projector = createTranscriptProjector();
    const plan = createTranscriptRowPlanner();
    const beforeProjection = projector.project(threadWith([leadTurn, hiddenTurn, tailTurn]), config);

    expect(beforeProjection.turns[1]?.entries).toEqual([]);
    const beforeRows = plan(beforeProjection);
    expect(beforeRows.map((row) => row.kind)).toEqual(["intentGroup"]);
    const beforeGroup = beforeRows[0];
    if (beforeGroup?.kind !== "intentGroup") throw new Error("expected a cross-turn action group");
    expect(beforeGroup.entries.map((entry) => entry.item.id)).toEqual(["call_1", "call_2"]);
    expect(beforeGroup.sourceTurnIds).toEqual(["turn_1", "turn_3"]);
    expectMatchesFreshRows(beforeRows, beforeProjection);

    const visibleTurn = turn("turn_2", [item("middle", "agentMessage", { turnId: "turn_2", text: "now visible" })]);
    const afterProjection = projector.project(threadWith([leadTurn, visibleTurn, tailTurn]), config);
    expect(afterProjection.turns[0]).toBe(beforeProjection.turns[0]);

    const afterRows = plan(afterProjection);
    expect(afterRows.map((row) => row.kind)).toEqual(["intentGroup", "item", "intentGroup"]);
    const groups = afterRows.filter((row) => row.kind === "intentGroup");
    expect(groups.map((group) => group.sourceTurnIds)).toEqual([["turn_1"], ["turn_3"]]);
    expectMatchesFreshRows(afterRows, afterProjection);
  });

  test("keeps quiet group changes authoritative as quiet tails join and leave", () => {
    const config = preset("chat");
    const firstQuiet = turn("turn_1", [quietYield("quiet_1")]);
    const secondQuiet = turn("turn_2", [quietYield("quiet_2")]);
    const messageTurn = turn("turn_3", [item("tail", "agentMessage", { turnId: "turn_3", text: "visible" })]);
    const projector = createTranscriptProjector();
    const plan = createTranscriptRowPlanner();
    const beforeProjection = projector.project(threadWith([firstQuiet, secondQuiet, messageTurn]), config);
    const beforeRows = plan(beforeProjection);

    expect(beforeRows.map((row) => row.kind)).toEqual(["quietYieldGroup", "item"]);
    const beforeGroup = beforeRows[0];
    if (beforeGroup?.kind !== "quietYieldGroup") throw new Error("expected a quiet group");
    expect(beforeGroup.sourceTurnIds).toEqual(["turn_1", "turn_2"]);
    expect(beforeGroup.quietCount).toBe(2);
    expect(beforeGroup.separatorTurn).toBeUndefined();
    expectMatchesFreshRows(beforeRows, beforeProjection);

    const quietTail = turn("turn_3", [quietYield("tail")]);
    const joinedProjection = projector.project(threadWith([firstQuiet, secondQuiet, quietTail]), config);
    expect(joinedProjection.turns[0]).toBe(beforeProjection.turns[0]);
    expect(joinedProjection.turns[1]).toBe(beforeProjection.turns[1]);
    const joinedRows = plan(joinedProjection);
    expect(joinedRows.map((row) => row.kind)).toEqual(["quietYieldGroup"]);
    const joinedGroup = joinedRows[0];
    if (joinedGroup?.kind !== "quietYieldGroup") throw new Error("expected a quiet group");
    expect(joinedGroup.sourceTurnIds).toEqual(["turn_1", "turn_2", "turn_3"]);
    expect(joinedGroup.quietCount).toBe(3);
    expect(joinedGroup.separatorTurn).toBe(quietTail);
    expect(joinedRows[0]).not.toBe(beforeRows[0]);
    expectMatchesFreshRows(joinedRows, joinedProjection);

    const splitProjection = projector.project(threadWith([firstQuiet, secondQuiet, messageTurn]), config);
    expect(splitProjection.turns[0]).toBe(beforeProjection.turns[0]);
    const splitRows = plan(splitProjection);
    expect(splitRows.map((row) => row.kind)).toEqual(["quietYieldGroup", "item"]);
    const splitGroup = splitRows[0];
    if (splitGroup?.kind !== "quietYieldGroup") throw new Error("expected a quiet group");
    expect(splitGroup.sourceTurnIds).toEqual(["turn_1", "turn_2"]);
    expect(splitGroup.separatorTurn).toBeUndefined();
    expectMatchesFreshRows(splitRows, splitProjection);
  });

  test("re-splits a thought across a quiet coalescing boundary when its neighbor changes", () => {
    const config = preset("intent");
    const leadingQuiet = turn("turn_1", [quietYield("quiet_1")]);
    const quietThoughtTurn = turn("turn_2", [
      quietYield("quiet_2"),
      item("thought_2", "reasoning", { turnId: "turn_2", reasoningSummaries: [["a thought"]] }),
    ]);
    const callTurn = turn("turn_3", [readCall("call_3", "turn_3")]);
    const projector = createTranscriptProjector();
    const plan = createTranscriptRowPlanner();
    const beforeProjection = projector.project(threadWith([leadingQuiet, quietThoughtTurn, callTurn]), config);
    const beforeRows = plan(beforeProjection);

    expect(beforeRows.map((row) => row.kind)).toEqual(["quietYieldGroup", "intentGroup"]);
    const beforeGroup = beforeRows[0];
    if (beforeGroup?.kind !== "quietYieldGroup") throw new Error("expected a quiet group");
    expect(beforeGroup.entries.map((entry) => entry.item.id)).toEqual(["quiet_1", "quiet_2", "thought_2"]);
    const beforeCall = beforeRows[1];
    if (beforeCall?.kind !== "intentGroup") throw new Error("expected the call's action group");
    expect(beforeCall.sourceTurnIds).toEqual(["turn_3"]);
    expectMatchesFreshRows(beforeRows, beforeProjection);

    const visibleLead = turn("turn_1", [item("quiet_1", "agentMessage", { turnId: "turn_1", text: "visible" })]);
    const afterProjection = projector.project(threadWith([visibleLead, quietThoughtTurn, callTurn]), config);
    expect(afterProjection.turns[1]).toBe(beforeProjection.turns[1]);
    const afterRows = plan(afterProjection);
    expect(afterRows.map((row) => row.kind)).toEqual(["item", "item", "intentGroup"]);
    const group = afterRows[2];
    if (group?.kind !== "intentGroup") throw new Error("expected a cross-turn action group");
    expect(group.entries.map((entry) => entry.item.id)).toEqual(["thought_2", "call_3"]);
    expect(group.sourceTurnIds).toEqual(["turn_2", "turn_3"]);
    expectMatchesFreshRows(afterRows, afterProjection);
  });

  test("re-splits cross-turn action groups at a changed seen divider without stale rows", () => {
    const config = preset("intent");
    const firstTurn = turn("turn_1", [readCall("call_1", "turn_1")]);
    const secondTurn = turn("turn_2", [readCall("call_2", "turn_2")]);
    const tailTurn = turn("turn_3", [item("tail", "agentMessage", { turnId: "turn_3", text: "done" })]);
    const projection = projectThread(threadWith([firstTurn, secondTurn, tailTurn]), config);
    const plan = createTranscriptRowPlanner();
    const undividedRows = plan(projection);

    expect(undividedRows.map((row) => row.kind)).toEqual(["intentGroup", "item"]);
    expectMatchesFreshRows(undividedRows, projection);

    const dividedRows = plan(projection, "turn_2");
    expect(dividedRows.map((row) => row.kind)).toEqual(["intentGroup", "seenDivider", "intentGroup", "item"]);
    expect(dividedRows.at(-1)).toBe(undividedRows.at(-1));
    expect(transcriptSeenDividerRowIndex(dividedRows, "turn_2")).toBe(1);
    expectMatchesFreshRows(dividedRows, projection, "turn_2");

    const mergedRows = plan(projection);
    expect(mergedRows.map((row) => row.kind)).toEqual(["intentGroup", "item"]);
    const mergedGroup = mergedRows[0];
    if (mergedGroup?.kind !== "intentGroup") throw new Error("expected a cross-turn action group");
    expect(mergedGroup.entries.map((entry) => entry.item.id)).toEqual(["call_1", "call_2"]);
    expect(mergedGroup.sourceTurnIds).toEqual(["turn_1", "turn_2"]);
    expect(mergedRows.at(-1)).toBe(dividedRows.at(-1));
    expectMatchesFreshRows(mergedRows, projection);
  });

  test("reuses rows for equal metadata values and replans when metadata changes", () => {
    const config = preset("chat");
    const firstTurn = turn("turn_1", [item("user_1", "userMessage", { text: "hello" })], { durationMs: 1500 });
    const secondTurn = turn("turn_2", [item("reply_2", "agentMessage", { text: "done" })], {
      durationMs: 2500,
    });
    const projection = projectThread(threadWith([firstTurn, secondTurn]), config);
    const plan = createTranscriptRowPlanner();
    const initialRows = plan(projection);

    expect(initialRows.map((row) => row.kind)).toEqual(["item", "item"]);

    const clonedMetadata = { ...projection, metadata: { ...projection.metadata } };
    const clonedRows = plan(clonedMetadata);
    expect(clonedRows[0]).toBe(initialRows[0]);
    expect(clonedRows[1]).toBe(initialRows[1]);
    expectMatchesFreshRows(clonedRows, clonedMetadata);

    const timedProjection = { ...projection, metadata: { ...projection.metadata, roundTimings: true } };
    const timedRows = plan(timedProjection);
    expect(timedRows.map((row) => row.kind)).toEqual(["item", "turnFooter", "item", "turnFooter"]);
    expect(timedRows[0]).not.toBe(initialRows[0]);
    expectMatchesFreshRows(timedRows, timedProjection);

    const untimedProjection = { ...projection, metadata: { ...projection.metadata, roundTimings: false } };
    const untimedRows = plan(untimedProjection);
    expect(untimedRows.map((row) => row.kind)).toEqual(["item", "item"]);
    expectMatchesFreshRows(untimedRows, untimedProjection);
  });

  test("replans system group rows when hook exit metadata changes", () => {
    const config = preset("full", { hookExits: "all" });
    const notice = (id: string, transcriptKey: string, eventKind: string, extra: Partial<ItemModel> = {}) =>
      item(id, "systemMessage", {
        turnId: "turn_1",
        transcriptKey,
        text: `${id} notice`,
        eventKind,
        ...extra,
      });
    const first = notice("system_1", "key-1", "environment");
    const hook = notice("system_2", "key-2", "hook_completed", { exitCode: 1 });
    const third = notice("system_3", "key-3", "environment");
    const projection = projectThread(threadWith([turn("turn_1", [first, hook, third])]), config);
    const plan = createTranscriptRowPlanner();
    const groupedRows = plan(projection);

    expect(groupedRows.map((row) => row.kind)).toEqual(["systemGroup"]);
    expectMatchesFreshRows(groupedRows, projection);

    const compactHookProjection: TranscriptProjection = {
      ...projection,
      metadata: { ...projection.metadata, hookExits: "none" },
    };
    const splitRows = plan(compactHookProjection);
    expect(splitRows.map((row) => row.kind)).toEqual(["item", "item", "item"]);
    expect(splitRows[0]).not.toBe(groupedRows[0]);
    expectMatchesFreshRows(splitRows, compactHookProjection);
  });
});
