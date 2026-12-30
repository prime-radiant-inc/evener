import {
  configFingerprint,
  createTranscriptProjector,
  formatQuoteBlock,
  type HarnessDiagnosticReport,
  harnessDiagnosticOf,
  harnessFailedTitle,
  needsHarnessReconnect,
  resolveEffectiveConfig,
  sessionActionError,
  type ThreadHistoryItemsFetchResponse,
  type ThreadItemPosition,
} from "@evener/appwire-client";
import {
  type CSSProperties,
  type ReactNode,
  useCallback,
  useContext,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { useStore } from "zustand";
import { chromeStore, ReaderHeaderPinContext } from "../../shell/chromeStore";
import { focusedSessionRef } from "../../shell/focusedSession";
import { useOptionalNeedsYouController } from "../../shell/NeedsYouProvider";
import { usePaneVisible } from "../../shell/paneVisibility";
import { navigate, paneToURL, refParam } from "../../shell/routing";
import { openSessionByRef } from "../../shell/sessionPlacement";
import { cadenceStateFor } from "../../shell/sessionStatus";
import { useIsMobile } from "../../shell/useIsMobile";
import { requestPaneFocus, workspaceStore } from "../../shell/workspace";
import { controlsFor } from "../../stores/liveControls";
import { navigationStore } from "../../stores/navigation/store";
import {
  currentTranscriptCachePort,
  outlineCacheKey,
  transcriptCacheHubScope,
} from "../../stores/outlineTranscriptSync";
import { usePrefsStore } from "../../stores/prefs";
import { ownerHandoffRef } from "../../stores/recoveryFence";
import { threadsStore, useOutlineHydrator, useThreadsStore } from "../../stores/threads";
import { useTopNotesExpanded } from "../../stores/topNotes";
import { transcriptDisplayStore, useTranscriptDisplayStore } from "../../stores/transcriptDisplay";
import { useThreadClaim } from "../../stores/useThreadModel";
import { getWiredClient } from "../../stores/wiredClient";
import {
  Button,
  Cadence,
  type CadenceState,
  EmptyState,
  InlineNotice,
  useToasts,
  type VirtualListHandle,
  VisuallyHidden,
} from "../../widgets";
import { useOwnedDocument } from "../../widgets/internal/useOwnedDocument";
import { HarnessDiagnosticNotice } from "../harness/HarnessDiagnosticNotice";
import { withMissingDetail } from "../spawn/startThread";
import { zoomPaneCoversConversation } from "../zoom/cascadeCoverage";
import { MobileAgentBar } from "../zoom/SiblingControls";
import { useACPPermissionCard } from "./ACPPermissionCard";
import { SessionChrome } from "./chrome/SessionChrome";
import { TopNotesPanel } from "./chrome/TopNotesPanel";
import { ColdStartSkeleton, useColdStartSkeleton } from "./coldStart";
import { AskDock, AskDockAnnouncements, useAskDockActivationEpoch, useAskDockPending } from "./composer/askDock";
import { Composer } from "./composer/Composer";
import { useLandscapePhoneLayout } from "./composer/narrowComposer";
import {
  useBlockedMessageEntries,
  useCanceledMessageEntries,
  useEditablePendingMutationIds,
  usePendingMessages,
  usePendingTurnEntries,
  useRecoveryMessageEntries,
} from "./composer/queue/pendingTurnsStore";
import { useActiveRecoveryIds } from "./composer/queueRowInsert";
import { requestQuoteInsert } from "./composer/quoteInsert";
import type { ComposerSourceState } from "./composer/sourceState";
import { type ComposerSubmission, useBuiltinSubmission } from "./composer/useBuiltinSubmission";
import { FindBar } from "./find/FindBar";
import { useFindInSession } from "./find/useFindInSession";
import { NOW_TICK_MS, SessionNowContext, useNowTick, useSessionNow } from "./liveness";
import { useMarkSessionSeenOnOpen } from "./markSeen";
import { NextNeedsYou, useNextNeedsYouMount } from "./NextNeedsYou";
import { withoutActiveRecoveries } from "./pending/pendingMessageLiveEdge";
import { CanSkipDecision } from "./SkipDecision";
import styles from "./session.module.css";
import { useHydratedThreadModel } from "./transcript/bodyHydration";
import { LivenessLine } from "./transcript/flow/LivenessLine";
import { LoadOlderRow } from "./transcript/flow/LoadOlderRow";
import { NewContentPill, newContentPillVisible } from "./transcript/flow/NewContentPill";
import { unseenOpeningTurnId, useSeenDivider } from "./transcript/flow/useSeenDivider";
import { useTranscriptScroll } from "./transcript/flow/useTranscriptScroll";
import { useTranscriptScrollKeys } from "./transcript/flow/useTranscriptScrollKeys";
import { HeldSteerAnnouncements } from "./transcript/messages/HeldSteerAnnouncements";
import { PendingRowStack, useHeldSteerEpoch } from "./transcript/messages/PendingRowStack";
import { SelectionQuote } from "./transcript/SelectionQuote";
import { createStreamSettlementMap } from "./transcript/stableEntryKey";
import {
  TranscriptBody,
  transcriptFirstRowIndexForTurn,
  transcriptSeenDividerRowIndex,
  transcriptSourceTurnRowIndexesForRows,
  visiblePosition,
} from "./transcript/TranscriptBody";
import { TranscriptDetailControl } from "./transcript/TranscriptDetailControl";
import { SnapshotSession } from "./transcript/tools/SnapshotWorkspace";
import { SandboxEscalationOwner, SandboxEscalationRail } from "./transcript/tools/sandboxEscalation";
import type { TranscriptReadView } from "./transcript/transcriptReadView";
import { createTranscriptAnchorPlanner, createTranscriptRowPlanner } from "./transcript/transcriptRows";
import { isDormantTranscript } from "./transcript/transcriptVisibility";
import { useTranscript } from "./transcript/useTranscript";
import { useConversationIdentity } from "./useConversationIdentity";

/* The conversation's two terminal faces, shared by the session pane and the
 * cascade column so both seats word and reason a session the same way. Each
 * seat adds what it owns: the pane its Close affordance and fuller hint. A
 * loading face carries no pane-only recovery control, so it stays with the
 * seat that can offer one. */
export function ConversationDeletedFace({
  hint = "Its transcript is gone.",
  action,
}: {
  hint?: string;
  action?: ReactNode;
}) {
  return <EmptyState title="This session was deleted" hint={hint} reason="deleted" action={action} />;
}

/* A transcript the hub reported it cannot serve, with the shared
 * session-action sentence every action error uses. */
export function ConversationUnavailableFace({ error }: { error: unknown }) {
  return (
    <EmptyState
      title="Transcript unavailable"
      reason="unavailable"
      hint={sessionActionError("Couldn't load transcript", error)}
    />
  );
}

// A conversation rendered in a seat. The session pane is one seat; a drilled
// cascade column is another. The seat supplies what the conversation cannot
// derive from its ref alone, and owns its own frame: the pane's scaffold and
// its deleted/loading faces, or the column's chrome and scoped explanations.
export interface ConversationSeat {
  mobileAgent?: { parentRef: string; canonicalRef?: string };
  openParent?: () => void;
  // Scroll-position retention: the pane's own read view, or a column's
  // retained cascade view.
  readView: TranscriptReadView | null;
  // Composer state for this conversation: the pane lifetime's source, or a
  // column's retained per-ref state. Null hides the composer.
  composerSource: ComposerSourceState | null;
  // Whether the seat still renders this conversation — the scroll
  // coordinator's remount gate. The pane checks its own record; a column
  // checks its readability.
  keepViewRemount(): boolean;
  // Identity for the scroll view and pane-scoped plumbing when no read view
  // exists: the hosting pane's id.
  viewFallbackId: string;
  // Whether the seat's frame is focused: pane focus, or a readable column.
  focused: boolean;
  // Seat-level policy for mount autofocus, independent of the shared editor.
  mountAutofocus?: boolean;
  // A resumed conversation continues under a new ref. A pane replaces its
  // route; a cascade column lets its own reconciliation replace the scope in
  // place. The draft always carries to the resumed identity first. The
  // callback reports whether the frame applied the change: the identity is
  // acknowledged only then, so a rejected replacement retries on the next
  // seat change instead of being lost.
  onResumedIdentity?(resumedRef: string): boolean | undefined;
  // The pane whose focus gates this seat's keyboard scroll: the pane's own
  // id, or the host pane's id for the cascade's active leaf column. Null on
  // every other column - the dispatcher runs same-action handlers in
  // registration order until one accepts, so a second registration under
  // the host pane's id would hand every scroll key to whichever column
  // mounted first.
  keyboardScrollPaneId: string | null;
  // The session menu belongs to the conversation pane; a cascade column's
  // chrome owns its actions.
  sessionMenu?: boolean;
}

export interface ConversationParts {
  state: "deleted" | "loading" | "live";
  content: React.ReactNode;
  footer: React.ReactNode;
  cadence: React.ReactNode;
}

// Whether a workspace view other than `exceptPaneId` still retains `ref` and so
// still has to follow a resume published for it: a session pane naming the ref
// in its params, or a cascade pane whose path covers it. The seat's own hosting
// pane is excluded — a cascade column replaces its whole path in place, so its
// interior scopes are handled with it — and a ref left with no other view is the
// ordinary single-view case, cleared as before.
export function otherRetainedViewOf(ref: string, exceptPaneId: string): boolean {
  return workspaceStore.getState().panes.some((pane) => {
    if (pane.id === exceptPaneId) return false;
    if (pane.type === "session") return refParam(pane.params) === ref;
    return zoomPaneCoversConversation(pane, ref);
  });
}

// The live conversation for one ref: transcript, composer, live surfaces and
// their retention. One implementation, two seats. The deleted and loading
// faces stay with the seat — the shell callback branches on `state` and
// renders its own face — because the pane's faces carry pane-only affordances
// (the Close button, the force-stop recovery) the column must not inherit.
export function ConversationBody({
  ref,
  seat,
  render,
}: {
  ref: string;
  seat: ConversationSeat;
  render: (parts: ConversationParts) => React.ReactNode;
}) {
  useThreadClaim(ref, seat.readView ?? undefined);

  // A child can own the route while its parent stays visible. Keep the
  // parent's placement even when a question replaces the composer menu.
  const visible = usePaneVisible();
  useEffect(() => {
    if (visible) return navigationStore.getState().retainLocation(ref);
  }, [visible, ref]);

  // Opening a conversation marks its session seen on the hub, so the
  // session's unseen dot clears on the phone too.
  useMarkSessionSeenOnOpen(ref);

  // Identity follow-up for a store-driven resume: the transcript is already
  // hydrated under the new ref (the driver's refreshThread). The draft
  // carries to the resumed identity in every seat; the seat then decides
  // whether its frame follows the new ref (a pane route) or lets cascade
  // reconciliation replace the scope in place. One ref can be retained by more
  // than one view at once — an ordinary pane and a cascade column embedding it,
  // or a collapsed column in another cascade — and dockview unmounts an inactive
  // pane's whole tree, so the notification is consumed only once no OTHER
  // retained view of `ref` still has to follow: an inactive view reads the
  // surviving entry on its next mount instead of reopening on the superseded
  // identity.
  useConversationIdentity(ref, {
    replace: (resumedRef) => seat.onResumedIdentity?.(resumedRef) !== false,
    hasOtherReaders: (sourceRef) => otherRetainedViewOf(sourceRef, seat.viewFallbackId),
  });

  const renderParts = (parts: ConversationParts) =>
    render({
      ...parts,
      footer: parts.state !== "live" && seat.sessionMenu ? <UnavailablePresentationControl /> : parts.footer,
    });
  return (
    <SandboxEscalationOwner key={ref} sessionRef={ref}>
      <StandardConversationBody ref={ref} seat={seat} render={renderParts} />
    </SandboxEscalationOwner>
  );
}

function UnavailablePresentationControl() {
  const [open, setOpen] = useState(false);
  const layout = useTranscriptDisplayStore((state) => state.viewport);
  return (
    <>
      <Button variant="quiet" onClick={() => setOpen(true)}>
        Conversation display
      </Button>
      <TranscriptDetailControl
        open={open}
        onClose={() => setOpen(false)}
        layout={layout}
        onEditHubDefaults={() => {
          const url = paneToURL("settings", { section: "transcript" });
          if (url !== null) navigate(url);
        }}
      />
    </>
  );
}

// Whether the conversation `ref`, seated under `paneId`, is the one the
// keyboard is in: a focused session pane showing it, or a focused cascade
// whose active leaf is it.
function holdsKeyboard(
  state: Pick<ReturnType<typeof workspaceStore.getState>, "panes" | "focusedPaneId">,
  paneId: string | null,
  ref: string,
): boolean {
  const focusedPane = state.panes.find((item) => item.id === state.focusedPaneId);
  if (!focusedPane || focusedPane.id !== paneId) return false;
  if (focusedPane.type === "session") return refParam(focusedPane.params) === ref;
  return focusedSessionRef() === ref;
}

function StandardConversationBody(props: {
  ref: string;
  seat: ConversationSeat;
  render(parts: ConversationParts): React.ReactNode;
}) {
  if (props.seat.composerSource === null) return <LiveConversationBody {...props} />;
  return <WithComposerSubmission {...props} source={props.seat.composerSource} />;
}

function WithComposerSubmission({
  source,
  ...props
}: {
  ref: string;
  seat: ConversationSeat;
  render(parts: ConversationParts): React.ReactNode;
  source: ComposerSourceState;
}) {
  const submission = useBuiltinSubmission(source, props.seat.viewFallbackId);
  return <LiveConversationBody {...props} submission={submission} />;
}

function LiveConversationBody({
  ref,
  seat,
  render,
  submission,
}: {
  ref: string;
  seat: ConversationSeat;
  render(parts: ConversationParts): React.ReactNode;
  submission?: ComposerSubmission;
}) {
  const virtualListRef = useRef<VirtualListHandle>(null);
  const transcriptContainerRef = useRef<HTMLDivElement>(null);
  const paneVisible = usePaneVisible();
  // A dormant conversation renders the empty surface instead of the transcript
  // subtree, so the transcript container never mounts and its ref stays null -
  // which resolves to the opener's document. Find would then install its
  // dispatcher on the wrong window and the chord would not open in a popout.
  // The pane publishes its own document whether or not the transcript mounts,
  // so prefer that registration whenever the container is absent.
  const mountedDocument = useOwnedDocument(transcriptContainerRef);
  const paneDocument = useStore(chromeStore, (s) => s.paneDocuments.get(seat.viewFallbackId) ?? null);
  const ownerDocument = transcriptContainerRef.current === null ? (paneDocument ?? mountedDocument) : mountedDocument;
  const {
    model,
    tail,
    hasOlder,
    olderPageKey,
    readerActive,
    loadOlder,
    loadingOlder,
    olderReadInFlight,
    loadOlderReportingError,
    olderError,
    newerFailure,
    olderPermanent,
    cancelOlder,
    findOlder,
    findWindow,
    cancelFindOlder,
    onVisiblePosition,
    returnToLive,
    hasNewer,
  } = useTranscript(ref, seat.readView, ownerDocument);
  const deletedRef = useThreadsStore((s) => s.deletedRefs.has(ref));
  const restartPending = useThreadsStore((s) => s.restartBlockingObligations.has(ref));
  const mutationStateAuthoritative = useThreadsStore((s) => s.mutationAuthorityRefs.has(ref));
  const isMobile = useIsMobile();
  const landscapePhone = useLandscapePhoneLayout();
  const notesExpanded = useTopNotesExpanded(ref);

  // While any question batch is pending, the answering surface is the
  // transcript's trailing row below (scrollable content, not the footer).
  const askPending = useAskDockPending(ref);
  const askEpoch = useAskDockActivationEpoch(ref);
  const acpPermission = useACPPermissionCard(ref, model?.pendingAcpPermissions?.[0]);
  const approvalPending = (model?.pendingEscalations.length ?? 0) > 0;
  // Editing is an in-progress IME composition, reported by the composer.
  // Editor focus never hides the floating control: a session open autofocuses
  // the composer. Draft content alone never hides it either.
  const [editingState, setEditingState] = useState<{ ref: string; value: boolean }>({ ref, value: false });
  const editing = editingState.ref === ref && editingState.value;
  const handleEditingChange = useCallback((value: boolean) => setEditingState({ ref, value }), [ref]);
  const [overlayHeight, setOverlayHeight] = useState(0);
  const handleOverlayHeightChange = useCallback(
    (height: number) => setOverlayHeight((current) => (current === height ? current : Math.max(0, height))),
    [],
  );
  // The height of the chrome the phone floats over the transcript: the footer
  // holding the composer and its notices. The reserve that lifts the floating
  // controls is sized from it (session.module.css --floating-chrome-height), so
  // a staged attachment strip or a grown draft moves the controls with the
  // composer instead of leaving them underneath it. Null until measured: the
  // stylesheet's own fallback is the reserve for that first frame.
  const [chromeHeight, setChromeHeight] = useState<number | null>(null);
  const footerRef = useRef<HTMLDivElement>(null);
  // The footer (and its ref) exists only while the live surface renders; the
  // effect must run again when a loading surface hands it back a footer.
  const footerPresent = !deletedRef && model !== undefined;
  useLayoutEffect(() => {
    const node = footerRef.current;
    if (!footerPresent || !isMobile || node === null) {
      setChromeHeight(null);
      return;
    }
    const measure = () => setChromeHeight(node.getBoundingClientRect().height);
    measure();
    // jsdom has no ResizeObserver; the mount measurement above is the whole
    // behavior there.
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(node);
    return () => observer.disconnect();
  }, [footerPresent, isMobile]);
  // On phones, a linked session can cover the main pane retained for Back.
  // Desktop keeps the queue on main even when another pane has focus.
  const attentionOwner = useStore(workspaceStore, (state) => {
    const main = state.panes.find((p) => p.slot === "main");
    if (seat.mobileAgent) return false;
    if (isMobile || !main) return holdsKeyboard(state, seat.keyboardScrollPaneId, ref);
    if (main.id !== seat.keyboardScrollPaneId) return false;
    return main.type === "session" ? refParam(main.params) === ref : holdsKeyboard(state, main.id, ref);
  });
  useEffect(() => {
    if (!attentionOwner) setOverlayHeight(0);
  }, [attentionOwner]);
  const pendingDecision = Boolean(askPending || approvalPending || acpPermission);

  const attentionHidden = editing || pendingDecision;
  // Production panes borrow the shell's shared owner; a bare conversation
  // fixture outside AppShell has no floating control. The mount flag is one
  // subscribed boolean (see useNextNeedsYouMount), so queue churn re-renders
  // the small control, not this whole pane.
  const hasWaitingSession = useNextNeedsYouMount(ref, editing);
  const canSkip = isMobile && attentionOwner && pendingDecision && hasWaitingSession;
  const pendingEntries = usePendingTurnEntries(ref);
  const blockedRows = useBlockedMessageEntries(ref);
  const canceledRows = useCanceledMessageEntries(ref);
  const recoveryRows = useRecoveryMessageEntries(ref);
  // The waiting family's own fact: a Send that queued while the session
  // needs recovery is settled undelivered work, not a live composition - it
  // mounts the trailing row through the read-only states, or its Edit and
  // Remove controls would be reachable from nowhere if the resume stalls.
  const editableRows = useEditablePendingMutationIds(ref);
  // Spec §1's live gate, complete: the read-only status family, plus the two
  // fence marks that can hold a session read-only while its status still
  // reads active/idle.
  const heldSurfaceLive =
    model !== undefined &&
    model.resumeRequired !== true &&
    !restartPending &&
    !HELD_SURFACE_OFF_STATUSES.has(model.status.type);
  // The new-content pill's arrival edge counts the visible pending
  // MESSAGES, not this client's pending entries: the reconcile excludes
  // identities the daemon's queue reflects, so an entries-keyed epoch never
  // fired for a queue row another client queued (issue #6363). This is the
  // same visible set the stack renders - the projection minus the live
  // recovery composition, which is already on screen as the composition
  // under edit.
  const heldMessages = usePendingMessages(ref);
  // The union of every pane's live composition (the same set the stack
  // excludes rows by): a sibling pane's activation is never an arrival
  // here, because the row it took up stays invisible in this pane's
  // visible set both before and after.
  const heldVisibleMessages = withoutActiveRecoveries(heldMessages, useActiveRecoveryIds(ref));
  const heldEpoch = useHeldSteerEpoch(ref, heldVisibleMessages, heldSurfaceLive);
  // The full pending set decides the trailing row: held steers, in-flight
  // sends, queued rows, and the durable failure families all render as
  // transcript rows now (the one-rendering rule), so the row mounts for any
  // of them. The live gate applies to the live-composition families only -
  // the steering-ghost spec's §1 rule for steers and the in-flight sends
  // that share its surface. The durable families (blocked, canceled,
  // refused recovery, the daemon's queue) render regardless of session
  // status: they are settled facts about the user's undelivered work, and
  // the retired footer strip showed them through ended/closed/notLoaded
  // and restartRequired sessions - hiding their Retry/Edit on those states
  // would leave the work reachable from nowhere. Input a shut-down session
  // accepted and never ran is settled in the same way: this row is the only
  // thing that says it is still waiting.
  const pendingRowsVisible =
    (heldSurfaceLive && pendingEntries.length > 0) ||
    pendingEntries.some((entry) => entry.state === "held") ||
    blockedRows.length > 0 ||
    canceledRows.length > 0 ||
    recoveryRows.length > 0 ||
    editableRows.size > 0 ||
    (model?.queue?.depth ?? 0) > 0;
  const trailingRow =
    askPending || approvalPending || acpPermission || pendingRowsVisible || overlayHeight > 0
      ? {
          id: "live-edge",
          content: (
            <>
              <CanSkipDecision.Provider value={canSkip}>
                {approvalPending && <SandboxEscalationRail sessionRef={ref} />}
                {acpPermission}
                {askPending && <AskDock ref={ref} paneId={seat.viewFallbackId} />}
              </CanSkipDecision.Provider>
              {pendingRowsVisible && <PendingRowStack ref={ref} paneId={seat.viewFallbackId} />}
              {overlayHeight > 0 && (
                <div data-testid="transcript-end-clearance" aria-hidden="true" style={{ height: overlayHeight }} />
              )}
            </>
          ),
        }
      : undefined;

  const displayViewport = useStore(transcriptDisplayStore, (state) => state.viewport);
  const displayLocal = useStore(transcriptDisplayStore, (state) => state.local[displayViewport]);
  const displayHub = useStore(transcriptDisplayStore, (state) => state.hub[displayViewport]);
  const displayConfig = useMemo(
    () => resolveEffectiveConfig({ local: displayLocal, hub: displayHub, layout: displayViewport }),
    [displayHub, displayLocal, displayViewport],
  );
  const hydrator = useOutlineHydrator(ref);
  const hydratedModel = useHydratedThreadModel(model, hydrator);
  // One projector per mounted conversation, so a streamed delta reuses the
  // derivation it already paid for: only the streaming turn is re-projected
  // (see createTranscriptProjector). A projector holds its last model, so it
  // must not be shared across conversations.
  const projector = useMemo(() => createTranscriptProjector(), []);
  const projection = useMemo(
    () => (hydratedModel ? projector.project(hydratedModel, displayConfig) : undefined),
    [projector, hydratedModel, displayConfig],
  );
  // A capture made while a reply was streaming names the stream slot; the
  // recorded reply it became is what the restored rows carry.
  // biome-ignore lint/correctness/useExhaustiveDependencies: a new session must start with a fresh settlement map even though the factory takes no arguments
  const settlement = useMemo(() => createStreamSettlementMap(), [ref]);
  const projectionEntries = useMemo(() => projection?.turns.flatMap((turn) => turn.entries) ?? [], [projection]);
  // One reconcile per projection, shared with the body: its disclosure
  // migrations are what a settled stream's expansion follows, and a second
  // reconcile of the same map could only report an empty set.
  const settlementMigrations = useMemo(
    () => settlement.reconcile(projectionEntries).migratedDisclosures,
    [settlement, projectionEntries],
  );
  // The seen divider is its own row (transcriptRows.ts), so the boundary has
  // to be known before the row list is built - and the same boundary the body
  // is handed, or the list it scrolls to would not contain the marker.
  const seenBoundary = useSeenDivider(ref, model, tail);
  const dividerTurnId = seenBoundary.dividerTurnId ?? undefined;
  // biome-ignore lint/correctness/useExhaustiveDependencies: release the previous session's retained rows on a ref change
  const planRows = useMemo(createTranscriptRowPlanner, [ref]);
  const renderRows = useMemo(
    () => (projection ? planRows(projection, dividerTurnId, displayConfig) : []),
    [planRows, projection, dividerTurnId, displayConfig],
  );
  // biome-ignore lint/correctness/useExhaustiveDependencies: release the previous session's retained anchors on a ref change
  const planAnchors = useMemo(createTranscriptAnchorPlanner, [ref]);
  const anchorEntries = useMemo(() => planAnchors(renderRows), [planAnchors, renderRows]);
  const sourceTurnRowIndexes = useMemo(() => transcriptSourceTurnRowIndexesForRows(renderRows), [renderRows]);
  const preparedView = useMemo(
    () =>
      projection
        ? {
            projection,
            rows: renderRows,
            anchorEntries,
            seenDividerTurnId: dividerTurnId,
            settlement,
            settlementMigrations,
          }
        : undefined,
    [projection, renderRows, anchorEntries, dividerTurnId, settlement, settlementMigrations],
  );

  const openAtUnreadReplies = usePrefsStore((state) => state.openAtUnreadReplies);
  // Disclosures follow the review across pane lifetimes. Standalone
  // transcript readers keep independent controls.
  const reviewScope = seat.readView?.reviewScope ?? seat.readView?.id ?? seat.viewFallbackId;
  const retainedCapture = seat.readView?.getCapture();
  const openingTurnId = unseenOpeningTurnId(
    seenBoundary,
    {
      thread: model,
      askDockPending: askPending,
      retained: retainedCapture,
    },
    openAtUnreadReplies,
  );
  const openAtRow = useMemo(() => {
    if (openingTurnId === null) return -1;
    // The divider row is the landing's own row, so it stays reachable even
    // when a tall opening prompt pushes it outside overscan; the turn's first
    // row is the fallback for a turn with no divider.
    const divider = transcriptSeenDividerRowIndex(renderRows, openingTurnId);
    return divider >= 0 ? divider : transcriptFirstRowIndexForTurn(renderRows, openingTurnId);
  }, [renderRows, openingTurnId]);
  // A capture that was following the end asks for the end again; the unseen
  // reply replaces that request, so the two never both place the reader.
  const initialViewCapture = openAtRow >= 0 ? undefined : retainedCapture;

  const announcementSequence = useRef(0);
  const [viewAnnouncement, setViewAnnouncement] = useState({ text: "", key: 0 });
  const flow = useTranscriptScroll({
    ref,
    viewId: seat.readView?.id ?? seat.viewFallbackId,
    keepViewRemount: seat.keepViewRemount,
    model,
    tail,
    listRef: virtualListRef,
    initialViewCapture,
    openAtRow: openAtRow >= 0 ? openAtRow : undefined,
    onReaderIntent: seat.readView?.supersedePositioning,
    onReaderMovement: seat.readView?.syncPositioningMovement,
    loadOlder,
    cancelOlder,
    viewKey: configFingerprint(displayConfig),
    anchorEntries,
    firstRenderedPosition: visiblePosition(renderRows, 0, "first"),
    settlement,
    // The synthetic rows are real virtual rows, so every end-targeted scroll
    // path must count them or it lands short: the trailing row when present,
    // and the end inset row whenever any content exists (the phone's
    // floating-composer reserve, always the list's last row - an empty
    // transcript keeps zero rows).
    renderedRowCount:
      renderRows.length +
      (trailingRow !== undefined ? 1 : 0) +
      (renderRows.length > 0 || trailingRow !== undefined ? 1 : 0),
    sourceTurnRowIndexes,
    // An ask batch completing changes no turn/item shape: without this
    // signal a scrolled-away reader would get no new-content pill.
    askDockPending: askPending,
    askDockActivationEpoch: askEpoch,
    pendingRowsVisible,
    heldEpoch,
    hasNewer,
    returnToLive,
  });
  // Find shares the transcript's rows, its scroll owner and its paging owner.
  // The chord reaches only the conversation the keyboard is in, read at keydown.
  const keyboardPaneId = seat.keyboardScrollPaneId;
  const ownsKeyboard = useCallback(
    () => holdsKeyboard(workspaceStore.getState(), keyboardPaneId, ref),
    [keyboardPaneId, ref],
  );
  const itemLoaded = useCallback(
    (itemId: string) => model?.turns.some((turn) => turn.items.some((item) => item.id === itemId)) ?? false,
    [model],
  );
  // The body hydrator a session renders with also feeds Find and the command
  // palette: a body already in memory is searched without any read.
  const incarnation = model?.history?.incarnation;
  const hubScope = transcriptCacheHubScope();
  const cachePort = useMemo(() => {
    if (incarnation === undefined) return undefined;
    try {
      return currentTranscriptCachePort();
    } catch {
      return undefined;
    }
  }, [incarnation]);
  const cacheKey = incarnation === undefined ? undefined : outlineCacheKey(hubScope, ref, incarnation);
  const threadId = model?.threadId;
  const itemsFetch = useCallback(
    async (positions: readonly ThreadItemPosition[]): Promise<ThreadHistoryItemsFetchResponse> => {
      const client = getWiredClient();
      if (client === null || incarnation === undefined) return { items: [] };
      return client.threadHistoryItemsFetch({
        ...(threadId === undefined ? {} : { threadId }),
        ref,
        incarnation,
        positions: [...positions],
      });
    },
    [ref, incarnation, threadId],
  );
  const find = useFindInSession({
    ref,
    paneId: seat.viewFallbackId,
    rows: renderRows,
    config: displayConfig,
    cwd: model?.cwd,
    disclosureScope: reviewScope,
    listRef: virtualListRef,
    ownerDocument,
    jumpToRow: flow.jumpToRow,
    holdPosition: flow.holdPosition,
    releaseHold: flow.releaseHold,
    markGesture: flow.markGesture,
    olderPageKey,
    olderLoading: loadingOlder,
    olderError,
    olderPermanent,
    findOlder,
    findWindow,
    returnToLive,
    cancelFindOlder,
    ownsKeyboard,
    itemLoaded,
    // A dormant conversation shows its empty-state surface instead of the
    // transcript, so the scroll port Find marks and observes is not mounted.
    transcriptMounted: model !== undefined && (!isDormantTranscript(model.turns) || pendingRowsVisible),
    hydrator,
    cachePort,
    hubScope,
    cacheKey,
    incarnation,
    itemsFetch,
  });
  const pinHeader = useContext(ReaderHeaderPinContext);
  const hasInlineControls = !deletedRef && !!model && keyboardPaneId !== null && (!!find.view || approvalPending);
  useLayoutEffect(() => {
    if (!pinHeader || !hasInlineControls) return;
    pinHeader(true);
    return () => pinHeader(false);
  }, [pinHeader, hasInlineControls]);
  // Going to the live end also ends Find's search into older history, so a
  // match arriving later cannot pull the reader back up.
  const { leaveHistory } = find;
  const { jumpToBottom } = flow;
  const jumpToLatest = useCallback(() => {
    leaveHistory();
    jumpToBottom();
  }, [leaveHistory, jumpToBottom]);

  // Per-pane keyboard scroll registers against the shared registry and
  // declines unless the hosting pane is the focused one.
  useTranscriptScrollKeys({
    paneId: seat.keyboardScrollPaneId,
    listRef: virtualListRef,
    jumpToBottom: jumpToLatest,
    markGesture: flow.markGesture,
    markReaderScrolledUp: flow.markReaderScrolledUp,
    pageAtBoundary: flow.pageAtBoundary,
    onPositioningCommand: seat.readView?.supersedePositioning,
  });

  // Each floating slot mounts only while its control would actually render
  // (the pill through its shared gate, Next through its shared predicate), so
  // an empty control never pads the stack; with both hidden the stack and
  // the transcript-end clearance it reserves disappear entirely.
  const pillWouldRender = newContentPillVisible({
    visible: flow.pillVisible,
    count: flow.pillCount,
    error: flow.pillError,
  });
  const attentionMounted = attentionOwner && !attentionHidden && hasWaitingSession;
  const queue = attentionMounted ? (
    <NextNeedsYou sessionRef={ref} viewId={seat.readView?.id ?? seat.viewFallbackId} hidden={attentionHidden} />
  ) : undefined;

  // The mount gate owns the control's suppression contract. While the control
  // stayed mounted through a visible-to-hidden flip, its own effect cancelled
  // the controller's deferred navigation so a late reply could not act; the
  // flip now unmounts it, so the gate performs the cancellation. Focus loss
  // needs none: the controller's reader guard drops a deferred navigation
  // when the focused reader changes.
  const attentionController = useOptionalNeedsYouController();
  const wasAttentionMountedRef = useRef(attentionMounted);
  useLayoutEffect(() => {
    const wasMounted = wasAttentionMountedRef.current;
    wasAttentionMountedRef.current = attentionMounted;
    if (!wasMounted || attentionMounted || !attentionOwner) return;
    attentionController?.cancel();
  }, [attentionMounted, attentionOwner, attentionController]);

  const showColdStartSkeleton = useColdStartSkeleton(ref, model);

  // A deleted ref outranks this body and retires its documents; loading has no
  // owner yet. One keyed provider keeps the seat's identity through the swap.
  if (deletedRef || !model)
    return (
      <SessionNowProvider>
        <SnapshotSession key={ref} sessionRef={deletedRef ? ref : undefined} retire={Boolean(deletedRef)}>
          {render({ state: deletedRef ? "deleted" : "loading", content: null, footer: null, cadence: null })}
        </SnapshotSession>
      </SessionNowProvider>
    );

  // A pending row is mounted content even on a turnless transcript: the
  // dormant empty surface yields to the transcript subtree so the pending
  // stack and its announcements mount (the steering-ghost spec §2 rule,
  // extended to every pending family).
  const showDormantSurface = isDormantTranscript(model.turns) && !pendingRowsVisible;
  // Share an existing work row. Otherwise let the transcript scroll beside the control.
  const inlineQueue =
    showDormantSurface ||
    (!isMobile && !landscapePhone && !!(model.tasks?.current?.description?.trim() || model.goal?.objective?.trim()));
  const dormantSurface = showColdStartSkeleton ? (
    <ColdStartSkeleton />
  ) : (
    <EmptyTranscript
      active={model.status.type === "active"}
      restartRequired={model.status.type === "restartRequired"}
    />
  );

  const recoveryOwnerRef = ownerHandoffRef(model, mutationStateAuthoritative);

  const cadence = (
    <ConversationCadence
      sessionRef={ref}
      state={
        askPending || acpPermission || approvalPending
          ? "needs-you"
          : cadenceStateFor(model.status.type, {
              askPending: model.askPending,
              approvalPending,
              awaitingAnswer: model.awaitingAnswer,
            })
      }
    />
  );

  const scrollControl = pillWouldRender ? (
    <NewContentPill
      count={flow.pillCount}
      visible={flow.pillVisible}
      needsYou={pendingDecision || flow.pillNeedsYou}
      destination={askPending ? "question" : pendingDecision ? "approval" : undefined}
      error={flow.pillError}
      pillArrowDirection={flow.pillArrowDirection}
      onClick={jumpToLatest}
    />
  ) : undefined;

  const transcriptContent = (
    <div className={styles.transcript} ref={transcriptContainerRef}>
      <SelectionQuote
        containerRef={transcriptContainerRef}
        actions={
          recoveryOwnerRef === undefined
            ? [
                {
                  label: "Quote in reply",
                  onInvoke: (selectedText) => {
                    const quoted = formatQuoteBlock(selectedText);
                    if (quoted !== "") requestQuoteInsert(ref, quoted, "append", seat.viewFallbackId);
                  },
                },
              ]
            : []
        }
      />
      <TranscriptBody
        model={hydratedModel ?? model}
        hydrator={hydrator}
        config={displayConfig}
        preparedView={preparedView}
        surface="live"
        disclosureScope={reviewScope}
        sessionRef={ref}
        sourcePaneId={seat.viewFallbackId}
        viewId={seat.readView?.id}
        initialViewCapture={initialViewCapture}
        readView={seat.readView ?? undefined}
        followingBottom={flow.isFollowingBottom}
        holdsPlace={flow.holdsPlace}
        historyPosition={flow.historyPosition}
        onAnnounceViewChange={(summary) => {
          announcementSequence.current += 1;
          setViewAnnouncement({ text: `Transcript detail: ${summary}`, key: announcementSequence.current });
        }}
        showSeenDividerTurnId={seenBoundary.dividerTurnId ?? undefined}
        opensAtRow={flow.openingAtRow}
        loadOlderRow={
          (hasOlder || newerFailure) && (
            <LoadOlderRow
              onLoad={newerFailure?.retry ?? loadOlderReportingError}
              loading={loadingOlder}
              readInFlight={olderReadInFlight}
              error={newerFailure?.error ?? olderError}
              pageKey={olderPageKey ?? null}
              readerActive={readerActive}
              seekingOlder={flow.isSeekingOlder}
              scrollElement={() => virtualListRef.current?.getScrollElement() ?? null}
            />
          )
        }
        attentionOverlay={inlineQueue ? undefined : queue}
        liveOverlay={pendingDecision ? undefined : scrollControl}
        onOverlayHeightChange={handleOverlayHeightChange}
        listRef={virtualListRef}
        readerScrolledUp={flow.isReaderScrolledUp}
        onVisiblePosition={paneVisible ? onVisiblePosition : undefined}
        onMeasurementsChange={flow.restoreViewAnchorAfterMeasurement}
        trailingContent={showColdStartSkeleton && <ColdStartSkeleton />}
        trailingRow={trailingRow}
      />
      <div role="status" aria-live="polite" data-testid="transcript-view-announcement">
        <VisuallyHidden key={viewAnnouncement.key}>{viewAnnouncement.text}</VisuallyHidden>
      </div>
      {/* The ask dock's ONE live region lives here, outside the virtual
          list: the dock row is virtualized, so an in-row region would
          re-announce on every scroll-away/scroll-back remount. */}
      <AskDockAnnouncements ref={ref} />
      {pendingDecision && <div className={styles.decisionNavigation}>{scrollControl}</div>}
    </div>
  );
  // The stack's committed clearance (its measured height plus the inset it
  // floats above the reader's bottom edge) is published as a property so the
  // end inset row can top up the phone's composer reserve instead of adding a
  // second full reserve above the stack. The chrome's own measured height is
  // published too: the reserve that lifts the floating controls is sized from
  // it, never from a constant that a taller composer outgrows.
  const content = (
    <div
      className={styles.contentColumn}
      style={
        {
          "--overlay-clearance": `${overlayHeight}px`,
          ...(chromeHeight === null ? {} : { "--floating-chrome-height": `${chromeHeight}px` }),
        } as CSSProperties
      }
    >
      {(!isMobile || notesExpanded) && (
        <TopNotesPanel sessionRef={ref} model={model} sourcePaneId={seat.viewFallbackId} />
      )}
      {find.view && <FindBar view={find.view} />}
      {/* The held-steer ghosts' ONE live region, same rule as the ask
          dock's: outside the virtual list, live-gated per spec §1. */}
      {heldSurfaceLive && <HeldSteerAnnouncements ref={ref} />}
      {showDormantSurface ? dormantSurface : transcriptContent}
    </div>
  );

  // Keep all mobile agent navigation in the measured footer. An extra
  // sibling above the full-height transcript makes its parent scroll too,
  // leaving the last line of output behind the floating controls.
  const agentBar =
    isMobile && seat.mobileAgent && seat.openParent && model.kind !== "fork" ? (
      <MobileAgentBar
        sessionRef={ref}
        paneId={seat.viewFallbackId}
        {...seat.mobileAgent}
        openParent={seat.openParent}
        actions={
          recoveryOwnerRef && seat.sessionMenu ? (
            <SessionChrome ref={ref} paneId={seat.viewFallbackId} placement="menu" />
          ) : null
        }
      />
    ) : null;
  const footer = (
    <div className={styles.footer} data-composer-footer="" ref={footerRef}>
      <div className={styles.measure}>
        <ConversationStatus sessionRef={ref} />
        {/* Recovery keeps the composer and its menu mounted. Retain the
            fallback for other local snapshots with no Send surface, and for
            remote ones on a phone: the composer never mounts for a
            notLoaded remote share, and a single-pane phone hides the rail.
            This fallback keeps session actions available; StackHost's top bar
            supplies Find and Overview.
            Owner-retained sessions replace the composer with the parent
            handoff instead. */}
        {model.status.type === "notLoaded" &&
          !recoveryOwnerRef &&
          (ref.startsWith("local:") || isMobile) &&
          !restartPending &&
          !controlsFor(model).send &&
          seat.sessionMenu && <SessionChrome ref={ref} paneId={seat.viewFallbackId} placement="menu" />}
        {/* The pending chips no longer render here: an in-flight send is a
            transcript row in the live-edge trailing region (the
            one-rendering rule), so the composer's measure row carries no
            message renderings. */}
        {inlineQueue && (recoveryOwnerRef || !seat.composerSource) && queue}
        {agentBar}
        {recoveryOwnerRef
          ? !agentBar && (
              <>
                {seat.sessionMenu && <SessionChrome ref={ref} paneId={seat.viewFallbackId} placement="menu" />}
                <OwnerHandoff ownerRef={recoveryOwnerRef} onOpen={seat.openParent} />
              </>
            )
          : seat.composerSource && (
              <Composer
                ref={ref}
                paneId={seat.viewFallbackId}
                source={seat.composerSource}
                attention={inlineQueue ? queue : undefined}
                submission={submission}
                focused={seat.focused}
                mountAutofocus={seat.mountAutofocus}
                onEditingChange={handleEditingChange}
              />
            )}
      </div>
    </div>
  );

  return (
    <SessionNowProvider>
      <SnapshotSession key={ref} sessionRef={ref} serving={model.imageSessionId}>
        {render({ state: "live", content, footer, cadence })}
      </SnapshotSession>
    </SessionNowProvider>
  );
}

// The single visible clock per mounted conversation. Its children arrive as
// stable elements from the body's render, so a tick only re-renders the
// context consumers that display time - never the transcript list owner.
function SessionNowProvider({ children }: { children: React.ReactNode }) {
  const now = useNowTick(NOW_TICK_MS);
  return <SessionNowContext.Provider value={now}>{children}</SessionNowContext.Provider>;
}

function ConversationCadence({ sessionRef, state }: { sessionRef: string; state: CadenceState }) {
  const now = useSessionNow();
  const frameTimes = useThreadsStore((s) => s.frameTimes.get(sessionRef) ?? EMPTY_FRAME_TIMES);
  return (
    <span className="headerCadence" data-state={state}>
      <Cadence state={state} frameTimes={frameTimes} now={now} />
      <span aria-hidden="true">
        {{ working: "Working", idle: "Idle", "needs-you": "Needs you", failed: "Failed", ended: "Ended" }[state]}
      </span>
    </span>
  );
}

function ConversationStatus({ sessionRef }: { sessionRef: string }) {
  const now = useSessionNow();
  const model = useThreadsStore((state) => state.threads.get(sessionRef));
  const reconciliationFailed = useThreadsStore((state) => state.mutationReconciliationFailures.has(sessionRef));
  if (!model) return null;
  const reconnectHarness = needsHarnessReconnect(model);
  const harnessFailure = harnessFailedTitle(model);
  return (
    <>
      <LivenessLine
        lastFrameAt={model.lastFrameAt}
        now={now}
        active={model.status.type === "active"}
        sessionRef={sessionRef}
        turnId={model.runningTurnId ?? model.activeTurnId}
        retry={model.modelRetry}
        primaryModel={model.model}
      />
      {model.status.type === "restartRequired" && <RestartRequiredNotice />}
      {reconnectHarness && (
        <HarnessReconnect key={sessionRef} sessionRef={sessionRef} savedFailure={model.harnessFailure} />
      )}
      {/* An owner whose harness generation failed serves a read-only transcript
          and names the reason in the envelope's failure title: the restore
          failure or vendor exit no transcript row explains. Nothing in this
          conversation can restart that generation, so the notice carries the
          title's own way out ("start a new thread") rather than an action. A
          native session's failed turn ends in its own end cap instead. */}
      {harnessFailure && (
        <InlineNotice live="alert" data-testid="harness-failure-notice">
          {harnessFailure}
        </InlineNotice>
      )}
      {!reconnectHarness && model.harnessFailure && (
        <HarnessDiagnosticNotice
          data-testid="thread-harness-diagnostic"
          diagnostic={model.harnessFailure.diagnostic}
          text={model.harnessFailure.text}
        />
      )}
      {reconciliationFailed && (
        <InlineNotice live="alert" data-testid="message-recovery-pending">
          Message recovery has not completed. Sending will resume after recovery succeeds.
        </InlineNotice>
      )}
    </>
  );
}

function HarnessReconnect({
  sessionRef,
  savedFailure,
}: {
  sessionRef: string;
  savedFailure: HarnessDiagnosticReport | undefined;
}) {
  const [pending, setPending] = useState(false);
  const [diagnostic, setDiagnostic] = useState<HarnessDiagnosticReport>();
  // A failed resume's own report replaces the saved failure it was meant to fix.
  const shown = diagnostic ?? savedFailure;
  const toasts = useToasts();
  const reconnect = async () => {
    setPending(true);
    setDiagnostic(undefined);
    try {
      await threadsStore.getState().reconnectHarness(sessionRef);
    } catch (error) {
      // A resume the hub refused for a missing program carries the same typed
      // fact a launch refusal does, so the operator gets the install pointer
      // here too: same URL guard, same message for every other refusal.
      toasts.push("error", withMissingDetail(sessionActionError("Could not resume harness", error), error));
      setDiagnostic(harnessDiagnosticOf(error));
    } finally {
      setPending(false);
    }
  };
  return (
    <>
      <Button data-testid="reconnect-harness" disabled={pending} onClick={() => void reconnect()}>
        Resume harness
      </Button>
      {shown && (
        <HarnessDiagnosticNotice
          data-testid={diagnostic ? "resume-harness-diagnostic" : "thread-harness-diagnostic"}
          diagnostic={shown.diagnostic}
          text={shown.text}
        />
      )}
    </>
  );
}

const EMPTY_FRAME_TIMES: number[] = [];

const HELD_SURFACE_OFF_STATUSES = new Set(["ended", "closed", "notLoaded", "restartRequired"]);

// An empty transcript is two situations wearing one face: a session that
// never ran a turn names the act the composer's button carries; a spawned
// session waiting on its first frame reports the wait instead.
function EmptyTranscript({ active, restartRequired }: { active: boolean; restartRequired: boolean }) {
  if (restartRequired) {
    return (
      <EmptyState title={DEGRADED_VERSION_EMPTY_TITLE} hint={DEGRADED_VERSION_EMPTY_HINT} reason="version-mismatch" />
    );
  }
  if (active) {
    return (
      <EmptyState title="Waiting for the first reply" hint="The agent has your message." reason="awaiting-reply" />
    );
  }
  return <EmptyState title="Send the first message" hint="This session hasn't started yet." reason="no-turns" />;
}

const DEGRADED_VERSION_EMPTY_TITLE = "This session is on a different Evener version";
const DEGRADED_VERSION_EMPTY_HINT =
  "To use it, stop it with Force shutdown in the session menu, then send a message to start it.";

function RestartRequiredNotice() {
  return (
    <InlineNotice tone="danger" live="alert" data-reason="version-mismatch">
      {DEGRADED_VERSION_NOTICE}
    </InlineNotice>
  );
}

// A child session has no direct composer: its parent agent owns input. Keep the
// next step in the composer's place rather than offering a field that cannot
// accept a message.
function OwnerHandoff({ ownerRef, onOpen }: { ownerRef: string; onOpen?: () => void }) {
  const openParent = () => {
    openSessionByRef(ownerRef);
    const paneId = workspaceStore.getState().focusedPaneId;
    if (paneId !== null) requestPaneFocus(paneId);
  };
  return (
    <InlineNotice
      data-owner-handoff=""
      tone="neutral"
      live="off"
      action={<Button onClick={onOpen ?? openParent}>Open parent</Button>}
    >
      This session is managed by another agent.
    </InlineNotice>
  );
}

const DEGRADED_VERSION_NOTICE =
  "This session is still working, and everything already saved is kept. It's running a different Evener version than this app, so it can't receive new messages. To use it again, use Force shutdown in the session menu to stop it (interrupting anything in progress), then send your next message to start it.";
