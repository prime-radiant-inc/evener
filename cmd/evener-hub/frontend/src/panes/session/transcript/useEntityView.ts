import type { SessionActivitySnapshot, ThreadModel } from "@evener/appwire-client";
import { jobOwnerSessionId, watchFoldKey } from "@evener/appwire-client";
import { useCallback, useMemo, useRef, useState } from "react";
import { usePaneDocument } from "../../../shell/paneDocument";
import { useVisibleInterval } from "../../../shell/useVisibleInterval";
import { useSessionActivitySelector } from "../../../stores/sessionActivity";
import { useThreadsStore } from "../../../stores/threads";
import { type ObserveJobStatus, sessionEntityViews } from "../../../transcriptDisplay/entityViews";

// Summary replies carry a fresh context. Only the owner, tree and recovery
// fields below affect inline tools. Keep page changes for continuation demand.
function entityActivitySelector() {
  let previous: SessionActivitySnapshot | null = null;
  return (snapshot: SessionActivitySnapshot | null) => {
    const before = previous?.context;
    const after = snapshot?.context;
    if (
      previous?.jobs !== snapshot?.jobs ||
      previous?.delegates !== snapshot?.delegates ||
      before?.ref !== after?.ref ||
      before?.sessionId !== after?.sessionId ||
      before?.delegateId !== after?.delegateId ||
      before?.ancestryKnown !== after?.ancestryKnown ||
      before?.availability !== after?.availability
    ) {
      previous = snapshot;
    }
    return previous;
  };
}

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
  loadMore: ReturnType<typeof useSessionActivitySelector>["loadMore"],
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

export function useEntityView(sessionRef: string, model: ThreadModel, live = false) {
  const jobsActivity = useSessionActivitySelector(sessionRef, "session", useMemo(entityActivitySelector, []), "jobs");
  const delegatesActivity = useSessionActivitySelector(
    sessionRef,
    "subtree",
    useMemo(entityActivitySelector, []),
    "delegates",
  );
  const watchKey = useMemo(() => watchFoldKey(model.turns), [model.turns]);
  const modelSessionId = (model.imageSessionId || model.threadId || "").trim();
  // A held page owns its turns. Only the same live session can supply newer delegates.
  const delegates = useThreadsStore((state) => {
    const current = live ? state.threads.get(sessionRef) : undefined;
    return current && (current.imageSessionId || current.threadId || "").trim() === modelSessionId
      ? current.delegates
      : model.delegates;
  });
  const snapshot = useMemo(
    () => combineActivitySnapshots(jobsActivity.snapshot, delegatesActivity.snapshot, modelSessionId),
    [jobsActivity.snapshot, delegatesActivity.snapshot, modelSessionId],
  );
  const ownerRef =
    snapshot?.context?.ref && modelSessionId && snapshot.context.sessionId === modelSessionId
      ? snapshot.context.ref
      : sessionRef;

  // Watch evidence belongs to the page, independently of live delegates and jobs.
  // Prose-only changes preserve the map; enriched watch payloads replace it.
  // biome-ignore lint/correctness/useExhaustiveDependencies: watchKey covers the watch-relevant subset of model.turns
  const watches = useMemo(
    () => sessionEntityViews({ sessionRef: ownerRef, snapshot: null, turns: model.turns }),
    [ownerRef, watchKey],
  );
  const entities = useMemo(() => {
    const current = sessionEntityViews({ sessionRef: ownerRef, snapshot, delegates });
    for (const [id, watch] of watches) current.set(id, watch);
    return current;
  }, [ownerRef, snapshot, delegates, watches]);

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
