import { describe, expect, test } from "vitest";
import type { ItemModel, ThreadModel, TurnModel } from "./model";
import { makeTranscriptDisplayConfig, presetContent, type TranscriptDisplayConfigV1 } from "./transcriptDisplayConfig";
import { entryDisplayKey, projectThread } from "./transcriptProjector";
import {
  WarningCodeContextBudget,
  WarningCodeDelegateAttentionRestore,
  WarningCodeMCPReconnected,
  WarningCodePluginCompatibility,
} from "./warnings";

const BASE_THREAD = {
  ref: "ref:test",
  threadId: "thread:test",
  name: "fixture",
  status: { type: "idle" },
  modelProvider: "test",
  model: "test-model",
  askPending: false,
  pendingEscalations: [],
  activeTurnId: undefined,
  queue: null,
  tasks: null,
  jobsUpdatedAt: null,
  jobsTreeRevision: null,
  lastFrameAt: 0,
  capabilities: {},
  goal: null,
  contextUsed: 0,
  contextWindow: 100,
  contextPressure: 0,
  contextAssumed: false,
  usage: null,
  workMillis: 0,
} as unknown as Omit<ThreadModel, "turns">;

function item(id: string, type: string, overrides: Partial<ItemModel> = {}): ItemModel {
  return { id, turnId: "turn-1", type, text: "", status: "completed", ...overrides };
}

function turn(items: ItemModel[], overrides: Partial<TurnModel> = {}): TurnModel {
  return { id: "turn-1", status: "completed", items, ...overrides };
}

function threadWith(...items: ItemModel[]): ThreadModel {
  return { ...BASE_THREAD, turns: [turn(items)] } as unknown as ThreadModel;
}

function preset(level: "chat" | "intent" | "tools" | "activity" | "full", advanced = {}) {
  return makeTranscriptDisplayConfig({ kind: "preset", level }, advanced);
}

function custom(content: {
  toolIntent: boolean;
  toolCalls: boolean;
  reasoning: boolean;
  expandByDefault: boolean;
  thinkingOpenByDefault?: boolean;
}) {
  return makeTranscriptDisplayConfig({
    kind: "custom",
    ...content,
    // The field is irrelevant to entry visibility; the migration-faithful
    // default mirrors expandByDefault for call sites that do not state it.
    thinkingOpenByDefault: content.thinkingOpenByDefault ?? content.expandByDefault,
  });
}

function entriesFor(model: ThreadModel, config: TranscriptDisplayConfigV1) {
  return projectThread(model, config).turns[0]?.entries ?? [];
}

describe("transcript projector", () => {
  test("Chat projects ordinary commands as intent proxies (catches toolIntent=false)", () => {
    const model = threadWith(item("tool-1", "commandExecution", { description: "Inspect the tree" }));

    expect(entriesFor(model, preset("chat"))).toEqual([
      expect.objectContaining({
        kind: "intent",
        id: "intent:tool-1",
        sourceItemId: "tool-1",
        rationale: "Inspect the tree",
        failed: false,
      }),
    ]);
  });

  test("intent-only vectors keep failed and active ordinary calls as proxies (catches critical escalation)", () => {
    const model = threadWith(
      item("failed-tool", "commandExecution", {
        toolName: "shell",
        description: "Run checks",
        error: "denied",
      }),
      item("active-tool", "commandExecution", {
        toolName: "shell",
        description: "Keep checking",
        status: "inProgress",
      }),
      item("blank-tool", "commandExecution", {
        toolName: "shell",
        description: "   ",
        status: "failed",
      }),
    );
    const intentOnly = custom({ toolIntent: true, toolCalls: false, reasoning: false, expandByDefault: false });

    expect(entriesFor(model, intentOnly)).toEqual([
      expect.objectContaining({ kind: "intent", id: "intent:failed-tool", rationale: "Run checks", failed: true }),
      expect.objectContaining({ kind: "intent", id: "intent:active-tool", rationale: "Keep checking", failed: false }),
      expect.objectContaining({
        kind: "intent",
        id: "intent:blank-tool",
        rationale: "Action summary unavailable",
        failed: true,
      }),
    ]);
  });

  test("Tools and above keep ordinary failed and active calls as full items", () => {
    const model = threadWith(
      item("failed-tool", "commandExecution", { description: "Run checks", status: "failed" }),
      item("active-tool", "commandExecution", { description: "Keep checking", status: "inProgress" }),
    );

    for (const level of ["tools", "activity", "full"] as const) {
      expect(entriesFor(model, preset(level))).toEqual([
        expect.objectContaining({ kind: "item", id: "failed-tool" }),
        expect.objectContaining({ kind: "item", id: "active-tool" }),
      ]);
    }
  });

  test("uses an intent proxy until the real tool row supersedes it", () => {
    const model = threadWith(item("tool-1", "commandExecution", { description: "Inspect the tree" }));

    expect(entriesFor(model, preset("chat"))).toEqual([
      expect.objectContaining({
        kind: "intent",
        id: "intent:tool-1",
        sourceItemId: "tool-1",
        rationale: "Inspect the tree",
        failed: false,
      }),
    ]);
    expect(entriesFor(model, preset("intent"))).toEqual([
      expect.objectContaining({ kind: "intent", id: "intent:tool-1", rationale: "Inspect the tree" }),
    ]);
    expect(entriesFor(model, preset("tools"))).toEqual([expect.objectContaining({ kind: "item", id: "tool-1" })]);
  });

  test.each([
    ["chat", ["user", "intent:tool", "agent"]],
    ["intent", ["user", "intent:tool", "think", "agent"]],
    ["tools", ["user", "tool", "think", "agent"]],
    ["activity", ["user", "tool", "think", "agent"]],
    ["full", ["user", "tool", "think", "agent"]],
  ] as const)("projects the cumulative %s content vector", (level, expectedIds) => {
    const model = threadWith(
      item("user", "userMessage"),
      item("tool", "commandExecution", { description: "Inspect" }),
      item("think", "reasoning"),
      item("agent", "agentMessage"),
    );
    expect(entriesFor(model, preset(level)).map((entry) => entry.id)).toEqual(expectedIds);
  });

  test("preserves conversation, all current transcript item types, and unknown items in source order", () => {
    const model = threadWith(
      item("user", "userMessage", { text: "Question" }),
      item("agent", "agentMessage", { text: "Answer" }),
      item("tool", "commandExecution", { description: "Read a file", toolName: "read_file" }),
      item("think", "reasoning", { text: "Reasoning" }),
      item("system", "systemMessage", { eventKind: "unknown_event" }),
      item("steer", "steering", { text: "Steer" }),
      item("warning", "warning", { text: "Warning" }),
      item("future", "futureItem", { text: "Future" }),
    );

    const entries = entriesFor(model, preset("full"));
    expect(entries.map((entry) => entry.id)).toEqual([
      "user",
      "agent",
      "tool",
      "think",
      "system",
      "steer",
      "warning",
      "future",
    ]);
    expect(entries[0]).toMatchObject({ kind: "item", isMessage: true });
    expect(entries[1]).toMatchObject({ kind: "item", isMessage: true });
    expect(entries[2]).toMatchObject({ kind: "item", isMessage: false });
    expect(entries[3]).toMatchObject({ kind: "item", isMessage: false });
    expect(entries[4]).toMatchObject({ kind: "item", isMessage: false });
    expect(entries[5]).toMatchObject({ kind: "critical", sourceItemId: "steer" });
    expect(entries[6]).toMatchObject({ kind: "critical", sourceItemId: "warning" });
    expect(entries[7]).toMatchObject({ kind: "item", isMessage: false });
  });

  test("a warning item's non-string title does not crash the projector", () => {
    // reducer.ts's own "warning" fold now coerces params.title/hint to
    // string-or-undefined (foldWarningParams), so a reducer-produced
    // ItemModel can never carry a non-string title. This guard is defense-
    // in-depth for an ItemModel built directly (a hand-built fixture, a
    // migrated legacy record) rather than through that fold.
    const model = threadWith(item("warning", "warning", { text: "", warning: { title: 42 as unknown as string } }));

    const entries = entriesFor(model, preset("full"));
    expect(entries).toMatchObject([{ kind: "critical", sourceItemId: "warning" }]);
  });

  test.each(["chat", "intent", "tools", "activity", "full"] as const)(
    "keeps interactions and non-tool failures critical at the %s level",
    (level) => {
      const model = threadWith(
        item("ask", "commandExecution", { toolName: "ask_user", description: "Ask for a choice" }),
        item("failed-tool", "commandExecution", { toolName: "shell", description: "Run checks", error: "denied" }),
        item("active-tool", "commandExecution", {
          toolName: "shell",
          description: "Run checks",
          status: "inProgress",
        }),
        item("hook-failure", "systemMessage", {
          eventKind: "hook_completed",
          description: "Hook",
          exitCode: 7,
        }),
        item("warning", "warning", { text: "Warning" }),
        item("steer", "steering", { text: "Steer" }),
        item("turn-error", "systemMessage", { eventKind: "error", text: "Failure" }),
      );
      const entries = entriesFor(model, preset(level));
      const compact = level === "chat" || level === "intent";
      const steer = level === "chat" ? [] : ["steer"];
      expect(entries.map((entry) => entry.id)).toEqual([
        "ask",
        compact ? "intent:failed-tool" : "failed-tool",
        compact ? "intent:active-tool" : "active-tool",
        "hook-failure",
        "warning",
        ...steer,
        "turn-error",
      ]);
      expect(entries.find((entry) => entry.id === "ask")?.kind).toBe("critical");
      const failedId = compact ? "intent:failed-tool" : "failed-tool";
      const activeId = compact ? "intent:active-tool" : "active-tool";
      expect(entries.find((entry) => entry.id === failedId)?.kind).toBe(compact ? "intent" : "item");
      expect(entries.find((entry) => entry.id === activeId)?.kind).toBe(compact ? "intent" : "item");
      expect(entries.find((entry) => entry.id === "hook-failure")?.kind).toBe("critical");
      const criticalIds = ["warning", ...steer, "turn-error"];
      for (const id of criticalIds) {
        expect(entries.find((entry) => entry.id === id)?.kind).toBe("critical");
      }
    },
  );

  test("the chat preset hides daemon steering; intent, tools, activity, full and custom keep it", () => {
    const model = threadWith(item("steer", "steering", { text: "Context a hook added", source: "" }));

    expect(entriesFor(model, preset("chat"))).toEqual([]);
    for (const level of ["intent", "tools", "activity", "full"] as const) {
      expect(entriesFor(model, preset(level)).map((entry) => [entry.id, entry.kind])).toEqual([["steer", "critical"]]);
    }
    const chatShapedCustom = custom({ toolIntent: true, toolCalls: false, reasoning: false, expandByDefault: false });
    expect(entriesFor(model, chatShapedCustom).map((entry) => [entry.id, entry.kind])).toEqual([["steer", "critical"]]);
  });

  test("a steer the human wrote shows at chat: it is the human's own words", () => {
    const model = threadWith(
      item("steer-user", "steering", { text: "Work in a new worktree.", source: "user" }),
      item("note", "steering", {
        text: "human updated their whiteboard: Ship Friday",
        source: "user",
        steeringKind: "human-note",
      }),
    );

    expect(entriesFor(model, preset("chat")).map((entry) => entry.id)).toEqual(["steer-user", "note"]);
    expect(entriesFor(model, preset("chat")).every((entry) => entry.kind === "critical")).toBe(true);
  });

  test("a steer from the parent agent shows at chat: it is a colleague's message, not daemon plumbing", () => {
    const model = threadWith(item("steer-parent", "steering", { text: "Use the drain_log table.", source: "parent" }));

    expect(entriesFor(model, preset("chat")).map((entry) => [entry.id, entry.kind])).toEqual([
      ["steer-parent", "critical"],
    ]);
  });

  test("a message from another session shows at chat", () => {
    const model = threadWith(
      item("steer-peer", "steering", { text: "Touching it?", source: "peer", steeringKind: "session-message" }),
    );

    expect(entriesFor(model, preset("chat")).map((entry) => entry.id)).toEqual(["steer-peer"]);
  });

  test("the terminal fallback does not resurrect a daemon steer chat hid when the error end cap renders", () => {
    const failedTurn = turn([item("daemon-steer", "steering", { text: "steer", source: "" })], {
      status: "failed",
      error: { message: "structured turn failure" },
    });
    const model = { ...threadWith(), turns: [failedTurn] } as ThreadModel;

    expect(projectThread(model, preset("chat")).turns[0]?.entries).toEqual([]);
    expect(entriesFor(model, preset("intent")).map((entry) => entry.id)).toEqual(["daemon-steer"]);
  });

  test("a turn interrupted on a daemon steer renders empty at chat, as the phone renders it", () => {
    const interruptedTurn = turn([item("daemon-steer", "steering", { text: "steer", source: "" })], {
      status: "interrupted",
    });
    const model = { ...threadWith(), turns: [interruptedTurn] } as ThreadModel;

    expect(entriesFor(model, preset("chat"))).toEqual([]);
    expect(entriesFor(model, preset("intent")).map((entry) => [entry.id, entry.kind])).toEqual([
      ["daemon-steer", "critical"],
    ]);
  });

  test("keeps a blank-intent tool call visible without dropping the action", () => {
    const model = threadWith(item("blank-tool", "commandExecution", { toolName: "shell", description: "   " }));

    expect(entriesFor(model, preset("intent"))).toEqual([
      expect.objectContaining({
        kind: "intent",
        id: "intent:blank-tool",
        sourceItemId: "blank-tool",
        rationale: "Action summary unavailable",
      }),
    ]);
    expect(entriesFor(model, preset("chat"))).toEqual([
      expect.objectContaining({
        kind: "intent",
        id: "intent:blank-tool",
        rationale: "Action summary unavailable",
      }),
    ]);
    // At tool-call levels the row is now an ordinary item; its renderer derives
    // the summary from the call's own arguments instead of the neutral text.
    for (const level of ["tools", "activity", "full"] as const) {
      expect(entriesFor(model, preset(level))).toEqual([expect.objectContaining({ kind: "item", id: "blank-tool" })]);
    }
  });

  type NoticeFactory = () => ItemModel;

  const informationalNotice: NoticeFactory = () =>
    item("budget", "warning", {
      text: "Output allocation reduced for inst/model: requested=100 admitted=50",
      warning: { title: "Context budget", code: WarningCodeContextBudget },
    });

  const repairNotice: NoticeFactory = () =>
    item("repair", "systemMessage", {
      eventKind: "tool_repair",
      text: 'Fixed the communicate call: filled the required "message" key.',
    });

  const pluginCompatibilityNotice =
    (type: string): NoticeFactory =>
    () => {
      const warning = { code: WarningCodePluginCompatibility };
      return item("compatibility", type, {
        eventKind: "warning",
        text: "allowed-tools is preserved as metadata but does not grant or restrict tools",
        warning,
        raw: { warning },
      });
    };

  const noticeGroups: {
    label: string;
    notice: NoticeFactory;
    hiddenRows: { name: string; notice: NoticeFactory }[];
  }[] = [
    {
      label: "informational warnings",
      notice: informationalNotice,
      hiddenRows: [
        { name: "the context-budget warning item", notice: informationalNotice },
        { name: "a plugin compatibility advisory through warning", notice: pluginCompatibilityNotice("warning") },
        {
          name: "a plugin compatibility advisory through systemMessage",
          notice: pluginCompatibilityNotice("systemMessage"),
        },
        {
          name: "a delegate-attention restore notice",
          notice: () =>
            item("restore", "systemMessage", {
              eventKind: "warning",
              description: "Evener error",
              text: "restore delegate attention: delegate runtime is busy",
              raw: {
                warning: {
                  source: "evener",
                  title: "Evener error",
                  code: WarningCodeDelegateAttentionRestore,
                },
              },
            }),
        },
        {
          name: "a coded warning notice",
          notice: () =>
            item("budget-notice", "systemMessage", {
              eventKind: "warning",
              description: "Context budget",
              text: "Output allocation reduced for inst/model: requested=100 admitted=50",
              raw: {
                warning: {
                  source: "evener",
                  title: "Context budget",
                  hint: "No action needed.",
                  code: WarningCodeContextBudget,
                },
              },
            }),
        },
      ],
    },
    {
      label: "tool-repair notices",
      notice: repairNotice,
      hiddenRows: [{ name: "the tool-repair notice", notice: repairNotice }],
    },
  ];

  describe.each(noticeGroups)("$label", ({ notice, hiddenRows }) => {
    test.each(hiddenRows)("$name is hidden at every level but full, critical at full", ({ notice: makeNotice }) => {
      const created = makeNotice();
      const model = threadWith(created);
      for (const level of ["chat", "intent", "tools", "activity"] as const) {
        expect(entriesFor(model, preset(level))).toEqual([]);
      }
      expect(entriesFor(model, preset("full"))).toEqual([
        expect.objectContaining({ kind: "critical", id: created.id }),
      ]);
    });

    test("a hidden notice leaves no visible item or anchor behind", () => {
      const model = threadWith(notice());
      const projection = projectThread(model, preset("tools"));
      expect(projection.turns[0]?.visibleItems).toEqual([]);
      expect(projection.anchors).toEqual([]);
    });

    test("a custom vector shows the notice only when it is the full vector", () => {
      const model = threadWith(notice());
      expect(
        entriesFor(model, custom({ toolIntent: false, toolCalls: false, reasoning: true, expandByDefault: false })),
      ).toEqual([]);
      expect(
        entriesFor(model, custom({ toolIntent: true, toolCalls: true, reasoning: true, expandByDefault: false })),
      ).toEqual([]);
      expect(
        entriesFor(model, custom({ toolIntent: true, toolCalls: true, reasoning: true, expandByDefault: true })),
      ).toEqual([expect.objectContaining({ kind: "critical", id: notice().id })]);
    });

    test("the terminal fallback does not resurrect the notice where an end cap will render", () => {
      const failedTurn = {
        ...BASE_THREAD,
        turns: [
          {
            id: "turn-1",
            status: "failed",
            error: { message: "the model call failed" },
            items: [notice()],
          },
        ],
      } as unknown as ThreadModel;
      expect(entriesFor(failedTurn, preset("activity"))).toEqual([]);
      expect(entriesFor(failedTurn, preset("full"))).toEqual([
        expect.objectContaining({ kind: "critical", id: notice().id }),
      ]);

      const interruptedTurn = {
        ...BASE_THREAD,
        turns: [{ id: "turn-1", status: "interrupted", items: [notice()] }],
      } as unknown as ThreadModel;
      expect(entriesFor(interruptedTurn, preset("tools"))).toEqual([
        expect.objectContaining({ kind: "critical", id: notice().id }),
      ]);
    });
  });

  test("the terminal fallback keeps a malformed-error turn's hidden informational warning visible", () => {
    for (const malformedError of ["boom", {}, { message: 7 }]) {
      const malformedTurn = {
        ...BASE_THREAD,
        turns: [
          {
            id: "turn-1",
            status: "failed",
            error: malformedError,
            items: [informationalNotice()],
          },
        ],
      } as unknown as ThreadModel;
      expect(entriesFor(malformedTurn, preset("tools"))).toEqual([
        expect.objectContaining({ kind: "critical", id: "budget" }),
      ]);
    }
  });

  test("the terminal fallback keeps an uncoded actionable warning on a failed turn", () => {
    const failedActionableTurn = {
      ...BASE_THREAD,
      turns: [
        {
          id: "turn-1",
          status: "failed",
          items: [item("actionable", "warning", { text: "provider degraded" })],
        },
      ],
    } as unknown as ThreadModel;
    for (const level of ["chat", "intent", "tools", "activity", "full"] as const) {
      expect(entriesFor(failedActionableTurn, preset(level))).toEqual([
        expect.objectContaining({ kind: "critical", id: "actionable" }),
      ]);
    }
  });

  test("an uncoded warning notice stays critical at every level", () => {
    const uncoded = threadWith(
      item("careful", "systemMessage", {
        eventKind: "warning",
        description: "Context budget",
        text: "Output allocation reduced for inst/model: requested=100 admitted=50",
        raw: {
          warning: {
            source: "evener",
            title: "Context budget",
            hint: "No action needed.",
          },
        },
      }),
    );
    for (const level of ["chat", "intent", "tools", "activity", "full"] as const) {
      expect(entriesFor(uncoded, preset(level))).toEqual([
        expect.objectContaining({ kind: "critical", id: "careful" }),
      ]);
    }
  });

  describe("informational warnings", () => {
    test.each(["warning", "systemMessage"])(
      "plugin compatibility advisory through %s is hidden at every level but full",
      (type) => {
        const warning = { code: WarningCodePluginCompatibility };
        const model = threadWith(
          item("compatibility", type, {
            eventKind: "warning",
            text: "allowed-tools is preserved as metadata but does not grant or restrict tools",
            warning,
            raw: { warning },
          }),
        );
        for (const level of ["chat", "intent", "tools", "activity"] as const) {
          expect(entriesFor(model, preset(level))).toEqual([]);
        }
        expect(entriesFor(model, preset("full"))).toEqual([
          expect.objectContaining({ kind: "critical", id: "compatibility" }),
        ]);
      },
    );

    test.each(["warning", "systemMessage"])(
      "MCP recovery through %s hides without hiding a failed retry or sign-in",
      (type) => {
        const warning = { code: WarningCodeMCPReconnected };
        const model = threadWith(
          item("recovery", type, { eventKind: "warning", text: "connection-1", warning, raw: { warning } }),
          item("retry", "commandExecution", {
            status: "failed",
            toolName: "server__probe",
            description: "probe-1",
            text: "failure-1",
          }),
          item("signin", "warning", { warning: { source: "mcp" }, text: "signin-1" }),
          item("interruption", "systemMessage", { eventKind: "error", text: "interruption-1", raw: { warning } }),
        );
        for (const level of ["chat", "intent", "tools", "activity", "full"] as const) {
          const entries = entriesFor(model, preset(level));
          expect(entries.some((entry) => entry.id === "recovery")).toBe(level === "full");
          expect(entries.find((entry) => entry.id === "retry" || entry.id === "intent:retry")).toMatchObject(
            level === "chat" || level === "intent"
              ? { kind: "intent", failed: true }
              : { kind: "item", item: { status: "failed" } },
          );
          expect(entries.find((entry) => entry.id === "signin")?.kind).toBe("critical");
          expect(entries.find((entry) => entry.id === "interruption")?.kind).toBe("critical");
        }
      },
    );

    const informational = () =>
      item("budget", "warning", {
        text: "Output allocation reduced for inst/model: requested=100 admitted=50",
        warning: { title: "Context budget", code: WarningCodeContextBudget },
      });

    test("hidden at every level but full, critical at full", () => {
      const model = threadWith(informational());
      for (const level of ["chat", "intent", "tools", "activity"] as const) {
        expect(entriesFor(model, preset(level))).toEqual([]);
      }
      expect(entriesFor(model, preset("full"))).toEqual([expect.objectContaining({ kind: "critical", id: "budget" })]);
    });

    // The daemon's warnings reach a client as overlay notices: a
    // systemMessage whose eventKind is "warning", its code on
    // raw.warning.code (internal/appoverlay/notices.go warningAnnouncement).
    // A coded one is the same informational notice as a warning item.
    // The daemon retries a failed delegate-attention restore on its own and
    // warns once per failure: detail for Full, never a Chat-level alarm.
    test("a delegate-attention restore notice is hidden at every level but full", () => {
      const model = threadWith(
        item("restore", "systemMessage", {
          eventKind: "warning",
          description: "Evener error",
          text: "restore delegate attention: delegate runtime is busy",
          raw: { warning: { source: "evener", title: "Evener error", code: WarningCodeDelegateAttentionRestore } },
        }),
      );
      for (const level of ["chat", "intent", "tools", "activity"] as const) {
        expect(entriesFor(model, preset(level))).toEqual([]);
      }
      expect(entriesFor(model, preset("full"))).toEqual([expect.objectContaining({ kind: "critical", id: "restore" })]);
    });

    test("a coded warning notice is hidden at every level but full, and an uncoded one shows at every level", () => {
      const notice = (id: string, code?: string) =>
        item(id, "systemMessage", {
          eventKind: "warning",
          description: "Context budget",
          text: "Output allocation reduced for inst/model: requested=100 admitted=50",
          raw: {
            warning: {
              source: "evener",
              title: "Context budget",
              hint: "No action needed.",
              ...(code ? { code } : {}),
            },
          },
        });
      const coded = threadWith(notice("budget-notice", WarningCodeContextBudget));
      for (const level of ["chat", "intent", "tools", "activity"] as const) {
        expect(entriesFor(coded, preset(level))).toEqual([]);
      }
      expect(entriesFor(coded, preset("full"))).toEqual([
        expect.objectContaining({ kind: "critical", id: "budget-notice" }),
      ]);
      const uncoded = threadWith(notice("careful"));
      for (const level of ["chat", "intent", "tools", "activity", "full"] as const) {
        expect(entriesFor(uncoded, preset(level))).toEqual([
          expect.objectContaining({ kind: "critical", id: "careful" }),
        ]);
      }
    });

    test("a hidden informational warning leaves no visible item or anchor behind", () => {
      const model = threadWith(informational());
      const projection = projectThread(model, preset("tools"));
      expect(projection.turns[0]?.visibleItems).toEqual([]);
      expect(projection.anchors).toEqual([]);
    });

    test("a custom vector shows informational warnings only when it is the full vector", () => {
      const model = threadWith(informational());
      expect(
        entriesFor(model, custom({ toolIntent: false, toolCalls: false, reasoning: true, expandByDefault: false })),
      ).toEqual([]);
      expect(
        entriesFor(model, custom({ toolIntent: true, toolCalls: true, reasoning: true, expandByDefault: false })),
      ).toEqual([]);
      expect(
        entriesFor(model, custom({ toolIntent: true, toolCalls: true, reasoning: true, expandByDefault: true })),
      ).toEqual([expect.objectContaining({ kind: "critical", id: "budget" })]);
    });

    test("an uncoded warning stays critical at every level", () => {
      const model = threadWith(item("actionable", "warning", { text: "provider degraded" }));
      for (const level of ["chat", "intent", "tools", "activity", "full"] as const) {
        expect(entriesFor(model, preset(level))).toEqual([
          expect.objectContaining({ kind: "critical", id: "actionable" }),
        ]);
      }
    });

    test("the terminal fallback does not resurrect a hidden informational warning where an end cap will render", () => {
      // A terminal turn renders no empty (terminalFallbackEntry promotes its
      // last item), but that fallback must consult the same visibility rule
      // decisionFor applied — EXCEPT where no failure end cap will render:
      // an interrupted turn carries no error object (TurnBlock renders
      // TurnFailureEndCap only from asTurnError(sourceTurn.error)), so
      // suppressing its fallback would show an empty block where the
      // pre-change notice showed something. Suppression holds only for a
      // failed turn that carries the error the end cap renders.
      const failedBudgetTurn = {
        ...BASE_THREAD,
        turns: [
          {
            id: "turn-1",
            status: "failed",
            error: { message: "the model call failed" },
            items: [
              item("budget", "warning", {
                text: "Output allocation reduced for inst/model: requested=100 admitted=50",
                warning: { title: "Context budget", code: WarningCodeContextBudget },
              }),
            ],
          },
        ],
      } as unknown as ThreadModel;
      expect(entriesFor(failedBudgetTurn, preset("activity"))).toEqual([]);
      expect(entriesFor(failedBudgetTurn, preset("full"))).toEqual([
        expect.objectContaining({ kind: "critical", id: "budget" }),
      ]);

      // An errorless terminal turn (the interrupted shape: no error object)
      // keeps the never-empty guarantee even when its only item is the
      // hidden notice — there is no end cap to represent it.
      const interruptedBudgetTurn = {
        ...BASE_THREAD,
        turns: [
          {
            id: "turn-1",
            status: "interrupted",
            items: [
              item("budget", "warning", {
                text: "Output allocation reduced for inst/model: requested=100 admitted=50",
                warning: { title: "Context budget", code: WarningCodeContextBudget },
              }),
            ],
          },
        ],
      } as unknown as ThreadModel;
      expect(entriesFor(interruptedBudgetTurn, preset("tools"))).toEqual([
        expect.objectContaining({ kind: "critical", id: "budget" }),
      ]);

      // The suppression trades on the end cap, and the renderer gates the
      // end cap on the error being a real TurnError (a { message: string }
      // object - asTurnError). A malformed error (a scalar, an object with
      // no string message) renders no end cap, so its fallback must also
      // keep the never-empty guarantee.
      for (const malformedError of ["boom", {}, { message: 7 }]) {
        const malformedTurn = {
          ...BASE_THREAD,
          turns: [
            {
              id: "turn-1",
              status: "failed",
              error: malformedError,
              items: [
                item("budget", "warning", {
                  text: "Output allocation reduced for inst/model: requested=100 admitted=50",
                  warning: { title: "Context budget", code: WarningCodeContextBudget },
                }),
              ],
            },
          ],
        } as unknown as ThreadModel;
        expect(entriesFor(malformedTurn, preset("tools"))).toEqual([
          expect.objectContaining({ kind: "critical", id: "budget" }),
        ]);
      }

      // An uncoded actionable warning keeps the fallback: a failed turn
      // whose only item is a real warning must never render empty.
      const failedActionableTurn = {
        ...BASE_THREAD,
        turns: [
          { id: "turn-1", status: "failed", items: [item("actionable", "warning", { text: "provider degraded" })] },
        ],
      } as unknown as ThreadModel;
      for (const level of ["chat", "intent", "tools", "activity", "full"] as const) {
        expect(entriesFor(failedActionableTurn, preset(level))).toEqual([
          expect.objectContaining({ kind: "critical", id: "actionable" }),
        ]);
      }
    });
  });

  // A human's Allow or Deny is a decision they made, like a question's
  // answer, so its history row shows at every level, system events off.
  test("an approval decision shows at every level", () => {
    const model = threadWith(
      item("approval", "systemMessage", {
        eventKind: "approval_decision",
        text: "Allowed write_file to access /tmp/a",
        raw: { approvalDecision: { approved: true, tool: "write_file", kind: "file_tool", deniedPath: "/tmp/a" } },
      }),
    );
    const quietest = custom({ toolIntent: false, toolCalls: false, reasoning: false, expandByDefault: false });
    const configs = [
      ...(["chat", "intent", "tools", "activity", "full"] as const).map((level) =>
        preset(level, { systemEvents: false }),
      ),
      quietest,
    ];
    for (const config of configs) {
      expect(entriesFor(model, config)).toEqual([expect.objectContaining({ kind: "item", id: "approval" })]);
    }
  });

  describe("tool-repair notices", () => {
    const repair = () =>
      item("repair", "systemMessage", {
        eventKind: "tool_repair",
        text: 'Fixed the communicate call: filled the required "message" key.',
      });

    test("hidden at every level but full, critical at full", () => {
      const model = threadWith(repair());
      for (const level of ["chat", "intent", "tools", "activity"] as const) {
        expect(entriesFor(model, preset(level))).toEqual([]);
      }
      expect(entriesFor(model, preset("full"))).toEqual([expect.objectContaining({ kind: "critical", id: "repair" })]);
    });

    test("a hidden repair leaves no visible item or anchor behind", () => {
      const model = threadWith(repair());
      const projection = projectThread(model, preset("tools"));
      expect(projection.turns[0]?.visibleItems).toEqual([]);
      expect(projection.anchors).toEqual([]);
    });

    test("a custom vector shows repair notices only when it is the full vector", () => {
      const model = threadWith(repair());
      expect(
        entriesFor(model, custom({ toolIntent: false, toolCalls: false, reasoning: true, expandByDefault: false })),
      ).toEqual([]);
      expect(
        entriesFor(model, custom({ toolIntent: true, toolCalls: true, reasoning: true, expandByDefault: false })),
      ).toEqual([]);
      expect(
        entriesFor(model, custom({ toolIntent: true, toolCalls: true, reasoning: true, expandByDefault: true })),
      ).toEqual([expect.objectContaining({ kind: "critical", id: "repair" })]);
    });

    test("an error systemMessage stays critical at every level", () => {
      const model = threadWith(item("boom", "systemMessage", { eventKind: "error", text: "provider went away" }));
      for (const level of ["chat", "intent", "tools", "activity", "full"] as const) {
        expect(entriesFor(model, preset(level))).toEqual([expect.objectContaining({ kind: "critical", id: "boom" })]);
      }
    });

    // The critical summary reads the item's description by the one stated-intent
    // rule every intent reader shares (statedIntentOf): trimmed, and blank means
    // absent - so a whitespace-only description yields to the item's own text
    // rather than masking it.
    test("a critical summary treats a blank description as absent and a stated one as the summary", () => {
      const blank = threadWith(
        item("quiet-error", "systemMessage", { eventKind: "error", description: "   ", text: "provider went away" }),
      );
      expect(entriesFor(blank, preset("full"))).toEqual([
        expect.objectContaining({ kind: "critical", id: "quiet-error", summary: "provider went away" }),
      ]);

      const stated = threadWith(
        item("stated-error", "systemMessage", {
          eventKind: "error",
          description: "  Balance the ledger  ",
          text: "provider went away",
        }),
      );
      expect(entriesFor(stated, preset("full"))).toEqual([
        expect.objectContaining({ kind: "critical", id: "stated-error", summary: "Balance the ledger" }),
      ]);
    });

    test("the terminal fallback does not resurrect a hidden repair where an end cap will render", () => {
      // The same shape the informational-warning fallback follows: a failed
      // turn that carries the error its end cap renders must not fall back to
      // the repair decisionFor just hid; an interrupted turn carries no error
      // object, so its fallback keeps the never-empty guarantee.
      const failedRepairTurn = {
        ...BASE_THREAD,
        turns: [
          {
            id: "turn-1",
            status: "failed",
            error: { message: "the model call failed" },
            items: [repair()],
          },
        ],
      } as unknown as ThreadModel;
      expect(entriesFor(failedRepairTurn, preset("activity"))).toEqual([]);
      expect(entriesFor(failedRepairTurn, preset("full"))).toEqual([
        expect.objectContaining({ kind: "critical", id: "repair" }),
      ]);

      const interruptedRepairTurn = {
        ...BASE_THREAD,
        turns: [{ id: "turn-1", status: "interrupted", items: [repair()] }],
      } as unknown as ThreadModel;
      expect(entriesFor(interruptedRepairTurn, preset("tools"))).toEqual([
        expect.objectContaining({ kind: "critical", id: "repair" }),
      ]);
    });
  });

  test("filters routine system events by typed event kind and keeps unknown events fail-open", () => {
    const model = threadWith(
      item("system", "systemMessage", { eventKind: "plugin_loaded" }),
      item("prompt", "systemMessage", { eventKind: "prompt_loaded" }),
      item("timing", "systemMessage", { eventKind: "round_timings" }),
      item("clean-hook", "systemMessage", { eventKind: "hook_completed", exitCode: 0 }),
      item("failed-hook", "systemMessage", { eventKind: "hook_completed", exitCode: 1 }),
      item("unknown", "systemMessage", { eventKind: "future_event" }),
    );

    expect(entriesFor(model, preset("chat")).map((entry) => entry.id)).toEqual(["failed-hook", "unknown"]);
    expect(
      entriesFor(
        model,
        preset("chat", { systemEvents: true, promptEvents: true, roundTimings: true, hookExits: "successful" }),
      ).map((entry) => entry.id),
    ).toEqual(["system", "prompt", "timing", "clean-hook", "failed-hook", "unknown"]);
    expect(entriesFor(model, preset("chat", { hookExits: "all" })).map((entry) => entry.id)).toEqual([
      "clean-hook",
      "failed-hook",
      "unknown",
    ]);
  });

  test("governs the environment event with Advanced systemEvents", () => {
    const model = threadWith(item("environment", "systemMessage", { eventKind: "environment" }));

    expect(entriesFor(model, preset("chat"))).toEqual([]);
    expect(entriesFor(model, preset("chat", { systemEvents: true }))).toEqual([
      expect.objectContaining({ kind: "item", id: "environment" }),
    ]);
  });

  test("hides notes-context at Conversation even with System events enabled", () => {
    const model = threadWith(item("notes-context", "systemMessage", { eventKind: "notes-context" }));

    expect(entriesFor(model, preset("chat"))).toEqual([]);
    const projection = projectThread(model, preset("chat", { systemEvents: true }));
    expect(projection.turns[0]?.entries).toEqual([]);
    expect(projection.turns[0]?.visibleItems).toEqual([]);
    expect(projection.anchors).toEqual([]);
  });

  test.each(["intent", "tools", "activity", "full"] as const)(
    "governs notes-context with System events at %s",
    (level) => {
      const model = threadWith(item("notes-context", "systemMessage", { eventKind: "notes-context" }));
      expect(entriesFor(model, preset(level))).toEqual([]);
      expect(entriesFor(model, preset(level, { systemEvents: true }))).toEqual([
        expect.objectContaining({ kind: "item", id: "notes-context" }),
      ]);
    },
  );

  test.each(["failed", "interrupted"] as const)("never resurrects hidden notes in a %s turn", (status) => {
    for (const error of [undefined, { message: "model call failed" }]) {
      const model = {
        ...BASE_THREAD,
        turns: [
          { id: "turn-1", status, error, items: [item("notes", "systemMessage", { eventKind: "notes-context" })] },
        ],
      } as ThreadModel;
      for (const level of ["chat", "intent", "tools", "activity", "full"] as const) {
        expect(entriesFor(model, preset(level))).toEqual([]);
        expect(entriesFor(model, preset(level, { systemEvents: true }))).toEqual(
          level === "chat" ? [] : [expect.objectContaining({ id: "notes" })],
        );
      }
    }
  });

  test("covers every current event kind with Advanced diagnostics enabled", () => {
    const eventKinds = [
      "system_prompt",
      "plugin_loaded",
      "skill_activated",
      "hook_completed",
      "prompt_loaded",
      "context_compaction",
      "compaction",
      "turn_limit",
      "loop_detection",
      "goal_ended",
      "fork_summary",
      "round_timings",
      "tool_repair",
      "model_switch",
      "error",
      "environment",
      "notes-context",
      "warning",
      "interrupted",
      "turn_uncertain",
    ] as const;
    const model = threadWith(
      ...eventKinds.map((eventKind, index) =>
        item(`event-${index}`, "systemMessage", {
          eventKind,
          exitCode: eventKind === "hook_completed" ? 0 : undefined,
        }),
      ),
    );

    // Repairs require Full, and shared-notes snapshots never render at Chat.
    // Both remain in the vocabulary and have their own visibility matrices.
    expect(
      entriesFor(
        model,
        preset("chat", { systemEvents: true, promptEvents: true, roundTimings: true, hookExits: "all" }),
      ).map((entry) => entry.id),
    ).toEqual(
      eventKinds.flatMap((kind, index) =>
        kind === "tool_repair" || kind === "notes-context" ? [] : [`event-${index}`],
      ),
    );
  });

  test("keeps approval vocabulary and recovery events critical without parsing prose", () => {
    const model = threadWith(
      item("approval", "commandExecution", { toolName: "approval", text: "ordinary text" }),
      item("escalation", "commandExecution", { toolName: "sandbox_escalation", text: "ordinary text" }),
      item("repair", "systemMessage", { eventKind: "tool_repair", text: "ordinary text" }),
    );

    expect(entriesFor(model, preset("full")).map((entry) => entry.kind)).toEqual(["critical", "critical", "critical"]);
  });

  test("keeps the overlay's warning and interrupted notices critical with system events off", () => {
    const model = threadWith(
      item("warning", "systemMessage", { eventKind: "warning", text: "ordinary text" }),
      item("interrupted", "systemMessage", { eventKind: "interrupted", text: "ordinary text" }),
      item("uncertain", "systemMessage", { eventKind: "turn_uncertain", text: "ordinary text" }),
    );

    expect(
      entriesFor(
        model,
        preset("chat", { systemEvents: false, promptEvents: false, roundTimings: false, hookExits: "none" }),
      ).map((entry) => entry.kind),
    ).toEqual(["critical", "critical", "critical"]);
  });

  test("uses turn and item status fields rather than message prose for active and failed work", () => {
    const model = {
      ...threadWith(
        item("active", "reasoning", { status: "inProgress", text: "not an active marker" }),
        item("failed", "futureItem", { status: "failed", text: "not a failure marker" }),
      ),
      turns: [
        turn(
          [
            item("active", "reasoning", { status: "inProgress", text: "not an active marker" }),
            item("failed", "futureItem", { status: "failed", text: "not a failure marker" }),
          ],
          { status: "interrupted" },
        ),
      ],
    } as ThreadModel;

    expect(entriesFor(model, preset("chat"))).toEqual([expect.objectContaining({ kind: "item", id: "failed" })]);
    expect(entriesFor(model, preset("intent"))).toEqual([
      expect.objectContaining({ kind: "critical", id: "active" }),
      expect.objectContaining({ kind: "item", id: "failed" }),
    ]);

    const turnStillOpening = {
      ...threadWith(item("status-only-active", "commandExecution", { toolName: "shell" })),
      turns: [turn([item("status-only-active", "commandExecution", { toolName: "shell" })], { status: "inProgress" })],
    } as ThreadModel;
    expect(entriesFor(turnStillOpening, preset("chat"))).toEqual([
      expect.objectContaining({ kind: "intent", id: "intent:status-only-active", failed: false }),
    ]);
  });

  test("projects a live current thought as a compact disclosure from Intent up, never at Chat", () => {
    const liveTurn = turn([item("think", "reasoning", { status: "inProgress", text: "in-flight thought" })], {
      status: "inProgress",
    });
    const model = { ...threadWith(), turns: [liveTurn] } as ThreadModel;

    const placeholder = [expect.objectContaining({ kind: "thinking", id: "think", live: true })];
    expect(entriesFor(model, preset("chat"))).toEqual([]);
    expect(entriesFor(model, preset("intent"))).toEqual(placeholder);
    expect(entriesFor(model, preset("tools"))).toEqual(placeholder);
    expect(
      entriesFor(model, custom({ toolIntent: true, toolCalls: true, reasoning: false, expandByDefault: false })),
    ).toEqual(placeholder);
    // A compact trace follows its own thinking-open default, not the
    // Full-view expansion baseline.
    expect(projectThread(model, preset("tools")).eligibleDisclosureIds).toEqual([]);

    // With reasoning on, the same live item is ordinary (streaming) content.
    expect(entriesFor(model, preset("full")).map((entry) => entry.id)).toEqual(["think"]);
    expect(entriesFor(model, preset("full")).map((entry) => entry.kind)).toEqual(["item"]);
  });

  test("a round-keyed reasoning entry contributes its display key to the expansion baseline", () => {
    // The thinking disclosure keys by the round display key, so the Full
    // baseline's open-everything inventory must name that same key - or the
    // baseline opens nothing for the row and a reader's earlier close
    // survives a Full level switch.
    const model = threadWith(
      item("item_reasoning_1_0", "reasoning", {
        roundId: "r-thought",
        status: "completed",
        reasoningSummaries: [["A"]],
      }),
    );
    expect(projectThread(model, preset("full")).eligibleDisclosureIds).toContain("round:r-thought:reasoning");
    expect(projectThread(model, preset("full")).eligibleDisclosureIds).not.toContain("item_reasoning_1_0");
  });

  test("keeps settled thoughts as compact trace rows at every reasoning-off level but the chat preset", () => {
    const model = threadWith(
      item("thought-a", "reasoning", { status: "completed", text: "first thought", reasoningSummaries: [["A"]] }),
      item("thought-b", "reasoning", { status: "completed", text: "second thought", reasoningSummaries: [["B"]] }),
    );
    const compactRow = (id: string) => expect.objectContaining({ kind: "thinking", id, live: false });

    expect(entriesFor(model, preset("tools"))).toEqual([compactRow("thought-a"), compactRow("thought-b")]);
    expect(entriesFor(model, preset("activity"))).toEqual([compactRow("thought-a"), compactRow("thought-b")]);
    expect(
      entriesFor(model, custom({ toolIntent: true, toolCalls: true, reasoning: false, expandByDefault: false })),
    ).toEqual([compactRow("thought-a"), compactRow("thought-b")]);
    // The chat preset stays conversation-only: settled traces stay hidden.
    expect(entriesFor(model, preset("chat"))).toEqual([]);
    // With reasoning on the same items are ordinary content.
    expect(entriesFor(model, preset("full")).map((entry) => entry.kind)).toEqual(["item", "item"]);
    // A compact trace row is a reader-expandable disclosure, not part of the
    // expansion baseline: its initial state comes from the config fallback.
    expect(projectThread(model, preset("tools")).eligibleDisclosureIds).toEqual([]);
  });

  test("keeps a superseded live thought as a settled compact row while the turn continues", () => {
    const liveTurn = turn(
      [
        item("think", "reasoning", { status: "inProgress", text: "superseded thought" }),
        item("agent", "agentMessage", { text: "answer" }),
      ],
      { status: "inProgress" },
    );
    const model = { ...threadWith(), turns: [liveTurn] } as ThreadModel;

    expect(entriesFor(model, preset("tools"))).toEqual([
      expect.objectContaining({ kind: "thinking", id: "think" }),
      expect.objectContaining({ kind: "item", id: "agent" }),
    ]);
    expect(entriesFor(model, preset("chat")).map((entry) => entry.id)).toEqual(["agent"]);
  });

  test("keeps a completed turn's stale in-progress thought as a settled compact row, never a live placeholder", () => {
    const completed = turn([item("think", "reasoning", { status: "inProgress", text: "stale" })], {
      status: "completed",
    });
    const model = { ...threadWith(), turns: [completed] } as ThreadModel;

    // The projector emits the compact row at reasoning-off levels; the turn's
    // completed status is what the renderer uses to stop the live treatment
    // (ThinkBlock's comparator compares it by value).
    expect(entriesFor(model, preset("tools"))).toEqual([expect.objectContaining({ kind: "thinking", id: "think" })]);
    expect(entriesFor(model, preset("chat"))).toEqual([]);
  });

  test("never shows the content-free placeholder on a terminal turn", () => {
    const interrupted = turn([item("think", "reasoning", { status: "inProgress", text: "cut short" })], {
      status: "interrupted",
    });
    const model = { ...threadWith(), turns: [interrupted] } as ThreadModel;

    const entries = entriesFor(model, preset("tools"));
    expect(entries).toHaveLength(1);
    expect(entries[0]).toMatchObject({
      kind: "critical",
      id: "think",
      redacted: true,
      // The summary must never be the thought's own text.
      summary: "Thought not shown",
    });
    expect(entries[0]).not.toMatchObject({ summary: "cut short" });
  });

  test("keeps the failed turn's typed marker at chat; an interrupted turn's steer marker shows where steering shows", () => {
    const model = {
      ...threadWith(),
      turns: [
        turn([item("failed-marker", "systemMessage", { eventKind: "error", status: "failed" })], {
          id: "failed-turn",
          status: "failed",
        }),
        turn([item("interrupted-steer", "steering", { steeringKind: "interrupted" })], {
          id: "interrupted-turn",
          status: "interrupted",
        }),
      ],
    } as ThreadModel;

    expect(projectThread(model, preset("chat")).turns.map((projected) => projected.entries[0]?.kind)).toEqual([
      "critical",
      undefined,
    ]);
    expect(projectThread(model, preset("intent")).turns.map((projected) => projected.entries[0]?.kind)).toEqual([
      "critical",
      "critical",
    ]);
  });

  test("hides failed reasoning at Chat while keeping routine work and the turn error", () => {
    const terminalTurn = turn(
      [
        item("failed-command", "commandExecution", { description: "Routine command", status: "completed" }),
        item("failed-reasoning", "reasoning", { status: "interrupted" }),
      ],
      { status: "failed", error: { message: "structured turn failure" } },
    );
    const model = { ...threadWith(), turns: [terminalTurn] } as ThreadModel;

    const reasoningOnly = turn([item("failed-reasoning", "reasoning", { status: "interrupted" })], {
      status: "failed",
      error: { message: "structured turn failure" },
    });
    const reasoningOnlyModel = { ...threadWith(), turns: [reasoningOnly] } as ThreadModel;
    const reasoningOnlyProjection = projectThread(reasoningOnlyModel, preset("chat"));
    expect(reasoningOnlyProjection.turns[0]?.entries).toEqual([]);
    expect(reasoningOnlyProjection.turns[0]?.source.error).toEqual({ message: "structured turn failure" });

    const projection = projectThread(model, preset("chat"));
    expect(projection.turns[0]?.entries.map((entry) => entry.id)).toEqual(["intent:failed-command"]);
    expect(projection.turns[0]?.entries.map((entry) => entry.kind)).toEqual(["intent"]);
    expect(projection.turns[0]?.source).toBe(terminalTurn);
    expect(projection.turns[0]?.source.status).toBe("failed");
    expect(projection.turns[0]?.source.error).toEqual({ message: "structured turn failure" });
  });

  test("keeps a terminal turn renderable when all ordinary rows are hidden", () => {
    const terminalTurn = turn([item("hidden-system", "systemMessage", { eventKind: "plugin_loaded" })], {
      status: "interrupted",
      error: { message: "structured interruption" },
    });
    const model = { ...threadWith(), turns: [terminalTurn] } as ThreadModel;

    const projection = projectThread(model, preset("chat"));
    expect(projection.turns[0]?.entries).toEqual([
      expect.objectContaining({ kind: "critical", id: "hidden-system", sourceItemId: "hidden-system" }),
    ]);
    expect(projection.turns[0]?.visibleItems).toEqual([terminalTurn.items[0]]);
    expect(projection.turns[0]?.source).toBe(terminalTurn);
  });

  test("returns metadata directly from Advanced and identifies eligible disclosures", () => {
    const config = preset("full", {
      roundTimings: true,
      tokenCounts: true,
      estimatedCost: true,
      systemEvents: true,
      promptEvents: true,
      hookExits: "all",
    });
    const model = threadWith(
      item("tool", "commandExecution", { description: "Read" }),
      item("think", "reasoning"),
      item("system", "systemMessage", { eventKind: "plugin_loaded" }),
      item("prompt", "systemMessage", { eventKind: "system_prompt" }),
      item("timing", "systemMessage", { eventKind: "round_timings", raw: { roundTimings: { round: 1 } } }),
      item("hook", "systemMessage", { eventKind: "hook_completed", exitCode: 0 }),
    );

    const projection = projectThread(model, config);
    expect(projection.metadata).toEqual(config.advanced);
    expect(projection.eligibleDisclosureIds).toEqual([
      "tool",
      "summary:tool",
      "think",
      "system",
      "prompt",
      "timing",
      "hook",
    ]);
    expect(projection.turns[0]?.entries.find((entry) => entry.id === "timing")).toMatchObject({
      kind: "item",
      item: { raw: { roundTimings: { round: 1 } } },
    });
  });

  test("eligibleDisclosureIds includes summary: keys only for commandExecution items", () => {
    const model = threadWith(
      item("cmd-1", "commandExecution", { description: "Run a command" }),
      item("think-1", "reasoning"),
      item("cmd-2", "commandExecution", { description: "Another command" }),
    );
    const projection = projectThread(model, preset("full"));
    const ids = projection.eligibleDisclosureIds;
    // commandExecution items get both their own id and a summary: id.
    expect(ids).toContain("cmd-1");
    expect(ids).toContain("summary:cmd-1");
    expect(ids).toContain("cmd-2");
    expect(ids).toContain("summary:cmd-2");
    // reasoning items get only their own id, no summary: key.
    expect(ids).toContain("think-1");
    expect(ids).not.toContain("summary:think-1");
  });

  test("filters before projection indexes and preserves anchors in source coordinates", () => {
    const model = threadWith(
      item("user", "userMessage"),
      item("hidden", "systemMessage", { eventKind: "plugin_loaded" }),
      item("tool", "commandExecution", { description: "Do it" }),
      item("agent", "agentMessage"),
    );
    const projection = projectThread(model, preset("intent"));

    expect(projection.turns[0]?.entries.map((entry) => [entry.id, entry.sourceIndex])).toEqual([
      ["user", 0],
      ["intent:tool", 2],
      ["agent", 3],
    ]);
    expect(projection.anchors).toEqual([
      { id: "user", sourceIndex: 0, index: 0, isMessage: true },
      { id: "intent:tool", sourceIndex: 2, index: 1, isMessage: false },
      { id: "agent", sourceIndex: 3, index: 2, isMessage: true },
    ]);
    expect(projection.turns[0]?.visibleItems.map((item) => item.id)).toEqual(["user", "tool", "agent"]);
  });

  test("provides grouping input after filtering hidden tools and system rows", () => {
    const model = threadWith(
      item("user", "userMessage"),
      item("hidden-tool", "commandExecution", { description: "Routine hidden action" }),
      item("hidden-system", "systemMessage", { eventKind: "plugin_loaded" }),
      item("warning", "warning", { text: "Attention" }),
      item("agent", "agentMessage"),
    );
    const projected = projectThread(model, preset("chat")).turns[0];

    expect(projected?.source.items.map((item) => item.id)).toEqual([
      "user",
      "hidden-tool",
      "hidden-system",
      "warning",
      "agent",
    ]);
    expect(projected?.visibleItems.map((item) => item.id)).toEqual(["user", "hidden-tool", "warning", "agent"]);
    expect(projected?.entries.map((entry) => entry.id)).toEqual(["user", "intent:hidden-tool", "warning", "agent"]);
  });

  test("preserves source turns and does not mutate the input model or items", () => {
    const sourceItem = item("tool", "commandExecution", { description: "Inspect" });
    const sourceTurn = turn([sourceItem]);
    const model = { ...threadWith(), turns: [sourceTurn] } as ThreadModel;
    const before = structuredClone(model);

    const projection = projectThread(model, preset("intent"));

    expect(projection.turns[0]?.source).toBe(sourceTurn);
    expect(projection.turns[0]?.visibleItems).toEqual([sourceItem]);
    expect(model).toEqual(before);
    expect(sourceTurn.items[0]).toBe(sourceItem);
  });

  test("supports representative Custom vectors without selecting a false preset", () => {
    const model = threadWith(item("tool", "commandExecution", { description: "Inspect" }), item("think", "reasoning"));

    const toolsWithoutIntent = projectThread(
      model,
      custom({ toolIntent: false, toolCalls: true, reasoning: false, expandByDefault: true }),
    );
    expect(toolsWithoutIntent.turns[0]?.entries.map((entry) => entry.id)).toEqual(["tool", "think"]);
    expect(toolsWithoutIntent.turns[0]?.entries[0]).toMatchObject({ kind: "item", id: "tool" });
    expect(toolsWithoutIntent.turns[0]?.entries[1]).toMatchObject({ kind: "thinking", id: "think" });

    const reasoningWithoutTools = projectThread(
      model,
      custom({ toolIntent: true, toolCalls: false, reasoning: true, expandByDefault: false }),
    );
    expect(reasoningWithoutTools.turns[0]?.entries.map((entry) => entry.id)).toEqual(["intent:tool", "think"]);
  });

  test("projects an equivalent Custom vector like its named preset without changing its kind", () => {
    const model = threadWith(
      item("user", "userMessage"),
      item("tool", "commandExecution", { description: "Inspect" }),
      item("think", "reasoning"),
      item("agent", "agentMessage"),
    );
    const customConfig = custom(presetContent("tools"));
    const presetConfig = preset("tools");

    expect(customConfig.content.kind).toBe("custom");
    expect(entriesFor(model, customConfig)).toEqual(entriesFor(model, presetConfig));
  });

  // A streaming reply is an overlay item ("stream:<round>/<attempt>:agentMessage")
  // until its round is recorded, when it becomes a history item with a new id
  // (roundId stays). The round's first reply keys by the round, so a renderer
  // that keys rows by displayKey reconciles it instead of remounting (markdown
  // re-render, lost selection, dead anchor).
  test("a streamed reply keeps its display key when history records its round", () => {
    const streaming = threadWith(
      item("stream:r1/0:agentMessage", "agentMessage", { roundId: "r1", text: "Looking", status: "inProgress" }),
    );
    const recorded = threadWith(item("item_assistant_1_0", "agentMessage", { roundId: "r1", text: "Looking" }));

    const live = entriesFor(streaming, preset("chat")).map(entryDisplayKey).at(-1);
    expect(live).toBe("round:r1:agentMessage");
    expect(entriesFor(recorded, preset("chat")).map(entryDisplayKey).at(-1)).toBe(live);
  });

  // A round can record two replies (text before and after a tool call), so only
  // the round's first reply takes the round key; keys stay unique. A
  // communicate preview carries the round but is recorded with no round id, so
  // it takes none.
  test("only a round's first reply takes the round key", () => {
    const model = threadWith(
      item("stream:r1/0:agentMessage", "agentMessage", { roundId: "r1", text: "first" }),
      item("item_assistant_1_1", "agentMessage", { roundId: "r1", text: "second" }),
      item("stream:preview", "agentMessage", { roundId: "r2", callId: "call_1", text: "preview" }),
    );

    expect(entriesFor(model, preset("chat")).map(entryDisplayKey)).toEqual([
      "round:r1:agentMessage",
      "item_assistant_1_1",
      "stream:preview",
    ]);
  });

  test("first thought retains its display key across attempt reset and recorded settlement", () => {
    const thought = (id: string, status = "inProgress") =>
      threadWith(item(id, "reasoning", { roundId: "r-thought", status, reasoningSummaries: [["A 🧭"]] }));
    const live = entriesFor(thought("stream:r-thought/0:reasoning"), preset("full"))[0];
    const reset = entriesFor(thought("stream:r-thought/1:reasoning"), preset("full"))[0];
    const recorded = entriesFor(thought("item_reasoning_1_0", "completed"), preset("full"))[0];
    expect([live?.id, reset?.id, recorded?.id]).toEqual([
      "stream:r-thought/0:reasoning",
      "stream:r-thought/1:reasoning",
      "item_reasoning_1_0",
    ]);
    expect([live, reset, recorded].map((entry) => entry && entryDisplayKey(entry))).toEqual([
      "round:r-thought:reasoning",
      "round:r-thought:reasoning",
      "round:r-thought:reasoning",
    ]);
    const multiple = threadWith(
      item("item_reasoning_1_0", "reasoning", { roundId: "r-thought" }),
      item("item_reasoning_1_1", "reasoning", { roundId: "r-thought" }),
      item("item_assistant_1_0", "agentMessage", { roundId: "r-thought" }),
    );
    expect(entriesFor(multiple, preset("full")).map(entryDisplayKey)).toEqual([
      "round:r-thought:reasoning",
      "item_reasoning_1_1",
      "round:r-thought:agentMessage",
    ]);
    const contentFree = {
      ...multiple,
      turns: [
        turn(
          [
            item("stream:r-thought/0:reasoning", "reasoning", {
              roundId: "r-thought",
              status: "inProgress",
            }),
          ],
          { status: "inProgress" },
        ),
      ],
    } as ThreadModel;
    expect(entriesFor(contentFree, preset("tools")).map(entryDisplayKey)).toEqual(["round:r-thought:reasoning"]);
  });
});

// --- automatic memory refresh (eventKind "memory-context") ------------------
// From Tools up the refresh is a standalone collapsed notification a reader can
// always reach: visible independently of the system-events gate, and opted out
// of the expand-everything (Full) disclosure baseline. Chat and Intent show the
// actions view instead, where every call is a one-line intent proxy, so no
// standalone refresh row appears there (Jesse, 2026-11-16). All of it is shared
// projector rules; each client renders the typed kind as its own collapsed
// "Refreshed my memory" disclosure.

describe("memory refresh projection", () => {
  function memoryItem(): ItemModel {
    return item("item_memory_context_0", "systemMessage", {
      eventKind: "memory-context",
      description: "Memory context",
      text: 'Personal memory index: "- [a](a.md) — a note\\n"',
    });
  }

  test.each(["chat", "intent"] as const)("hides the refresh at %s, where actions fold to intent", (level) => {
    for (const advanced of [{}, { systemEvents: true }]) {
      const projection = projectThread(threadWith(memoryItem()), preset(level, advanced));
      expect(projection.turns[0]?.entries).toEqual([]);
      expect(projection.turns[0]?.visibleItems).toEqual([]);
      expect(projection.anchors).toEqual([]);
    }
  });

  test.each(["tools", "activity", "full"] as const)(
    "stays a visible item entry at %s, even with system events off",
    (level) => {
      expect(entriesFor(threadWith(memoryItem()), preset(level))).toEqual([
        expect.objectContaining({ kind: "item", id: "item_memory_context_0" }),
      ]);
    },
  );

  test("never resurrects a hidden refresh in a failed or interrupted turn", () => {
    for (const status of ["failed", "interrupted"] as const) {
      const model = {
        ...threadWith(),
        turns: [turn([memoryItem()], { status, error: { message: "model call failed" } })],
      } as unknown as ThreadModel;
      for (const level of ["chat", "intent"] as const) {
        expect(entriesFor(model, preset(level))).toEqual([]);
      }
      expect(entriesFor(model, preset("tools"))).toEqual([expect.objectContaining({ id: "item_memory_context_0" })]);
    }
  });

  test("follows the tool-calls field, so a custom vector with calls on still shows it", () => {
    const model = threadWith(memoryItem());
    const withCalls = custom({ toolIntent: true, toolCalls: true, reasoning: false, expandByDefault: false });
    expect(entriesFor(model, withCalls)).toEqual([
      expect.objectContaining({ kind: "item", id: "item_memory_context_0" }),
    ]);
    const withoutCalls = custom({ toolIntent: true, toolCalls: false, reasoning: false, expandByDefault: true });
    expect(entriesFor(model, withoutCalls)).toEqual([]);
  });

  test("is not an eligible-disclosure id, so no general baseline can open it", () => {
    const projection = projectThread(threadWith(memoryItem()), preset("full"));
    expect(projection.eligibleDisclosureIds).not.toContain("item_memory_context_0");
  });
});

describe("quiet yield projection", () => {
  test.each(["chat", "intent", "tools", "activity", "full"] as const)(
    "keeps quiet_yield visible as an item entry at %s even with system events off",
    (level) => {
      const quiet = item("item_quiet_yield_1", "systemMessage", {
        eventKind: "quiet_yield",
        description: "Quiet yield",
        text: "Ended turn quietly",
      });
      const entries = entriesFor(threadWith(quiet), preset(level, { systemEvents: false }));
      expect(entries).toEqual([expect.objectContaining({ kind: "item", id: "item_quiet_yield_1", isMessage: false })]);
    },
  );
});
