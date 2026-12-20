import { expect, test } from "vitest";
import type { CachedOutlineItem, CachedSessionMeta, ItemModel, OutlineCacheWrite } from "./model";
import {
  outlineRow,
  planOutlineWrite,
  type TranscriptOutlineRow,
  type TranscriptTurnRow,
  turnRow,
} from "./transcriptCachePlanners";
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

function plan(
  write: OutlineCacheWrite,
  stored?: CachedSessionMeta,
  storedItems: readonly TranscriptOutlineRow[] = [],
  storedTurns: readonly TranscriptTurnRow[] = [],
) {
  const result = planOutlineWrite({
    write,
    stored,
    storedItems,
    storedTurns,
    clearEpoch: 0,
    generations: {},
    now: 1,
  });
  if (result.outcome !== "applied") throw new Error(`expected an applied plan, got ${result.outcome}`);
  return result;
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

function at(entry: number, text: string, identityOnly = false): CachedOutlineItem {
  return { ...row(text, identityOnly), transcriptKey: `key_${entry}`, position: { entry, item: 0 } };
}

test("validation is set by a clean replacement, carried by clean writes, and cleared by poisoning", () => {
  const poisonedReplacement = plan(replaceWrite([at(1, "", true), at(2, "real body")]));
  expect(poisonedReplacement.meta.outlineValidated).not.toBe(true);
  const clean = plan(replaceWrite([at(2, "real body")]), poisonedReplacement.meta);
  expect(clean.meta.outlineValidated).toBe(true);
  const delta = plan({ ...replaceWrite([at(3, "later")]), mode: "delta", baseSnapshotLength: 10 }, clean.meta);
  expect(delta.meta.outlineValidated).toBe(true);
  const poisoned = plan({ ...replaceWrite([at(4, "", true)]), mode: "delta", baseSnapshotLength: 10 }, delta.meta);
  expect(poisoned.meta.outlineValidated).not.toBe(true);
  const prepend = plan(
    {
      ...replaceWrite([at(0, "", true)]),
      mode: "prepend",
      expectedOldestPosition: { entry: 2, item: 0 },
      pageSnapshotLength: 10,
    },
    clean.meta,
  );
  expect(prepend.meta.outlineValidated).not.toBe(true);
  expect(plan(replaceWrite([at(5, "real body")]), poisoned.meta).meta.outlineValidated).toBe(true);
});

test("scalar-only turn ids persist until the turn's first item arrives", () => {
  const empty = { turnId: "turn", version: 1, metadata: { status: "inProgress" as const, startedAt: undefined } };
  const seeded = plan({ ...replaceWrite([]), turns: [empty] });
  expect(seeded.meta.scalarOnlyTurnIds).toEqual(["turn"]);
  const updated = plan(
    { ...replaceWrite([]), mode: "delta", baseSnapshotLength: 10, turns: [{ ...empty, version: 2 }] },
    seeded.meta,
    [],
    [turnRow("key", empty)],
  );
  expect(updated.meta.scalarOnlyTurnIds).toEqual(["turn"]);
  const firstItem = plan({ ...replaceWrite([at(2, "first")]), mode: "delta", baseSnapshotLength: 10 }, updated.meta);
  expect(firstItem.meta.scalarOnlyTurnIds).toBeUndefined();
});
