import { expect, test } from "vitest";
import type { CachedOutlineItem, CachedSessionMeta, ItemModel, OutlineCacheWrite } from "./model";
import { outlineRow, planOutlineWrite } from "./transcriptCachePlanners";
import { markItemIdentityOnly, markItemTextOmitted } from "./transcriptItems";

const POSITION = { entry: 1, item: 0 };

function meta(): CachedSessionMeta {
  return {
    cacheKey: "key",
    hubScope: "hub",
    hostId: "hub",
    sessionId: "session",
    requestedRefs: ["ref"],
    resolvedIdentity: { hubScope: "hub", hostId: "hub", sessionId: "session", incarnation: "inc" },
    incarnation: "inc",
    bootGeneration: "1",
    epoch: 1,
    snapshotLength: 10,
    outlineComplete: true,
    savedAt: 1,
    accessedAt: 1,
    outlineBytes: 0,
    bodyBytes: 0,
  };
}

function row(text: string, identityOnly: boolean): CachedOutlineItem {
  const bare: ItemModel = { id: "row", turnId: "turn", type: "agentMessage", text, position: POSITION };
  const item = identityOnly ? markItemIdentityOnly(markItemTextOmitted({ ...bare, text: "" })) : bare;
  return {
    transcriptKey: "key_row",
    position: POSITION,
    version: 1,
    ...(identityOnly ? { textOmitted: true, identityOnly: true } : {}),
    item,
  };
}

function replaceWrite(items: readonly CachedOutlineItem[]): OutlineCacheWrite {
  return {
    hubScope: "hub",
    cacheKey: "key",
    mode: "replace",
    fence: { clearEpoch: 0, refGenerations: {} },
    sourceAuthority: { bootGeneration: "1", epoch: 1, incarnation: "inc", snapshotLength: 10 },
    meta: meta(),
    items,
    turns: [],
  };
}

test("a real row at equal version replaces a stored identity-only row", () => {
  const plan = planOutlineWrite({
    write: replaceWrite([row("", true), row("real body", false)]),
    stored: undefined,
    storedItems: [],
    storedTurns: [],
    clearEpoch: 0,
    generations: {},
    now: 1,
  });

  expect(plan.outcome).toBe("applied");
  if (plan.outcome !== "applied") throw new Error("expected an applied plan");
  expect(plan.items).toHaveLength(1);
  expect(plan.items[0]?.identityOnly).toBeUndefined();
  expect(plan.items[0]?.item.text).toBe("real body");
});

test("a real row at equal version replaces a stored identity-only row on a delta", () => {
  const stored = meta();
  const existing = outlineRow("key", row("", true));
  const plan = planOutlineWrite({
    write: {
      ...replaceWrite([row("real body", false)]),
      mode: "delta",
      baseSnapshotLength: 10,
    },
    stored,
    storedItems: [existing],
    storedTurns: [],
    clearEpoch: 0,
    generations: {},
    now: 1,
  });

  expect(plan.outcome).toBe("applied");
  if (plan.outcome !== "applied") throw new Error("expected an applied plan");
  expect(plan.items).toHaveLength(1);
  expect(plan.items[0]?.identityOnly).toBeUndefined();
  expect(plan.items[0]?.item.text).toBe("real body");
});

test("a same-version ask-evidence fill updates the stored row", () => {
  const existing = row("body", false);
  const evidence = { ...existing, item: { ...existing.item, resolvedAskLegacyCount: 2 } };
  const plan = planOutlineWrite({
    write: { ...replaceWrite([evidence]), mode: "delta", baseSnapshotLength: 10 },
    stored: meta(),
    storedItems: [outlineRow("key", existing)],
    storedTurns: [],
    clearEpoch: 0,
    generations: {},
    now: 1,
  });
  expect(plan.outcome).toBe("applied");
  if (plan.outcome !== "applied") throw new Error("expected an applied plan");
  expect({ text: plan.items[0]?.item.text, evidence: plan.items[0]?.item.resolvedAskLegacyCount }).toEqual({
    text: "body",
    evidence: 2,
  });
});

test("an identity-only row never replaces a real row at equal version", () => {
  const plan = planOutlineWrite({
    write: replaceWrite([row("real body", false), row("", true)]),
    stored: undefined,
    storedItems: [],
    storedTurns: [],
    clearEpoch: 0,
    generations: {},
    now: 1,
  });

  expect(plan.outcome).toBe("applied");
  if (plan.outcome !== "applied") throw new Error("expected an applied plan");
  expect(plan.items).toHaveLength(1);
  expect(plan.items[0]?.identityOnly).toBeUndefined();
  expect(plan.items[0]?.item.text).toBe("real body");
});
