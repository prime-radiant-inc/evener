import { expect, test } from "vitest";
import type { HistoryServingFacts } from "./historyServing";
import type { ItemModel, ThreadModel, TurnModel } from "./model";
import { itemAt, turnAt } from "./testing/modelAccessors";
import {
  applyHistory,
  CAPABILITIES,
  hydrateWithShaImage,
  positionedFragmentTurn,
  SHA_IMAGE,
  type TestThreadOverrides,
  testHydrate,
  testHydrateV6,
  testThread,
} from "./testing/reducerTestKit";
import {
  applyReadModel,
  applyReadResponse,
  frontierFromCursor,
  hydrateThread,
  mergeHistory,
  mergeTranscriptItemVersioned,
  mergeTranscriptTurnVersioned,
  olderFrontierOf,
  splitWireTurns,
} from "./transcriptHistory";
import { itemIsIdentityOnly, markItemIdentityOnly, markItemTextOmitted } from "./transcriptItems";
import type { Thread, ThreadItem, ThreadReadResponse, Turn } from "./types.gen";

// A v6 read response for the standard test thread. `olderCursor` absent is a
// source read that named no older history; a value is the opaque continuation.
function historyRead(olderCursor?: string): ThreadReadResponse {
  return {
    thread: testThread(),
    bootGeneration: "",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    ...(olderCursor === undefined ? {} : { olderCursor }),
  } as ThreadReadResponse;
}

// Item versions are entry ordinals; a response's snapshot length is transcript
// bytes. A bounded read therefore states its own omission boundary with the
// highest entry ordinal it returned, never with that byte count.
function versionedFragmentTurn(entries: number[]): Turn {
  const turn = positionedFragmentTurn(
    "paged",
    entries.map((entry) => [`entry-${entry}`, entry] as const),
  );
  return { ...turn, items: (turn.items ?? []).map((item) => ({ ...item, version: item.position?.entry })) };
}

test("hydration omits unavailable serving facts from the model shape", () => {
  for (const response of [historyRead(), { thread: testThread() }]) {
    expect(hydrateThread(response, "ref_t", 1000)).not.toHaveProperty("servingFacts");
  }
});

for (const path of ["wire", "hydrated"] as const) {
  test(`${path} refresh clears previous serving facts when the new read has none`, () => {
    const live = { ...historyRead(), servedFrom: "live-daemon", asOf: "2026-11-08T00:00:00Z" };
    const held = hydrateThread(live, "ref_t", 1000);
    expect(held.servingFacts?.servedFrom).toBe("live-daemon");
    const response = { ...historyRead(), epoch: 2, requestGeneration: 1 };
    const refreshed =
      path === "wire"
        ? applyReadResponse(held, response, 1001)
        : applyReadModel(held, hydrateThread(response, "ref_t", 1001));
    expect(refreshed).not.toHaveProperty("servingFacts");
    expect(held.servingFacts?.servedFrom).toBe("live-daemon");
  });
}

// The daemon was killed while the second call ran, so history still holds it open.
function cutOffRead(status: string, facts: HistoryServingFacts = {}, epoch = 1): ThreadReadResponse {
  const call = (id: string, status: string, entry: number) => ({
    id,
    turnId: "turn_1",
    type: "commandExecution",
    toolName: "shell",
    callId: id,
    status,
    version: entry,
    transcriptKey: `entry:${entry}`,
    position: { entry, item: 0 },
  });
  return {
    ...historyRead(),
    epoch,
    requestGeneration: epoch,
    thread: testThread({
      status: { type: status },
      turns: [
        {
          id: "turn_1",
          status: "inProgress",
          version: 1,
          itemsView: "full",
          items: [call("call_done", "completed", 1), call("call_cut", "inProgress", 2)],
        },
      ] as Turn[],
    }),
    ...facts,
  } as ThreadReadResponse;
}

const callStatuses = (turns: readonly TurnModel[] | undefined) =>
  Object.fromEntries((turns ?? []).flatMap((turn) => turn.items.map((item) => [item.id, item.status])));
const RECORDED = { call_done: "completed", call_cut: "inProgress" };

for (const entryPoint of ["a fresh client", "an open client"] as const) {
  test(`${entryPoint} reads a call as interrupted once no daemon can finish it`, () => {
    const cold = cutOffRead("notLoaded", { servedFrom: "saved-index", asOf: "2026-11-08T00:00:00Z" }, 2);
    const running = hydrateThread(cutOffRead("active"), "ref_t", 1000);
    expect(callStatuses(running.turns)).toEqual(RECORDED);
    const model =
      entryPoint === "a fresh client" ? hydrateThread(cold, "ref_t", 1000) : applyReadResponse(running, cold, 1001);

    expect(callStatuses(model.turns)).toEqual({ call_done: "completed", call_cut: "interrupted" });
    // Only the display settles: history keeps what was recorded, and a daemon
    // that comes back shows the call as its own records have it.
    expect(callStatuses(model.history?.turns)).toEqual(RECORDED);
    expect(callStatuses(applyReadResponse(model, cutOffRead("active", {}, 3), 1002).turns)).toEqual(RECORDED);
  });
}

test("a saved read that stands in for an unanswered daemon leaves its running call open", () => {
  const facts = { servedFrom: "saved-index", fallbackReason: "live-read-failed", asOf: "2026-11-08T00:00:00Z" };
  expect(callStatuses(hydrateThread(cutOffRead("notLoaded", facts), "ref_t", 1000).turns)).toEqual(RECORDED);
});

const WAITING = {
  queue: { revision: 4, depth: 1, texts: ["later"], ids: ["queue_1"], clientMutationIds: ["m-later"] },
  pendingMutations: [
    {
      clientMutationId: "m-later",
      method: "turn/queue",
      executionState: "accepted",
      projectionState: "pending",
      queueEntryIds: ["queue_1"],
      input: [{ type: "text", text: "later" }],
    },
  ],
};
// A saved read that cannot tell what waits: its queue is empty for want of an answer.
const NO_ANSWER = { queue: { revision: 0 }, waitingInputUnknown: true };

for (const path of ["wire", "hydrated"] as const) {
  const reread = (held: ThreadModel, evener: Partial<Thread["evener"]>, thread: Partial<Thread> = {}, at = 1) => {
    const response = { ...historyRead(), requestGeneration: at, thread: testThread({ ...thread, evener }) };
    return path === "wire"
      ? applyReadResponse(held, response, 1000 + at)
      : applyReadModel(held, hydrateThread(response, "ref_t", 1000 + at));
  };
  const waiting = () => hydrateThread({ ...historyRead(), thread: testThread({ evener: WAITING }) }, "ref_t", 1000);

  test(`${path} read that cannot tell what waits leaves the waiting input as it was`, () => {
    const held = reread(waiting(), NO_ANSWER);
    expect(held).toMatchObject(WAITING);
    // However often that happens, the next read that can tell decides.
    const answered = reread(reread(held, NO_ANSWER, {}, 2), { queue: { revision: 5 } }, {}, 3);
    expect(answered.queue).toEqual({ revision: 5 });
    expect(answered.pendingMutations).toEqual([]);
  });

  test(`${path} read of another thread takes over no waiting input`, () => {
    const replaced = reread(waiting(), NO_ANSWER, { id: "thread_other" });
    expect(replaced.queue).toEqual({ revision: 0 });
    expect(replaced.pendingMutations).toEqual([]);
  });
}

test("hydrateThread records a real read's older-frontier provenance (#5585)", () => {
  const cursorless = hydrateThread(historyRead(), "ref_t", 1000);
  expect(cursorless.olderCursor).toBeUndefined();
  // A source read with no cursor names the end of older history; it is not
  // the same state as a cache seed that never asked.
  expect(cursorless.olderFrontier).toBe("none");

  const windowed = hydrateThread(historyRead("cursor-1"), "ref_t", 1000);
  expect(windowed.olderCursor).toBe("cursor-1");
  expect(windowed.olderFrontier).toBe("cursor-1");
});

test("a model that never recorded a frontier is unknown, never source-named none (#5585)", () => {
  expect(olderFrontierOf({})).toBe("unknown");
  expect(olderFrontierOf({ olderFrontier: "none" })).toBe("none");
  expect(frontierFromCursor({})).toBe("none");
  expect(frontierFromCursor({ olderCursor: "c9" })).toBe("c9");
});

test("bounds identity reads on hydration and replay", () => {
  const n = 32;
  const turn = versionedFragmentTurn(Array.from({ length: n }, (_, i) => i + 1));
  const fragment = splitWireTurns([{ ...turn, version: n }], undefined);
  let reads = 0;
  for (const item of fragment.items) {
    Object.defineProperty(item, "transcriptKey", {
      get: () => {
        reads++;
        return item.id;
      },
    });
  }
  const held = mergeHistory([], fragment);
  const freshReads = reads;
  reads = 0;
  const replay = mergeHistory(held, fragment);
  expect(held[0]?.items).toHaveLength(n);
  expect(replay).toBe(held);
  expect.soft(freshReads).toBeLessThanOrEqual(4 * n);
  expect.soft(reads).toBeLessThanOrEqual(4 * n);

  reads = 0;
  const firstOnly = mergeHistory(held, { turns: [], items: fragment.items.slice(0, 1) });
  expect(firstOnly).toBe(held);
  expect(reads).toBeLessThanOrEqual(2);
});

test("updates the first matching row in each turn without reordering it across inserts", () => {
  const row = (id: string, entry?: number): ItemModel => ({
    id,
    turnId: "a",
    type: "assistant",
    text: "",
    version: 1,
    position: entry === undefined ? undefined : { entry, item: 0 },
  });
  const first = { ...row("original", 4), transcriptKey: "shared" };
  const duplicate = { ...first, id: "duplicate" };
  const held = [{ id: "a", status: "completed", items: [first, duplicate] }];
  const items = [
    row("tail"),
    row("early", 2),
    { ...row("shared", 1), turnId: "b" },
    row("tie", 2),
    { ...row("shared", 12), version: 2 },
    row("shared", 10),
    row("middle", 6),
    row("last"),
    { ...row("early", 2), version: 2 },
  ];
  const merged = mergeHistory(held, { turns: [], items });
  expect(merged.map((turn) => turn.items.map((item) => item.id))).toEqual([
    ["shared"],
    ["early", "tie", "middle", "shared", "duplicate", "tail", "last"],
  ]);
  expect(merged[1]?.items[0]?.version).toBe(2);
  expect(merged[1]?.items[3]?.position?.entry).toBe(12);
  expect(merged[1]?.items[4]).toBe(duplicate);
  const early = row("early", 2);
  const updated = { ...early, version: 2 };
  const tie = row("tie", 2);
  const inserted = mergeHistory(held, { turns: [], items: [early, tie, updated] });
  expect(inserted[0]?.items).toEqual([updated, tie, first, duplicate]);
  expect(held[0]?.items).toEqual([first, duplicate]);
});

test("held-only updates fill a placeholder and its evidence without adding rows", () => {
  const body: ItemModel = { id: "i", turnId: "a", type: "assistant", text: "body", version: 2 };
  const placeholder = markItemIdentityOnly({ ...body, text: "" });
  const held = [{ id: "a", status: "completed", items: [placeholder] }];
  const items = [body, { ...body, id: "new" }, { ...body, turnId: "b" }, { ...body, resolvedAskLegacyCount: 1 }];
  const merged = mergeHistory(held, { turns: [], items }, true);
  expect(merged).toMatchObject([{ id: "a", items: [{ ...body, resolvedAskLegacyCount: 1 }] }]);
  expect(itemIsIdentityOnly(placeholder)).toBe(true);
});

test("versioned entry merge rejects older input and preserves richer equal-version text", () => {
  const held: ItemModel = { id: "item-1", turnId: "turn-1", type: "assistant", text: "known text" };
  const stale: ItemModel = { ...held, text: "stale text" };
  const omitted = markItemTextOmitted({ ...held, text: "" });

  expect(mergeTranscriptItemVersioned(held, 4, stale, 3)).toBe(held);
  expect(mergeTranscriptItemVersioned(held, 4, omitted, 4)).toMatchObject({ text: "known text" });
});

test("versioned turn merge rejects older and equal metadata without copying item arrays", () => {
  const item: ItemModel = { id: "item-1", turnId: "turn-1", type: "assistant", text: "body" };
  const held: TurnModel = { id: "turn-1", status: "completed", version: 8, items: [item] };
  expect(mergeTranscriptTurnVersioned(held, { ...held, status: "stale", version: 7, items: [] })).toBe(held);
  expect(mergeTranscriptTurnVersioned(held, { ...held, status: "equal", items: [] })).toBe(held);
  const newer = mergeTranscriptTurnVersioned(held, { ...held, status: "new", version: 9, items: [] });
  expect(newer).toMatchObject({ status: "new", version: 9 });
  expect(newer.items).toBe(held.items);
});

test("hydrateThread carries the snapshot plugin diagnostics into ThreadModel", () => {
  const model = testHydrate({
    evener: {
      ref: "ref_t",
      capabilities: CAPABILITIES,
      queue: {},
      diagnostics: {
        plugins: [
          { name: "enabled", skillCount: 1, agentCount: 0, hookCount: 0, mcpCount: 0 },
          { name: "another", skillCount: 0, agentCount: 1, hookCount: 0, mcpCount: 0 },
        ],
      },
    },
  });

  expect(model.diagnostics?.plugins?.map((plugin) => plugin.name)).toEqual(["enabled", "another"]);
});

test("hydrateThread preserves an explicit empty plugin inventory", () => {
  const model = testHydrate({
    evener: {
      ref: "ref_t",
      capabilities: CAPABILITIES,
      queue: {},
      diagnostics: { plugins: [] },
    },
  });

  expect(model.diagnostics?.plugins).toEqual([]);
});

test("hydrateThread leaves diagnostics unavailable when the wire omits them", () => {
  expect(testHydrate().diagnostics).toBeUndefined();
});

test("hydrateThread retains and copies the tool inventory, including authoritative empty", () => {
  const tools = [
    { name: "read_file", source: "core" },
    { name: "linear__search", source: "mcp:linear" },
  ];
  const model = testHydrate({ evener: { diagnostics: { tools } } });
  expect(model.diagnostics?.tools).toEqual(tools);
  tools[0]!.source = "changed";
  expect(model.diagnostics?.tools?.[0]?.source).toBe("core");
  expect(testHydrate({ evener: { diagnostics: { tools: [] } } }).diagnostics?.tools).toEqual([]);
  expect(testHydrate({ evener: { diagnostics: {} } }).diagnostics?.tools).toBeUndefined();
});

test("hydrateThread retains and copies the owning command inventory, including authoritative empty", () => {
  const commands = [{ name: "project-only", source: "project", description: "owner" }];
  const model = testHydrate({ evener: { diagnostics: { commands } } });
  expect(model.diagnostics?.commands).toEqual(commands);
  commands[0]!.description = "changed source";
  expect(model.diagnostics?.commands?.[0]?.description).toBe("owner");
  expect(testHydrate({ evener: { diagnostics: { commands: [] } } }).diagnostics?.commands).toEqual([]);
  expect(testHydrate({ evener: { diagnostics: {} } }).diagnostics?.commands).toBeUndefined();
});

test("hydrateThread retains canonical skill descriptors", () => {
  const model = testHydrate({
    evener: {
      diagnostics: {
        skills: [
          {
            name: "plugin:simplify",
            description: "rewrite",
            disableModelInvocation: false,
            userInvocable: true,
            available: true,
          },
        ],
      },
    },
  });
  expect(model.skills).toEqual([
    {
      name: "plugin:simplify",
      description: "rewrite",
      disableModelInvocation: false,
      userInvocable: true,
      available: true,
    },
  ]);
});

test("hydrateThread defaults missing skills and copies wire descriptors", () => {
  expect(testHydrate().skills).toEqual([]);

  const skills = [
    {
      name: "plugin:simplify",
      description: "rewrite",
      disableModelInvocation: false,
      userInvocable: true,
      available: true,
    },
  ];
  const model = testHydrate({ evener: { diagnostics: { skills } } });
  expect(model.skills).not.toBe(skills);
  expect(model.skills?.[0]).not.toBe(skills[0]);
});

test("stable delegate diagnostics preserve lossless fields and omit call-scoped wait reasons", () => {
  const thread = testThread();
  (thread.evener as unknown as Record<string, unknown>).diagnostics = {
    delegates: [
      {
        delegateId: "dlg_lossless",
        ownerSessionId: "sess_t",
        rootSessionId: "sess_t",
        childSessionId: "sess_child",
        transcriptRef: "local:sess_child",
        parentDelegateId: "dlg_parent",
        type: "delegate",
        lifecycle: "idle",
        phase: "idle",
        status: "idle",
        outcome: "exhausted",
        reason: "turn_budget_exhausted",
        terminal: true,
        resumable: false,
        notResumableReason: "turn_budget_exhausted",
        projectionRevision: 9,
        task: "Inspect the repo",
        description: "repository inspection",
        agentType: "explorer",
        requestedModel: "fast",
        resolvedProfileId: "anthropic",
        resolvedModel: "claude-sonnet",
        model: "anthropic/claude-sonnet",
        reasoningEffort: "high",
        originTurnId: "turn_1",
        originToolCallId: "call_1",
        originItemId: "item_1",
        runStartedAt: "2026-08-15T10:00:00Z",
        runEndedAt: "2026-08-15T10:01:00Z",
        latestActivityAt: "2026-08-15T10:00:59Z",
        runningForMs: null,
        quietForMs: 1000,
        durationMs: 60000,
        packetKind: "communicate",
        message: null,
        structuredResult: null,
        structuredResultValid: true,
        structuredResultReason: "explicit null",
        warnings: ["warning one"],
        diagnostics: ["observer armed"],
        exhaustionBudget: "turns",
        exhaustionLimit: 12,
        exhaustionResumable: false,
        delegationAllowance: 2,
        parentWatchGranted: true,
        usage: { inputTokens: 41, outputTokens: 7, cacheReadTokens: 3, totalTokens: 48 },
        worktree: { path: "/tmp/wt", branch: "delegate/dlg_lossless", headSha: "abc", ahead: 2, dirty: true },
        waitIgnoredReason: "must never enter stable state",
      },
    ],
    turnSlots: { inUse: 1, cap: 4, jobs: 2, driveTurns: 1 },
  };

  const model = hydrateThread({ thread }, thread.evener.ref, 1000) as ThreadModel & {
    delegates?: Array<Record<string, unknown>>;
    turnSlots?: Record<string, unknown>;
  };

  expect(model.delegates).toHaveLength(1);
  expect(model.delegates?.[0]).toMatchObject({
    delegateId: "dlg_lossless",
    message: null,
    structuredResult: null,
    structuredResultValid: true,
    structuredResultReason: "explicit null",
    exhaustionBudget: "turns",
    exhaustionLimit: 12,
    exhaustionResumable: false,
    runningForMs: null,
    quietForMs: 1000,
    durationMs: 60000,
    usage: { inputTokens: 41, outputTokens: 7, cacheReadTokens: 3, totalTokens: 48 },
    worktree: { path: "/tmp/wt", branch: "delegate/dlg_lossless", headSha: "abc", ahead: 2, dirty: true },
    warnings: ["warning one"],
    diagnostics: ["observer armed"],
    delegationAllowance: 2,
    parentWatchGranted: true,
  });
  expect(model.delegates?.[0]).not.toHaveProperty("waitIgnoredReason");
  expect(model.turnSlots).toEqual({ inUse: 1, cap: 4, jobs: 2, driveTurns: 1 });
});

// transcriptEntryIndex is the item's 1-based position in the parent
// transcript's entry list (appwire.ThreadItem.TranscriptEntryIndex), and it is
// the ONLY field that names a fork divergence position: thread/fork's
// sourceTurnId is read as that index, while a LIVE turn id is numbered off a
// different counter entirely. The model must therefore carry it through
// verbatim rather than leaving renderers to reach for turnId.
test("wire items carry transcriptEntryIndex into the model - it is what thread/fork's divergence position is read from", () => {
  let model = testHydrateV6();
  model = applyHistory(
    model,
    {
      turns: [{ id: "turn_2", status: "inProgress", itemsView: "" }],
    },
    1001,
  );
  model = applyHistory(
    model,
    {
      items: [
        {
          ...{
            type: "userMessage",
            id: "item_user",
            turnId: "turn_2",
            transcriptEntryIndex: 5,
            text: "second task",
            status: "completed",
          },
          turnId: "turn_2",
        },
      ],
    },
    1002,
  );
  expect(itemAt(turnAt(model, 0), 0).transcriptEntryIndex).toBe(5);

  // Absent on the wire stays absent in the model: a missing index means "this
  // entry has no persisted transcript position", never entry 0.
  const hydrated = hydrateThread(
    {
      thread: testThread({
        turns: [
          {
            id: "turn_1",
            status: "completed",
            itemsView: "full",
            items: [{ id: "item_a", turnId: "turn_1", type: "userMessage", text: "hello" }],
          },
        ],
      }),
    },
    "ref_t",
    1000,
  );
  expect(itemAt(turnAt(hydrated, 0), 0).transcriptEntryIndex).toBeUndefined();
});

test("hydrateThread resolves a sha-bearing image without a stamped url to the serving session's image route", () => {
  const model = hydrateWithShaImage();
  expect(model.imageSessionId).toBe("sess_t");
  expect(itemAt(turnAt(model, 0), 0).images).toEqual([
    { src: `/s/sess_t/images/${SHA_IMAGE}`, name: "photo.png", path: undefined },
  ]);
});

test("hydrateThread trims a whitespace-padded sessionId and falls back to the trimmed thread id", () => {
  // stampThreadImageURLs (output_images.go) trims both (strings.TrimSpace):
  // a padded-but-blank "  " session id must fall back to the thread id, and
  // a clean thread id must survive — neither may escape to a /s/%20... route.
  const blankPadded = testHydrate({ id: "thr_t", sessionId: "   " });
  expect(blankPadded.imageSessionId).toBe("thr_t");
  const padded = testHydrate({ id: "  thr_t  ", sessionId: "  sess_t  " });
  expect(padded.imageSessionId).toBe("sess_t");
});

type HydrateItemFieldRow = {
  name: string;
  field: keyof ItemModel;
  turnId: string;
  itemsView: "full" | "default";
  wireItem: ThreadItem;
  expected: unknown;
};

const hydrateItemFieldRows: HydrateItemFieldRow[] = [
  {
    name: "hydrateThread leaves images unset when the wire carries an empty input-images list",
    field: "images",
    turnId: "turn_1",
    itemsView: "default",
    wireItem: {
      id: "user-item",
      turnId: "turn_1",
      type: "userMessage",
      text: "look",
      status: "completed",
      images: [],
    },
    expected: undefined,
  },
  {
    name: "hydrateThread maps a settled item's error onto the model",
    field: "error",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      type: "commandExecution",
      id: "item_tool",
      turnId: "turn_1",
      toolName: "run_tests",
      callId: "call_1",
      error: "exit status 1",
      status: "completed",
    },
    expected: "exit status 1",
  },
  {
    name: "hydrateThread maps a settled item's exitCode onto the model",
    field: "exitCode",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      type: "commandExecution",
      id: "item_tool",
      turnId: "turn_1",
      toolName: "shell",
      callId: "call_1",
      output: "ok",
      exitCode: 0,
      status: "completed",
    },
    expected: 0,
  },
  {
    name: "hydrateThread maps the wire description onto the item",
    field: "description",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      id: "item_tool_1_0",
      type: "commandExecution",
      toolName: "delegate",
      callId: "c1",
      description: "audit the reducer",
      status: "completed",
    },
    expected: "audit the reducer",
  },
  {
    name: "hydrateThread maps the wire eventKind onto the item",
    field: "eventKind",
    turnId: "turn_system",
    itemsView: "full",
    wireItem: {
      id: "item_system_prompt",
      type: "systemMessage",
      text: "You are Evener.",
      eventKind: "system_prompt",
      status: "completed",
    },
    expected: "system_prompt",
  },
  {
    name: "hydrateThread maps the wire conversationInputIds onto the item",
    field: "conversationInputIds",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      id: "item_user_1",
      type: "userMessage",
      text: "promoted message",
      clientMutationId: "promotion-control",
      conversationInputIds: ["client:original-queue"],
      status: "completed",
    },
    expected: ["client:original-queue"],
  },
  {
    name: "hydrateThread maps the wire observation's answerToTurnIds onto the item",
    field: "answerToTurnIds",
    turnId: "turn_2",
    itemsView: "full",
    wireItem: {
      id: "item_user_2",
      type: "userMessage",
      turnId: "turn_2",
      text: '[answers]\n1. [Deploy?] → "Yes"',
      status: "completed",
      observation: { ref: "", turnId: "turn_2", answerToTurnIds: ["turn_1"], causalKnown: false },
    },
    expected: ["turn_1"],
  },
  {
    name: "hydrateThread leaves answerToTurnIds absent when the wire carries no observation",
    field: "answerToTurnIds",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      id: "item_user_1",
      type: "userMessage",
      text: "plain message",
      status: "completed",
    },
    expected: undefined,
  },
  {
    name: "hydrateThread maps the wire raw detail onto the item",
    field: "raw",
    turnId: "turn_timings",
    itemsView: "full",
    wireItem: {
      id: "item_round_timings_1",
      type: "systemMessage",
      text: "Round 0 total=1.5s llm=1.2s",
      eventKind: "round_timings",
      raw: { roundTimings: { round: 0, total_round_ns: 1_500_000_000, llm_call_ns: 1_200_000_000 } },
      status: "completed",
    },
    expected: { roundTimings: { round: 0, total_round_ns: 1_500_000_000, llm_call_ns: 1_200_000_000 } },
  },
  {
    name: "hydrateThread maps the wire steeringKind onto the item",
    field: "steeringKind",
    turnId: "turn_0",
    itemsView: "full",
    wireItem: {
      id: "item_steering_0",
      type: "steering",
      text: "done",
      steeringKind: "tasks-done",
      status: "completed",
    },
    expected: "tasks-done",
  },
  {
    name: "hydrateThread preserves clientMutationId on the item",
    field: "clientMutationId",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      id: "item_a",
      turnId: "turn_1",
      type: "userMessage",
      text: "hello",
      clientMutationId: "mutation-a",
    },
    expected: "mutation-a",
  },
];

test.each(hydrateItemFieldRows)("$name", (row) => {
  const model = hydrateThread(
    {
      thread: testThread({
        turns: [
          {
            id: row.turnId,
            status: "completed",
            itemsView: row.itemsView,
            items: [row.wireItem],
          },
        ],
      }),
    },
    "ref_t",
    1000,
  );
  const actual = itemAt(turnAt(model, 0), 0)[row.field];
  if (row.expected === undefined) {
    expect(actual).toBeUndefined();
  } else {
    expect(actual).toEqual(row.expected);
  }
});

// On reload, apptranscript.TurnsFromFile mints one wire turn per transcript
// entry, so a tool CALL (assistant entry) and its RESULT (tool-results entry)
// arrive as two items sharing a callId, with different ids, in separate turns.
// The Go contract says "the client merges the two by call id"; the reducer must
// collapse them into the single item the live path already produces, and drop
// the now-empty result turn so its TurnSeparator disappears.
test("reload merges a tool CALL and its RESULT (separate turns, same callId) into one item", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_tool_1_0",
            type: "commandExecution",
            toolName: "shell",
            callId: "call_A",
            argumentsJson: JSON.stringify({ command: "make test" }),
            startedAt: 1,
            status: "inProgress",
          },
        ],
      },
      {
        id: "turn_2",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_tool_result_2_0",
            type: "commandExecution",
            toolName: "shell",
            callId: "call_A",
            output: "ok",
            exitCode: 0,
            completedAt: 2,
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 0);

  // Exactly one tool item survives, carrying both halves.
  const items = model.turns.flatMap((t) => t.items).filter((i) => i.callId === "call_A");
  expect(items).toHaveLength(1);
  const merged = items[0];
  if (!merged) throw new Error("expected merged item");
  expect(merged.id).toBe("item_tool_1_0"); // keeps the CALL id
  expect(merged.argumentsJSON).toBe(JSON.stringify({ command: "make test" })); // from the CALL
  expect(merged.output).toBe("ok"); // from the RESULT
  expect(merged.exitCode).toBe(0); // from the RESULT
  expect(merged.status).toBe("completed"); // settled from the RESULT
  expect(merged.startedAt).toBeTruthy(); // carried from the CALL half
  expect(merged.completedAt).toBeTruthy(); // carried from the RESULT half

  // The now-empty result turn is gone, so only one turn (and one separator) remains.
  expect(model.turns).toHaveLength(1);
});

test("reload merges a tool RESULT's raw state into the CALL item (hydration preserves structured raw)", () => {
  const delegateRaw = { id: "dlg_42", type: "delegate", status: "running", task: "do work" };
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_tool_1_0",
            type: "commandExecution",
            toolName: "job_status",
            callId: "call_B",
            argumentsJson: JSON.stringify({ target: "dlg_42" }),
            startedAt: 1,
            status: "inProgress",
          },
        ],
      },
      {
        id: "turn_2",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_tool_result_2_0",
            type: "commandExecution",
            toolName: "job_status",
            callId: "call_B",
            output: JSON.stringify(delegateRaw),
            raw: delegateRaw,
            completedAt: 2,
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 0);
  const items = model.turns.flatMap((t) => t.items).filter((i) => i.callId === "call_B");
  expect(items).toHaveLength(1);
  expect(items[0]?.raw).toEqual(delegateRaw); // raw from the RESULT survives the merge
});

type HydrateThreadFieldRow = {
  name: string;
  field: keyof ThreadModel;
  source?: "evener" | "thread";
  wireValue: unknown;
  expected: unknown;
  whenAbsent: unknown;
  withdraw?: boolean;
};

const hydrateThreadFieldRows: HydrateThreadFieldRow[] = [
  {
    name: "hydrateThread maps conversationProvenance verbatim from thread.evener",
    field: "conversationProvenance",
    wireValue: {
      version: 1,
      authoritative: true,
      instanceId: "instance_1",
      revision: 7,
      consumedFrontierId: "",
      admittedInputs: [],
      retiredInputs: ["client:canceled-message"],
      frontiers: [],
    },
    expected: {
      version: 1,
      authoritative: true,
      instanceId: "instance_1",
      revision: 7,
      consumedFrontierId: "",
      admittedInputs: [],
      retiredInputs: ["client:canceled-message"],
      frontiers: [],
    },
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps visionModel from thread.evener and defaults absence to empty",
    field: "visionModel",
    wireValue: "anthropic/claude-haiku-4-5",
    expected: "anthropic/claude-haiku-4-5",
    whenAbsent: "",
  },
  {
    name: "hydrateThread maps access from thread.evener and leaves absence absent",
    field: "access",
    wireValue: { sandbox: "workspace-write", network: false },
    expected: { sandbox: "workspace-write", network: false },
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps pendingEscalations from thread.evener and defaults absence to empty",
    field: "pendingEscalations",
    wireValue: [
      {
        threadId: "thr_t",
        ref: "ref_t",
        escalationId: "esc_1",
        mode: "exempt_denied_path",
        tool: "write_file",
        kind: "file_tool",
        deniedPath: "/etc/passwd",
      },
    ],
    expected: [
      {
        threadId: "thr_t",
        ref: "ref_t",
        escalationId: "esc_1",
        mode: "exempt_denied_path",
        tool: "write_file",
        kind: "file_tool",
        deniedPath: "/etc/passwd",
      },
    ],
    whenAbsent: [],
  },
  {
    name: "hydrateThread maps kind from thread.evener and leaves absence absent",
    field: "kind",
    wireValue: "fork",
    expected: "fork",
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps cost from thread.evener and defaults absence to null",
    field: "cost",
    wireValue: "~$1.23",
    expected: "~$1.23",
    whenAbsent: null,
  },
  {
    name: "hydrateThread maps tasks from thread.evener and defaults absence to null",
    field: "tasks",
    wireValue: { total: 0, done: 0 },
    expected: { total: 0, done: 0 },
    whenAbsent: null,
  },
  {
    name: "hydrateThread maps goal from thread.evener and defaults absence to null",
    field: "goal",
    wireValue: { status: "active", iterations: 2 },
    expected: { status: "active", iterations: 2 },
    whenAbsent: null,
  },
  {
    name: "hydrateThread maps contextUsed from thread.evener and defaults absence to zero",
    field: "contextUsed",
    wireValue: 12_000,
    expected: 12_000,
    whenAbsent: 0,
  },
  {
    name: "hydrateThread maps contextWindow from thread.evener and defaults absence to zero",
    field: "contextWindow",
    wireValue: 200_000,
    expected: 200_000,
    whenAbsent: 0,
  },
  {
    name: "hydrateThread maps contextPressure from thread.evener and defaults absence to zero",
    field: "contextPressure",
    wireValue: 0.06,
    expected: 0.06,
    whenAbsent: 0,
  },
  {
    name: "hydrateThread maps contextAssumed from thread.evener and defaults absence to false",
    field: "contextAssumed",
    wireValue: true,
    expected: true,
    whenAbsent: false,
  },
  {
    name: "hydrateThread maps usage from thread.evener and defaults absence to null",
    field: "usage",
    wireValue: { inputTokens: 100, outputTokens: 50, cacheReadTokens: 10, totalTokens: 160 },
    expected: { inputTokens: 100, outputTokens: 50, cacheReadTokens: 10, totalTokens: 160 },
    whenAbsent: null,
  },
  {
    name: "hydrateThread maps workMillis from thread.evener and defaults absence to zero",
    field: "workMillis",
    wireValue: 45_000,
    expected: 45_000,
    whenAbsent: 0,
  },
  {
    name: "hydrateThread maps activeTurnStartedAt from thread.evener to an ISO instant",
    field: "activeTurnStartedAt",
    wireValue: 1_000,
    expected: new Date(1_000).toISOString(),
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps reasoningEffortLevels from thread.evener and defaults absence to empty",
    field: "reasoningEffortLevels",
    wireValue: ["low", "medium", "high"],
    expected: ["low", "medium", "high"],
    whenAbsent: [],
  },
  {
    name: "hydrateThread maps supportsReasoning from thread.evener and defaults absence to false",
    field: "supportsReasoning",
    wireValue: true,
    expected: true,
    whenAbsent: false,
  },
  {
    name: "hydrateThread maps defaultReasoningEffort from thread.evener and leaves absence absent",
    field: "defaultReasoningEffort",
    wireValue: "high",
    expected: "high",
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps capabilities verbatim from thread.evener",
    field: "capabilities",
    wireValue: CAPABILITIES,
    expected: CAPABILITIES,
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps createdAt wire seconds to an ISO instant",
    field: "createdAt",
    source: "thread",
    wireValue: 1_784_829_766,
    expected: new Date(1_784_829_766_000).toISOString(),
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps updatedAt wire seconds to an ISO instant",
    field: "updatedAt",
    source: "thread",
    wireValue: 1_784_872_877,
    expected: new Date(1_784_872_877_000).toISOString(),
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread treats a zero createdAt stamp as absent",
    field: "createdAt",
    source: "thread",
    wireValue: 0,
    expected: undefined,
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread treats a zero updatedAt stamp as absent",
    field: "updatedAt",
    source: "thread",
    wireValue: 0,
    expected: undefined,
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps humanNote from thread.evener and defaults absence to empty",
    field: "humanNote",
    wireValue: "human hello",
    expected: "human hello",
    whenAbsent: "",
  },
  {
    name: "hydrateThread maps agentNote from thread.evener and defaults absence to empty",
    field: "agentNote",
    wireValue: "agent hello",
    expected: "agent hello",
    whenAbsent: "",
  },
  {
    name: "hydrateThread maps sessionUrls from thread.evener and defaults absence to empty",
    field: "sessionUrls",
    wireValue: [{ id: "u1", url: "https://x.test/y", label: "x", addedBy: "agent", addedAt: 7 }],
    expected: [{ id: "u1", url: "https://x.test/y", label: "x", addedBy: "agent", addedAt: 7 }],
    whenAbsent: [],
  },
  {
    name: "hydrateThread maps resumeRequired from thread.evener and defaults absence to false",
    field: "resumeRequired",
    wireValue: true,
    expected: true,
    whenAbsent: false,
  },
  {
    name: "hydrateThread maps resumeOnlyFoldable from thread.evener and defaults absence to false",
    field: "resumeOnlyFoldable",
    wireValue: true,
    expected: true,
    whenAbsent: false,
  },
  {
    name: "hydrateThread maps artifactsDir from thread.evener and a withdrawn read clears it",
    field: "artifactsDir",
    wireValue: "/state/a/artifacts",
    expected: "/state/a/artifacts",
    whenAbsent: undefined,
    withdraw: true,
  },
  {
    name: "hydrateThread maps scratchDir from thread.evener and a withdrawn read clears it",
    field: "scratchDir",
    wireValue: "/tmp/evener-1000/scratch/a/a",
    expected: "/tmp/evener-1000/scratch/a/a",
    whenAbsent: undefined,
    withdraw: true,
  },
];

test.each(hydrateThreadFieldRows)("$name", (row) => {
  const present =
    row.source === "thread"
      ? testHydrate({ [row.field]: row.wireValue } as TestThreadOverrides)
      : testHydrate({ evener: { [row.field]: row.wireValue } } as TestThreadOverrides);
  const absent =
    row.source === "thread"
      ? testHydrate({ [row.field]: undefined } as TestThreadOverrides)
      : row.field === "capabilities"
        ? testHydrate({ evener: { capabilities: undefined } } as TestThreadOverrides)
        : testHydrate();

  const actual = present[row.field];
  if (row.expected === undefined) {
    expect(actual).toBeUndefined();
  } else {
    expect(actual).toEqual(row.expected);
  }
  const actualAbsent = absent[row.field];
  if (row.whenAbsent === undefined) {
    expect(actualAbsent).toBeUndefined();
  } else {
    expect(actualAbsent).toEqual(row.whenAbsent);
  }
  if (row.withdraw) {
    const clearedByModel = applyReadModel(present, testHydrate({ evener: {} }));
    expect(clearedByModel[row.field]).toBeUndefined();
    const clearedByResponse = applyReadResponse(
      present,
      {
        thread: testThread({ evener: {} }),
        requestGeneration: 1,
      } as ThreadReadResponse,
      2000,
    );
    expect(clearedByResponse[row.field]).toBeUndefined();
  }
});

test("each authoritative read replaces the saved harness identity", () => {
  const saved = testThread({ evener: { harness: "pi" } });
  const model = hydrateThread({ thread: saved }, saved.evener.ref, 1000);
  expect(model.harness).toBe("pi");
  const native = { thread: testThread({}) };
  expect(applyReadResponse(model, native, 2000)).not.toHaveProperty("harness");
  expect(applyReadModel(model, hydrateThread(native, saved.evener.ref, 2000))).not.toHaveProperty("harness");
});

// Observed reasoning timing: the wire never carries reasoning timestamps at
// all (neither the live projector nor the historical reader sets
// ThreadItem.StartedAt/CompletedAt for reasoning items), so the reducer
// stamps its own client-observed arrival times from `now` — see
// ItemModel.observedStartedAt/observedCompletedAt's doc comment in
// model.ts and the reducer's appendReasoningDelta/mergeObservedTiming/
// settleItem comments for the full rationale.

test("hydrated items never carry observed timing fields", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [{ type: "reasoning", id: "item_r", turnId: "turn_1", text: "done thinking", status: "completed" }],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);

  const item = itemAt(turnAt(model, 0), 0);
  expect(item.observedStartedAt).toBeUndefined();
  expect(item.observedCompletedAt).toBeUndefined();
});

// A bounded replacement read omits files the same way it omits images: the
// row says nothing about them, so the held metadata stays rather than
// disappearing from a turn the user already sent.
test("a bounded item replacement preserves the files the held row recorded", () => {
  const files = [{ name: "a.csv", mediaType: "text/csv", size: 3, sha: "abc", path: "/tmp/a.csv", marker: 1 }];
  const held: ItemModel = { id: "item_user", turnId: "turn_1", type: "user", text: "see [file 1]", files };
  const incoming: ItemModel = { id: "item_user", turnId: "turn_1", type: "user", text: "see [file 1]" };

  expect(mergeTranscriptItemVersioned(held, 1, incoming, 2).files).toEqual(files);
});
