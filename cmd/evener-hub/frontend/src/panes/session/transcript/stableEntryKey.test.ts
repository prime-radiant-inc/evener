import type { ItemModel, ProjectedEntry } from "@evener/appwire-client";
import { describe, expect, test } from "vitest";
import { createStreamSettlementMap, parseStreamItemType, stableEntryKey } from "./stableEntryKey";

type ItemProjectedEntry = Extract<ProjectedEntry, { kind: "item" }>;

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return {
    id: "item_1",
    turnId: "turn_1",
    type: "agentMessage",
    text: "Hello",
    status: "completed",
    ...overrides,
  };
}

function itemEntry(
  itemOverrides: Partial<ItemModel> = {},
  entryOverrides: Partial<ItemProjectedEntry> = {},
): ProjectedEntry {
  const model = item(itemOverrides);
  return {
    kind: "item",
    id: model.id,
    turnId: model.turnId,
    sourceIndex: 0,
    item: model,
    isMessage: model.type === "userMessage" || model.type === "agentMessage",
    ...entryOverrides,
  };
}

function reasoningEntry(itemOverrides: Partial<ItemModel> = {}, entryOverrides: Partial<ItemProjectedEntry> = {}) {
  return itemEntry(
    { type: "reasoning", text: "a thought", reasoningSummaries: [["a thought"]], ...itemOverrides },
    entryOverrides,
  );
}

function streamEntry(type: "agentMessage" | "reasoning", streamId = `stream:r1/0:${type}`): ProjectedEntry {
  return itemEntry(
    { id: streamId, type, roundId: "r1", status: "inProgress", pendingText: ["partial"] },
    { id: streamId, sourceIndex: 0 },
  );
}

function recordedReply(id: string, transcriptKey: string): ProjectedEntry {
  return itemEntry({ id, transcriptKey, roundId: "r1" }, { id, sourceIndex: 1 });
}

function recordedThought(id: string, transcriptKey: string): ProjectedEntry {
  return reasoningEntry({ id, transcriptKey, roundId: "r1" }, { id, sourceIndex: 2 });
}

function interruptedNotice(turnId: string): ProjectedEntry {
  return itemEntry(
    {
      id: "item_interrupted_1",
      turnId,
      type: "systemMessage",
      eventKind: "interrupted",
      text: "The model round ended before its output was recorded.",
    },
    { id: "item_interrupted_1", sourceIndex: 1 },
  );
}

const STREAM_REPLY = "stream:r1/0:agentMessage";
const STREAM_THOUGHT = "stream:r1/0:reasoning";

describe("stableEntryKey", () => {
  test("uses the immutable recorded transcriptKey, never a transferable round display key", () => {
    const reply = itemEntry({
      id: "recorded-reply",
      transcriptKey: "apptranscript-item-v2:turn_1:2:0",
      roundId: "r1",
    });
    const entry = { ...reply, displayKey: "round:r1:agentMessage" } as ItemProjectedEntry;

    expect(stableEntryKey(entry)).toBe("apptranscript-item-v2:turn_1:2:0");
    expect(stableEntryKey(entry)).not.toBe("round:r1:agentMessage");
  });

  test("prepending an older reply in the same round leaves a later reply's key unchanged", () => {
    const firstReply = itemEntry({
      id: "recorded-first",
      transcriptKey: "key-first",
      roundId: "r1",
    });
    const secondReply = itemEntry({
      id: "recorded-second",
      transcriptKey: "key-second",
      roundId: "r1",
    });
    const olderReply = itemEntry({
      id: "recorded-older",
      transcriptKey: "key-older",
      roundId: "r1",
    });

    const before = stableEntryKey(secondReply);
    // The older reply is prepended ahead of the pair in the same round; the
    // displayKey transfer that used to move between them is irrelevant here.
    const after = stableEntryKey(secondReply);
    expect(secondReply).not.toBe(olderReply);
    expect(before).toBe("key-second");
    expect(after).toBe("key-second");
    expect(stableEntryKey(firstReply)).toBe("key-first");
  });

  test("keys an intent entry by its own id, which is already round-stable", () => {
    const intent: ProjectedEntry = {
      kind: "intent",
      id: "intent:item_1",
      turnId: "turn_1",
      sourceIndex: 3,
      sourceItemId: "item_1",
      rationale: "Read a file",
      failed: false,
      item: item({ id: "item_1", type: "commandExecution", toolName: "read_file" }),
    };

    expect(stableEntryKey(intent)).toBe("intent:item_1");
  });

  test("falls back to the entry id when a recorded item carries no transcriptKey", () => {
    const entry = itemEntry({ id: "unrecorded-item" });
    expect(stableEntryKey(entry)).toBe("unrecorded-item");
  });
});

describe("parseStreamItemType", () => {
  test("extracts the item type from a stream overlay slot key", () => {
    expect(parseStreamItemType("stream:r1/0:agentMessage")).toBe("agentMessage");
    expect(parseStreamItemType("stream:r1/1:reasoning")).toBe("reasoning");
  });

  test("rejects non-stream, preview, and malformed keys", () => {
    expect(parseStreamItemType("preview:call_1")).toBeUndefined();
    expect(parseStreamItemType("tool:history-key")).toBeUndefined();
    expect(parseStreamItemType("notice:hub:relay-gave-up")).toBeUndefined();
    expect(parseStreamItemType("stream:r1/0")).toBeUndefined();
    expect(parseStreamItemType("stream:not-an-attempt:agentMessage")).toBeUndefined();
  });
});

describe("createStreamSettlementMap", () => {
  test("binds a settled stream reply to its first recorded reply and keeps the stream react key", () => {
    const map = createStreamSettlementMap();
    const rep1 = recordedReply("recorded-rep1", "key-rep1");
    const rep2 = recordedReply("recorded-rep2", "key-rep2");
    const thought = recordedThought("recorded-thought", "key-thought");

    expect(map.reconcile([streamEntry("agentMessage"), streamEntry("reasoning")]).migratedDisclosures).toEqual([]);

    const settled = map.reconcile([rep1, rep2, thought]);
    expect(map.reactKeyFor(rep1)).toBe(STREAM_REPLY);
    expect(map.reactKeyFor(rep2)).toBe("key-rep2");
    expect(map.resolveAnchorId(STREAM_REPLY)).toBe("key-rep1");
    expect(map.resolveAnchorId("key-rep1")).toBe("key-rep1");
    expect(settled.migratedDisclosures).toContainEqual({ from: STREAM_THOUGHT, to: "key-thought" });
    expect(map.reactKeyFor(thought)).toBe(STREAM_THOUGHT);
  });

  test("migrates an expanded streaming thought's disclosure to the recorded stable key", () => {
    const map = createStreamSettlementMap();
    const thought = recordedThought("recorded-thought", "key-thought");

    map.reconcile([streamEntry("reasoning")]);
    const settled = map.reconcile([thought]);

    expect(settled.migratedDisclosures).toContainEqual({ from: STREAM_THOUGHT, to: "key-thought" });
    expect(map.reactKeyFor(thought)).toBe(STREAM_THOUGHT);
    expect(map.resolveAnchorId(STREAM_THOUGHT)).toBe("key-thought");
  });

  test("excludes call-bearing communicate previews from settlement", () => {
    const map = createStreamSettlementMap();
    const preview = itemEntry({
      id: "recorded-preview",
      transcriptKey: "key-preview",
      roundId: "r1",
      callId: "call_1",
    });

    map.reconcile([streamEntry("agentMessage")]);
    const settled = map.reconcile([preview]);

    expect(settled.migratedDisclosures).toEqual([]);
    expect(map.reactKeyFor(preview)).toBe("key-preview");
    expect(map.resolveAnchorId(STREAM_REPLY)).toBe(STREAM_REPLY);
  });

  test("prunes a departed stream whose round ended without recording it", () => {
    const map = createStreamSettlementMap();
    map.reconcile([streamEntry("agentMessage")]);

    // The overlay ends the unrecorded round with its interrupted notice, in
    // the same turn the stream belonged to.
    map.reconcile([interruptedNotice("turn_1")]);

    // Nothing of that round can record the stream any more, so a later reply
    // of the round must not inherit the retired slot's stream alias.
    const late = recordedReply("recorded-late", "key-late");
    expect(map.reconcile([late]).migratedDisclosures).toEqual([]);
    expect(map.reactKeyFor(late)).toBe("key-late");
    expect(map.resolveAnchorId(STREAM_REPLY)).toBe(STREAM_REPLY);
  });

  test("keeps a pending handoff when the interrupted notice is another turn's", () => {
    const map = createStreamSettlementMap();
    map.reconcile([streamEntry("agentMessage")]);

    // Another turn's interruption says nothing about this stream's round.
    map.reconcile([interruptedNotice("turn_2")]);

    const reply = recordedReply("recorded-rep1", "key-rep1");
    map.reconcile([reply]);
    expect(map.reactKeyFor(reply)).toBe(STREAM_REPLY);
    expect(map.resolveAnchorId(STREAM_REPLY)).toBe("key-rep1");
  });

  test("historical prepends never bind a stream alias, before or after settlement", () => {
    const map = createStreamSettlementMap();
    const rep1 = recordedReply("recorded-rep1", "key-rep1");
    const older = recordedReply("recorded-older", "key-older");

    map.reconcile([streamEntry("agentMessage")]);
    map.reconcile([rep1]);
    expect(map.resolveAnchorId(STREAM_REPLY)).toBe("key-rep1");

    // An older reply of the same round is prepended into the loaded window.
    const prepended = map.reconcile([older, rep1]);
    expect(prepended.migratedDisclosures).toEqual([]);
    expect(map.resolveAnchorId(STREAM_REPLY)).toBe("key-rep1");
    expect(map.reactKeyFor(older)).toBe("key-older");
    expect(map.reactKeyFor(rep1)).toBe(STREAM_REPLY);

    // A map that never saw the stream mounted binds nothing at all.
    const fresh = createStreamSettlementMap();
    expect(fresh.reconcile([older, rep1]).migratedDisclosures).toEqual([]);
    expect(fresh.resolveAnchorId(STREAM_REPLY)).toBe(STREAM_REPLY);
    expect(fresh.reactKeyFor(rep1)).toBe("key-rep1");
  });

  test("binds by stream attempt ordinal so a second streaming reply settles onto the second record", () => {
    const map = createStreamSettlementMap();
    const rep1 = recordedReply("recorded-rep1", "key-rep1");
    const rep2 = recordedReply("recorded-rep2", "key-rep2");

    map.reconcile([
      streamEntry("agentMessage", "stream:r1/0:agentMessage"),
      streamEntry("agentMessage", "stream:r1/1:agentMessage"),
    ]);
    map.reconcile([rep1, rep2]);

    expect(map.reactKeyFor(rep1)).toBe("stream:r1/0:agentMessage");
    expect(map.reactKeyFor(rep2)).toBe("stream:r1/1:agentMessage");
    expect(map.resolveAnchorId("stream:r1/1:agentMessage")).toBe("key-rep2");
  });

  test("a discarded attempt never settles the reply its retry recorded", () => {
    const map = createStreamSettlementMap();
    const reply = recordedReply("recorded-reply", "key-reply");
    const discarded = "stream:r1/0:agentMessage";
    const retry = "stream:r1/1:agentMessage";

    map.reconcile([streamEntry("agentMessage", discarded)]);
    // overlay/reset discards the first attempt; the retry mounts alone.
    map.reconcile([streamEntry("agentMessage", retry)]);
    map.reconcile([reply]);

    expect(map.reactKeyFor(reply)).toBe(retry);
    expect(map.resolveAnchorId(retry)).toBe("key-reply");
  });

  test("reset clears every settlement mapping", () => {
    const map = createStreamSettlementMap();
    const rep1 = recordedReply("recorded-rep1", "key-rep1");

    map.reconcile([streamEntry("agentMessage")]);
    map.reconcile([rep1]);
    expect(map.reactKeyFor(rep1)).toBe(STREAM_REPLY);

    map.reset();

    expect(map.reactKeyFor(rep1)).toBe("key-rep1");
    expect(map.resolveAnchorId(STREAM_REPLY)).toBe(STREAM_REPLY);
  });
});
