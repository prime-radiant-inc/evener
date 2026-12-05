// @vitest-environment node
import { describe, expect, it } from "vitest";
import * as packageRoot from "./index";
import {
  type ActivityNodeLike,
  type ActivityWatchRow,
  activityNodeID,
  asJsonObject,
  boolField,
  buildEntityView,
  buildWatchRows,
  type CachedSessionRecord,
  type ConditionSpec,
  cachedSessionRecord,
  conditionSpec,
  createFileMentionStore,
  type DelegateEntityView,
  delegateRowFields,
  ENTITY_LINK_SCHEMES,
  type EntityIdMatch,
  type EntityKind,
  type EntityLinkScheme,
  type EntityLinkTarget,
  type EntityView,
  entityKindOf,
  entityOpenTarget,
  FILE_MENTION_DEBOUNCE_MS,
  FILE_MENTION_DEFAULT_LIMIT,
  FILE_MENTION_MAX_QUERY_LENGTH,
  type FileMentionMatch,
  type FileMentionSearchInputs,
  type FileMentionSnapshot,
  type FileMentionSpliceResult,
  type FileMentionStore,
  type FileMentionTarget,
  type FileMentionToken,
  findEntityIds,
  foldWatchSummaries,
  humanizeInterval,
  humanizeSeconds,
  indexActivityEntities,
  isEntityLinkScheme,
  type JobEntityView,
  type JsonObject,
  jobOwnerSessionId,
  jobRowFields,
  matchFileMentionPositions,
  mergeTurnHistory,
  normalizeRow,
  numField,
  type OpenTarget,
  parseConditionText,
  parseEntityLink,
  parseFileMentionToken,
  rankFileMentions,
  scoreFileMention,
  sourceLabel,
  spliceFileMention,
  strArrayField,
  strField,
  type TranscriptDisplayAdvancedV1,
  type TurnHistoryMergeResult,
  threadModelFromCache,
  type WatchDisplayState,
  type WatchEntityView,
  type WatchRow,
  type WatchSummary,
  watchDeliveryInstants,
  watchDisplayState,
  watchFacts,
  watchFoldKey,
  watchIsScheduled,
  watchItems,
  watchMeta,
  watchName,
  watchRowID,
} from "./index";
import * as transcriptDisplayConfigModule from "./transcriptDisplayConfig";

type EntityLinkPublicTypes =
  | ConditionSpec
  | DelegateEntityView
  | EntityIdMatch
  | EntityKind
  | EntityLinkScheme
  | EntityLinkTarget
  | EntityView
  | JobEntityView
  | JsonObject
  | OpenTarget
  | WatchDisplayState
  | WatchEntityView
  | WatchRow
  | WatchSummary;

type FileMentionPublicTypes =
  | FileMentionMatch
  | FileMentionSearchInputs
  | FileMentionSnapshot
  | FileMentionSpliceResult
  | FileMentionStore
  | FileMentionTarget
  | FileMentionToken;

// activityNodeID's parameter type is part of the package's public surface: an
// installed consumer must be able to name it. Import it from the package root
// in a type position so a missing re-export fails compilation here.
describe("protocol package root public exports", () => {
  it("re-exports the plugin compatibility warning code", () => {
    expect(packageRoot).toHaveProperty("WarningCodePluginCompatibility", "plugin_compatibility");
  });

  it("re-exports mergeTurnHistory and its result type", () => {
    const result: TurnHistoryMergeResult = mergeTurnHistory([], []);
    expect(result.turns).toEqual([]);
    expect(result.olderCoverage).toBe(false);
    expect(result.transcriptOverlap).toBe(false);
  });

  it("re-exports the type that activityNodeID's parameter uses", () => {
    const nodes: ActivityNodeLike[] = [
      { kind: "session", ref: "r1" },
      { kind: "delegate", delegateId: "d1", childRef: "r2" },
      { kind: "shell", jobId: "j1", ownerRef: "r1" },
    ];
    expect(nodes.map(activityNodeID)).toEqual(["session:r1", 'delegate:["r2","d1"]', 'job:["r1","j1"]']);
  });

  it("re-exports the transcript entity-link surface", () => {
    const typeSurface: EntityLinkPublicTypes | undefined = undefined;
    expect(typeSurface).toBeUndefined();
    expect([
      asJsonObject,
      boolField,
      buildEntityView,
      conditionSpec,
      delegateRowFields,
      entityKindOf,
      entityOpenTarget,
      findEntityIds,
      foldWatchSummaries,
      humanizeInterval,
      humanizeSeconds,
      indexActivityEntities,
      jobOwnerSessionId,
      jobRowFields,
      normalizeRow,
      numField,
      parseConditionText,
      sourceLabel,
      strArrayField,
      strField,
      watchDisplayState,
      watchFoldKey,
      watchItems,
    ]).toSatisfy((values: unknown[]) => values.every((value) => typeof value === "function"));
  });

  it("re-exports the Markdown entity link parser", () => {
    const scheme: EntityLinkScheme = "task";
    const parsed: EntityLinkTarget | undefined = parseEntityLink("task:3");
    expect(ENTITY_LINK_SCHEMES).toEqual(["job", scheme, "agent", "session"]);
    expect(isEntityLinkScheme("task:3")).toBe(true);
    expect(parsed).toEqual({ kind: "task", id: 3 });
  });

  // The watch-row API is part of the same row surface as the job/delegate/fold
  // rows. Importing the type and every helper from the package root (not the
  // module) means a future removal from index.ts fails this test at compile
  // time, which is exactly the regression the barrel gap let through.
  it("re-exports ActivityWatchRow and the watch-row helpers from the package root", () => {
    const rows = buildWatchRows([
      {
        ownerRef: "r1",
        sourceRef: "r1",
        receiverRef: "r1",
        state: "armed",
        watch: { id: "w1", source: "self", deliveries: 0, createdAt: "2026-09-12T19:00:00Z", active: true },
      },
      {
        ownerRef: "r1",
        sourceRef: "r1",
        receiverRef: "r1",
        state: "ended",
        watch: {
          id: "w2",
          source: "timer",
          deliveries: 2,
          createdAt: "2026-09-12T18:00:00Z",
          active: false,
          cadence: [{ kind: "every", seconds: 600 }],
          deliveryTimes: ["2026-09-12T19:00:01Z"],
        },
      },
    ]);
    const watched: ActivityWatchRow = rows[0]!;
    expect(watched).toMatchObject({ kind: "watch", id: watchRowID("r1", "w1"), level: 1, defaultDetailOpen: true });
    expect(watched.watch.watch.id).toBe("w1");
    expect(rows.map((row) => row.id)).toEqual([watchRowID("r1", "w1"), watchRowID("r1", "w2")]);

    const scheduled = rows[1]!.watch;
    expect(watchIsScheduled(scheduled)).toBe(true);
    expect(watchDeliveryInstants(scheduled)).toEqual([Date.parse("2026-09-12T19:00:01Z")]);
    expect(watchName(watched.watch)).toBe("w1");
    expect(typeof watchMeta(scheduled)).toBe("string");
    expect(typeof watchFacts(scheduled, Date.parse("2026-09-12T20:00:00Z"))).toBe("string");
  });

  // The local advanced block shares its base name with the wire type, so the
  // V1 suffix is what lets a consumer name it from the package root without
  // shadowing the wire export. Importing it here in a type position fails
  // compilation if index.ts stops publishing it.
  it("re-exports TranscriptDisplayAdvancedV1 from the package root", () => {
    const advanced: TranscriptDisplayAdvancedV1 = {
      roundTimings: false,
      tokenCounts: false,
      estimatedCost: false,
      systemEvents: false,
      promptEvents: false,
      hookExits: "none",
    };
    expect(advanced.hookExits).toBe("none");
  });

  // #1431: transcriptDisplayConfig advertised up to three spellings per
  // operation (encodeLocalConfig / encodeConfig / encodeLocal) and C4 mirrored
  // the module 1:1 into this barrel, so every alias had become package API.
  // Assert the removal at both surfaces a consumer can reach: a root that
  // still re-published one would advertise a second spelling, and a module
  // that still exported one would leave it importable by module path.
  it("does not publish the retired transcriptDisplayConfig aliases", () => {
    const retiredValueAliases = [
      "encodeConfig",
      "encodeLocal",
      "decodeConfig",
      "decodeLocal",
      "parseLocalConfig",
      "wireToConfig",
      "configToWire",
      "fromWireTranscriptDisplayConfig",
      "toWireTranscriptDisplayConfig",
      "wireToDefault",
      "defaultToWire",
      "wireToDefaults",
      "defaultsToWire",
      "fingerprintConfig",
      "categoryInventory",
      "migrateLegacyConfig",
      "configFromLegacyPrefs",
      "legacyPrefsFromConfig",
      "SHIPPED_DESKTOP_CONFIG",
      "SHIPPED_MOBILE_CONFIG",
      "SHIPPED_DEFAULTS",
    ];
    for (const name of retiredValueAliases) {
      expect(name in packageRoot).toBe(false);
      expect(name in transcriptDisplayConfigModule).toBe(false);
    }
  });

  // The check above can only prove a name is absent, so the canonical
  // functions it must not sweep up need the opposite assertion. toWireDefault
  // and fromWireDefault are the symmetric default-codec pair and both stay
  // exported (#1431 removed aliases, not the canonical spellings).
  it("keeps the transcript display default codec pair on the package root", () => {
    expect(typeof packageRoot.fromWireDefault).toBe("function");
    expect(typeof packageRoot.toWireDefault).toBe("function");
  });

  it("re-exports the session-cache record surface from the package root", () => {
    const record: CachedSessionRecord = {
      ref: "local:t",
      threadId: "t",
      name: "n",
      modelProvider: "p",
      model: "m",
      savedAt: 1,
      history: {
        bootGeneration: "",
        epoch: 0,
        incarnation: "i",
        length: 1,
        appliedGeneration: 1,
        issuedGeneration: 1,
        turns: [],
      },
    };
    expect(threadModelFromCache(record, 1).ref).toBe("local:t");
    expect(threadModelFromCache(record, 1).capabilities.send).toBe(false);
    expect(cachedSessionRecord(threadModelFromCache(record, 1), 2)?.history.incarnation).toBe("i");
  });

  // The reducer's package-root surface is pinned by name and kind so a split
  // of reducer.ts cannot drop or retype an export unnoticed.
  it("exports the reducer surface from the package root", () => {
    const functions = [
      "applyHistoryReadFailure",
      "applyNotification",
      "applyOverlayEndForTranscriptHandoff",
      "applyReadModel",
      "applyReadResponse",
      "cachedSessionRecord",
      "collectAuthoritativeMutationIds",
      "comparePositions",
      "copyItemTextPresence",
      "currentTranscriptState",
      "decodeCurrentTranscriptState",
      "decodeTranscriptItem",
      "encodeTranscriptItem",
      "foldWarningParams",
      "historyServingFacts",
      "hydrateThread",
      "imageSessionRouteForSession",
      "invalidateHistory",
      "isToolCallItemId",
      "isToolResultItemId",
      "issueLatestWindowRead",
      "itemIdentityMatches",
      "itemTextPresence",
      "joinWarningParts",
      "joinedReasoningParagraphs",
      "markItemIdentityOnly",
      "markItemTextOmitted",
      "mergeOlderItemPage",
      "mergeOlderItemPageWithFolds",
      "mergeTailTurns",
      "mergeTranscriptItemVersioned",
      "mergeTranscriptReaderWindow",
      "mergeTranscriptTurnVersioned",
      "mergeTurnHistory",
      "mergeTurnHistoryWithFolds",
      "notificationRoutingKey",
      "notificationTargetsThread",
      "notificationTouchesTranscript",
      "prependOlderTurns",
      "pruneBackgroundHistoryBodies",
      "readDisposition",
      "readWindowBounds",
      "resolvePendingEscalation",
      "threadModelFromCache",
      "threadModelFromCurrentState",
    ];
    for (const name of functions) {
      expect(typeof (packageRoot as Record<string, unknown>)[name], name).toBe("function");
    }
    expect(Array.isArray(packageRoot.ITEM_OMISSION_TOLERANT_FIELDS)).toBe(true);
  });

  it("re-exports the fileMention surface from the package root", () => {
    const typeSurface: FileMentionPublicTypes | undefined = undefined;
    expect(typeSurface).toBeUndefined();
    expect(FILE_MENTION_DEBOUNCE_MS).toBe(80);
    expect(FILE_MENTION_MAX_QUERY_LENGTH).toBe(256);
    expect(FILE_MENTION_DEFAULT_LIMIT).toBe(25);
    for (const fn of [
      parseFileMentionToken,
      spliceFileMention,
      scoreFileMention,
      matchFileMentionPositions,
      rankFileMentions,
      createFileMentionStore,
    ]) {
      expect(typeof fn).toBe("function");
    }
  });
});
