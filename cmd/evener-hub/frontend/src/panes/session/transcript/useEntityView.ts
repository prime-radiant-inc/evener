import type { SessionActivityCollection, ThreadModel, TurnModel } from "@evener/appwire-client";
import {
  type EntityView,
  entityKindOf,
  findEntityIds,
  findEntityView,
  isParentSteer,
  isSuppressedSteeringKind,
  parseArgs,
  parseJSONObject,
  steeringNotificationFragments,
  str,
  toolJSONResult,
  watchFoldKey,
} from "@evener/appwire-client";
import { useEffect, useMemo } from "react";
import { useSessionActivity } from "../../../stores/sessionActivity";
import { sessionEntityViews } from "../../../transcriptDisplay/entityViews";

const ENTITY_COLLECTIONS: readonly SessionActivityCollection[] = ["jobs", "delegates"];

const DELEGATE_REF_TOOLS = new Set([
  "job_status",
  "job_read_output",
  "job_stop",
  "delegate_send",
  "job_send_message",
  "job_list",
  "job_watch",
]);
const ARG_DELEGATE_KEYS = ["target", "job_id", "to", "source"] as const;

function addDelegateId(value: unknown, ids: Set<string>): void {
  if (typeof value === "string" && entityKindOf(value) === "delegate") ids.add(value);
}

function addDelegateEntityIds(text: string | undefined, ids: Set<string>): void {
  if (!text?.includes("dlg_")) return;
  for (const match of findEntityIds(text)) {
    if (match.kind === "delegate") ids.add(match.id);
  }
}

function addObjectDelegateIds(value: unknown, keys: readonly string[], ids: Set<string>): void {
  if (typeof value !== "object" || value === null || Array.isArray(value)) return;
  const obj = value as Record<string, unknown>;
  for (const key of keys) addDelegateId(obj[key], ids);
}

function addRawDelegateIds(raw: unknown, ids: Set<string>): void {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) return;
  const obj = raw as Record<string, unknown>;
  addObjectDelegateIds(obj, ["id", "job_id", "delegate_id", "source"], ids);
  for (const key of ["items", "jobs", "watches"] as const) {
    const list = obj[key];
    if (!Array.isArray(list)) continue;
    for (const entry of list) addObjectDelegateIds(entry, ["id", "job_id", "source"], ids);
  }
}

function transcriptDelegateIds(turns: TurnModel[]): Set<string> {
  const ids = new Set<string>();
  for (const turn of turns) {
    for (const item of turn.items) {
      const tool = item.toolName;
      if (tool === "delegate") {
        const parsed = parseJSONObject(item.output);
        const delegateId = (parsed ? str(parsed, "delegate_id") : undefined) || item.outlineMeta?.delegate?.delegateId;
        if (delegateId) ids.add(delegateId);
      } else if (item.outlineMeta?.delegate?.delegateId) {
        addDelegateId(item.outlineMeta.delegate.delegateId, ids);
      }
      if (tool && DELEGATE_REF_TOOLS.has(tool)) {
        if (item.argumentsJSON?.includes("dlg_")) {
          addObjectDelegateIds(parseArgs(item.argumentsJSON), ARG_DELEGATE_KEYS, ids);
        }
        if ((tool === "job_status" || tool === "job_read_output") && item.output?.includes("dlg_")) {
          addObjectDelegateIds(toolJSONResult(item.output), ["id", "job_id"], ids);
        }
        addRawDelegateIds(item.raw, ids);
      }
      const suppressedSteering = item.type === "steering" && isSuppressedSteeringKind(item.steeringKind);
      if (
        item.type === "steering" &&
        !suppressedSteering &&
        item.source !== "user" &&
        item.steeringKind !== "human-note" &&
        !isParentSteer(item.source) &&
        typeof item.text === "string" &&
        item.text.includes("<delegate-notification")
      ) {
        for (const fragment of steeringNotificationFragments(item.text) ?? []) {
          if (
            fragment.kind === "notification" &&
            fragment.notification.type === "delegate" &&
            fragment.notification.delegateId
          ) {
            ids.add(fragment.notification.delegateId);
          }
        }
      }
      addDelegateEntityIds(item.description, ids);
      if (!suppressedSteering && item.type !== "commandExecution") addDelegateEntityIds(item.text, ids);
      const meta = item.outlineMeta;
      if (meta) {
        for (const text of [
          meta.summaryTarget,
          meta.summaryDetail,
          meta.jobSummary,
          meta.watchSummary,
          meta.firstSubstantiveLine,
        ]) {
          addDelegateEntityIds(text, ids);
        }
        for (const record of meta.watchRecords ?? []) addDelegateEntityIds(record.source, ids);
      }
    }
  }
  return ids;
}

export function useEntityView(sessionRef: string, model: ThreadModel): Map<string, EntityView> {
  const { snapshot, loadMore } = useSessionActivity(sessionRef, "session", ENTITY_COLLECTIONS);
  const watchKey = watchFoldKey(model.turns);

  // watchKey represents every watch-fold input; prose-only turns changes must
  // not rebuild the shared map, while watch payload enrichment must.
  // biome-ignore lint/correctness/useExhaustiveDependencies: watchKey covers the watch-relevant subset of model.turns
  const entities = useMemo(
    () => sessionEntityViews({ sessionRef, snapshot, delegates: model.delegates, turns: model.turns }),
    [sessionRef, snapshot, model.delegates, watchKey],
  );

  const delegates = snapshot?.delegates;
  const delegatesHasMore = Boolean(delegates?.hasMore);
  const canLoadMore = Boolean(delegates?.hasMore && !delegates.loading && !delegates.error && !delegates.permanent);
  const delegatesRows = delegates?.rows;

  const hasMissingDelegate = useMemo(() => {
    if (!delegatesHasMore) return false;
    for (const id of transcriptDelegateIds(model.turns)) {
      if (findEntityView(entities, "delegate", id, sessionRef) === undefined) return true;
    }
    return false;
  }, [delegatesHasMore, model.turns, entities, sessionRef]);

  useEffect(() => {
    if (!hasMissingDelegate || !canLoadMore || !delegatesRows) return;
    void Promise.resolve()
      .then(() => loadMore("delegates"))
      .catch(() => {});
  }, [hasMissingDelegate, canLoadMore, delegatesRows, loadMore]);

  return entities;
}
