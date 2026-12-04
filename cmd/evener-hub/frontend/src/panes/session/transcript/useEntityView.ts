import type { SessionActivityCollection, ThreadModel, TurnModel } from "@evener/appwire-client";
import {
  type EntityView,
  findEntityView,
  isParentSteer,
  isSuppressedSteeringKind,
  parseJSONObject,
  steeringNotificationFragments,
  str,
  watchFoldKey,
} from "@evener/appwire-client";
import { useEffect, useMemo } from "react";
import { useSessionActivity } from "../../../stores/sessionActivity";
import { sessionEntityViews } from "../../../transcriptDisplay/entityViews";

const ENTITY_COLLECTIONS: readonly SessionActivityCollection[] = ["jobs", "delegates"];

function transcriptDelegateIds(turns: TurnModel[]): Set<string> {
  const ids = new Set<string>();
  for (const turn of turns) {
    for (const item of turn.items) {
      if (item.toolName === "delegate") {
        const parsed = parseJSONObject(item.output);
        const delegateId = (parsed ? str(parsed, "delegate_id") : undefined) || item.outlineMeta?.delegate?.delegateId;
        if (delegateId) ids.add(delegateId);
        continue;
      }
      if (
        item.type === "steering" &&
        item.source !== "user" &&
        item.steeringKind !== "human-note" &&
        !isParentSteer(item.source) &&
        !isSuppressedSteeringKind(item.steeringKind) &&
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
  const delegatesLoading = Boolean(delegates?.loading);
  const delegatesError = delegates?.error ?? null;
  const delegatesPermanent = Boolean(delegates?.permanent);
  const delegatesRows = delegates?.rows;

  const hasMissingDelegate = useMemo(() => {
    if (!delegatesHasMore) return false;
    for (const id of transcriptDelegateIds(model.turns)) {
      if (findEntityView(entities, "delegate", id, sessionRef) === undefined) return true;
    }
    return false;
  }, [delegatesHasMore, model.turns, entities, sessionRef]);

  useEffect(() => {
    if (!hasMissingDelegate || !delegatesHasMore || delegatesLoading || delegatesError || delegatesPermanent) return;
    if (!delegatesRows) return;
    void Promise.resolve()
      .then(() => loadMore("delegates"))
      .catch(() => {});
  }, [
    hasMissingDelegate,
    delegatesHasMore,
    delegatesLoading,
    delegatesError,
    delegatesPermanent,
    delegatesRows,
    loadMore,
  ]);

  return entities;
}
