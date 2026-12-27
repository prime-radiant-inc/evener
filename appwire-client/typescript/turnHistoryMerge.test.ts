import { expect, test } from "vitest";
import type { ItemModel, ThreadModel, TurnModel } from "./model";
import { applyHistory, testHydrateV6 } from "./testing/reducerTestKit";
import { markItemTextOmitted } from "./transcriptItems";
import { mergeTurnHistory, mergeTurnHistoryWithFolds } from "./turnHistoryMerge";
import type { ThreadItem } from "./types.gen";

function toolModelTurn(turnId: string, item: Partial<ItemModel> & Pick<ItemModel, "id" | "callId">): TurnModel {
  const { id, callId, ...overrides } = item;
  return {
    id: turnId,
    status: "completed",
    items: [
      {
        ...overrides,
        id,
        turnId,
        type: overrides.type ?? "commandExecution",
        text: overrides.text ?? "",
        toolName: overrides.toolName ?? "shell",
        callId,
      },
    ],
  };
}

function orderedHistoryTurn(id: string, entry?: number): TurnModel {
  return {
    id,
    status: "completed",
    items:
      entry === undefined
        ? []
        : [
            {
              id: `item-${id}`,
              turnId: id,
              type: "agentMessage",
              text: id,
              status: "completed",
              position: { entry, item: 0 },
            },
          ],
  };
}

function historyTurnWithItems(id: string, itemIds: string[]): TurnModel {
  return {
    id,
    status: "completed",
    items: itemIds.map((itemId) => ({
      id: itemId,
      turnId: id,
      type: "agentMessage",
      text: itemId,
      status: "completed",
    })),
  };
}

// The #2213 final-verdict Medium: contribution tracking attributed text
// suppliers by strict value equality, so an explicitly provided empty text
// and an omitted text — both hydrating to "" — recorded as sharing the text
// supplier. The side that actually supplied text then held every supplier
// only together with the side that supplied none, so itemSideContributes
// denied it the claim and the page's contribution went unrecorded. The
// attribution must follow mergePageItem's own presence rule: itemTextPresence
// for text, property presence for the spread-merged fields.
test("an explicitly provided empty text claims the text supply over an omitted-text item", () => {
  // The page side: a hand-built item carries no presence marker, which the
  // package reads as "provided" — the same semantics an older/mixed producer
  // that spells text: "" gets. The retained side: the sparse wire shape,
  // which hydrates an omitted text to "" under the omitted marker.
  const pageItem: ItemModel = { id: "x1", turnId: "tp", type: "assistant", text: "" };
  const retainedItem: ItemModel = markItemTextOmitted({
    id: "x1",
    turnId: "t1",
    type: "assistant",
    text: "",
  });
  const folds = mergeTurnHistoryWithFolds(
    [{ id: "tp", status: "completed", items: [pageItem] }],
    [{ id: "t1", status: "completed", items: [retainedItem] }],
  );
  const merged = folds.turns.flatMap((turn) => turn.items).find((item) => item.id === "x1");
  expect(merged).toBeDefined();
  // The merge kept the page's text (mergePageItem's presence rule: a provided
  // text wins over an omitted one), so the page is the only side that
  // supplied it — removing the page loses the merged item's text settle.
  const pageInputs = new Set<ItemModel>([pageItem]);
  expect(folds.itemSideContributes(merged!, (input) => pageInputs.has(input))).toBe(true);
});

test("mergeTurnHistory keeps a fresh completed call ahead of an older partial result", () => {
  const merged = mergeTurnHistory(
    [
      toolModelTurn("turn-public-A", {
        id: "item_tool_result_0_0",
        callId: "call-public-A",
        output: "older output",
        completedAt: new Date(10).toISOString(),
      }),
    ],
    [
      toolModelTurn("turn-public-A", {
        id: "item_tool_1_0",
        callId: "call-public-A",
        output: "fresh output",
        status: "completed",
        completedAt: new Date(20).toISOString(),
      }),
    ],
  );

  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.items[0]).toMatchObject({
    id: "item_tool_1_0",
    output: "fresh output",
    status: "completed",
    completedAt: new Date(20).toISOString(),
  });
  expect(merged.olderCoverage).toBe(false);
});

test("mergeTurnHistory keeps a fresh result ahead of an older call", () => {
  const merged = mergeTurnHistory(
    [
      toolModelTurn("turn-public-B", {
        id: "item_tool_1_0",
        callId: "call-public-B",
        status: "inProgress",
        startedAt: new Date(10).toISOString(),
      }),
    ],
    [
      toolModelTurn("turn-public-B", {
        id: "item_tool_result_2_0",
        callId: "call-public-B",
        output: "fresh result",
        status: "completed",
        completedAt: new Date(20).toISOString(),
      }),
    ],
  );

  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.items[0]).toMatchObject({
    id: "item_tool_1_0",
    output: "fresh result",
    status: "completed",
    completedAt: new Date(20).toISOString(),
    startedAt: new Date(10).toISOString(),
  });
  expect(merged.olderCoverage).toBe(true);
});

test("mergeTurnHistory counts an older result field the fresh call does not supply", () => {
  const merged = mergeTurnHistory(
    [
      toolModelTurn("turn-public-C", {
        id: "item_tool_result_0_0",
        callId: "call-public-C",
        output: "older output",
        exitCode: 0,
      }),
    ],
    [
      toolModelTurn("turn-public-C", {
        id: "item_tool_1_0",
        callId: "call-public-C",
        output: "fresh output",
        status: "completed",
      }),
    ],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns[0]?.items[0]).toMatchObject({ id: "item_tool_1_0", output: "fresh output", exitCode: 0 });
});

test("mergeTurnHistory does not count a result a fresh call in another turn supersedes", () => {
  const merged = mergeTurnHistory(
    [
      toolModelTurn("turn-older-result", {
        id: "item_tool_result_0_0",
        callId: "call-cross-turn",
        output: "older output",
        completedAt: new Date(10).toISOString(),
      }),
    ],
    [
      toolModelTurn("turn-fresh-call", {
        id: "item_tool_1_0",
        callId: "call-cross-turn",
        output: "fresh output",
        status: "completed",
        completedAt: new Date(20).toISOString(),
      }),
    ],
  );

  expect(merged.olderCoverage).toBe(false);
  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.items[0]).toMatchObject({ id: "item_tool_1_0", output: "fresh output" });
});

test("mergeTurnHistory counts a consumed shell's preserved usage as coverage", () => {
  const merged = mergeTurnHistory(
    [
      {
        id: "turn-older-result",
        status: "completed",
        usage: { inputTokens: 30, outputTokens: 4 },
        items: [
          {
            id: "item_tool_result_0_0",
            turnId: "turn-older-result",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-cross-turn",
            text: "",
            output: "older output",
            status: "completed",
            completedAt: new Date(10).toISOString(),
          },
        ],
      },
    ],
    [
      toolModelTurn("turn-fresh-call", {
        id: "item_tool_1_0",
        callId: "call-cross-turn",
        output: "fresh output",
        status: "completed",
        completedAt: new Date(20).toISOString(),
      }),
    ],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns.map((turn) => turn.id)).toEqual(["turn-older-result", "turn-fresh-call"]);
  expect(merged.turns[0]?.items).toHaveLength(0);
  expect(merged.turns[0]?.usage).toEqual({ inputTokens: 30, outputTokens: 4 });
  expect(merged.turns[1]?.items[0]).toMatchObject({ id: "item_tool_1_0", output: "fresh output" });
  expect(merged.turns[1]?.usage).toBeUndefined();
});

test("mergeTurnHistory does not count fallback fields on a fold-discarded matched result", () => {
  const merged = mergeTurnHistory(
    [
      {
        id: "turn-matched",
        status: "completed",
        items: [
          {
            id: "item_tool_result_1",
            turnId: "turn-matched",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-matched",
            text: "",
            output: "older output",
            startedAt: "2026-09-19T10:00:00.000Z",
            status: "completed",
            completedAt: new Date(10).toISOString(),
          },
        ],
      },
    ],
    [
      {
        id: "turn-matched",
        status: "completed",
        items: [
          {
            id: "item_tool_1",
            turnId: "turn-matched",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-matched",
            text: "",
            output: "fresh output",
            status: "completed",
            completedAt: new Date(20).toISOString(),
          },
          {
            id: "item_tool_result_1",
            turnId: "turn-matched",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-matched",
            text: "",
            status: "completed",
            completedAt: new Date(20).toISOString(),
          },
        ],
      },
    ],
  );

  expect(merged.olderCoverage).toBe(false);
  expect(merged.turns).toHaveLength(1);
  const items = merged.turns[0]?.items ?? [];
  expect(items).toHaveLength(1);
  expect(items[0]).toMatchObject({ id: "item_tool_1", output: "fresh output" });
  expect(items[0]?.startedAt).toBeUndefined();
  expect(items.map((item) => item.id)).not.toContain("item_tool_result_1");
});

test("mergeTurnHistory counts surviving result output beside a consumed shell's preserved usage", () => {
  const merged = mergeTurnHistory(
    [
      {
        id: "turn-older-result",
        status: "completed",
        usage: { inputTokens: 30, outputTokens: 4 },
        items: [
          {
            id: "item_tool_result_0_0",
            turnId: "turn-older-result",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-cross-turn",
            text: "",
            output: "older output",
            status: "completed",
            completedAt: new Date(10).toISOString(),
          },
        ],
      },
    ],
    [
      toolModelTurn("turn-fresh-call", {
        id: "item_tool_1_0",
        callId: "call-cross-turn",
        status: "completed",
        completedAt: new Date(20).toISOString(),
      }),
    ],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns.map((turn) => turn.id)).toEqual(["turn-older-result", "turn-fresh-call"]);
  expect(merged.turns[0]?.items).toHaveLength(0);
  expect(merged.turns[0]?.usage).toEqual({ inputTokens: 30, outputTokens: 4 });
  expect(merged.turns[1]?.items[0]).toMatchObject({ id: "item_tool_1_0", output: "older output" });
  expect(merged.turns[1]?.usage).toBeUndefined();
});

test("mergeTurnHistory counts surviving output despite a folded result's discarded text", () => {
  let model = testHydrateV6({
    turns: [{ id: "turn-live", status: "inProgress", itemsView: "full", items: [] }],
  });
  const startItem = (item: ThreadItem, at: number): ThreadModel =>
    applyHistory(
      model,
      {
        items: [{ ...item, turnId: "turn-live" }],
      },
      at,
    );
  // Wire items without text land with omitted text presence, and the live path
  // appends both without folding the result into its call.
  model = startItem(
    { type: "commandExecution", id: "item_tool_1", turnId: "turn-live", toolName: "shell", callId: "call-text" },
    2000,
  );
  model = startItem(
    {
      type: "commandExecution",
      id: "item_tool_result_1",
      turnId: "turn-live",
      toolName: "shell",
      callId: "call-text",
      status: "completed",
    },
    2100,
  );

  const merged = mergeTurnHistory(
    [
      {
        id: "turn-page",
        status: "completed",
        items: [
          {
            id: "item_tool_result_1",
            turnId: "turn-page",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-text",
            text: "older settled text",
            output: "older output",
            status: "completed",
          },
        ],
      },
    ],
    model.turns,
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns).toHaveLength(1);
  const items = merged.turns[0]?.items ?? [];
  expect(items).toHaveLength(1);
  expect(items[0]).toMatchObject({ id: "item_tool_1", output: "older output" });
  expect(items[0]?.text).toBe("");
});

test("mergeTurnHistory counts an older result whose only call coalesced into a fresh result", () => {
  const merged = mergeTurnHistory(
    [
      {
        id: "turn-call",
        status: "completed",
        items: [
          {
            id: "item_tool_1",
            turnId: "turn-call",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-z",
            transcriptKey: "shared-key",
            text: "",
            argumentsJSON: "same args",
          },
        ],
      },
      {
        id: "turn-page",
        status: "completed",
        items: [
          {
            id: "item_tool_result_2",
            turnId: "turn-page",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-z",
            text: "",
            output: "older output",
            status: "completed",
            completedAt: new Date(10).toISOString(),
          },
        ],
      },
    ],
    [
      {
        id: "turn-fresh",
        status: "completed",
        items: [
          {
            id: "item_tool_result_9",
            turnId: "turn-fresh",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-z",
            transcriptKey: "shared-key",
            text: "",
            argumentsJSON: "same args",
            output: "fresh output",
            status: "completed",
            completedAt: new Date(20).toISOString(),
          },
        ],
      },
    ],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns.map((turn) => turn.id)).toEqual(["turn-fresh", "turn-page"]);
  expect(merged.turns[1]?.items[0]).toMatchObject({ id: "item_tool_result_2", output: "older output" });
});

test("mergeTurnHistory does not count an older field a fresh alias chain replaces", () => {
  const newer: TurnModel[] = [
    {
      id: "turn-f1",
      status: "completed",
      items: [
        {
          id: "a",
          turnId: "turn-f1",
          type: "agentMessage",
          text: "",
          transcriptKey: "k",
        },
      ],
    },
    {
      id: "turn-f2",
      status: "completed",
      items: [
        {
          id: "b",
          turnId: "turn-f2",
          type: "agentMessage",
          text: "",
          transcriptKey: "k",
          output: "fresh",
        },
      ],
    },
  ];
  const merged = mergeTurnHistory(
    [
      {
        id: "turn-old",
        status: "completed",
        items: [
          {
            id: "a",
            turnId: "turn-old",
            type: "agentMessage",
            text: "",
            output: "old",
          },
        ],
      },
    ],
    newer,
  );

  expect(merged.turns).toBe(newer);
  expect(merged.olderCoverage).toBe(false);
  expect(merged.transcriptOverlap).toBe(true);
});

test("mergeTurnHistory does not count a field a later older fragment clears", () => {
  const newer: TurnModel[] = [
    {
      id: "turn-f",
      status: "completed",
      items: [{ id: "a", turnId: "turn-f", type: "agentMessage", text: "", status: "completed" }],
    },
  ];
  const merged = mergeTurnHistory(
    [
      {
        id: "turn-1",
        status: "completed",
        items: [
          { id: "a", turnId: "turn-1", type: "agentMessage", text: "", status: "completed", transcriptEntryIndex: 5 },
        ],
      },
      {
        id: "turn-2",
        status: "completed",
        items: [
          {
            id: "a",
            turnId: "turn-2",
            type: "agentMessage",
            text: "",
            status: "completed",
            transcriptEntryIndex: undefined,
          },
        ],
      },
    ],
    newer,
  );

  expect(merged.turns).toBe(newer);
  expect(merged.olderCoverage).toBe(false);
  expect(merged.transcriptOverlap).toBe(true);
});

test("mergeTurnHistory counts an older status the rank merge retains", () => {
  const item = { id: "a", turnId: "turn-1", type: "agentMessage", text: "same" };
  const merged = mergeTurnHistory(
    [{ id: "turn-1", status: "completed", items: [{ ...item, status: "completed" }] }],
    [{ id: "turn-1", status: "completed", items: [{ ...item, status: "inProgress" }] }],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.items[0]).toMatchObject({ id: "a", status: "completed" });
});

test("mergeTurnHistory counts a turn status the rank merge retains", () => {
  const merged = mergeTurnHistory(
    [{ id: "t", status: "completed", items: [] }],
    [{ id: "t", status: "inProgress", items: [] }],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.id).toBe("t");
  expect(merged.turns[0]?.status).toBe("completed");
});

test("mergeTurnHistory does not count an older call a coalesced result supersedes", () => {
  const merged = mergeTurnHistory(
    [
      {
        id: "turn-call",
        status: "completed",
        items: [
          {
            id: "item_tool_1",
            turnId: "turn-call",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-x",
            transcriptKey: "shared-key",
            text: "",
            argumentsJSON: "older args",
          },
        ],
      },
      {
        id: "turn-result",
        status: "completed",
        items: [
          {
            id: "item_tool_result_2",
            turnId: "turn-result",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-x",
            transcriptKey: "shared-key",
            text: "",
            output: "older output",
            status: "completed",
            completedAt: new Date(10).toISOString(),
          },
        ],
      },
    ],
    [
      toolModelTurn("turn-fresh-call", {
        id: "item_tool_9_0",
        callId: "call-x",
        output: "fresh output",
        status: "completed",
        completedAt: new Date(20).toISOString(),
      }),
    ],
  );

  expect(merged.olderCoverage).toBe(false);
  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.id).toBe("turn-fresh-call");
  expect(merged.turns[0]?.items[0]).toMatchObject({ id: "item_tool_9_0", output: "fresh output" });
});

test("mergeTurnHistory counts a result the fold keeps when no call item exists", () => {
  const merged = mergeTurnHistory(
    [
      toolModelTurn("turn-shared", {
        id: "item_tool_result_0_0",
        callId: "call-results-only",
        output: "older output",
      }),
    ],
    [
      toolModelTurn("turn-shared", {
        id: "item_tool_result_2_0",
        callId: "call-results-only",
        output: "fresh result",
        status: "completed",
      }),
    ],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.items).toHaveLength(2);
});

test("mergeTurnHistory keeps older fallback fields and fragments while fresh fields win", () => {
  const older: TurnModel[] = [
    {
      id: "turn-old",
      status: "completed",
      usage: { inputTokens: 500, outputTokens: 20 },
      items: [
        {
          id: "old-only",
          transcriptKey: "old-only",
          turnId: "turn-old",
          type: "agentMessage",
          text: "older-only item",
          position: { entry: 1, item: 0 },
          status: "completed",
        },
        {
          id: "old-shared",
          transcriptKey: "shared-item",
          turnId: "turn-old",
          type: "agentMessage",
          text: "older text",
          position: { entry: 2, item: 0 },
          status: "completed",
        },
      ],
    },
  ];
  const newer: TurnModel[] = [
    {
      id: "turn-fresh",
      status: "completed",
      items: [
        {
          id: "fresh-shared",
          transcriptKey: "shared-item",
          turnId: "turn-fresh",
          type: "agentMessage",
          text: "fresh text",
          position: { entry: 2, item: 0 },
          status: "completed",
        },
        {
          id: "fresh-only",
          transcriptKey: "fresh-only",
          turnId: "turn-fresh",
          type: "agentMessage",
          text: "fresh-only item",
          position: { entry: 3, item: 0 },
          status: "completed",
        },
      ],
    },
  ];

  const merged = mergeTurnHistory(older, newer);
  expect(merged.olderCoverage).toBe(true);
  expect(merged.transcriptOverlap).toBe(true);
  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.id).toBe("turn-fresh");
  expect(merged.turns[0]?.usage).toEqual({
    inputTokens: 500,
    outputTokens: 20,
  });
  expect(merged.turns[0]?.items.map((item) => item.transcriptKey)).toEqual(["old-only", "shared-item", "fresh-only"]);
  expect(merged.turns[0]?.items.find((item) => item.transcriptKey === "shared-item")?.text).toBe("fresh text");
});

test("mergeTurnHistory returns the fresh view when older history contributes nothing", () => {
  const newer: TurnModel[] = [{ id: "turn-1", status: "completed", items: [], usage: { inputTokens: 1 } }];
  const older: TurnModel[] = [
    {
      id: "turn-1",
      status: "completed",
      items: [],
      usage: { inputTokens: 99 },
    },
  ];

  const merged = mergeTurnHistory(older, newer);
  expect(merged.turns).toBe(newer);
  expect(merged.olderCoverage).toBe(false);
  expect(merged.transcriptOverlap).toBe(false);
});

test("mergeTurnHistory does not fold duplicate fresh fragments when older history contributes nothing", () => {
  const older: TurnModel[] = [{ id: "turn-1", status: "completed", items: [] }];
  const newer: TurnModel[] = [
    { id: "turn-0", status: "completed", items: [] },
    {
      id: "turn-1",
      status: "completed",
      items: [
        {
          id: "fresh-a",
          turnId: "turn-1",
          type: "agentMessage",
          text: "a",
          status: "completed",
        },
      ],
    },
    {
      id: "turn-1",
      status: "completed",
      items: [
        {
          id: "fresh-b",
          turnId: "turn-1",
          type: "agentMessage",
          text: "b",
          status: "completed",
        },
      ],
    },
  ];

  const merged = mergeTurnHistory(older, newer);
  expect(merged.turns).toBe(newer);
  expect(merged.turns.map((turn) => turn.id)).toEqual(["turn-0", "turn-1", "turn-1"]);
  expect(merged.olderCoverage).toBe(false);
  expect(merged.transcriptOverlap).toBe(false);
});

test("mergeTurnHistory treats matching fresh fragments as one coverage window", () => {
  const older: TurnModel[] = [
    {
      id: "turn-1",
      status: "completed",
      usage: { inputTokens: 1 },
      items: [{ id: "item-a", turnId: "turn-1", type: "agentMessage", text: "a", status: "completed" }],
    },
  ];
  const newer: TurnModel[] = [
    {
      id: "turn-1",
      status: "completed",
      items: [{ id: "item-a", turnId: "turn-1", type: "agentMessage", text: "a", status: "completed" }],
    },
    {
      id: "turn-1",
      status: "completed",
      usage: { inputTokens: 1 },
      items: [{ id: "item-b", turnId: "turn-1", type: "agentMessage", text: "b", status: "completed" }],
    },
  ];

  const merged = mergeTurnHistory(older, newer);
  expect(merged.turns).toBe(newer);
  expect(merged.turns).toHaveLength(2);
  expect(merged.olderCoverage).toBe(false);
  expect(merged.transcriptOverlap).toBe(true);
});

test("mergeTurnHistory checks coverage against every transitively matching fresh fragment", () => {
  const newer: TurnModel[] = [
    {
      id: "turn-a",
      status: "completed",
      items: [{ id: "item-x", turnId: "turn-a", type: "agentMessage", text: "fresh-a", status: "completed" }],
    },
    {
      id: "turn-b",
      status: "completed",
      usage: { inputTokens: 11 },
      items: [{ id: "item-x", turnId: "turn-b", type: "agentMessage", text: "fresh-b", status: "completed" }],
    },
  ];

  const merged = mergeTurnHistory(
    [{ id: "turn-a", status: "completed", usage: { inputTokens: 11 }, items: [] }],
    newer,
  );

  expect(merged.turns).toBe(newer);
  expect(merged.olderCoverage).toBe(false);
  expect(merged.transcriptOverlap).toBe(false);
});

test("mergeTurnHistory treats collectively supplied item fields as covered", () => {
  const newer: TurnModel[] = [
    {
      id: "turn-a",
      status: "completed",
      items: [{ id: "item-x", turnId: "turn-a", type: "agentMessage", text: "fresh-a", status: "completed" }],
    },
    {
      id: "turn-b",
      status: "completed",
      items: [
        {
          id: "item-x",
          turnId: "turn-b",
          type: "agentMessage",
          text: "fresh-b",
          output: "settled output",
          status: "completed",
        },
      ],
    },
  ];

  const merged = mergeTurnHistory(
    [
      {
        id: "turn-a",
        status: "completed",
        items: [
          {
            id: "item-x",
            turnId: "turn-a",
            type: "agentMessage",
            text: "older",
            output: "settled output",
            status: "completed",
          },
        ],
      },
    ],
    newer,
  );

  expect(merged.turns).toBe(newer);
  expect(merged.olderCoverage).toBe(false);
  expect(merged.transcriptOverlap).toBe(true);
});

test.each([
  ["unmatched turn between anchors", ["A", "B", "C"], ["A", "C"], ["A", "B", "C"]],
  ["unanchored history and fresh prefix", ["A", "B", "C"], ["D", "A", "C"], ["D", "A", "B", "C"]],
  ["fresh unmatched turn wins the no-position tie", ["A", "B", "C"], ["A", "D", "C"], ["A", "D", "B", "C"]],
  ["unmatched head and tail", ["X", "A", "C", "Z"], ["A", "C"], ["X", "A", "C", "Z"]],
])("mergeTurnHistory weaves %s deterministically", (_name, olderIds, newerIds, expected) => {
  const merged = mergeTurnHistory(
    olderIds.map((id) => orderedHistoryTurn(id)),
    newerIds.map((id) => orderedHistoryTurn(id)),
  );
  expect(merged.turns.map((turn) => turn.id)).toEqual(expected);
  expect(merged.olderCoverage).toBe(true);
});

test("mergeTurnHistory uses canonical item positions to place an older run", () => {
  const merged = mergeTurnHistory(
    [orderedHistoryTurn("A", 1), orderedHistoryTurn("B", 2), orderedHistoryTurn("C", 4)],
    [orderedHistoryTurn("A", 1), orderedHistoryTurn("D", 3), orderedHistoryTurn("C", 4)],
  );

  expect(merged.turns.map((turn) => turn.id)).toEqual(["A", "B", "D", "C"]);
});

test("mergeTurnHistory keeps live-only fields and warning items out of transcript coverage", () => {
  const merged = mergeTurnHistory(
    [
      {
        id: "turn-1",
        status: "completed",
        items: [
          {
            id: "reasoning-1",
            turnId: "turn-1",
            type: "reasoning",
            text: "same",
            status: "completed",
            pendingText: ["live delta"],
            reasoningSummaries: [["same"]],
          },
          {
            id: "warning-1",
            turnId: "turn-1",
            type: "warning",
            text: "provider warning",
            status: "completed",
            warning: { source: "provider", title: "Provider", hint: "slow" },
          },
        ],
      },
    ],
    [
      {
        id: "turn-1",
        status: "completed",
        items: [{ id: "reasoning-1", turnId: "turn-1", type: "reasoning", text: "same", status: "completed" }],
      },
    ],
  );

  expect(merged.olderCoverage).toBe(false);
  expect(merged.turns[0]?.items).toHaveLength(2);
  expect(merged.turns[0]?.items[0]?.pendingText).toEqual(["live delta"]);
  expect(merged.turns[0]?.items[0]?.reasoningSummaries).toEqual([["same"]]);
  expect(merged.turns[0]?.items[1]).toMatchObject({ type: "warning", warning: { title: "Provider" } });

  const warningOnly = mergeTurnHistory(
    [
      {
        id: "turn-warning",
        status: "completed",
        items: [
          {
            id: "warning-only",
            turnId: "turn-warning",
            type: "warning",
            text: "provider warning",
            status: "completed",
            warning: { title: "Provider" },
          },
        ],
      },
    ],
    [{ id: "turn-warning", status: "completed", items: [] }],
  );
  expect(warningOnly.olderCoverage).toBe(false);
  expect(warningOnly.turns[0]?.items).toHaveLength(1);

  const unmatchedWarning = mergeTurnHistory(
    [
      {
        id: "unmatched-warning-turn",
        status: "completed",
        items: [
          {
            id: "unmatched-warning",
            turnId: "unmatched-warning-turn",
            type: "warning",
            text: "provider warning",
            status: "completed",
            warning: { title: "Provider" },
          },
        ],
      },
    ],
    [],
  );
  expect(unmatchedWarning.olderCoverage).toBe(false);
  expect(unmatchedWarning.turns[0]?.items).toHaveLength(1);
});

test("mergeTurnHistory counts canonical fields on an unmatched warning-only turn", () => {
  const merged = mergeTurnHistory(
    [
      {
        id: "unmatched-warning-with-usage",
        status: "completed",
        usage: { inputTokens: 11, outputTokens: 4 },
        completedAt: "2026-09-19T12:00:00.000Z",
        items: [
          {
            id: "warning-with-usage",
            turnId: "unmatched-warning-with-usage",
            type: "warning",
            text: "provider warning",
            status: "completed",
            warning: { title: "Provider" },
          },
        ],
      },
    ],
    [],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns[0]?.usage).toEqual({ inputTokens: 11, outputTokens: 4 });
  expect(merged.turns[0]?.completedAt).toBe("2026-09-19T12:00:00.000Z");
  expect(merged.turns[0]?.items).toHaveLength(1);
  expect(merged.turns[0]?.items[0]).toMatchObject({ type: "warning", warning: { title: "Provider" } });
});

test("mergeTurnHistory counts older usage a fresh null does not overwrite", () => {
  const item = { id: "item-1", turnId: "turn-1", type: "agentMessage", text: "shared", status: "completed" };
  const merged = mergeTurnHistory(
    [{ id: "turn-1", status: "completed", usage: { inputTokens: 7, outputTokens: 2 }, items: [item] }],
    [{ id: "turn-1", status: "completed", usage: null, items: [{ ...item }] }],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns[0]?.usage).toEqual({ inputTokens: 7, outputTokens: 2 });
});

test("mergeTurnHistory does not count an older null as persisted coverage", () => {
  const item = { id: "item-1", turnId: "turn-1", type: "agentMessage", text: "shared", status: "completed" };
  const merged = mergeTurnHistory(
    [{ id: "turn-1", status: "completed", usage: null, items: [item] }],
    [{ id: "turn-1", status: "completed", items: [{ ...item }] }],
  );

  expect(merged.olderCoverage).toBe(false);
  expect(merged.turns[0]?.usage).toBeNull();
});

test("mergeTurnHistory counts older item raw a fresh null does not overwrite", () => {
  const merged = mergeTurnHistory(
    [
      {
        id: "turn-1",
        status: "completed",
        items: [
          {
            id: "item-1",
            turnId: "turn-1",
            type: "agentMessage",
            text: "",
            raw: { roundTimings: { totalMs: 5 } },
            status: "completed",
          },
        ],
      },
    ],
    [
      {
        id: "turn-1",
        status: "completed",
        items: [{ id: "item-1", turnId: "turn-1", type: "agentMessage", text: "", raw: null, status: "completed" }],
      },
    ],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns[0]?.items[0]?.raw).toEqual({ roundTimings: { totalMs: 5 } });
});

test("mergeTurnHistory does not count a spread-overwritten transcript index as coverage", () => {
  const item = { id: "item-1", turnId: "turn-1", type: "agentMessage", text: "shared", status: "completed" };
  const merged = mergeTurnHistory(
    [{ id: "turn-1", status: "completed", items: [{ ...item, transcriptEntryIndex: 5 }] }],
    [{ id: "turn-1", status: "completed", items: [{ ...item, transcriptEntryIndex: undefined }] }],
  );

  expect(merged.olderCoverage).toBe(false);
  expect(merged.turns[0]?.items[0]?.transcriptEntryIndex).toBeUndefined();
});

test("mergeTurnHistory counts older position a fresh undefined does not overwrite", () => {
  const item = { id: "item-1", turnId: "turn-1", type: "agentMessage", text: "shared", status: "completed" };
  const merged = mergeTurnHistory(
    [{ id: "turn-1", status: "completed", items: [{ ...item, position: { entry: 2, item: 0 } }] }],
    [{ id: "turn-1", status: "completed", items: [{ ...item, position: undefined }] }],
  );

  expect(merged.olderCoverage).toBe(true);
  expect(merged.turns[0]?.items[0]?.position).toEqual({ entry: 2, item: 0 });
});

test("mergeTurnHistory does not duplicate an older turn consumed by shared fresh fragments", () => {
  const sharedItem = {
    id: "shared-item",
    turnId: "turn-a",
    type: "agentMessage",
    text: "shared",
    status: "completed",
  };
  const merged = mergeTurnHistory(
    [{ id: "turn-a", status: "completed", usage: { inputTokens: 10 }, items: [] }],
    [
      { id: "turn-a", status: "completed", items: [sharedItem] },
      { id: "turn-b", status: "completed", items: [{ ...sharedItem, turnId: "turn-b" }] },
    ],
  );

  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.id).toBe("turn-b");
  expect(merged.turns[0]?.usage).toEqual({ inputTokens: 10 });
  expect(merged.turns[0]?.items).toHaveLength(1);
});

test.each([
  ["collapsed anchor alone", ["F"], ["F", "B"]],
  ["fresh prefix", ["X", "F"], ["X", "F", "B"]],
  ["fresh suffix", ["F", "Y"], ["F", "Y", "B"]],
  ["fresh prefix and suffix", ["X", "F", "Y"], ["X", "F", "Y", "B"]],
])("mergeTurnHistory retains a run between collapsed anchors with %s", (_name, freshIds, expectedIds) => {
  const merged = mergeTurnHistory(
    [
      historyTurnWithItems("A", ["item-A"]),
      historyTurnWithItems("B", ["item-B"]),
      historyTurnWithItems("C", ["item-C"]),
    ],
    freshIds.map((id) => historyTurnWithItems(id, id === "F" ? ["item-A", "item-C"] : [])),
  );

  expect(merged.turns.map((turn) => turn.id)).toEqual(expectedIds);
  expect(merged.olderCoverage).toBe(true);
  expect(merged.transcriptOverlap).toBe(true);
  expect(merged.turns.flatMap((turn) => turn.items).filter((item) => item.id === "item-B")).toHaveLength(1);
});

test("mergeTurnHistory retains a warning-only run between collapsed anchors", () => {
  const merged = mergeTurnHistory(
    [
      historyTurnWithItems("A", ["item-A"]),
      {
        id: "B",
        status: "completed",
        items: [{ id: "warning-B", turnId: "B", type: "warning", text: "live warning", status: "completed" }],
      },
      historyTurnWithItems("C", ["item-C"]),
    ],
    [historyTurnWithItems("F", ["item-A", "item-C"])],
  );

  expect(merged.turns.map((turn) => turn.id)).toEqual(["F", "B"]);
  expect(merged.olderCoverage).toBe(false);
  expect(merged.transcriptOverlap).toBe(true);
  expect(merged.turns[1]?.items).toMatchObject([{ id: "warning-B", type: "warning" }]);
});

test("mergeTurnHistory retains runs across multiple collapsed anchor groups", () => {
  const merged = mergeTurnHistory(
    [
      historyTurnWithItems("A", ["item-A"]),
      historyTurnWithItems("B", ["item-B"]),
      historyTurnWithItems("C", ["item-C"]),
      historyTurnWithItems("D", ["item-D"]),
      historyTurnWithItems("E", ["item-E"]),
      historyTurnWithItems("F", ["item-F"]),
      historyTurnWithItems("G", ["item-G"]),
    ],
    [
      historyTurnWithItems("X", []),
      historyTurnWithItems("H", ["item-A", "item-C"]),
      historyTurnWithItems("I", ["item-F", "item-G"]),
      historyTurnWithItems("Y", []),
    ],
  );

  expect(merged.turns.map((turn) => turn.id)).toEqual(["X", "H", "B", "D", "E", "I", "Y"]);
  expect(merged.olderCoverage).toBe(true);
  expect(merged.transcriptOverlap).toBe(true);
  expect(
    merged.turns
      .flatMap((turn) => turn.items)
      .map((item) => item.id)
      .sort(),
  ).toEqual(["item-A", "item-B", "item-C", "item-D", "item-E", "item-F", "item-G"].sort());
});

test("mergeTurnHistory preserves fresh ordering when its window extends before retained turns", () => {
  const older: TurnModel[] = [
    { id: "turn-1", status: "completed", items: [], usage: { inputTokens: 1 } },
    { id: "turn-2", status: "completed", items: [], usage: { inputTokens: 2 } },
  ];
  const newer: TurnModel[] = [
    { id: "turn-0", status: "completed", items: [], usage: { inputTokens: 0 } },
    { id: "turn-1", status: "completed", items: [], usage: { inputTokens: 1 } },
    { id: "turn-2", status: "completed", items: [], usage: { inputTokens: 2 } },
  ];

  const merged = mergeTurnHistory(older, newer);
  expect(merged.turns).toBe(newer);
  expect(merged.turns.map((turn) => turn.id)).toEqual(["turn-0", "turn-1", "turn-2"]);
});

test("mergeTurnHistory preserves fresh ordering when matching older fields contribute", () => {
  const older: TurnModel[] = [
    {
      id: "turn-1",
      status: "completed",
      usage: { inputTokens: 500 },
      items: [
        {
          id: "shared-old",
          transcriptKey: "shared",
          turnId: "turn-1",
          type: "agentMessage",
          text: "old",
          position: { entry: 1, item: 0 },
          status: "completed",
        },
      ],
    },
    { id: "turn-2", status: "completed", items: [], usage: { inputTokens: 2 } },
  ];
  const newer: TurnModel[] = [
    { id: "turn-0", status: "completed", items: [], usage: { inputTokens: 0 } },
    {
      id: "turn-1",
      status: "completed",
      items: [
        {
          id: "shared-new",
          transcriptKey: "shared",
          turnId: "turn-1",
          type: "agentMessage",
          text: "new",
          position: { entry: 1, item: 0 },
          status: "completed",
        },
      ],
    },
    { id: "turn-2", status: "completed", items: [], usage: { inputTokens: 2 } },
  ];

  const merged = mergeTurnHistory(older, newer);
  expect(merged.turns.map((turn) => turn.id)).toEqual(["turn-0", "turn-1", "turn-2"]);
  expect(merged.turns[1]?.usage).toEqual({ inputTokens: 500 });
  expect(merged.olderCoverage).toBe(true);
  expect(merged.transcriptOverlap).toBe(true);
});

test("mergeTurnHistory folds matching fresh fragments once and keeps disjoint items", () => {
  const older: TurnModel[] = [
    {
      id: "turn-1",
      status: "completed",
      items: [
        {
          id: "old",
          transcriptKey: "old",
          turnId: "turn-1",
          type: "agentMessage",
          text: "old",
          status: "completed",
        },
      ],
    },
  ];
  const newer: TurnModel[] = [
    {
      id: "turn-1",
      status: "completed",
      items: [
        {
          id: "fresh-a",
          transcriptKey: "fresh-a",
          turnId: "turn-1",
          type: "agentMessage",
          text: "a",
          status: "completed",
        },
      ],
    },
    {
      id: "turn-1",
      status: "completed",
      items: [
        {
          id: "fresh-b",
          transcriptKey: "fresh-b",
          turnId: "turn-1",
          type: "agentMessage",
          text: "b",
          status: "completed",
        },
      ],
    },
  ];

  const merged = mergeTurnHistory(older, newer);
  expect(merged.turns).toHaveLength(1);
  expect(merged.turns[0]?.items.map((item) => item.transcriptKey)).toEqual(["old", "fresh-a", "fresh-b"]);
  expect(merged.olderCoverage).toBe(true);
  expect(merged.transcriptOverlap).toBe(false);
});

test("mergeTurnHistory keeps unproven disjoint turn fragments separate", () => {
  const merged = mergeTurnHistory(
    [
      {
        id: "old-fragment",
        status: "completed",
        items: [
          {
            id: "old-item",
            turnId: "old-fragment",
            type: "agentMessage",
            text: "old",
            status: "completed",
          },
        ],
      },
    ],
    [
      {
        id: "fresh-fragment",
        status: "completed",
        items: [
          {
            id: "fresh-item",
            turnId: "fresh-fragment",
            type: "agentMessage",
            text: "fresh",
            status: "completed",
          },
        ],
      },
    ],
  );

  expect(merged.turns.map((turn) => turn.id)).toEqual(["old-fragment", "fresh-fragment"]);
  expect(merged.olderCoverage).toBe(true);
  expect(merged.transcriptOverlap).toBe(false);
});

test("mergeTurnHistory does not treat retained observation metadata as transcript coverage", () => {
  const older: TurnModel[] = [
    {
      id: "turn-1",
      status: "completed",
      items: [
        {
          id: "item-1",
          turnId: "turn-1",
          type: "reasoning",
          text: "same",
          status: "completed",
          observedStartedAt: "2026-09-18T00:00:01.000Z",
        },
      ],
    },
  ];
  const newer: TurnModel[] = [
    {
      id: "turn-1",
      status: "completed",
      items: [
        {
          id: "item-1",
          turnId: "turn-1",
          type: "reasoning",
          text: "same",
          status: "completed",
        },
      ],
    },
  ];

  const merged = mergeTurnHistory(older, newer);
  expect(merged.olderCoverage).toBe(false);
  expect(merged.transcriptOverlap).toBe(true);
  expect(merged.turns[0]?.items[0]?.observedStartedAt).toBe("2026-09-18T00:00:01.000Z");
});

// A page that omits files says nothing about them; the held attachment
// metadata stays on the merged row.
test("mergeTurnHistory preserves files a newer page omits", () => {
  const files = [{ name: "a.csv", mediaType: "text/csv", size: 3, marker: 1 }];
  const older: TurnModel[] = [
    {
      id: "turn_1",
      status: "completed",
      items: [{ id: "item_1", turnId: "turn_1", type: "user", text: "see [file 1]", files }],
    },
  ];
  const newer: TurnModel[] = [
    {
      id: "turn_1",
      status: "completed",
      items: [{ id: "item_1", turnId: "turn_1", type: "user", text: "see [file 1]" }],
    },
  ];

  expect(mergeTurnHistory(older, newer).turns[0]?.items[0]?.files).toEqual(files);
});
