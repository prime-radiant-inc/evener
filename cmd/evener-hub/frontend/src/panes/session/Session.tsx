// The live session pane. dockview UNMOUNTS a pane's whole tree when its tab
// isn't active (see PaneHost's own comment in shell/DockHost.tsx), so every
// durable piece of state here lives in the threads store (ThreadModel,
// frameTimes) — this component's own state is limited to what may honestly
// die on a tab switch.
//
// The conversation itself — transcript, composer, live surfaces, retention —
// lives in ConversationBody, shared with the cascade's embedded columns. This
// pane is one seat for it: it supplies the pane record's lifetime, the
// pane-owned scroll view, route navigation on resume, keyboard scroll
// registration, the session menu, and the deleted/loading scaffold faces
// with their pane-only affordances (the Close button, force-stop recovery).
import { useEffect, useMemo, useState } from "react";
import { useStore } from "zustand";
import { attentionEntryOwnsReader } from "../../shell/attentionHistory";
import { conversationPaneLifetime } from "../../shell/paneLifetime";
import type { PaneProps } from "../../shell/paneRegistry";
import { navigate, paneToURL, refParam } from "../../shell/routing";
import { useRemoteHost } from "../../shell/sessionIdentity";
import { ForceStopDialog } from "../../shell/sessionMenu/ForceStopDialog";
import { StatusBar } from "../../shell/statusbar/StatusBar";
import { useIsMobile } from "../../shell/useIsMobile";
import { carryComposerSeatForPlacement, workspaceStore } from "../../shell/workspace";
import { useNavigationStore } from "../../stores/navigation/store";
import { useSessionActivitySelector } from "../../stores/sessionActivity";
import { useThreadsStore } from "../../stores/threads";
import { Button, InlineNotice, Loader, PaneScaffold, Skeleton } from "../../widgets";
import { ConversationBody, ConversationDeletedFace, type ConversationSeat } from "./ConversationBody";
import { SessionInspectionActions } from "./chrome/SessionInspectionActions";
import { RepoLocation } from "./composer/RepoLocation";
import { forceStopAndRefresh } from "./forceStop";
import styles from "./session.module.css";
import { navigationSummaryFor, resolveThreadName } from "./threadTitle";
import { openTranscript } from "./transcript/openTranscript";
import { retainedTranscriptReadView } from "./transcript/transcriptReadView";

export interface SessionPaneParams {
  ref: string;
}

export const RECOVERY_HINT_DELAY_MS = import.meta.env.MODE === "test" ? 50 : 8_000;

function SessionLoading({ sessionRef, repairing }: { sessionRef: string; repairing: boolean }) {
  const [showRecovery, setShowRecovery] = useState(false);
  const local = sessionRef.startsWith("local:");
  useEffect(() => {
    if (!local) return;
    const timer = setTimeout(() => setShowRecovery(true), RECOVERY_HINT_DELAY_MS);
    return () => clearTimeout(timer);
  }, [local]);
  return (
    <div className={styles.loading}>
      <Loader label={repairing ? "Repairing session history" : "Loading transcript"} />
      <div className={styles.loadingSkeleton} data-testid="session-loading-skeleton" aria-hidden="true">
        <Skeleton lines={4} />
      </div>
      <div aria-live="polite">
        {showRecovery && local && (
          <div data-testid="session-loading-recovery">
            <p className={styles.loadingHint}>
              If the session is unresponsive, you can stop its process to recover it.
            </p>
            <SessionForceStopRecovery sessionRef={sessionRef} />
          </div>
        )}
      </div>
    </div>
  );
}

function SessionForceStopRecovery({ sessionRef }: { sessionRef: string }) {
  const [open, setOpen] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const stop = () => {
    setError(null);
    return forceStopAndRefresh(sessionRef, setError);
  };
  return (
    <>
      <Button variant="quiet" onClick={() => setOpen(true)}>
        Force shutdown…
      </Button>
      <ForceStopDialog open={open} onClose={() => setOpen(false)} onConfirm={stop} />
      {error && <InlineNotice tone="danger">{error}</InlineNotice>}
    </>
  );
}

export default function Session({ params, paneId, focused: paneFocused }: PaneProps<SessionPaneParams>) {
  const { ref } = params;
  const isMobile = useIsMobile();
  const pane = useStore(workspaceStore, (state) =>
    state.panes.find((record) => record.id === paneId && record.type === "session" && refParam(record.params) === ref),
  );
  const lifetime = pane ? conversationPaneLifetime(pane) : null;
  const composerSource = lifetime?.composer ?? null;
  const readView = lifetime ? retainedTranscriptReadView(lifetime, ref, "session") : null;
  // Hydration and retention belong to the conversation body's claim.
  const name = useThreadsStore((state) => state.threads.get(ref)?.name);
  const cwd = useThreadsStore((state) => state.threads.get(ref)?.cwd);
  const deletedRef = useThreadsStore((state) => state.deletedRefs.has(ref));
  // #4343: a ref whose latest read answered the hub's transcriptIndexRebuilding
  // discriminant is being repaired in the background, not stalled: the
  // loading face says so. Follows the ref's reads — cleared by the next read
  // that does not fail with the code — so it never outlives the repair.
  const repairingRef = useThreadsStore((state) => state.repairingRefs.has(ref));
  const resolvedTitle = useNavigationStore((state) => resolveThreadName(ref, name, state));
  const projectName = useNavigationStore((state) => navigationSummaryFor(ref, state)?.project?.trim());

  // Same fallback chain, and same shared resolver, as DockHost's dockview
  // tab title — the live thread name wins once hydrated, else the rail's
  // tree store title, else the raw ref. Never the raw ref while the deleted
  // state is showing: the ref is the one thing about a gone session that
  // means nothing to a person reading the pane's own header.
  // Activity discovery can acquire its own background thread. Let the
  // conversation claim hydrate first so it owns the only initial read.
  const hydrated = useThreadsStore((state) => state.threads.has(ref));
  const { snapshot: agentContext } = useSessionActivitySelector(
    hydrated && !deletedRef ? ref : null,
    "session",
    (s) => s?.context,
  );
  const delegateName = agentContext?.delegateName?.trim() || undefined;
  const title = deletedRef ? "Session deleted" : (delegateName ?? resolvedTitle ?? ref);

  // Closing follows Settings.tsx's own handleClose seam exactly: navigate()
  // to "/" FIRST, then closePane. AppShell reconciles the CURRENT pathname
  // against the workspace on every pane change, so closePane alone — leaving
  // window.location.pathname on /s/{ref} — would just get this pane reopened
  // right back onto the same eternal loading state.
  function handleCloseDeleted() {
    const url = paneToURL("welcome", {});
    if (url !== null) navigate(url);
    workspaceStore.getState().closePane(paneId);
  }

  const footerCwd = deletedRef ? null : (cwd ?? null);
  const location = useMemo(() => {
    // The phone layout keeps one bottom surface, the composer: the activity
    // counts live in the top bar's Overview sheet, and the working-directory
    // line stays a desktop-line concern (a phone reads the working directory
    // and branch through that sheet's session facts), so a landscape phone
    // spends its height on content rather than chrome strips.
    if (isMobile) return undefined;
    return footerCwd === null ? null : <RepoLocation cwd={footerCwd} local={ref.startsWith("local:")} />;
  }, [footerCwd, isMobile, ref]);

  // Mobile links open standalone sessions. The recovery owner can be the
  // top-level session, whereas Open parent must move exactly one level.
  const parent = isMobile ? agentContext?.parentRef : undefined;
  const seat = useMemo<ConversationSeat>(
    () => ({
      readView,
      composerSource,
      keepViewRemount: () =>
        workspaceStore
          .getState()
          .panes.some(
            (record) =>
              record.id === paneId && record.type === "session" && (record.params as SessionPaneParams).ref === ref,
          ),
      viewFallbackId: paneId,
      focused: paneFocused,
      mountAutofocus: !attentionEntryOwnsReader(paneId, ref),
      // A resumed conversation replaces this pane's route so the workspace
      // opens the resumed session rather than leaving a stale identity.
      onResumedIdentity: (resumedRef) => {
        const url = paneToURL("session", { ref: resumedRef });
        if (url === null) return false;
        // Seat-carry: the retargeted rows keep this pane's seat as their
        // composition owner, so the resumed pane's placement takes it. The
        // superseded pane closes in the same transition - a main pane is
        // removed by its own replacement - so the carried seat is never held
        // live by two panes, and this pane's retained state closing early is
        // the approved cost of the shape.
        const pane = workspaceStore.getState().panes.find((record) => record.id === paneId);
        if (pane) {
          carryComposerSeatForPlacement(resumedRef, pane.composerSeatId ?? pane.id);
          if (pane.slot !== "main") workspaceStore.getState().closePane(paneId);
        }
        navigate(url, { replace: true });
        return true;
      },
      keyboardScrollPaneId: paneId,
      sessionMenu: true,
      mobileAgent: parent ? { parentRef: parent, canonicalRef: agentContext?.ref } : undefined,
      openParent: parent ? () => openTranscript(parent) : undefined,
    }),
    [readView, composerSource, paneId, paneFocused, ref, parent, agentContext?.ref],
  );

  const host = useRemoteHost(ref);
  const scaffold = {
    host,
    paneId,
    focused: paneFocused,
    scaffoldMarker: `session:${ref}`,
    projectName: deletedRef ? undefined : projectName,
    title,
    edgeFooter: isMobile ? undefined : (
      <StatusBar
        sessionRef={ref}
        agentTreeRef={agentContext?.parentRef && agentContext.rootRef !== agentContext.ref ? agentContext.rootRef : ref}
        paneId={paneId}
        leading={location}
      />
    ),
  };

  return (
    <ConversationBody
      ref={ref}
      seat={seat}
      render={({ state, content, footer, cadence }) => {
        // The deleted surface outranks any cached model: a durably deleted
        // target can never hydrate a fresh one, and its last cached snapshot
        // is stale.
        if (state === "deleted") {
          return (
            <PaneScaffold {...scaffold} footer={footer}>
              <ConversationDeletedFace
                hint="Its transcript is gone. You can close this pane."
                action={
                  <Button variant="quiet" onClick={handleCloseDeleted}>
                    Close
                  </Button>
                }
              />
            </PaneScaffold>
          );
        }
        if (state === "loading") {
          return (
            <PaneScaffold {...scaffold}>
              <SessionLoading key={ref} sessionRef={ref} repairing={repairingRef} />
            </PaneScaffold>
          );
        }
        return (
          <PaneScaffold
            {...scaffold}
            focusSelector='[data-composer] [role="textbox"]'
            cadence={cadence}
            actions={
              isMobile ? undefined : <SessionInspectionActions sessionRef={ref} paneId={paneId} ownerName={title} />
            }
            footer={footer}
          >
            {content}
          </PaneScaffold>
        );
      }}
    />
  );
}
