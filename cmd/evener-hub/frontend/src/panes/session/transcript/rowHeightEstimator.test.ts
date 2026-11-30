import type { ItemModel, TurnModel } from "@evener/appwire-client";
import { describe, expect, test } from "vitest";
import {
  createRowHeightCache,
  estimatedMessageCharLength,
  estimateTranscriptRowHeight,
  type RowHeightCacheKey,
  type RowHeightEstimateContext,
  rowHeightCacheKey,
} from "./rowHeightEstimator";
import type {
  TranscriptBodyRow,
  TranscriptItemRow,
  TranscriptQuietYieldGroupRow,
  TranscriptSeenDividerRow,
  TranscriptSystemGroupRow,
  TranscriptToolRunRow,
  TranscriptTurnFooterRow,
} from "./transcriptRows";

const TURN = { id: "turn_1", status: "completed", items: [] } as unknown as TurnModel;

function itemRow(item: Partial<ItemModel>): TranscriptItemRow {
  const model = {
    id: "item_1",
    turnId: "turn_1",
    type: "agentMessage",
    text: "",
    status: "completed",
    ...item,
  } as ItemModel;
  return {
    kind: "item",
    id: model.id,
    turn: TURN,
    sourceTurnIndex: 0,
    entry: { kind: "item", id: model.id, turnId: "turn_1", sourceIndex: 0, item: model, isMessage: true },
    item: model,
  };
}

const CONTEXT: RowHeightEstimateContext = {
  viewportWidth: 720,
  sessionKey: "session:a",
  configFingerprint: "config:a",
};

function context(overrides: Partial<RowHeightEstimateContext> = {}): RowHeightEstimateContext {
  return { ...CONTEXT, ...overrides };
}

function compact(row: TranscriptBodyRow, overrides: Partial<RowHeightEstimateContext> = {}): number {
  return estimateTranscriptRowHeight(row, context(overrides));
}

describe("estimateTranscriptRowHeight", () => {
  test("gives a collapsed coalesced group a compact height", () => {
    const toolRun: TranscriptToolRunRow = {
      kind: "toolRun",
      id: "run:call_1",
      turn: TURN,
      sourceTurnIndex: 0,
      run: {
        kind: "run",
        id: "run:call_1",
        entries: [],
      } as unknown as TranscriptToolRunRow["run"],
    };
    const systemGroup: TranscriptSystemGroupRow = {
      kind: "systemGroup",
      id: "system-group:key-1",
      turn: TURN,
      sourceTurnIndex: 0,
      items: [],
      entries: [],
      disclosureKey: "key-1",
      slot: "system-group-slot:turn_1:0",
    };
    const quietYield: TranscriptQuietYieldGroupRow = {
      kind: "quietYieldGroup",
      id: "quiet-yield-group:q1",
      turn: TURN,
      entries: [],
      turns: [],
      quietCount: 2,
      sourceTurnIndex: 0,
      sourceTurnIndexes: [0, 1],
      sourceTurnIds: ["turn_1", "turn_2"],
    };
    for (const row of [toolRun, systemGroup, quietYield] as const) {
      const height = compact(row);
      expect(height).toBeGreaterThanOrEqual(36);
      expect(height).toBeLessThanOrEqual(52);
    }
  });

  test("gives the footer and the seen divider their own compact heights", () => {
    const footer: TranscriptTurnFooterRow = {
      kind: "turnFooter",
      id: "turn-footer:turn_1",
      turn: TURN,
      sourceTurnIndex: 0,
      showTurnSeparator: true,
      showFailureEndCap: false,
    };
    const divider: TranscriptSeenDividerRow = {
      kind: "seenDivider",
      id: "seen-divider:turn_1",
      turnId: "turn_1",
    };
    expect(compact(footer)).toBeGreaterThanOrEqual(28);
    expect(compact(footer)).toBeLessThanOrEqual(44);
    expect(compact(divider)).toBeGreaterThanOrEqual(28);
    expect(compact(divider)).toBeLessThanOrEqual(44);
    const failed: TranscriptTurnFooterRow = { ...footer, showFailureEndCap: true };
    expect(compact(failed)).toBeGreaterThan(compact(footer));
  });

  test("scales a message estimate with its text, its breaks, its fences, and its tables", () => {
    const short = compact(itemRow({ text: "short" }));
    const long = compact(itemRow({ text: "word ".repeat(900) }));
    expect(long).toBeGreaterThan(short);

    const broken = compact(itemRow({ text: `${"word ".repeat(60)}\n\n${"word ".repeat(60)}` }));
    const flat = compact(itemRow({ text: "word ".repeat(120) }));
    expect(broken).toBeGreaterThan(flat);

    const fenced = compact(itemRow({ text: `before\n\n\`\`\`\n${"line\n".repeat(40)}\`\`\`\n\nafter` }));
    const prose = compact(itemRow({ text: "line ".repeat(44) }));
    expect(fenced).toBeGreaterThan(prose);

    const tableRows = Array.from({ length: 12 }, (_, index) => `| ${index} | value |`).join("\n");
    const table = compact(itemRow({ text: `| a | b |\n| --- | --- |\n${tableRows}` }));
    expect(table).toBeGreaterThan(compact(itemRow({ text: "| a | b |" })));
  });

  test("clamps every message estimate to the supported range", () => {
    const tiny = compact(itemRow({ text: "x" }));
    expect(tiny).toBeGreaterThanOrEqual(48);
    const huge = compact(itemRow({ text: "word ".repeat(200_000) }));
    expect(huge).toBeLessThanOrEqual(2400);
  });

  test("grows a message estimate as the viewport narrows", () => {
    const text = { text: "word ".repeat(400) };
    const wide = compact(itemRow(text), { viewportWidth: 1200 });
    const narrow = compact(itemRow(text), { viewportWidth: 360 });
    expect(narrow).toBeGreaterThan(wide);
  });

  test("a disclosure signature changes a row whose geometry depends on it", () => {
    const thought = itemRow({ type: "reasoning", reasoningSummaries: [["a thought"]], text: "" });
    const closed = compact(thought, { disclosureSignature: "closed" });
    const open = compact(thought, { disclosureSignature: "open" });
    expect(closed).toBeLessThan(open);
  });

  test("counts the text a message will show", () => {
    const pending = itemRow({ type: "agentMessage", text: "", pendingText: ["still typing"] });
    expect(estimatedMessageCharLength(pending.item)).toBe("still typing".length);
    const recorded = itemRow({ type: "agentMessage", text: "recorded reply" });
    expect(estimatedMessageCharLength(recorded.item)).toBe("recorded reply".length);
  });

  test("estimates divider-rendered steering compactly and a human steer as a message", () => {
    const text = "x".repeat(3000);
    // Daemon steering renders as a one-line divider or a notification card,
    // never the full user-message bubble, so a long notification body does
    // not paint thousands of pixels.
    expect(compact(itemRow({ type: "steering", text, steeringKind: "notification" }))).toBe(44);
    // A human note is the labeled divider, not a user bubble.
    expect(compact(itemRow({ type: "steering", text, source: "user", steeringKind: "human-note" }))).toBe(44);
    // A human steer that is not a note renders as the user's own message.
    const humanSteer = compact(itemRow({ type: "steering", text, source: "user" }));
    expect(humanSteer).toBe(compact(itemRow({ type: "userMessage", text })));
    expect(humanSteer).toBeGreaterThan(44);
  });
});

describe("createRowHeightCache", () => {
  const row = itemRow({ id: "reply_1", text: "hello" });

  function key(overrides: Partial<RowHeightEstimateContext> = {}): RowHeightCacheKey {
    return rowHeightCacheKey(row, context(overrides));
  }

  test("separates identical rows recorded under different sessions", () => {
    const cache = createRowHeightCache();
    cache.set(key(), 120);
    expect(cache.get(key())).toBe(120);
    // A prelude transcriptKey is identical across sessions; a measurement from
    // one session must not estimate the other session's row.
    expect(cache.get(key({ sessionKey: "session:b" }))).toBeUndefined();
  });

  test("separates rows by disclosure signature, width bucket, and config", () => {
    const cache = createRowHeightCache();
    cache.set(key({ disclosureSignature: "open" }), 240);
    expect(cache.get(key({ disclosureSignature: "closed" }))).toBeUndefined();
    expect(cache.get(key({ viewportWidth: 720 + 32 }))).toBeUndefined();
    expect(cache.get(key({ configFingerprint: "config:b" }))).toBeUndefined();
    expect(cache.get(key({ disclosureSignature: "open", viewportWidth: 720 + 8 }))).toBe(240);
  });

  test("evicts the least recently used entry past its bound", () => {
    const cache = createRowHeightCache(2);
    const first = rowHeightCacheKey(row, context({ sessionKey: "s1" }));
    const second = rowHeightCacheKey(row, context({ sessionKey: "s2" }));
    const third = rowHeightCacheKey(row, context({ sessionKey: "s3" }));
    cache.set(first, 10);
    cache.set(second, 20);
    expect(cache.get(first)).toBe(10);
    cache.set(third, 30);
    expect(cache.get(second)).toBeUndefined();
    expect(cache.get(first)).toBe(10);
    expect(cache.get(third)).toBe(30);
  });
});
