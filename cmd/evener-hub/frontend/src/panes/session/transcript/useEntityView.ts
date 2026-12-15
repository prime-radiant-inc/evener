import type { SessionActivitySnapshot, ThreadModel } from "@evener/appwire-client";
import { jobOwnerSessionId, watchFoldKey } from "@evener/appwire-client";
import { useCallback, useMemo, useRef, useState } from "react";
import { usePaneDocument } from "../../../shell/paneDocument";
import { useVisibleInterval } from "../../../shell/useVisibleInterval";
import { useSessionActivity } from "../../../stores/sessionActivity";
import { type ObserveJobStatus, sessionEntityViews } from "../../../transcriptDisplay/entityViews";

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

// Each completed page gives mounted rows one new chance to ask for the next.
// The store combines same-turn demand before it starts the cursor read.
function useNextPage(
  snapshot: SessionActivitySnapshot | null,
  resource: "delegates" | "jobs",
  loadMore: ReturnType<typeof useSessionActivity>["loadMore"],
) {
  const page = snapshot?.[resource];
  const rows = page?.hasMore && !page.loading && !page.error && !page.permanent ? page.rows : undefined;
  return useMemo(() => {
    if (!rows) return undefined;
    return () => {
      void loadMore(resource);
    };
  }, [rows, resource, loadMore]);
}

export function useEntityView(sessionRef: string, model: ThreadModel) {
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

  const requestMoreDelegates = useNextPage(snapshot, "delegates", delegatesActivity.loadMore);
  const requestMoreJobs = useNextPage(snapshot, "jobs", jobsActivity.loadMore);
  const liveStrips = useRef(new Map<symbol, string>());
  const [sampling, setSampling] = useState(false);
  const sessionId = snapshot?.context?.sessionId;
  const observeJobStatus = useCallback<ObserveJobStatus>(
    (id, state) => {
      if (state === "missing") {
        if (sessionId && jobOwnerSessionId(id) === sessionId) requestMoreJobs?.();
        return;
      }
      const strip = Symbol();
      liveStrips.current.set(strip, id);
      setSampling(true);
      return () => {
        liveStrips.current.delete(strip);
        if (!liveStrips.current.size) setSampling(false);
      };
    },
    [sessionId, requestMoreJobs],
  );
  // Start and finish invalidate the list. Output alone changes quiet time
  // without an invalidation, so only mounted live strips need a sample.
  useVisibleInterval(
    () => jobsActivity.sampleJobs(new Set(liveStrips.current.values())),
    30_000,
    sampling,
    usePaneDocument(),
  );
  return { entities, ownerRef, requestMoreDelegates, observeJobStatus };
}
