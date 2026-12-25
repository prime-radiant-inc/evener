// One provisional transcript row per undelivered message. The shared
// pending-message projection owns membership, order and display identity;
// each delivery family supplies the controls for its current owner.
// ConversationBody mounts this stack in its trailing virtual-list row, below
// the recorded transcript and scrolling with it.

import {
  type ComposerMention,
  errorText,
  formatElapsed,
  hasForeignHarness,
  type ItemFile,
  type ItemImage,
  type ItemModel,
  isTurnActive,
  SHUT_DOWN_STATUSES,
  sessionActionError,
} from "@evener/appwire-client";
import type { PendingMessage } from "@evener/appwire-client/state/mutation";
import {
  canEditQueuedMessage,
  canRemoveQueuedMessage,
  type PendingMessageFile,
  type PendingMessageImage,
  queueEntryAt,
  reflectedMutationIds,
} from "@evener/appwire-client/state/mutation";
import type { JSX, ReactNode } from "react";
import { useEffect, useMemo, useRef, useState } from "react";
import { copyToClipboard } from "../../../../shell/palette/commands";
import { controlsFor, pressLocalRecoveryFenced, pressRefusal } from "../../../../stores/liveControls";
import type {
  MutationAttachment,
  MutationOutboxRecord,
  MutationRecoveryRecord,
} from "../../../../stores/mutationOutbox";
import { isUnansweredClear, mayHaveArrived } from "../../../../stores/mutationOutbox";
import { ownerHandoffRef } from "../../../../stores/recoveryFence";
import {
  threadsStore,
  useEditableQueuedMutationEntries,
  useRetryBlockedForTarget,
  useThreadsStore,
} from "../../../../stores/threads";
import { Button, IconButton, useToasts } from "../../../../widgets";
import { QUEUE_ACTIONS_RECOVERY_FENCED_REASON } from "../../composer/controlTooltips";
import type { PendingTurnEntry } from "../../composer/queue/pendingReconcile";
import {
  discardRecoveryPendingTurn,
  refreshPendingTurnsProjection,
  removeQueuedPendingTurn,
  retryBlockedPendingTurn,
  retryUnansweredClearPendingTurn,
  useBlockedMessageEntries,
  useCanceledMessageEntries,
  useEditablePendingMutationIds,
  usePendingMessages,
  usePendingTurnEntries,
  useRecoveryMessageEntries,
} from "../../composer/queue/pendingTurnsStore";
import {
  commandMarkers,
  outboxRecordPreview,
  pendingEntryPreview,
  skillMarkers,
  truncateForDisplay,
} from "../../composer/queue/queueDisplay";
import {
  consumeQueueRowRestore,
  requestQueueRowRestore,
  useActiveRecoveryIds,
  useComposerBusy,
  waitForQueueRowRestoreConsumed,
} from "../../composer/queueRowInsert";
import { useSessionNow } from "../../liveness";
import { pendingMessageCaption } from "../../pending/pendingMessageCaption";
import { rowMatchesIdentity, withoutActiveRecoveries } from "../../pending/pendingMessageLiveEdge";
import { pendingRowActionOwner } from "../../pending/usePendingMessageActions";
import styles from "./pendingrowstack.module.css";
import { UserMessageView } from "./UserMessageItem";

// The steer-family filter, kept for Session's epoch and the announcements
// region (the held-steer family's live-gate consumers). The stack itself
// renders every family now.
export function heldSteerEntries(
  entries: readonly PendingTurnEntry[],
  queueStripIds?: ReadonlySet<string>,
): PendingTurnEntry[] {
  return entries.filter(
    (entry) =>
      (entry.method === "steer" || entry.method === "drain" || entry.method === "promote") &&
      !queueStripIds?.has(entry.id) &&
      entry.state !== "blockedUnknown" &&
      entry.state !== "canceled",
  );
}

// The caption state table (steering-ghost spec §4, extended to send/queue):
// both arms read the thread STATUS TYPE (isTurnActive), never
// model.activeTurnId - the projector closes one turn row before opening the
// next, so the id goes false between inline turns while the run continues
// (#1330). The count is elapsed time from createdAt through the package's
// formatElapsed, and is omitted entirely when createdAt is unknown - never
// NaN, never a false 0s.
export interface HeldCaptionParts {
  stage: "next-turn" | "step-finishes" | "joining" | "waiting-for-hub" | "sending" | "queued";
  held: boolean;
  elapsedMs?: number;
}

const HELD_STAGE_LABELS: Record<HeldCaptionParts["stage"], string> = {
  "next-turn": "Delivers with the next turn",
  "step-finishes": "Delivers when this step finishes",
  joining: "Joining this turn",
  "waiting-for-hub": "Waiting for the hub",
  sending: "Sending",
  queued: "Queued for the next turn",
};

export function heldCaptionParts(
  entry: PendingTurnEntry,
  turnActive: boolean,
  now: number,
  hubRefused = false,
): HeldCaptionParts {
  if (entry.method === "send")
    return {
      stage: "sending",
      held: false,
      ...(entry.createdAt !== undefined ? { elapsedMs: now - entry.createdAt } : {}),
    };
  if (entry.method === "queue")
    return {
      stage: "queued",
      held: false,
      ...(entry.createdAt !== undefined ? { elapsedMs: now - entry.createdAt } : {}),
    };
  let stage: HeldCaptionParts["stage"];
  let held: boolean;
  if (hubRefused) {
    // A hub-refused steer waits on the store's paced retry, not on the turn:
    // the caption must not read as an ordinary in-flight join while the hub
    // has explicitly not accepted the row yet.
    stage = "waiting-for-hub";
    held = false;
  } else {
    held = entry.state === "accepted";
    // An accepted steer waits out the running step; a submitting one joins
    // the turn already in flight.
    stage = !turnActive ? "next-turn" : held ? "step-finishes" : "joining";
  }
  return entry.createdAt === undefined ? { stage, held } : { stage, held, elapsedMs: now - entry.createdAt };
}

export function heldCaption(entry: PendingTurnEntry, turnActive: boolean, now: number, hubRefused = false): string {
  const { stage, held, elapsedMs } = heldCaptionParts(entry, turnActive, now, hubRefused);
  const label = HELD_STAGE_LABELS[stage];
  if (elapsedMs === undefined) return label;
  const elapsed = formatElapsed(elapsedMs);
  return held ? `${label} · held ${elapsed}` : `${label} · ${elapsed}`;
}

// The pending set's arrival counter, mirroring askDockStore's activationEpoch
// semantics: bumps when an id joins the current pending set, never on removal
// (a departure is the announcements region's job, not new content). The
// comparison is against the PREVIOUS observation, not a lifetime set: a
// retried blocked/canceled mutation re-enters holding the id it already had,
// and its reappeared row is new content again for a scrolled-away reader.
// `visible` carries Session's §1 live gate: a suppressed surface counts no
// arrivals.
const NO_VISIBLE_ROWS: readonly { id: string; displayId?: string }[] = [];

// The new-content pill's arrival edge counts the visible pending MESSAGES -
// the same rows the stack renders from the shared projection - not this
// client's pending entries alone. The reconcile excludes identities the
// daemon's queue already reflects, so an entries-keyed epoch never fired
// for a queue row another client queued (issue #6363); the projection is the
// one set that holds every family the pane can see (own holds, the daemon's
// queue, its executions, the durable failure rows). Rows key on their
// display identity - `displayId ?? id` - so a row that merges from source
// to consumer (a promotion absorbing its queue entry) is the SAME arrival,
// never a second one. Removers never bump, and a pane's first observation
// baselines without firing (a pane opened with work already in flight
// scrolled to the end on mount).
export function useHeldSteerEpoch(
  ref: string,
  rows: readonly { id: string; displayId?: string }[],
  visible: boolean,
): number {
  const [epoch, setEpoch] = useState(0);
  const prevRef = useRef<{ ref: string; ids: ReadonlySet<string> } | null>(null);
  const visibleRows = visible ? rows : NO_VISIBLE_ROWS;
  const ids = useMemo(() => new Set(visibleRows.map((row) => row.displayId ?? row.id)), [visibleRows]);
  useEffect(() => {
    const prev = prevRef.current;
    prevRef.current = { ref, ids };
    if (prev?.ref !== ref) return;
    const added = visibleRows.some((row) => !prev.ids.has(row.displayId ?? row.id));
    if (!added) return;
    setEpoch((count) => count + 1);
  }, [ref, ids, visibleRows]);
  return epoch;
}

function recordPreview(record: MutationOutboxRecord): string {
  // A durable row is a transcript bubble: the whole message body reads in
  // place, never a 140-character cut that forces Edit to inspect the rest.
  // Previews stay for preview-only records (the daemon's queued preview).
  return pendingEntryPreview(outboxRecordPreview(record));
}

function recoveryPreview(record: MutationRecoveryRecord): string {
  switch (record.method) {
    case "turn/interrupt":
      return "Stop didn't reach the session";
    case "turn/cancelQueued":
      return "Couldn't remove this message from the queue";
    case "thread/clear":
      return "Couldn't clear this session";
    default:
      return recordPreview(record);
  }
}

// The queue controls' icon glyphs: one aria-hidden element per verb, shared
// by every row family that offers the verb.
const GLYPH_EDIT = <span aria-hidden="true">✎</span>;
const GLYPH_REMOVE = <span aria-hidden="true">✕</span>;
const GLYPH_STEER = <span aria-hidden="true">⇧</span>;

// The provisional bubble every pending family starts from; only the text and
// the gallery bytes differ between a queue entry, a durable record and the
// merged projection row that owns it.
function pendingItem(id: string, text: string, images?: ItemImage[], files?: readonly PendingMessageFile[]): ItemModel {
  const itemFiles = itemFilesOf(files);
  return {
    id,
    turnId: "",
    type: "userMessage",
    text,
    ...(images !== undefined && images.length > 0 ? { images } : {}),
    ...(itemFiles.length > 0 ? { files: itemFiles } : {}),
  };
}

// The bubble's file chips: the pending projection's file record carries no
// bytes and may predate the size, path, or hash it now records, so the display
// type's required size floors at zero rather than dropping the chip.
function itemFilesOf(files: readonly PendingMessageFile[] | undefined): ItemFile[] {
  return (files ?? []).map((file) => ({
    name: file.name,
    size: file.size ?? 0,
    ...(file.mediaType !== undefined ? { mediaType: file.mediaType } : {}),
    ...(file.marker !== undefined ? { marker: file.marker } : {}),
    ...(file.path !== undefined ? { path: file.path } : {}),
    ...(file.sha !== undefined ? { sha: file.sha } : {}),
  }));
}

// One row shell for every pending family. The families differ in their item,
// caption, controls and data attributes, never in the li/UserMessageView
// scaffold; the caller keeps the `key` because React reads it from the mapped
// element.
function PendingRow({
  item,
  provisional,
  footer,
  kind,
  busy,
}: {
  item: ItemModel;
  provisional: string;
  footer?: ReactNode;
  kind?: string;
  busy?: boolean;
}): JSX.Element {
  return (
    <li data-kind={kind} data-busy={busy ? "true" : undefined}>
      <UserMessageView item={item} opensExchange={false} provisional={provisional} footer={footer} />
    </li>
  );
}

export function PendingRowStack({
  ref: sessionRef,
  paneId,
}: {
  ref: string;
  // The seat the stack mounts under: restore requests address this pane the
  // way quote inserts do, so one ref's two mounted composers (an embedded
  // cascade column) never both consume one request.
  paneId?: string;
}): JSX.Element | null {
  const entries = usePendingTurnEntries(sessionRef);
  const queueStripIds = useEditablePendingMutationIds(sessionRef);
  const blockedEntries = useBlockedMessageEntries(sessionRef);
  const canceledEntries = useCanceledMessageEntries(sessionRef);
  const recoveryEntries = useRecoveryMessageEntries(sessionRef);
  // The composer's live recovery composition never renders as a row: the
  // message being edited is already visible as the composition under edit,
  // and the retired strip's activeRecoveryId exclusion moves with it.
  const activeRecoveryIds = useActiveRecoveryIds(sessionRef);
  const composerBusy = useComposerBusy(sessionRef);
  const visibleRecoveryEntries = recoveryEntries.filter((record) => !activeRecoveryIds.has(record.clientMutationId));
  // This client's unattempted editable rows (the queueStripIds set's own
  // selector): an empty drain or a remove-only promotion parks here as a
  // durable local row - the waiting family, rendered with its own
  // Edit/Remove affordances below.
  const model = useThreadsStore((s) => s.threads.get(sessionRef));
  const mutationAuthoritative = useThreadsStore((s) => s.mutationAuthorityRefs.has(sessionRef));
  const managedByAnotherAgent = model !== undefined && ownerHandoffRef(model, mutationAuthoritative) !== undefined;
  // The ONE reflected-identity rule (the appwire core's own): an id the
  // live model already carries - a delivered transcript item or a daemon
  // queue row - is not a waiting row, or a send that landed would render
  // both as its delivered row and as its durable waiting row.
  const reflectedIds = reflectedMutationIds(model);
  const editableEntries = useEditableQueuedMutationEntries(sessionRef).filter(
    (record) => record.state === "submitting" && !reflectedIds.has(record.clientMutationId),
  );
  const refusedId = useThreadsStore((s) => s.transientRefusalPaces.get(sessionRef)?.clientMutationId);
  // The merged pending-message projection is the one place that joins a
  // daemon queue row with the durable family that owns it: the queue wire
  // carries no image field (its preview speaks the [image] grammar only
  // for a textless entry), so a queued text-and-image row arrives with no
  // image trace the row itself can read. The projection keeps the family's
  // real imageCount - and the bytes, when this client holds them - so the
  // queue rows below can refuse the image-destroying Edit and render the
  // gallery the wire could not describe.
  const mergedPendingRows = usePendingMessages(sessionRef);
  const mergedRowByQueueEntryId = useMemo(() => {
    const byEntryId = new Map<string, PendingMessage>();
    for (const row of mergedPendingRows) {
      for (const entryId of row.queueEntryIds) byEntryId.set(entryId, row);
      if (row.queueEntryId) byEntryId.set(row.queueEntryId, row);
    }
    return byEntryId;
  }, [mergedPendingRows]);
  const mergedRowByWireId = useMemo(() => {
    const byId = new Map<string, PendingMessage>();
    for (const row of mergedPendingRows) {
      byId.set(row.id, row);
      for (const record of [row.outbox, row.optimistic]) {
        if (record) byId.set(record.clientMutationId, row);
      }
    }
    for (const mutation of model?.pendingMutations ?? []) {
      for (const id of mutation.queueEntryIds ?? []) {
        const row = mergedRowByQueueEntryId.get(id);
        if (!row) continue;
        byId.set(mutation.clientMutationId, row);
        break;
      }
    }
    return byId;
  }, [mergedPendingRows, mergedRowByQueueEntryId, model?.pendingMutations]);
  // An edited recovery shares its storage id with the original wire attempt,
  // but owns a separate row and separate controls.
  const mergedRowByRecoveryId = useMemo(
    () =>
      new Map(
        mergedPendingRows.flatMap((row) => (row.recovery ? [[row.recovery.clientMutationId, row] as const] : [])),
      ),
    [mergedPendingRows],
  );
  // The caption reads the same clock the liveness line does: Session's 3s
  // SessionNowContext tick, so no per-second machinery re-renders the
  // virtualized row.
  const now = useSessionNow();
  const toasts = useToasts();
  const [busyEntryIds, setBusyEntryIds] = useState<ReadonlySet<string>>(new Set());
  const [retryErrors, setRetryErrors] = useState<ReadonlyMap<string, string>>(new Map());
  const localActions = useRef(new Set<string>());

  const queue = model?.queue ?? null;
  const ids = queue?.ids;
  const texts = queue?.texts;
  const preview = queue?.preview;
  const rowCount = preview?.length ?? texts?.length ?? ids?.length ?? 0;
  const hasIds = ids !== undefined;
  const hasTexts = texts !== undefined;
  const depth = queue?.depth ?? 0;
  const pendingQueueEntries = useMemo(
    () =>
      entries.filter(
        (entry) =>
          entry.method === "queue" &&
          entry.state !== "blockedUnknown" &&
          entry.state !== "canceled" &&
          !queueStripIds.has(entry.id),
      ),
    [entries, queueStripIds],
  );
  // One preview per entry, computed once per projection change: the
  // pending-entry rows below render it as their text, and the daemon-row
  // twin check reads its queue-method subset as a matching key - the
  // optimistic twin renders instead of the daemon row (it carries
  // createdAt), so the daemon row and its twin never both render. Edits
  // remove the daemon row first and leave the optimistic pending row for
  // the composition; the pending side owns everything it can be reconciled
  // against.
  const entryPreviews = useMemo(() => {
    const previews = new Map<string, string>();
    for (const entry of entries) previews.set(entry.id, pendingEntryPreview(entry));
    return previews;
  }, [entries]);
  const pendingTexts = useMemo(
    () => new Set(pendingQueueEntries.map((entry) => entryPreviews.get(entry.id) ?? "")),
    [pendingQueueEntries, entryPreviews],
  );

  const turnActive = isTurnActive(model?.status.type ?? "");
  // The queue of a session that shut down waits in its files: changing it takes
  // the runtime that a message to the session starts.
  const queueAtRest = SHUT_DOWN_STATUSES.has(model?.status.type ?? "");

  // The recovery fence, re-read live at the press (the same render-vs-press
  // rule every queue press follows): the hub refuses the queue's verbs for
  // the obligation's whole window. Shared by the three daemon-queue action
  // handlers below; guardSteerPress adds the live-controls refusal check
  // the Steer-now press carries.
  const guardQueuePress = (): boolean => {
    const liveStatus = threadsStore.getState().threads.get(sessionRef)?.status.type ?? "";
    if (pressLocalRecoveryFenced(sessionRef) || SHUT_DOWN_STATUSES.has(liveStatus)) {
      toasts.push("error", QUEUE_ACTIONS_RECOVERY_FENCED_REASON);
      return true;
    }
    return false;
  };
  const guardSteerPress = (): boolean => {
    if (guardQueuePress()) return true;
    const refusal = pressRefusal(sessionRef, "drain");
    if (refusal !== undefined) {
      toasts.push("error", refusal);
      return true;
    }
    return false;
  };

  // Steer-now on a daemon queue row: promote that row into the running turn.
  async function handlePromote(
    index: number,
    entryId: string,
    displayText: string,
    skillNames?: readonly string[],
    commandNames?: readonly string[],
    images?: readonly PendingMessageImage[],
    files?: readonly PendingMessageFile[],
    attachments?: readonly MutationAttachment[],
    sourceMutationId?: string,
  ): Promise<void> {
    if (guardSteerPress()) return;
    setRowBusy(entryId, true);
    try {
      await threadsStore.getState().promoteQueuedAsSteer(
        sessionRef,
        index,
        entryId,
        {
          text: displayText,
          skillNames,
          commandNames,
          ...(images && images.length > 0 ? { images } : {}),
          ...(files && files.length > 0 ? { files } : {}),
          ...(attachments && attachments.length > 0 ? { attachments } : {}),
        },
        sourceMutationId,
      );
    } catch (err) {
      toasts.push("error", sessionActionError("Couldn't steer with this message now", err));
    } finally {
      setRowBusy(entryId, false);
    }
  }

  async function handleCancel(index: number, entryId: string): Promise<void> {
    if (guardQueuePress()) return;
    setRowBusy(entryId, true);
    try {
      await threadsStore.getState().cancelQueued(sessionRef, index, entryId);
    } catch (err) {
      toasts.push("error", sessionActionError("Couldn't remove this message from the queue", err));
    } finally {
      setRowBusy(entryId, false);
    }
  }

  // Edit a daemon queue row. The message stays in the queue, and out of the
  // composer, until the daemon has handed it back: one that has already begun
  // runs, and a copy of it would run twice. A refusal's own row says why.
  async function handleEdit(
    index: number,
    entryId: string,
    text: string,
    skillNames?: readonly string[],
    commandNames?: readonly string[],
    mentions?: readonly ComposerMention[],
    knownAttachments = false,
  ): Promise<void> {
    if (guardQueuePress()) return;
    // Recheck attachment counts against live queue state before canceling so a
    // row carrying images or files can never lose its uploads.
    if (knownAttachments) return;
    const liveQueue = threadsStore.getState().threads.get(sessionRef)?.queue;
    if (liveQueue) {
      const byId = liveQueue.ids?.indexOf(entryId) ?? -1;
      const liveIndex = byId >= 0 ? byId : index;
      const liveEntry = queueEntryAt(liveQueue, liveIndex);
      if (liveEntry.imageCount > 0 || liveEntry.fileCount > 0) return;
    }
    setRowBusy(entryId, true);
    try {
      const message = await threadsStore.getState().editQueued(sessionRef, index, entryId, {
        text,
        skillNames,
        commandNames,
        mentions,
      });
      if (!message) return;
      requestQueueRowRestore(sessionRef, { recoveryRecord: message, target: paneId ?? null });
      // With no composer to open it, the message keeps its own row here.
      if (!(await waitForQueueRowRestoreConsumed(sessionRef))) consumeQueueRowRestore(sessionRef);
    } catch (err) {
      toasts.push("error", sessionActionError("Couldn't take this message out of the queue", err));
    } finally {
      setRowBusy(entryId, false);
    }
  }

  function setRowBusy(entryId: string, busy: boolean): void {
    setBusyEntryIds((prev) => {
      const next = new Set(prev);
      if (busy) next.add(entryId);
      else next.delete(entryId);
      return next;
    });
  }

  // Edit on this client's own durable rows (blocked, canceled, waiting): the
  // row's own destination identity governs its controls - a retargeted row
  // surfaced under the displayed ref carries the resumed session as its
  // targetRef, and the identity checks inside edit and remove reject a pane
  // ref that differs from the row's destination. An edit routes through the
  // restore seam so the composer's own gates (an attachment still encoding,
  // the recovery-operation lease) run BEFORE the durable claim, exactly
  // where the retired strip's handler ran them.
  async function handleLocalAction(record: MutationOutboxRecord, action: "edit" | "remove"): Promise<void> {
    const id = record.clientMutationId;
    if (localActions.current.has(id)) return;
    if (action === "edit") {
      requestQueueRowRestore(sessionRef, { outboxRecord: record, target: paneId ?? null });
      return;
    }
    localActions.current.add(id);
    setRowBusy(id, true);
    try {
      const ref = record.targetRef;
      if (!(await removeQueuedPendingTurn(id, ref))) {
        toasts.push("error", "This message changed elsewhere; reopen it to edit");
      }
      if (ref !== sessionRef) await refreshPendingTurnsProjection(sessionRef);
    } catch (error) {
      toasts.push("error", sessionActionError("Remove failed", error));
    } finally {
      localActions.current.delete(id);
      setRowBusy(id, false);
    }
  }

  async function handleRetry(record: MutationOutboxRecord): Promise<void> {
    setRowBusy(record.clientMutationId, true);
    setRetryErrors((errors) => {
      const next = new Map(errors);
      next.delete(record.clientMutationId);
      return next;
    });
    const reportFailure = (cause: string) =>
      setRetryErrors((errors) => new Map(errors).set(record.clientMutationId, `Retry failed: ${cause}`));
    try {
      const outcome = await retryBlockedPendingTurn(record.clientMutationId, sessionRef);
      if (!outcome.released) {
        const { current } = outcome;
        if (current?.state === "blockedUnknown")
          reportFailure("Delivery still cannot be checked. The original message is kept; you can send a new message.");
        else if (current?.state === "canceled")
          reportFailure("Still canceled by Stop. The original message is kept; press Retry again.");
      }
    } catch (error) {
      reportFailure(errorText(error));
    } finally {
      setRowBusy(record.clientMutationId, false);
    }
  }

  async function handleRetryClear(record: MutationRecoveryRecord): Promise<void> {
    setRowBusy(record.clientMutationId, true);
    try {
      await retryUnansweredClearPendingTurn(record.clientMutationId, sessionRef);
    } catch (error) {
      toasts.push("error", `Retry failed: ${errorText(error)}`);
    } finally {
      setRowBusy(record.clientMutationId, false);
    }
  }

  async function handleDismiss(record: MutationRecoveryRecord): Promise<void> {
    setRowBusy(record.clientMutationId, true);
    try {
      const discarded = await discardRecoveryPendingTurn(
        record.clientMutationId,
        sessionRef,
        undefined,
        record.compositionRevision ?? 0,
      );
      if (!discarded) toasts.push("error", "This message changed elsewhere; reopen it to edit");
    } catch (error) {
      toasts.push("error", `Couldn't dismiss this row: ${errorText(error)}`);
    } finally {
      setRowBusy(record.clientMutationId, false);
    }
  }

  async function handleCopy(record: MutationOutboxRecord): Promise<void> {
    setRowBusy(record.clientMutationId, true);
    try {
      const { text, skillNames, commandNames } = outboxRecordPreview(record);
      const content = [text, skillMarkers(skillNames), commandMarkers(commandNames)]
        .filter((part) => part !== "")
        .join("\n");
      await copyToClipboard(content);
      toasts.push("success", "Copied message");
    } catch (error) {
      toasts.push("error", `Couldn't copy message: ${errorText(error)}`);
    } finally {
      setRowBusy(record.clientMutationId, false);
    }
  }

  // The count signal carries what the stack renders: recovery rows the
  // composer's live composition already owns are excluded here exactly as
  // the render excludes them (the retired strip applied the same
  // activeRecoveryId cut at selection time).
  const queuedCount =
    depth +
    pendingQueueEntries.length +
    blockedEntries.length +
    canceledEntries.length +
    editableEntries.length +
    visibleRecoveryEntries.length;
  // One rendering per message: the durable families below own blockedUnknown
  // and canceled rows (their Retry affordance lives there), and this client's
  // editable queue rows own their unattempted entries, so the pending-entry
  // map must exclude exactly those ids or a row appears twice - once as an
  // in-flight entry and once as its durable replacement.
  const durableRowIds = useMemo(
    () =>
      new Set([
        ...blockedEntries.map((record) => record.clientMutationId),
        ...canceledEntries.map((record) => record.clientMutationId),
        ...queueStripIds,
      ]),
    [blockedEntries, canceledEntries, queueStripIds],
  );
  const stackEntries = entries.filter((entry) => !durableRowIds.has(entry.id));
  const visibleMessages = withoutActiveRecoveries(mergedPendingRows, activeRecoveryIds);
  if (visibleMessages.length === 0) return null;

  // The controls read the model at the press, not at the render: the turn can
  // have ended in between (stores/liveControls.ts).
  const controls = model ? controlsFor(model) : { drain: false, reason: { drain: undefined } };

  function renderLocalActions(record: MutationOutboxRecord, rowBusy: boolean): JSX.Element {
    return (
      <>
        {!managedByAnotherAgent && canEditQueuedMessage(record) && (
          <IconButton
            label="Edit message"
            icon={GLYPH_EDIT}
            size="sm"
            // The composer's live busy gate keeps Edit from racing an
            // in-flight submit, read through the seam store.
            disabled={rowBusy || composerBusy}
            disabledReason={composerBusy ? "Wait for the current message to finish sending" : ""}
            onClick={() => void handleLocalAction(record, "edit")}
          />
        )}
        {canRemoveQueuedMessage(record) && (
          <IconButton
            label="Remove from queue"
            icon={GLYPH_REMOVE}
            size="sm"
            variant="danger"
            disabled={rowBusy}
            onClick={() => void handleLocalAction(record, "remove")}
          />
        )}
      </>
    );
  }

  const foreignHarness = model !== undefined && hasForeignHarness(model);
  const renderById = new Map<string, () => JSX.Element>();
  stackEntries.forEach((entry) => {
    const message = mergedRowByWireId.get(entry.id);
    if (!message) return;
    const hubRefused = entry.id === refusedId && entry.state === "submitting";
    renderById.set(message.id, () => (
      <PendingRow
        key={message.displayId ?? message.id}
        item={pendingItem(message.id, message.displayText || "[queued messages]", message.images, message.files)}
        provisional={pendingMessageCaption(message, turnActive, now, hubRefused, foreignHarness)}
        busy={hubRefused}
      />
    ));
  });
  for (let index = 0; index < rowCount; index += 1) {
    if (!queue) break;
    const queueEntry = queueEntryAt(queue, index);
    const { entryId, fullText, clientMutationId: mutationId } = queueEntry;
    const entrySkillNames = queue?.skillNames?.[index];
    const entryCommandNames = queue?.commandNames?.[index];
    const entryMentions = queue?.mentions?.[index]?.flatMap((item): ComposerMention[] =>
      item.kind === "skill" || item.kind === "command" ? [{ ...item, kind: item.kind }] : [],
    );
    const entryPreview = truncateForDisplay(preview?.[index] ?? fullText ?? "");
    const namedMarkers = [skillMarkers(entrySkillNames ?? []), commandMarkers(entryCommandNames ?? [])]
      .filter(Boolean)
      .join(" ");
    // The daemon's generic "[N skills]" preview doubles the named
    // markers a selection-only row already renders - suppress it so the
    // synthetic placeholder never reads as the message (the retired
    // strip's own rule).
    const genericSelectionPlaceholder =
      (fullText ?? "").trim() === "" &&
      namedMarkers !== "" &&
      /^\[\d*\s*(skills?|commands?)\]$/i.test(entryPreview.trim());
    const previewText = genericSelectionPlaceholder ? "" : entryPreview;
    // The optimistic twin owns the row while this client's durable
    // record reconciles against the daemon's queue.
    if (pendingTexts.has(entryPreview) && entryId === undefined) continue;
    // The merged projection row that owns this queue entry, when one
    // does: its family holds what the wire dropped (image counts, and
    // the bytes when this client submitted them).
    const mergedRow =
      (entryId !== undefined ? mergedRowByQueueEntryId.get(entryId) : undefined) ??
      (mutationId !== undefined ? mergedRowByWireId.get(mutationId) : undefined) ??
      mergedPendingRows.find((row) => row.queueIndex === index);
    if (!mergedRow || pendingRowActionOwner(mergedRow) !== "queue") continue;
    const busy = (entryId !== undefined && busyEntryIds.has(entryId)) || mergedRow.method !== "queue";
    const actionsAvailable = hasIds && entryId !== undefined;
    // The restore seam is text-and-selections only: the queue projection
    // carries no image bytes, so an edit's cancel would destroy the row's
    // attachments permanently. Any attachment-bearing row refuses Edit for that
    // reason - not just a textless image-only row, which a selection
    // would otherwise make look editable. The wire's preview speaks the
    // image grammar only for a textless entry, so the row's own reading
    // joins the merged projection's: the durable family that owns this
    // queue entry still knows the real counts the wire dropped.
    const carriesImages = queueEntry.imageCount > 0 || mergedRow.imageCount > 0;
    const carriesFiles = queueEntry.fileCount > 0 || mergedRow.fileCount > 0;
    const carriesAttachments = carriesImages || carriesFiles;
    const imageOnly =
      hasTexts &&
      (fullText ?? "").trim() === "" &&
      (entrySkillNames?.length ?? 0) === 0 &&
      (entryCommandNames?.length ?? 0) === 0;
    const editDisabledReason = queueAtRest
      ? QUEUE_ACTIONS_RECOVERY_FENCED_REASON
      : carriesImages && carriesFiles
        ? "Editing can't take the attachments back - remove the message and re-attach them instead"
        : carriesFiles
          ? "Editing can't take the file back - remove the message and re-attach it instead"
          : carriesImages
            ? "Editing can't take the image back - remove the message and re-attach it instead"
            : "";
    const actions = actionsAvailable ? (
      <>
        <IconButton
          label="Steer now"
          icon={GLYPH_STEER}
          size="sm"
          disabled={!controls.drain || busy}
          onClick={() => {
            if (entryId !== undefined) {
              // The ghost's display text: the row's full text, or -
              // for a blank row - the same stripped preview the row
              // renders (nothing for a selection-only row, where the
              // named markers carry the whole content). The merged row's
              // images ride along: the promotion's optimistic input is
              // the one place the in-flight and refused states read
              // from, so it must carry the count the queue wire dropped
              // or the entry's Edit would unlock mid-transition.
              const rowText = fullText ?? "";
              const displayText = rowText.trim() !== "" ? rowText : previewText;
              void handlePromote(
                index,
                entryId,
                displayText,
                entrySkillNames,
                entryCommandNames,
                mergedRow?.images,
                mergedRow?.files,
                (mergedRow.outbox?.attachments?.length
                  ? mergedRow.outbox.attachments
                  : mergedRow.optimistic?.attachments) as readonly MutationAttachment[] | undefined,
                mutationId,
              );
            }
          }}
        />
        {!managedByAnotherAgent && (
          <IconButton
            label="Edit message"
            icon={GLYPH_EDIT}
            size="sm"
            disabled={!hasTexts || imageOnly || carriesAttachments || queueAtRest || busy}
            disabledReason={editDisabledReason}
            onClick={() => {
              if (entryId !== undefined && fullText !== undefined) {
                handleEdit(
                  index,
                  entryId,
                  fullText,
                  entrySkillNames,
                  entryCommandNames,
                  entryMentions,
                  carriesAttachments,
                );
              }
            }}
          />
        )}
        <IconButton
          label="Remove from queue"
          icon={GLYPH_REMOVE}
          variant="danger"
          size="sm"
          disabled={queueAtRest || busy}
          disabledReason={queueAtRest ? QUEUE_ACTIONS_RECOVERY_FENCED_REASON : ""}
          onClick={() => {
            if (entryId !== undefined) void handleCancel(index, entryId);
          }}
        />
      </>
    ) : undefined;
    // A blank full text leaves the preview to speak: the daemon's image
    // grammar ("[image]", "[N images]") is the row's whole content for a
    // textless foreign entry, so an empty composed body never renders an
    // empty bubble. The gallery is the one this client can still prove:
    // the merged row's family holds the bytes the queue wire never carries.
    renderById.set(mergedRow.id, () => (
      <PendingRow
        key={mergedRow.displayId ?? mergedRow.id}
        item={pendingItem(
          entryId ?? `queue_${index}`,
          mergedRow.method !== "queue"
            ? mergedRow.displayText
            : [fullText !== undefined && fullText.trim() !== "" ? fullText : previewText, namedMarkers]
                .filter(Boolean)
                .join(" "),
          mergedRow.images,
          mergedRow.files,
        )}
        provisional={pendingMessageCaption(mergedRow, turnActive, now, false, foreignHarness)}
        footer={actions}
        kind="queued"
      />
    ));
  }
  editableEntries.forEach((record) => {
    const message = mergedRowByWireId.get(record.clientMutationId);
    if (
      !message ||
      message.outbox?.clientMutationId !== record.clientMutationId ||
      pendingRowActionOwner(message) !== "local"
    )
      return;
    // The waiting family: this client's unattempted editable rows - the
    // same durable-local slot the retired strip's waiting kind held.
    const rowBusy = busyEntryIds.has(record.clientMutationId);
    const hubRefused = record.clientMutationId === refusedId;
    const actions = renderLocalActions(record, rowBusy);
    // The merged projection row for this record holds the submission's
    // image bytes - the waiting row renders the gallery the record's
    // preview text cannot describe.
    renderById.set(message.id, () => (
      <PendingRow
        key={message.displayId ?? message.id}
        item={pendingItem(
          record.clientMutationId,
          recordPreview(record) || "[queued messages]",
          message.images,
          message.files,
        )}
        provisional={hubRefused ? "Waiting for the hub" : "Waiting to send"}
        footer={actions}
        kind="waiting"
        busy={hubRefused}
      />
    ));
  });
  [
    ...blockedEntries.map((record) => ({ kind: "blocked" as const, record })),
    ...canceledEntries.map((record) => ({ kind: "canceled" as const, record })),
  ].forEach(({ kind, record }) => {
    const message = mergedRowByWireId.get(record.clientMutationId);
    if (
      !message ||
      message.outbox?.clientMutationId !== record.clientMutationId ||
      pendingRowActionOwner(message) !== "local"
    )
      return;
    const rowBusy = busyEntryIds.has(record.clientMutationId);
    const retryError = retryErrors.get(record.clientMutationId);
    const text = recordPreview(record);
    const actions = (
      <>
        {renderLocalActions(record, rowBusy)}
        {/* The message of an edit that nobody has answered: its words can be
            kept, but not changed while it may still run. */}
        {record.method === "turn/cancelQueued" && text !== "" && (
          <Button size="sm" variant="quiet" disabled={rowBusy} onClick={() => void handleCopy(record)}>
            Copy
          </Button>
        )}
        <RetryButton record={record} busy={rowBusy} onRetry={() => void handleRetry(record)} />
      </>
    );
    const label = kind === "canceled" ? "Canceled by Stop" : "Delivery uncertain";
    // A failed Retry has to announce itself: the provisional caption is
    // an ordinary span, so the error gets its own live node - the
    // retired strip rendered it with role="alert". The merged projection
    // row holds the submission's image bytes through these states too -
    // the gallery survives a blocked or canceled delivery.
    renderById.set(message.id, () => (
      <PendingRow
        key={message.displayId ?? message.id}
        item={pendingItem(record.clientMutationId, text, message.images, message.files)}
        provisional={label}
        footer={
          <>
            {actions}
            {retryError !== undefined && <span role="alert">{retryError}</span>}
          </>
        }
        kind={kind}
      />
    ));
  });
  visibleRecoveryEntries.forEach((record) => {
    const message = mergedRowByRecoveryId.get(record.clientMutationId);
    if (!message || pendingRowActionOwner(message) !== "recovery") return;
    const rowBusy = busyEntryIds.has(record.clientMutationId);
    const isInterrupt = record.method === "turn/interrupt";
    // Stop, queue cancellation and Clear carry no editable composition.
    // Their refused rows offer Dismiss with the daemon's reason. A Clear that
    // got no answer from a stopped session offers Retry as well.
    const unansweredClear = isUnansweredClear(record);
    const isControlFailure = message.interrupt === true;
    // A message whose edit ended without an answer may have run, so its words are
    // there to copy.
    const editUnanswered = record.recoveryKind === "editing" && mayHaveArrived(record);
    const reason = record.recoveryReason;
    if (record.recoveryKind === "orphaned") {
      // The merged projection's recovery row is built from the family's own
      // input, so the gallery survives the refusal.
      renderById.set(message.id, () => (
        <PendingRow
          key={message.displayId ?? message.id}
          item={pendingItem(record.clientMutationId, recordPreview(record), message.images, message.files)}
          provisional="Destination deleted"
          footer={
            <Button size="sm" variant="quiet" disabled={rowBusy} onClick={() => void handleCopy(record)}>
              Copy
            </Button>
          }
          kind="orphaned"
        />
      ));
      return;
    }
    // A control failure is not a message: it carries no input, so say what
    // failed instead of offering to edit a Stop or an empty removal. The
    // refused row keeps the gallery too: the projection's recovery row holds
    // the family input's image bytes.
    renderById.set(message.id, () => (
      <PendingRow
        key={message.displayId ?? message.id}
        item={pendingItem(record.clientMutationId, recoveryPreview(record), message.images, message.files)}
        provisional={
          unansweredClear || editUnanswered
            ? "Delivery uncertain"
            : reason
              ? `Not delivered · ${reason}`
              : "Not delivered"
        }
        footer={
          isControlFailure || editUnanswered ? (
            <>
              {editUnanswered && (
                <Button size="sm" variant="quiet" disabled={rowBusy} onClick={() => void handleCopy(record)}>
                  Copy
                </Button>
              )}
              {unansweredClear && (
                <Button size="sm" variant="quiet" disabled={rowBusy} onClick={() => void handleRetryClear(record)}>
                  Retry
                </Button>
              )}
              <IconButton
                label="Dismiss"
                icon={GLYPH_REMOVE}
                size="sm"
                disabled={rowBusy}
                onClick={() => void handleDismiss(record)}
              />
            </>
          ) : managedByAnotherAgent ? undefined : (
            <IconButton
              label="Edit message"
              icon={GLYPH_EDIT}
              size="sm"
              // A refused control has to say so: the composer's live
              // busy gate (an in-flight submit/steer/drain) keeps the
              // press from racing, read through the seam store because
              // only the composer knows its own busyAction. The
              // refusal is aria-disabled rather than native, so the
              // reason stays reachable from the keyboard.
              disabled={rowBusy || composerBusy}
              disabledReason={composerBusy ? "Wait for the current message to finish sending" : ""}
              onClick={() => requestQueueRowRestore(sessionRef, { recoveryRecord: record, target: paneId ?? null })}
            />
          )
        }
        kind={isInterrupt ? "refused-stop" : isControlFailure ? "control-failure" : "refused"}
      />
    ));
  });
  // Families supply their controls, but only the shared projection owns row
  // membership and identity. One flat keyed list keeps the bubble mounted
  // when its source moves between transport, queue and execution families.
  return (
    <ul className={styles.stack} data-testid="pending-row-stack" data-queued-count={queuedCount}>
      {visibleMessages.map((message) => {
        const displayId = message.displayId ?? message.id;
        const render = renderById.get(message.id);
        return render ? (
          render()
        ) : (
          <PendingRow
            key={displayId}
            item={pendingItem(message.id, message.displayText, message.images, message.files)}
            provisional={pendingMessageCaption(
              message,
              turnActive,
              now,
              refusedId !== undefined && rowMatchesIdentity(message, refusedId),
              foreignHarness,
            )}
          />
        );
      })}
    </ul>
  );
}

// A durable failure row's Retry affordance, its own component so the
// retry-verdict hook runs once per ROW target (hooks cannot sit inside the
// map callback above): it subscribes to exactly the inputs the press's own
// retryBlockedForTarget reads, so the row re-renders precisely when its own
// verdict flips.
function RetryButton({
  record,
  busy,
  onRetry,
}: {
  record: MutationOutboxRecord;
  busy: boolean;
  onRetry(): void;
}): JSX.Element {
  // Retry is offered only when retryBlockedMutation can actually act, and
  // it acts on the ROW's own target - which for a retargeted row is not
  // this pane's ref. A blocked target keeps Retry disabled exactly as its
  // press would refuse. The busy state is a different verdict: transient
  // (this press's own in-flight window), so it refuses through
  // aria-disabled instead - a native disabled drops keyboard focus when
  // the label flips to "Retrying…", stranding a keyboard reader whose
  // retry then failed with no control to re-press. The widget swallows
  // the click itself.
  const retryBlocked = useRetryBlockedForTarget(record.targetRef);
  return (
    <Button
      size="sm"
      variant="quiet"
      disabled={retryBlocked}
      aria-disabled={busy ? "true" : undefined}
      onClick={onRetry}
    >
      {busy ? "Retrying…" : "Retry"}
    </Button>
  );
}
