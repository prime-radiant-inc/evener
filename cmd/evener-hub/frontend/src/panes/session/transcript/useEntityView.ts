import type { SessionActivitySnapshot, ThreadModel } from "@evener/appwire-client";
import { type EntityView, watchFoldKey } from "@evener/appwire-client";
import { useMemo } from "react";
import { useSessionActivity } from "../../../stores/sessionActivity";
import { sessionEntityViews } from "../../../transcriptDisplay/entityViews";

function combineActivitySnapshots(
  jobsSnapshot: SessionActivitySnapshot | null,
  delegatesSnapshot: SessionActivitySnapshot | null,
  modelSessionId: string,
): SessionActivitySnapshot | null {
  if (!jobsSnapshot) return delegatesSnapshot;
  if (!delegatesSnapshot) return jobsSnapshot;
  const jobsCtx = jobsSnapshot.context;
  const delegatesCtx = delegatesSnapshot.context;
  if (jobsCtx && delegatesCtx && jobsCtx.sessionId !== delegatesCtx.sessionId) {
    if (modelSessionId && jobsCtx.sessionId === modelSessionId) return jobsSnapshot;
    return delegatesSnapshot;
  }
  const base = delegatesCtx ? delegatesSnapshot : jobsSnapshot;
  return {
    ...base,
    context: delegatesCtx ?? jobsCtx,
    delegates: delegatesSnapshot.delegates,
    jobs: jobsSnapshot.jobs,
  };
}

export function useEntityView(
  sessionRef: string,
  model: ThreadModel,
): { entities: Map<string, EntityView>; ownerRef: string; requestMoreDelegates: (() => void) | undefined } {
  const jobsActivity = useSessionActivity(sessionRef, "session", "jobs");
  const delegatesActivity = useSessionActivity(sessionRef, "subtree", "delegates");
  const watchKey = watchFoldKey(model.turns);
  const modelSessionId = (model.imageSessionId || model.threadId || "").trim();
  const snapshot = useMemo(
    () => combineActivitySnapshots(jobsActivity.snapshot, delegatesActivity.snapshot, modelSessionId),
    [jobsActivity.snapshot, delegatesActivity.snapshot, modelSessionId],
  );
  const ownerRef =
    snapshot?.context?.ref && modelSessionId && snapshot.context.sessionId === modelSessionId
      ? snapshot.context.ref
      : sessionRef;

  // watchKey represents every watch-fold input; prose-only turns changes must
  // not rebuild the shared map, while watch payload enrichment must.
  // biome-ignore lint/correctness/useExhaustiveDependencies: watchKey covers the watch-relevant subset of model.turns
  const entities = useMemo(
    () => sessionEntityViews({ sessionRef: ownerRef, snapshot, delegates: model.delegates, turns: model.turns }),
    [ownerRef, snapshot, model.delegates, watchKey],
  );

  const delegates = snapshot?.delegates;
  const canLoadMore = Boolean(delegates?.hasMore && !delegates.loading && !delegates.error && !delegates.permanent);
  const delegatesRows = delegates?.rows;
  const loadMoreDelegates = delegatesActivity.loadMore;

  // Rotate the demand callback once per completed page (delegatesRows) so any
  // mounted consumer still missing a delegate advances one cursor step even
  // when React batches loading transitions, while staying undefined on error.
  const requestMoreDelegates = useMemo(
    () =>
      canLoadMore && delegatesRows
        ? () => {
            void Promise.resolve()
              .then(() => loadMoreDelegates("delegates"))
              .catch(() => {});
          }
        : undefined,
    [canLoadMore, delegatesRows, loadMoreDelegates],
  );

  return { entities, ownerRef, requestMoreDelegates };
}
