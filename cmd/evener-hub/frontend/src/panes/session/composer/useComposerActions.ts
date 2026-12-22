import {
  type ComposerMention,
  checkAttachmentCaps,
  hasForeignHarness,
  NO_ACTIVE_TURN,
  sessionActionError,
} from "@evener/appwire-client";
import { ownPendingSend } from "@evener/appwire-client/state/mutation";
import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { tellIPhoneHost } from "../../../shell/iPhoneHost";
import { webAttachmentByteSize } from "../../../stores/attachmentHydration";
import { controlsFor, liveThreadModel, pressLocalRecoveryFenced, pressRefusal } from "../../../stores/liveControls";
import type { MutationRecoveryRecord } from "../../../stores/mutationOutbox";
import {
  hasBlockedUnknown,
  hasQueuedNonSend,
  type InputAttachment,
  threadsStore,
  useConversationModel,
  useThreadsStore,
} from "../../../stores/threads";
import { useToasts } from "../../../widgets";
import { createAttachmentOperations, useAttachments } from "./attachments/useAttachments";
import { STEER_RECOVERY_FENCED_REASON } from "./controlTooltips";
import { clearDraft, clearPersistedDraft, readDraftRevision } from "./draft";
import { pendingTurnEntries, submitWithPendingTracking, usePendingTurnEntries } from "./queue";
import {
  resendRecoveryPendingTurn,
  useBlockedMutationEntries,
  useComposerSubmitting,
  useRecoveryEntries,
} from "./queue/pendingTurnsStore";
import {
  compositionIsEmpty,
  mergeRecoveryComposerDraft,
  recoveredCompositionIsEmpty,
  recoveryComposerDraft,
} from "./recovery/recoveryDraft";
import { sameStrings } from "./selection";
import {
  materializeSelectionReferences,
  parseSkillDocument,
  patchSelectionText,
  serializeSkillDocument,
  skillAtomMentions,
  submissionMentions,
} from "./skillDocument";
import {
  beginRecoverySubmission,
  type ComposerSourceState,
  recoverySubmissionInFlight,
  restoredSkillNames,
} from "./sourceState";
import { composerAvailability } from "./submissionAvailability";
import {
  captureRecoverySendIntent,
  pushRecoveryRefusal,
  pushSelectionRefusal,
  pushUnbackedImageRefusal,
  selectionRefusal,
  submitDraftToStore,
  unbackedAttachmentRangesIn,
  withRecoveryDestinationClaim,
} from "./submitProtocol";

// The retargeted recovery Send's destination refusal, branded so the
// submission's catch can tell it from every other failure: the destination
// admits neither a fresh send nor a queue, so the press could not route. The
// brand - and the ref it carries, the one datum the user needs, since they
// are looking at a different session than the one that refused - is the
// observable contract; the catch keys feedback on the class, never the
// message.
class DestinationRouteRefused extends Error {
  constructor(readonly ref: string) {
    super(`Send is not available for the destination session (${ref})`);
  }
}

type BusyAction = "submit" | "steer" | "interrupt" | "drain" | null;

/** Shared actions retain source ownership and the thread store's mutation policy. */
export function useComposerActions(source: ComposerSourceState, externalBusy = false) {
  const ref = source.ref;
  const model = useConversationModel(ref);
  const recoveryRequired = useThreadsStore((s) => s.restartBlockingObligations.has(ref));
  // Delivery-uncertain rows do NOT fence Send here: they clear the resume-only
  // fold's uncertainMessages clause (isResumeOnly, read from
  // hasBlockedUnknown), so a local fenced session falls to the Send-resumes
  // face, where the press parks its send and the store drives the resume.
  const blockedMutations = useBlockedMutationEntries(ref);
  // A Force stop this page started is still draining: the hub refuses even
  // turn/start for that window, so the resume-only carve-out does not apply.
  const stopping = useThreadsStore((s) => s.stoppingRefs.has(ref));
  // The mutation-recency mark the Send-resumes face reads (stores/liveControls
  // .ts's isSendResumes): a local snapshot whose parent still owns its
  // uncertain rows is not Send-driven. Read reactively, like the fence around
  // it, so the badge clears when a resume makes the snapshot authoritative.
  const mutationAuthoritative = useThreadsStore((s) => s.mutationAuthorityRefs.has(ref));
  const mutationWriteStalled = useThreadsStore((s) => s.mutationWriteStalled);
  const submitting = useComposerSubmitting(ref);
  const pendingSendEntries = usePendingTurnEntries(ref, "send");
  const toasts = useToasts();
  const {
    text,
    skillNames,
    commandNames,
    mentions,
    adoptedImageMarkers,
    adoptedImageRanges,
    activeRecoveryId,
    recoveryActivating,
    recoveryOperationBusy,
    builtinOperationBusy,
    freshRecoveryRef,
  } = useSyncExternalStore(source.subscribe, source.getSnapshot, source.getSnapshot);
  const {
    draftEditRevisionRef,
    textRef,
    skillNamesRef,
    selectionMetaRef,
    recoveryOwnerLeaseRef,
    recoveryOwnsLocalDraftRef,
  } = source.continuity;
  const {
    updateText,
    updateSkillNames,
    editSkillNames,
    updateSelectionMeta,
    setActiveRecoveryId,
    setAdoptedImageRanges,
    markRestore,
    queueRecoveryPersistence,
    clearIfUnchanged,
    clearSubmittedAttachments,
  } = source;
  const observedAttachments = useAttachments(source.editor, source.attachments);
  const attachments = useMemo(() => createAttachmentOperations(source.editor, source.attachments), [source]);
  const recoveryEntries = useRecoveryEntries(ref);
  // An unresolved durable read is unknown, not empty (useRetryPendingProjection's
  // same rule): mount restoration must not adopt rows from a possibly-stale
  // in-memory snapshot while the ref's current read is still in flight.
  const recoveryProjectionLoaded = useThreadsStore((s) => s.pendingProjectionLoadedRefs.has(ref));
  // Submission locations are judged on the document a recovery restores
  // (file pills as prose), so an unchanged resend replays the same mutation
  // identity; drafts keep the raw list the snapshot carries.
  const selectionMeta = useMemo(
    () => ({ commandNames, mentions: submissionMentions({ text, skillNames, commandNames, mentions }) }),
    [text, skillNames, commandNames, mentions],
  );
  const [busyAction, updateBusyAction] = useState<BusyAction>(null);
  const busyActionRef = useRef<BusyAction>(null);
  const externalBusyRef = useRef(externalBusy);
  externalBusyRef.current = externalBusy;
  const submittingRef = useRef(submitting);
  submittingRef.current = submitting;
  const mountedRef = useRef(false);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);
  function setBusyAction(action: BusyAction): void {
    busyActionRef.current = action;
    if (mountedRef.current) updateBusyAction(action);
  }
  function isBusy(): boolean {
    const snapshot = source.getSnapshot();
    return (
      !source.alive ||
      externalBusyRef.current ||
      busyActionRef.current !== null ||
      submittingRef.current ||
      threadsStore.getState().mutationWriteStalled ||
      snapshot.recoveryActivating ||
      snapshot.recoveryOperationBusy ||
      snapshot.builtinOperationBusy
    );
  }
  const busy =
    externalBusy ||
    busyAction !== null ||
    submitting ||
    mutationWriteStalled ||
    recoveryActivating ||
    recoveryOperationBusy ||
    builtinOperationBusy;
  const availability = model
    ? composerAvailability(model, ownPendingSend(pendingSendEntries), recoveryRequired, {
        uncertainMessages: blockedMutations.length > 0,
        stopInFlight: stopping,
        queuedNonSend: hasQueuedNonSend(ref),
        mutationStateAuthoritative: mutationAuthoritative,
      })
    : { canSend: false, canQueue: false };
  useEffect(() => {
    source.refreshRecovery();
  }, [source]);

  // A store-driven resume failure (the Send-resumes face) surfaces as a toast
  // naming the reason: a store cannot push one, so it publishes the failure and
  // this composer - the press surface, mounted whenever a session pane is -
  // reports it. The toast therefore needs a mounted composer; with none, the
  // failure is only in the store. The pressed text is already a durable outbox
  // row and Send stays offered, so a later press re-drives the resume.
  const resumeFailure = useThreadsStore((s) => s.resumeFailures.get(ref));
  const toastedResumeFailureSeqRef = useRef<number | null>(null);
  useEffect(() => {
    const seq = resumeFailure?.seq ?? 0;
    // Seed from the store on the first run: a failure already published when
    // this composer mounted has been reported, and a remount (dockview unmounts
    // inactive panes routinely) must not re-toast it. Only a failure published
    // after mount is new to this instance.
    if (toastedResumeFailureSeqRef.current === null) {
      toastedResumeFailureSeqRef.current = seq;
      return;
    }
    if (seq <= toastedResumeFailureSeqRef.current) return;
    toastedResumeFailureSeqRef.current = seq;
    if (resumeFailure) toasts.push("error", `Resume failed: ${resumeFailure.message}`);
  }, [resumeFailure, toasts]);

  useEffect(() => {
    if (activeRecoveryId === null || observedAttachments.hasPending || recoverySubmissionInFlight(activeRecoveryId))
      return;
    void queueRecoveryPersistence(
      activeRecoveryId,
      text,
      attachments.toInputAttachments(),
      skillNames,
      selectionMeta.commandNames,
      selectionMeta.mentions,
      undefined,
      adoptedImageMarkers,
      adoptedImageRanges,
    );
  }, [
    activeRecoveryId,
    observedAttachments.hasPending,
    attachments.toInputAttachments,
    queueRecoveryPersistence,
    text,
    skillNames,
    selectionMeta,
    adoptedImageMarkers,
    adoptedImageRanges,
  ]);

  useEffect(() => {
    if (
      freshRecoveryRef !== ref ||
      !recoveryProjectionLoaded ||
      activeRecoveryId !== null ||
      !compositionIsEmpty({
        text: textRef.current,
        attachments: attachments.items,
        skillNames: skillNamesRef.current,
        commandNames: selectionMetaRef.current.commandNames,
        mentions: selectionMetaRef.current.mentions,
      })
    ) {
      return;
    }
    // An interrupt is not a draft. It carries no input, so activating one
    // loads an empty composer and then resends the user's next keystrokes as a
    // turn/start -- a Stop becoming a message. The pending rows render it as a
    // failure with its reason instead.
    // Mount restoration is seat-owned: only a row this pane's durable
    // composer seat authored is a candidate, so a fresh pane never injects
    // another pane's (or a legacy, ownerless) row. pending stack's explicit
    // Edit/Retry/Send-now still reach every row.
    // The entries arrive sorted ascending by intent sequence; a pane that
    // bounced more than one composition restores the NEWEST one - the user's
    // latest work - not the oldest.
    let record: (typeof recoveryEntries)[number] | undefined;
    for (const entry of recoveryEntries) {
      if (entry.recoveryKind !== "rejected") continue;
      if (entry.method === "turn/interrupt" || entry.preserveComposer) continue;
      if (entry.compositionOwnerId !== source.compositionOwnerId) continue;
      // An empty rejected drain is a notice, not a draft: activating it loads
      // an empty composer that the persistence effect immediately discards,
      // so the click only flashes recovery state. The pending stack already
      // shows the refusal and its reason (lifecycle ruling 2026-11-09, issue
      // #1436).
      if (recoveredCompositionIsEmpty(recoveryComposerDraft(entry))) continue;
      if (record === undefined || (entry.intentSequence ?? 0) > (record.intentSequence ?? 0)) record = entry;
    }
    if (!record) return;
    const recovered = recoveryComposerDraft(record);
    const visible = materializeSelectionReferences({ ...recovered, skillNames: restoredSkillNames(recovered) });
    Object.assign(recovered, visible);
    recoveryOwnsLocalDraftRef.current = false;
    setActiveRecoveryId(record);
    // Restoration replaces this mount's local owner without editing the
    // shared recovery draft that an earlier mount may still be submitting.
    draftEditRevisionRef.current += 1;
    markRestore();
    updateText(recovered.text);
    updateSkillNames(restoredSkillNames(recovered));
    updateSelectionMeta(recovered);
    // A bounced composition keeps its missing-reference provenance across the
    // reload that mounts this pane, so Send stays refused until it is repaired.
    setAdoptedImageRanges(recovered.adoptedImageRanges ?? [], recovered.adoptedImageMarkers ?? []);
    attachments.replaceWithSettled(recovered.attachments);
    clearPersistedDraft(ref);
  }, [
    activeRecoveryId,
    attachments.replaceWithSettled,
    draftEditRevisionRef,
    freshRecoveryRef,
    markRestore,
    recoveryProjectionLoaded,
    recoveryEntries,
    recoveryOwnsLocalDraftRef,
    ref,
    setAdoptedImageRanges,
    setActiveRecoveryId,
    skillNamesRef,
    selectionMetaRef,
    source.compositionOwnerId,
    textRef,
    updateText,
    updateSkillNames,
    updateSelectionMeta,
    attachments.items,
  ]);
  // restoreTextToComposer implements the shared "put text back into the
  // composer without clobbering what's already typed there" merge (parity-
  // m5-composer.md line 101, byte-ported from renderer.js:6823-6837's own
  // restoreTextToComposer): existing text is right-trimmed then kept, the
  // incoming text is appended after a blank line, textEditor.write() keeps
  // the draft in sync (mirrors the legacy synthetic `input` event) and
  // parks the cursor at the very end, and the textarea is refocused - same
  // as legacy's own ta.focus() call.
  //
  // pending stack uses this behavior when a queued entry is moved back into
  // the composer for editing.
  //
  // `attachments` is accepted for signature symmetry but never restored: a
  // queued entry's edit keeps image attachments out of the composer per
  // parity (contracts-composer-queue-pending.md:122, parity-m5-
  // composer.md:102) - dropped image attachments surface via pending stack's
  // own durable queue state. `skillNames` restores the entry's selections
  // as chips (union with the current draft's chips, deduped by name): a
  // queued skill selection must survive the edit round-trip, not silently
  // drop.
  function restoreTextToComposer(
    restoredText: string,
    _attachments?: InputAttachment[],
    restoredNames?: readonly string[],
    restoredCommands?: readonly string[],
    restoredMentions?: readonly ComposerMention[],
  ): void {
    const current = patchSelectionText(
      { text: textRef.current, skillNames: skillNamesRef.current, ...selectionMetaRef.current },
      textRef.current.trim() === "" ? "" : textRef.current.replace(/\s+$/, ""),
    );
    // An entry can carry a selection with no prose of its own. Its chip has to
    // be visible in the sentence either way, so spell the reference out rather
    // than let the restore drop what the user chose.
    const restored = materializeSelectionReferences({
      text: restoredText,
      skillNames: [...(restoredNames ?? [])],
      commandNames: [...(restoredCommands ?? [])],
      ...(restoredMentions ? { mentions: [...restoredMentions] } : {}),
    });
    const merged = mergeRecoveryComposerDraft(
      current.text,
      [],
      { ...restored, attachments: [], mentions: skillAtomMentions(parseSkillDocument(restored)) },
      current.skillNames,
      current.commandNames,
      skillAtomMentions(parseSkillDocument(current)),
      // What THIS composer already adopted. The shared merge scopes provenance
      // to the side that supplied each occurrence, so passing it is what stops
      // a dormant adoption from claiming a literal "[image N]" the edited entry
      // happens to spell - and what keeps an adoption the person still means.
      source.getSnapshot().adoptedImageMarkers,
      source.getSnapshot().adoptedImageRanges,
    );
    const value = serializeSkillDocument(parseSkillDocument(merged));
    const text = value.text;
    editSkillNames(value.skillNames);
    updateSelectionMeta(value);
    setAdoptedImageRanges(merged.adoptedImageRanges ?? [], merged.adoptedImageMarkers ?? []);
    // A queued entry's selections are named, not spelled out, so the value that
    // carries them is authoritative here exactly as a recovery activation's is:
    // without this the merge is a partial append, the references land as plain
    // text, and the request would carry activations the user cannot see.
    markRestore();
    updateText(text);
    source.editor.write(text, text.length);
  }

  async function activateRecovery(record: MutationRecoveryRecord): Promise<void> {
    // The pending row's Edit press already carried this record through the
    // restore seam; the seam's own consumed-request bookkeeping serializes
    // presses, so this callback runs at most once per press.
    if (!source.alive) return;
    const pendingRefusal = attachments.refusalReason();
    if (pendingRefusal) return toasts.push("error", pendingRefusal);
    try {
      if (!(await source.activateRecovery(record))) {
        if (source.alive) pushRecoveryRefusal("changed");
        return;
      }
      if (!source.alive) return;
    } catch (error) {
      if (source.alive) toasts.push("error", sessionActionError("Edit failed", error));
    }
  }

  // submitAction wraps every method in submitWithPendingTracking (the wave's
  // own beyond-parity decision - w5-task-3-report.md: "T2's own send/steer
  // submissions should wrap their threadsStore.send/.steer calls in
  // submitWithPendingTracking the same way pending stack's own drain handler
  // wraps drainAsSteer... that's what makes optimistic pending genuinely
  // uniform across all four methods"), exactly mirroring pending stack.tsx's
  // own handleDrain shape.
  //
  // Toast/bookkeeping split, reconciled against pendingTurnsStore's own
  // documented contract (its submitWithPendingTracking doc comment: onFailure
  // is for toasting, "rethrowing so the caller's OWN catch can still run its
  // own non-toast bookkeeping"): the toast lives ENTIRELY inside onFailure
  // (same as pending stack's own handleDrain), and the outer catch below only
  // ever re-runs the isQueuedDrainPartial state-clearing (never a second
  // toast) - so a failure surfaces exactly once regardless of which branch
  // it takes. Before this reconciliation, both sides pushed a toast for the
  // SAME failure; this is the fix, not a pre-existing split.
  async function submit(
    kind: "send" | "queue" | "steer" | "drain",
    options: { text?: string; clearDraftText?: string } = {},
  ): Promise<void> {
    if (isBusy()) return;
    const pendingRefusal = attachments.refusalReason();
    if (pendingRefusal) return toasts.push("error", pendingRefusal);
    const model = liveThreadModel(ref);
    if (!model || (hasForeignHarness(model) && attachments.items.length > 0)) return;
    if (kind === "send" || kind === "queue") {
      const allowed = liveAvailability();
      if (!(kind === "send" ? allowed.canSend : allowed.canQueue)) {
        toasts.push("error", "Send is not available for this session");
        return;
      }
    } else {
      if (pressLocalRecoveryFenced(ref)) {
        toasts.push("error", STEER_RECOVERY_FENCED_REASON);
        return;
      }
      const reason = pressRefusal(ref, kind);
      if (reason !== undefined) {
        const verb = kind === "drain" ? "Drain" : "Steer";
        toasts.push("error", reason === NO_ACTIVE_TURN ? `${verb} failed: ${reason}` : reason);
        return;
      }
    }
    const releaseRecoveryOperation = source.tryAcquireRecoveryOperation();
    if (!releaseRecoveryOperation) return;
    if (source.getSnapshot().recoveryActivating) {
      releaseRecoveryOperation();
      return;
    }
    const submittedText = options.text ?? textRef.current;
    const clearDraftText = options.clearDraftText ?? submittedText;
    const submittedAttachments = attachments.items;
    const submittedSkillNames = [...skillNamesRef.current];
    const submittedCommandNames = [...selectionMetaRef.current.commandNames];
    const submittedMentions = submissionMentions({
      text: submittedText,
      skillNames: submittedSkillNames,
      commandNames: submittedCommandNames,
      mentions: selectionMetaRef.current.mentions,
    });
    // Press-time adoption: the row this press persists must name the same
    // occurrences its own `submittedText` spells, not whatever the editor
    // marks by the time the write lands.
    const submittedAdoptedImageMarkers = source.getSnapshot().adoptedImageMarkers;
    const submittedAdoptedImageRanges = source.getSnapshot().adoptedImageRanges;
    const submittedRevision = draftEditRevisionRef.current;
    const submittedDraftRevision = readDraftRevision(ref);
    const payload = attachments.toInputAttachments();
    // The whole payload is measured before anything durable is written: a
    // staged set that grew past a cap (several batches, a restore) must not
    // ride a request the wire would refuse. The tiles stay so the person can
    // remove one.
    const capRejection = checkAttachmentCaps(
      payload.map((item) => ({
        kind: item.kind ?? "image",
        size: webAttachmentByteSize(item),
      })),
    );
    if (capRejection !== undefined) {
      toasts.push("error", `Attachments can't be sent: ${capRejection}. Remove some and try again.`, "attachment-caps");
      releaseRecoveryOperation();
      return;
    }
    // Every route passes here - Send and Queue from the composer, Steer and
    // drain from its own control, and a typed /queue or /steer which supplies
    // its own text - so the refusal lives at this one seam. An adopted anchor
    // with no image behind it would reach the model as literal text (#4826),
    // and the draft is kept because nothing below this point runs.
    const unbacked = unbackedAttachmentRangesIn(
      submittedText,
      submittedAdoptedImageRanges,
      submittedAdoptedImageMarkers,
    );
    if (unbacked.length > 0) {
      pushUnbackedImageRefusal("unbacked-image");
      releaseRecoveryOperation();
      return;
    }
    const submittedLease = recoveryOwnerLeaseRef.current;
    const submittedRecoveryId = submittedLease?.clientMutationId ?? null;
    let releaseRecoveryInFlight: (() => void) | null = null;
    const releaseInFlightRecovery = () => {
      releaseRecoveryInFlight?.();
      releaseRecoveryInFlight = null;
    };
    // The synchronous intent: both Stop fences are captured in the press's own
    // synchronous prefix, before any await below, so a Stop pressed while this
    // Send waits on persistence or destination hydration lands between the
    // press and its mutation for BOTH refs the send can cross - the displayed
    // ref this pane renders and the row's durable destination, which a peer
    // retarget may have moved away from the displayed one.
    const pressedRecoveryIntent =
      submittedRecoveryId === null ? undefined : captureRecoverySendIntent(ref, submittedRecoveryId);
    let recoveryResendRefused = false;
    let recoveryAlreadySent = false;
    const recoveryWriteRefusal = new Error("Recovery persistence was refused");
    const recoveryAlreadySentRefusal = new Error("Recovery source was already consumed");
    // The UI-side half of the skillInput gate (threads.ts's composerMutationIntent
    // is the store-side half, and Task 12 gates the hub's forwarding too): a
    // target that never advertised the capability keeps the draft and hears
    // why, instead of minting durable intent the wire would refuse.
    const refusal = selectionRefusal(
      {
        skillNames: submittedSkillNames,
        commandNames: submittedCommandNames,
        hasFiles: payload.some((item) => (item.kind ?? "image") === "file"),
      },
      model.capabilities,
    );
    if (refusal) {
      pushSelectionRefusal(refusal);
      releaseRecoveryOperation();
      return;
    }
    setBusyAction(kind === "send" || kind === "queue" ? "submit" : "steer");
    if (submittedRecoveryId !== null) releaseRecoveryInFlight = beginRecoverySubmission(submittedRecoveryId);
    let submissionFailed = false;
    try {
      await submitWithPendingTracking(
        {
          ref,
          text: submittedText,
          attachments: payload,
          skillNames: submittedSkillNames,
          commandNames: submittedCommandNames,
          recoveryId: submittedRecoveryId ?? undefined,
          onFailure: (err) => {
            // The branded destination refusal has its own deliberate
            // feedback in the submission's catch: this generic wrapper must
            // not double-report it, nor surface the raw exception text this
            // path embeds.
            if (
              err === recoveryWriteRefusal ||
              err === recoveryAlreadySentRefusal ||
              err instanceof DestinationRouteRefused
            )
              return;
            const label = kind === "send" ? "Send" : kind === "queue" ? "Queue" : kind === "steer" ? "Steer" : "Drain";
            toasts.push("error", sessionActionError(`${label} failed`, err));
          },
        },
        async () => {
          if (submittedRecoveryId !== null) {
            await source.runRecoveryOperation(async () => {
              const persisted = await queueRecoveryPersistence(
                submittedRecoveryId,
                submittedText,
                payload,
                submittedSkillNames,
                submittedCommandNames,
                submittedMentions,
                clearDraftText,
                submittedAdoptedImageMarkers,
                submittedAdoptedImageRanges,
              );
              if (!persisted) {
                throw recoveryWriteRefusal;
              }
              const committedRevision = recoveryOwnerLeaseRef.current?.compositionRevision;
              if (committedRevision === undefined) {
                throw recoveryWriteRefusal;
              }
              const durable = await pressedRecoveryIntent?.durableSnapshot;
              if (durable?.record === undefined) {
                recoveryAlreadySent = true;
                throw recoveryAlreadySentRefusal;
              }
              const sendTargetRef = source.recoveryTargetRef;
              if (sendTargetRef !== durable.record.targetRef) {
                // The row moved again while this Send was persisting. No fence
                // this press holds dates that destination's Stop history, so
                // fail closed rather than let the Send cross a Stop it never
                // captured.
                recoveryResendRefused = true;
                throw recoveryWriteRefusal;
              }
              await withRecoveryDestinationClaim(sendTargetRef, async () => {
                const route = destinationSendRoute(sendTargetRef, kind);
                const outcome = await resendRecoveryPendingTurn(
                  submittedRecoveryId,
                  sendTargetRef,
                  route,
                  submittedText,
                  payload,
                  submittedSkillNames,
                  submittedCommandNames,
                  submittedMentions,
                  // The press-time snapshot of the destination's Stop epoch
                  // is the destination fence - it was captured with the row in
                  // one readonly transaction, ordered before any Stop pressed
                  // after the press.
                  { stopEpoch: durable.stopEpoch },
                  { [submittedRecoveryId]: committedRevision },
                  source.compositionOwnerId,
                  pressedRecoveryIntent?.displayedBarrier,
                );
                if (outcome.status !== "sent") {
                  // A not-sent outcome answers the press as a refusal: the
                  // composition never left the recovery tray, so the composer
                  // must not take the success path - no clear, no consumed
                  // guard.
                  recoveryResendRefused = outcome.status === "refused";
                  recoveryAlreadySent = outcome.status === "consumed";
                  throw recoveryResendRefused ? recoveryWriteRefusal : recoveryAlreadySentRefusal;
                }
                // The resend transaction consumed the recovery row, so a remount
                // can no longer restore it. Keep the guard until here rather than
                // until the network settles.
                releaseInFlightRecovery();
              });
            });
            return;
          }
          return submitDraftToStore(
            kind,
            ref,
            {
              text: submittedText,
              attachments: payload,
              skillNames: submittedSkillNames,
              commandNames: submittedCommandNames,
              mentions: submittedMentions,
            },
            // This pane's seat rides the send: a refusal's bounced row is
            // this pane's own work and restores here, never elsewhere.
            source.compositionOwnerId,
          );
        },
      );
      if (!source.alive) return;
      const submittedEditorMatches =
        textRef.current === clearDraftText &&
        sameStrings(skillNamesRef.current, submittedSkillNames) &&
        sameStrings(selectionMetaRef.current.commandNames, submittedCommandNames);
      const cleared = clearIfUnchanged(
        clearDraftText,
        submittedRevision,
        submittedDraftRevision,
        submittedSkillNames,
        submittedCommandNames,
      );
      // Recovery settlement can persist the literal built-in invocation with
      // a new stored revision. It does not advance the source's edit revision,
      // so only a successful guarded clear may retire that owned stored draft.
      // Equal content alone cannot distinguish an edit away and back.
      if (
        cleared &&
        options.clearDraftText !== undefined &&
        options.text !== undefined &&
        options.text !== options.clearDraftText &&
        submittedEditorMatches
      ) {
        // Only the tab that still owns the persisted record may delete it: a
        // peer's newer write is that peer's draft, not this submission's leavings.
        if (source.ownsDraftRevision()) {
          clearDraft(ref);
          // clearDraft bumped the tab-local counter, so the source has to
          // re-claim the record it now owns.
          source.claimDraftRevision();
        }
      }
      clearSubmittedAttachments(submittedAttachments);
      // The staged bytes are now in the durable outbox, so iOS may release the
      // App Group copy that backed this share. Matching by the tile's staging
      // identity also catches an image the decoder fell back to a file, since
      // the fallback keeps the identity it was staged with.
      for (const share of source.settleSubmittedFileShares(submittedAttachments))
        tellIPhoneHost({ type: "sharePlaced", id: share.id, path: share.path });
      tellIPhoneHost({ type: "haptic", kind: "light" });
    } catch (error) {
      submissionFailed = true;
      // A refused recovery resend keeps its composer payload. Ordinary sends
      // retain the store's existing eligible direct-dispatch fallback policy.
      if (source.alive && recoveryResendRefused) pushRecoveryRefusal("changed");
      else if (source.alive && recoveryAlreadySent) pushRecoveryRefusal("consumed");
      else if (error instanceof DestinationRouteRefused) {
        // The press could not route on the destination: the composition is
        // still in the recovery tray. The refusal is deliberate, named
        // feedback - one error toast with a reason key callers and tests can
        // match without reading copy - never the generic failure wrapper
        // that embeds the raw exception text.
        if (source.alive)
          toasts.push(
            "error",
            `Send is not available for the destination session (${error.ref})`,
            "destination-refused",
          );
      } else if (error !== recoveryWriteRefusal && error !== recoveryAlreadySentRefusal) return;
    } finally {
      setBusyAction(null);
      releaseInFlightRecovery();
      if (submissionFailed && source.alive && draftEditRevisionRef.current !== submittedRevision) {
        // The recovery autosave effect is suppressed while the guard is held.
        // Persist edits typed during the failed send through the recovery
        // chain so reloading does not merge them with the older record as two
        // separate copies.
        const activeRecoveryId = source.getSnapshot().activeRecoveryId;
        if (activeRecoveryId === null) {
          source.persistDraft(textRef.current);
        } else {
          void source.queueRecoveryPersistence(
            activeRecoveryId,
            textRef.current,
            attachments.toInputAttachments(),
            skillNamesRef.current,
            selectionMetaRef.current.commandNames,
            submissionMentions({
              text: textRef.current,
              skillNames: skillNamesRef.current,
              commandNames: selectionMetaRef.current.commandNames,
              mentions: selectionMetaRef.current.mentions,
            }),
            undefined,
            source.getSnapshot().adoptedImageMarkers,
            source.getSnapshot().adoptedImageRanges,
          );
        }
      }
      releaseRecoveryOperation();
    }
  }
  async function stop(): Promise<void> {
    if (isBusy()) return;
    // Same press-time rule as Steer: the turn this button was rendered for can
    // have ended by the time the press lands.
    const reason = pressRefusal(ref, "stop");
    if (reason !== undefined) {
      toasts.push("error", reason === NO_ACTIVE_TURN ? `Interrupt failed: ${reason}` : reason);
      return;
    }
    setBusyAction("interrupt");
    try {
      await threadsStore.getState().interrupt(ref);
    } catch (err) {
      toasts.push("error", sessionActionError("Interrupt failed", err));
    } finally {
      setBusyAction(null);
    }
  }

  function liveAvailability(targetRef: string = ref) {
    const target = liveThreadModel(targetRef);
    if (!target) return { canSend: false, canQueue: false };
    const state = threadsStore.getState();
    return composerAvailability(
      target,
      ownPendingSend(pendingTurnEntries(targetRef, "send")),
      state.restartBlockingObligations.has(targetRef),
      {
        uncertainMessages: hasBlockedUnknown(targetRef),
        stopInFlight: state.stoppingRefs.has(targetRef),
        queuedNonSend: hasQueuedNonSend(targetRef),
        mutationStateAuthoritative: state.mutationAuthorityRefs.has(targetRef),
      },
    );
  }

  // The press routed Send/Queue on the DISPLAYED session's availability. A
  // retargeted recovery resend targets a destination that can be running a
  // turn of its own by the time the send reaches it, and a fresh turn/start
  // there is refused outright - stranding the send as a rejected recovery
  // under a session the user is not looking at. The implicit Send/Queue
  // choice is re-derived from the hydrated destination and its own pending
  // input; explicitly requested control actions (Steer, drain) pass through.
  function destinationSendRoute(targetRef: string, kind: "send" | "queue" | "steer" | "drain") {
    if (kind !== "send" && kind !== "queue") return kind;
    const allowed = liveAvailability(targetRef);
    if (!allowed.canSend && !allowed.canQueue) {
      throw new DestinationRouteRefused(targetRef);
    }
    return allowed.canQueue ? "queue" : "send";
  }

  async function submitFromLiveState(): Promise<void> {
    if (isBusy()) return;
    const current = source.getSnapshot();
    const { text, skillNames, commandNames, mentions } = current;
    if (compositionIsEmpty({ text, attachments: attachments.items, skillNames, commandNames, mentions })) return;
    const allowed = liveAvailability();
    if (!allowed.canSend && !allowed.canQueue) {
      toasts.push("error", "Send is not available for this session");
      return;
    }
    await submit(allowed.canQueue ? "queue" : "send");
  }

  // The pending-row seam's composer-side callbacks (queueRowInsert.ts): the
  // transcript's pending rows hand a queued row's text, or a recovery
  // record's editing, back to this composer through them. The drain halves
  // of the retired strip's prop bundle are gone - the composer's own Steer
  // control routes the drain (decideSteerRoute), and its submit path already
  // owns the recovery-resend and busy-gate machinery the strip duplicated.
  const queueRowActions = {
    onRestoreToComposer: restoreTextToComposer,
    onEditRecovery: activateRecovery,
  };
  return {
    availability,
    busy,
    showStop: !!model && controlsFor(model).stop,
    submitFromLiveState,
    submit,
    stop,
    queueRowActions,
  };
}
