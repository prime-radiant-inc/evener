// useAttachments orchestrates the composer's staged-attachment pipeline
// (parity-m5-composer.md §G, contracts §Attachments): validate against the
// package's attachmentLimits, classify each pick as an image or an ordinary
// file, reserve a marker + splice it into the composer text synchronously
// (before any async work - test-composer-image-markers.js's own "pending: true"
// contract), then settle one at a time. Images decode + encode via
// encodeImage.ts and keep the encoded bytes; files keep their raw File bytes
// and are hashed. An image the decoder refuses settles as a file when its
// source fits the file caps. By default the bag belongs to the mounted
// composer. A caller can supply an in-memory store to retain the bag and its
// continuations across remounts. Bytes never go through localStorage.
import {
  type AttachmentKind,
  admissionRejection,
  attachmentMarkerKey,
  attachmentMarkerRanges,
  type ComposerMention,
  classifyAttachmentKind,
  type ImageMarkerRange,
  insertMarker,
  isRasterImageMediaType,
  MAX_ATTACHMENT_BYTES,
  MAX_ATTACHMENTS,
  MAX_FILE_BYTES,
  MAX_IMAGE_SOURCE_BYTES,
  MAX_SOURCE_PIXELS,
  MAX_TOTAL_ATTACHMENT_BYTES,
  MAX_TOTAL_FILE_BYTES,
  markerText,
  nextComposerImageMarker,
  parseAttachmentMarkerKey,
  stripMarker,
  stripMarkerAt,
  type TextSplice,
} from "@evener/appwire-client";
import { type SetStateAction, useMemo, useState } from "react";
import { useStore } from "zustand";
import { createStore } from "zustand/vanilla";
import { snapshotBlob, type WebInputAttachment } from "../../../../stores/attachmentHydration";
import { createSecureUUID } from "../../../../stores/secureUUID";
import { encodeImage, ImageEncodeError } from "./encodeImage";

const MAX_SOURCE_MEGAPIXELS = Math.floor(MAX_SOURCE_PIXELS / 1_000_000);
const MAX_ATTACHMENT_MB = Math.round(MAX_ATTACHMENT_BYTES / (1024 * 1024));
const MAX_FILE_MB = Math.round(MAX_FILE_BYTES / (1024 * 1024));
const MAX_IMAGE_SOURCE_MB = Math.round(MAX_IMAGE_SOURCE_BYTES / (1024 * 1024));
const MAX_TOTAL_FILE_MB = Math.round(MAX_TOTAL_FILE_BYTES / (1024 * 1024));
const MAX_TOTAL_ATTACHMENT_MB = Math.round(MAX_TOTAL_ATTACHMENT_BYTES / (1024 * 1024));

interface StagingBudget {
  fileBytes: number;
  totalBytes: number;
}

function budgetOf(items: readonly PendingAttachment[]): StagingBudget {
  let fileBytes = 0;
  let totalBytes = 0;
  for (const item of items) {
    // Pending inline images still carry raw source bytes until encodeImage
    // produces their wire-sized bytes, so only settled attachments and raw
    // files count against the combined send budget.
    if (item.pending && (item.kind ?? "image") === "image") continue;
    const size = item.size ?? 0;
    totalBytes += size;
    if (item.kind === "file") fileBytes += size;
  }
  return { fileBytes, totalBytes };
}

function fileBudgetError(fileName: string, size: number, otherBudget: StagingBudget): string | undefined {
  const name = fileName || "unknown";
  if (size > MAX_FILE_BYTES) return `${name} (maximum ${MAX_FILE_MB} MB)`;
  if (otherBudget.fileBytes + size > MAX_TOTAL_FILE_BYTES) return `${name} (maximum ${MAX_TOTAL_FILE_MB} MB of files)`;
  if (otherBudget.totalBytes + size > MAX_TOTAL_ATTACHMENT_BYTES) {
    return `${name} (maximum ${MAX_TOTAL_ATTACHMENT_MB} MB total)`;
  }
  return undefined;
}

/** The kind a pick is staged as and, when it cannot be staged, the reason in
 * the composer's words. Admission runs before any decode: a raster image is
 * bounded by its source bytes (a camera photo may exceed the inline limit and
 * still encode smaller), while a file is bounded by the file cap and the
 * cumulative file budget. */
function admissionFor(
  file: File,
  reservedCount: number,
  budget: StagingBudget,
): { kind: AttachmentKind; reason?: string } {
  const kind = classifyAttachmentKind(file);
  const name = file.name || "unknown";
  switch (admissionRejection(file, reservedCount, budget)) {
    case undefined:
      break;
    case "tooMany":
      return { kind, reason: `${name} (maximum ${MAX_ATTACHMENTS} attachments)` };
    case "tooLarge":
      if (isRasterImageMediaType(file.type) && file.size > MAX_IMAGE_SOURCE_BYTES) {
        return { kind, reason: `${name} (maximum ${MAX_IMAGE_SOURCE_MB} MB)` };
      }
      return { kind, reason: `${name} (maximum ${MAX_FILE_MB} MB)` };
    case "totalFileTooLarge":
      return { kind, reason: `${name} (maximum ${MAX_TOTAL_FILE_MB} MB total for files)` };
    case "totalTooLarge":
      return { kind, reason: `${name} (maximum ${MAX_TOTAL_ATTACHMENT_MB} MB total)` };
    case "notImage":
      return { kind, reason: name };
  }
  return { kind };
}

function mediaTypeForFile(file: File): string {
  return file.type || "application/octet-stream";
}

function isFallbackEncodeFailure(error: unknown): error is ImageEncodeError {
  return (
    error instanceof ImageEncodeError &&
    (error.code === "decodeFailed" || error.code === "tooManyPixels" || error.code === "tooLarge")
  );
}

function encodeFailureMessage(fileName: string, error: unknown): string {
  const name = fileName || "unknown";
  if (error instanceof ImageEncodeError) {
    switch (error.code) {
      case "tooManyPixels":
        return `${name} (image too large; maximum ${MAX_SOURCE_MEGAPIXELS} MP)`;
      case "tooLarge":
        return `${name} (maximum ${MAX_ATTACHMENT_MB} MB)`;
    }
  }
  return `${name} (image decode failed)`;
}

export interface PendingAttachment {
  /** Identity of this staging, minted once when its tile is created. A marker
   * number is reused as soon as a submitted draft empties the composer, so a
   * pending iPhone share records the ids of the tiles it staged and settles on
   * those - never on a number a later, unrelated tile can take. A tile no
   * staging gesture of this page created (a fixture, or a restore that predates
   * the id) carries none and settles no share. */
  stagedId?: string;
  marker: number;
  name: string;
  mediaType: string;
  /** Omitted means "image", for recovered records written before files shared
   * this pipeline. Every newly staged item names its kind. */
  kind?: "image" | "file";
  width?: number;
  height?: number;
  // Legacy inline bytes recovered from older records. Newly staged images
  // keep `blob` (the encoded PNG/JPEG) and leave `data` undefined.
  data?: string; // base64
  // A recovered attachment's bytes come back as the durable record's Blob,
  // not as base64: the record is the only holder of them, and the submit
  // boundary stages that same Blob again rather than re-encoding it.
  blob?: Blob;
  size?: number;
  contentSha?: string;
  attachmentRefId?: string;
  pending: boolean;
}

/** The one refusal every guarded press shows while a staged image encodes. */
const PENDING_ATTACHMENT_REFUSAL = "Image attachment is still processing";

// Markers identify text references and may change when recovery merges around
// a literal marker. Encode continuations instead own this stable item token.
const operationTokens = new WeakMap<PendingAttachment, symbol>();

function operationToken(item: PendingAttachment): symbol {
  let token = operationTokens.get(item);
  if (!token) {
    token = Symbol("pending attachment");
    operationTokens.set(item, token);
  }
  return token;
}

// TextEditor is the seam this hook uses to change the composer's text
// instead of ever touching a DOM node's `.value` directly: the textarea is
// a React-controlled input, and a direct `el.value = ...` mutation gets
// silently reverted by React's own controlled-input restoration pass when
// a "change"-family native event fires ANYWHERE in the tree (verified: the
// hidden file-picker input's own change event specifically, not a click or
// a paste event - caught by Composer.test.tsx's file-picker attach case
// actually failing, not by inspection). Composer.tsx is the one owner of
// `text` state, so it implements both halves: read() reports the CURRENT
// text and native cursor position (fresh, not cached, so sequential
// inserts in one ingestFiles() batch each see the previous insert's own
// result); write() applies a new value through setText() and separately
// restores the native cursor position once that commits (its own
// layout-effect, since only Composer.tsx has that lifecycle hook).
//
// Implementer's invariant, learned the hard way: read() must be equally
// "live" in EVERY field, not just some. A first Composer.tsx implementation
// read cursor live (off the DOM ref) but text from a plain per-render
// const - ingestFiles' own decode-failure .catch() can resume long after
// the render that registered it, so that stale `text` closure, fed back
// through write()'s (always-stable) setText, silently reverted the whole
// composer to however old that render's text was - discarding anything
// typed since. Composer.tsx's fix mirrors BOTH text and cursor through
// refs updated synchronously the instant write() runs, not waiting for a
// React commit - see its own textRef/cursorToRestoreRef comments. This
// hook's own tests use a fake TextEditor backed by one shared closure
// (see useAttachments.test.ts's makeFakeEditor), which is always-current
// by construction and therefore can't reproduce that specific staleness
// class - Composer.test.tsx's own regression test is what has to.
// "rewrite" is the raster-to-file fallback's own background marker rewrite. It
// records the occurrence it splices as staged (the tile now backs it as a
// file), but it may only persist when the source that started the fallback
// still owns the shared draft.
export type TextEditSource = "edit" | "submission" | "cleanup" | "rewrite";

export interface TextEditor {
  /** Selection is the UTF-16 range replaced by an accepted attachment marker. */
  read(): { text: string; cursor: number; selection: { start: number; end: number } };
  /** `splice`, when supplied, is the exact span in the CURRENT text this write
   * replaced and how much text went in its place. It is what makes the write
   * unambiguous: a gesture that inserts a marker immediately before an
   * existing one produces a before/after pair that shares "[image " with the
   * untouched marker, and inferring the edit from that pair would put the
   * insertion INSIDE it and retire its provenance. Callers that know their own
   * coordinates should always say so. */
  write(
    text: string,
    cursor: number,
    source?: TextEditSource,
    splice?: TextSplice,
    restoredMentions?: readonly ComposerMention[],
  ): void;
  /** Captures skill/command mention metadata wholly contained within `[start, end)`,
   * with offsets relative to `start`, so a failed encode can restore both text
   * and atom identity when rolling back a replaced selection. */
  captureMentions?(start: number, end: number): readonly ComposerMention[];
  /** Returns the tracked staged occurrence range for `marker` (if still in
   * text) and whether `marker` ever had positional provenance. Used so tile
   * removal and cleanup delete only the staged occurrence, preserving literals. */
  stagedRangeFor?(marker: number, kind?: AttachmentKind): { range?: ImageMarkerRange; positioned: boolean };
}

export interface UseAttachmentsResult {
  items: PendingAttachment[];
  /** Replaces the staged items with already-encoded durable attachments
   * restored into Composer state. Their marker high-water mark remains
   * authoritative for attachments added afterward. */
  replaceWithSettled(items: PendingAttachment[]): void;
  /** Moves every staged item whose marker `text` spells to a free number,
   * leaving `text` exactly as it arrived. A retained composer keeps its tiles
   * across the draft another pane replaced, so a tile's number can name an
   * occurrence the incoming text owns as ordinary prose; leaving the tile
   * there would pair that literal with this tile's bytes at Send. The tile's
   * identity (its bytes and its encode continuation) moves with it - only the
   * number changes. `reserved` names numbers this move must also skip. */
  renumberOff(text: string, reserved?: readonly number[]): void;
  /** Clears every staged item, restarts marker numbering, and invalidates all
   * encode continuations already in flight. The editor text is owned by the
   * caller and is deliberately left untouched. */
  reset(): void;
  /** True while any item is still mid-encode - gates submit (parity §A: "a
   * staged attachment is still mid-encode" blocks send/steer alike). */
  hasPending: boolean;
  /** Why submitting or restoring now must be refused - the shared message for
   * a staged item that is still mid-encode - or undefined when none is. */
  refusalReason(): string | undefined;
  /** Validates + stages every file, synchronously splicing one "[image N]"
   * marker per accepted file into the composer text, replacing the selection,
   * then encodes each serially via encodeImage. Every rejection reason from
   * this one call is combined into a single onRejected call (never one per
   * file) - the caller (Composer.tsx) wires this straight to
   * useToasts().push("error", ...), per the wave's failure-feedback
   * convention; this hook has no toast/DOM-banner opinion of its own. */
  ingestFiles(files: File[], onRejected: (message: string) => void, options?: { insertAt?: "selection" | "end" }): void;
  /** Removes one item by its stable marker (not array index, which shifts
   * as items are added/removed) and strips its "[image N]" text from the
   * composer. Never resets the marker counter - only clearSubmitted does,
   * and only when the result is empty (parity: removing the highest
   * marker still never reuses it). */
  removeItem(marker: number, kind?: AttachmentKind): void;
  /** Maps settled items to the InputAttachment shape stores/threads.ts
   * expects - marker/mediaType/data/name, dropping the UI-only width/height/
   * pending fields. The marker travels so the store can pair text and
   * attachment by identity (see InputAttachment's own doc comment); the wire
   * never sees it. Callers should only invoke this once hasPending is false
   * (nothing here defends against an in-flight item; the composer's own
   * submit-gating on hasPending is what prevents that). */
  toInputAttachments(): WebInputAttachment[];
  /** Removes exactly the items whose marker is in `submittedMarkers` -
   * called after a successful send/steer/queue/drain with the marker set
   * from the snapshot taken at submit time, so anything staged WHILE that
   * request was in flight (not part of the snapshot) survives untouched.
   * Also strips each submitted marker's own "[image N]" text from the
   * editor (same as removeItem) - without this, a concurrent edit that
   * diverged the composer's text from the submitted snapshot would leave
   * an orphaned marker with no backing item behind (harmless when the
   * caller ALSO blanks the whole textarea alongside this call, the common
   * case, but a real, silent leak otherwise). Resets the marker counter to
   * restart at 1 only when the result is empty (mirrors composer-
   * attachments.js's resetMarkerCounter, called only when
   * clearSubmittedComposerItems empties the list). */
  clearSubmitted(submittedKeys: ReadonlySet<string>): void;
}

export interface QueuedImageEncode {
  generation: number;
  token: symbol;
  start: () => Promise<void>;
}

export function createAttachmentStore() {
  return createStore(() => ({
    items: [] as PendingAttachment[],
    nextMarkerRef: { current: 0 },
    removedWhilePendingRef: { current: new Set<symbol>() },
    generationRef: { current: 0 },
    encodeQueueRef: { current: [] as QueuedImageEncode[] },
    encodeInFlightRef: { current: false },
    // Numbers a staged image may not take: an adoption record this composer
    // carries (a draft it read but cannot back with bytes) still names them.
    // The composer source fills this from its own provenance; a store nothing
    // fills reserves nothing, which is the mounted-composer-only path's
    // pre-existing behavior.
    reservedMarkersRef: { current: [] as number[] },
  }));
}

export type AttachmentStore = ReturnType<typeof createAttachmentStore>;

/** Whether a staged tile carries bytes a launch persists: a live tile holds a
 * Blob, a legacy record may hold base64. A tile still encoding carries neither,
 * so it does not ride the launch and places no share. */
export function carriesBytes(item: { data?: string; blob?: Blob }): boolean {
  return item.data !== undefined || item.blob !== undefined;
}

/** The staging identities among `items`. A tile that carries none - a fixture,
 * or a restore from before identities existed - names no share and settles
 * none. */
export function stagedIdsOf(items: readonly Pick<PendingAttachment, "stagedId">[]): string[] {
  return items.flatMap((item) => item.stagedId ?? []);
}

/** The attachments a composition persists, with whichever bytes it holds: a
 * live tile carries a Blob, a legacy record may carry base64. A dataless item
 * is not staged and never travels as one. */
export function pendingToWebInputAttachments(
  items: readonly {
    marker: number;
    kind?: AttachmentKind;
    mediaType: string;
    data?: string;
    blob?: Blob;
    size?: number;
    contentSha?: string;
    attachmentRefId?: string;
    name?: string;
  }[],
): WebInputAttachment[] {
  return items
    .filter((item): item is (typeof items)[number] & ({ data: string } | { blob: Blob }) => carriesBytes(item))
    .map((item) => ({
      marker: item.marker,
      ...(item.kind === undefined ? {} : { kind: item.kind }),
      mediaType: item.mediaType,
      ...(item.data === undefined ? {} : { data: item.data }),
      ...(item.blob === undefined ? {} : { blob: item.blob }),
      ...(item.size === undefined ? {} : { size: item.size }),
      ...(item.contentSha === undefined ? {} : { contentSha: item.contentSha }),
      ...(item.attachmentRefId === undefined ? {} : { attachmentRefId: item.attachmentRefId }),
      ...(item.name === undefined ? {} : { name: item.name }),
    }));
}

/** Removes the staged tiles a caller names by their per-staging identity.
 * Identity is what a caller can still name after a submitted draft emptied the
 * composer and its marker numbers started over. */
export function removeAttachmentsByStagedId(store: AttachmentStore, stagedIds: ReadonlySet<string>): void {
  if (stagedIds.size === 0) return;
  const { items, nextMarkerRef, removedWhilePendingRef, encodeQueueRef } = store.getState();
  const remaining = items.filter((item) => item.stagedId === undefined || !stagedIds.has(item.stagedId));
  if (remaining.length === items.length) return;
  for (const item of items) {
    if (item.stagedId === undefined || !stagedIds.has(item.stagedId) || !item.pending) continue;
    const token = operationToken(item);
    removedWhilePendingRef.current.add(token);
    encodeQueueRef.current = encodeQueueRef.current.filter((queued) => queued.token !== token);
  }
  store.setState({ items: remaining });
  if (remaining.length === 0) nextMarkerRef.current = 0;
}

export function createAttachmentOperations(editor: TextEditor, store: AttachmentStore): UseAttachmentsResult {
  const setItems = (next: SetStateAction<PendingAttachment[]>) => {
    store.setState((state) => ({ items: typeof next === "function" ? next(state.items) : next }));
  };
  const stripTrackedMarker = (
    text: string,
    cursor: number | undefined,
    marker: number,
    kind: AttachmentKind = "image",
  ) => {
    if (editor.stagedRangeFor) {
      const tracked = editor.stagedRangeFor(marker, kind);
      if (tracked.range && (tracked.range.kind ?? "image") === kind) return stripMarkerAt(text, cursor, tracked.range);
      if (tracked.positioned) return { value: text, cursor };
    }
    return stripMarker(text, cursor, marker, kind);
  };
  // The marker high-water mark is deliberately NOT derived from items.length
  // (which shrinks on removal) - a plain ref persists across renders without
  // re-triggering one, exactly mirroring composer-attachments.js's own
  // pendingState.__nextMarker bookkeeping.
  const {
    nextMarkerRef,
    removedWhilePendingRef,
    generationRef,
    encodeQueueRef,
    encodeInFlightRef,
    reservedMarkersRef,
  } = store.getState();
  // kata kt4j: operation tokens removed via removeItem while decode was still
  // in flight. The browser's Image/canvas pipeline has no cancellation hook,
  // so an encodeImage call started before removal keeps running and still
  // settles (success or failure) afterward - the queue continuation checks
  // below check this set before touching the editor or calling onRejected,
  // so a decode failure for something the user already discarded is
  // silently swallowed instead of toasted. Populated SYNCHRONOUSLY inside
  // removeItem, not derived from `items` at settle time - a render-cycle-
  // timed read is the wrong tool for an async continuation that can resume
  // arbitrarily later (the same lesson TextEditor's read()/write() above
  // learned the hard way, see this file's own header comment). Drained by
  // whichever settle branch runs first, so it only ever holds markers
  // currently removed-while-pending.
  // A reset cannot cancel browser image/canvas work already in flight, so each
  // continuation captures this generation and becomes a no-op if replacement
  // increments it before the encode settles.

  const replaceWithSettled = (nextItems: PendingAttachment[]) => {
    nextMarkerRef.current = nextItems.reduce((highest, item) => Math.max(highest, item.marker), 0);
    // A recovery merge carries existing staged objects alongside new items.
    // Preserve operation identity when the merge remaps a staged item's marker.
    // Current attachments remain the ordered prefix of the merged composition.
    const previous = store.getState().items;
    setItems(
      nextItems.map((item, index) => {
        const original = previous.includes(item) ? item : previous[index];
        let token: symbol | undefined;
        if (
          original &&
          original.name === item.name &&
          original.mediaType === item.mediaType &&
          original.data === item.data &&
          original.pending === item.pending
        ) {
          token = operationToken(original);
        }
        const retained = previous.includes(item) ? item : { ...item };
        operationTokens.set(retained, token ?? operationToken(retained));
        return retained;
      }),
    );
  };

  const invalidateEncodes = () => {
    removedWhilePendingRef.current.clear();
    encodeQueueRef.current.length = 0;
    generationRef.current += 1;
  };

  const reset = () => {
    invalidateEncodes();
    nextMarkerRef.current = 0;
    setItems([]);
  };

  const drainEncodeQueue = () => {
    if (encodeInFlightRef.current) return;
    while (encodeQueueRef.current.length > 0) {
      const next = encodeQueueRef.current.shift();
      if (!next) continue;
      if (generationRef.current !== next.generation) continue;
      if (removedWhilePendingRef.current.delete(next.token)) continue;
      encodeInFlightRef.current = true;
      void next.start().finally(() => {
        encodeInFlightRef.current = false;
        drainEncodeQueue();
      });
      return;
    }
  };

  const renumberOff = (text: string, reserved: readonly number[] = []) => {
    // A marker the text spells is that text's own occurrence - whoever wrote
    // it, it is not an anchor this composer staged for this text.
    const spelled = new Set(attachmentMarkerRanges(text).map((range) => range.marker));
    if (spelled.size === 0) return;
    const blocked = [...new Set([...reserved, ...reservedMarkersRef.current])];
    const items = store.getState().items;
    let highWater = nextMarkerRef.current;
    // Nothing moved means the text spells none of this composer's numbers, which
    // is the ordinary rebind and must stay a no-op.
    let moved = false;
    // The accumulating list starts as the current tiles and takes each new
    // number as it is assigned, so `nextComposerImageMarker` sees both the
    // unmoved tiles' numbers and the ones this same call already handed out.
    const assigned: PendingAttachment[] = [...items];
    for (const [index, item] of items.entries()) {
      if (!spelled.has(item.marker)) continue;
      // Each assignment starts above the previous one, so two moved tiles never
      // land on the same number and no move can land on a tile that is staying.
      const marker = nextComposerImageMarker(text, assigned, highWater, blocked);
      highWater = marker;
      assigned[index] = { ...item, marker };
      moved = true;
    }
    if (!moved) return;
    // replaceWithSettled matches each item against the one at its own index, so
    // a moved tile keeps its operation token and therefore its in-flight encode
    // (and, once settled, its bytes).
    replaceWithSettled(assigned);
    // The assigned numbers are this high-water mark now; a later gesture starts
    // above them.
    nextMarkerRef.current = highWater;
  };

  interface AcceptedStaging {
    file: File;
    marker: number;
    token: symbol;
    kind: AttachmentKind;
  }

  /** Removes one staged tile and its marker after its bytes could not be
   * staged. When the gesture replaced a selection and every attachment in the
   * batch failed, the replaced prose (and its atoms) comes back too. */
  const discardStaged = (
    token: symbol,
    selectionBatch: {
      text: string;
      mentions: readonly ComposerMention[];
      pending: number;
      keepReplaced: boolean;
    } | null,
    message: string,
    onRejected: (message: string) => void,
  ) => {
    if (selectionBatch) selectionBatch.pending -= 1;
    const restoreBatch =
      selectionBatch !== null && !selectionBatch.keepReplaced && selectionBatch.pending === 0 ? selectionBatch : null;
    const currentItem = store.getState().items.find((item) => operationToken(item) === token);
    if (currentItem) {
      // The tile leaves the store before the strip's own write, so the save that
      // write performs never names this marker as staged (see removeItem).
      setItems((prev) => prev.filter((item) => operationToken(item) !== token));
      const current = editor.read();
      const stripped = stripTrackedMarker(
        current.text,
        current.cursor,
        currentItem.marker,
        currentItem.kind ?? "image",
      );
      const stripSplice = stripped.splice;
      if (restoreBatch !== null && stripSplice) {
        const restoredText =
          stripped.value.slice(0, stripSplice.start) + restoreBatch.text + stripped.value.slice(stripSplice.start);
        const baseCursor = stripped.cursor ?? current.cursor;
        const restoredCursor = baseCursor >= stripSplice.start ? baseCursor + restoreBatch.text.length : baseCursor;
        const restoredMentions =
          restoreBatch.mentions.length > 0
            ? restoreBatch.mentions.map((mention) => ({
                ...mention,
                offset: mention.offset + stripSplice.start,
              }))
            : undefined;
        editor.write(
          restoredText,
          restoredCursor,
          "cleanup",
          {
            start: stripSplice.start,
            end: stripSplice.end,
            insertedLength: restoreBatch.text.length,
          },
          restoredMentions,
        );
      } else {
        editor.write(stripped.value, stripped.cursor ?? current.cursor, "cleanup", stripSplice);
      }
    }
    onRejected(message);
  };

  const ingestFiles = (
    files: File[],
    onRejected: (message: string) => void,
    options?: { insertAt?: "selection" | "end" },
  ) => {
    const generation = generationRef.current;
    const rejections: string[] = [];
    const accepted: AcceptedStaging[] = [];
    // Reserved count starts at the CURRENT pending total and increments per
    // accepted file within this same batch, so a drop of 8 files at once
    // rejects the 9th within that single batch. The byte budget runs the same
    // way: each accepted file's size counts against the batch's own cap before
    // the next file is considered.
    let reservedCount = store.getState().items.length;
    const budget = budgetOf(store.getState().items);
    for (const file of files) {
      const admission = admissionFor(file, reservedCount, budget);
      if (admission.reason) {
        rejections.push(admission.reason);
        continue;
      }
      reservedCount++;
      if (admission.kind === "file") {
        budget.fileBytes += file.size;
        budget.totalBytes += file.size;
      }
      nextMarkerRef.current = nextComposerImageMarker(
        editor.read().text,
        store.getState().items,
        nextMarkerRef.current,
        reservedMarkersRef.current,
      );
      accepted.push({
        file,
        marker: nextMarkerRef.current,
        token: Symbol("pending attachment"),
        kind: admission.kind,
      });
    }

    if (accepted.length > 0) {
      // Spliced synchronously, in order, before any async work - each sibling
      // marker in the SAME batch chains off the cursor position the previous
      // insertMarker call already advanced to.
      let {
        text,
        selection: { start, end },
      } = editor.read();
      if (options?.insertAt === "end") {
        start = text.length;
        end = text.length;
      }
      const replacedSelection = start < end ? text.slice(start, end) : "";
      const replacedMentions = replacedSelection.length > 0 ? (editor.captureMentions?.(start, end) ?? []) : [];
      const selectionBatch =
        replacedSelection.length > 0
          ? { text: replacedSelection, mentions: replacedMentions, pending: accepted.length, keepReplaced: false }
          : null;
      // One write reaches the editor for the whole batch, so its splice is the
      // batch's own: the selection the gesture replaced, and the markers put
      // there. Reported as exact coordinates rather than left to be inferred -
      // an insertion directly before an adopted marker shares "[image " with
      // it, and the inference would retire that marker.
      const splice: TextSplice = { start, end, insertedLength: 0 };
      const newItems: PendingAttachment[] = accepted.map(({ file, marker, token, kind }) => {
        const literal = markerText(marker, kind);
        const edit = insertMarker(text, start, end, literal);
        text = edit.value;
        start = end = edit.cursor;
        splice.insertedLength += literal.length;
        const item: PendingAttachment = {
          stagedId: createSecureUUID(),
          marker,
          kind,
          name: file.name,
          mediaType: kind === "image" ? "image/png" : mediaTypeForFile(file),
          size: file.size,
          ...(kind === "file" ? { blob: file } : {}),
          pending: true,
        };
        operationTokens.set(item, token);
        return item;
      });
      setItems((prev) => [...prev, ...newItems]);
      // The text and the tile that backs its marker are one gesture, so the
      // persisted record is written once, AFTER the tile exists: the write
      // carries the marker in stagedImageRanges because the bytes are in the
      // store by then. Writing the text first would persist an anchor with no
      // provenance, and the store's own change notification would then depend
      // on a second write to repair it - which is the window a reload, or an
      // encode settling late, could read the wrong draft through.
      editor.write(text, start, undefined, splice);

      /** Whether this continuation was discarded (reset) or removed by the
       * user while its bytes were being prepared. Consumes a pending removal. */
      const discarded = (token: symbol): boolean => {
        if (generationRef.current !== generation) return true;
        return removedWhilePendingRef.current.delete(token);
      };

      const settle = (token: symbol, patch: Partial<PendingAttachment>): void => {
        if (selectionBatch) selectionBatch.keepReplaced = true;
        setItems((prev) =>
          prev.map((item) => (operationToken(item) === token ? { ...item, ...patch, pending: false } : item)),
        );
      };

      /** Rewrites one exact "[image N]" occurrence to "[file N]", preserving
       * the prose on either side. The tracked range is preferred; an untracked
       * literal is found by its own spelling. A user who deleted the marker
       * leaves nothing to rewrite, which is not a failure. */
      const rewriteImageMarkerAsFile = (marker: number): void => {
        const oldLiteral = markerText(marker, "image");
        const newLiteral = markerText(marker, "file");
        const current = editor.read();
        const tracked = editor.stagedRangeFor?.(marker, "image");
        const trackedRange = tracked?.range;
        const trackedIsImage =
          trackedRange !== undefined &&
          (trackedRange.kind ?? "image") === "image" &&
          current.text.slice(trackedRange.start, trackedRange.end) === oldLiteral;
        let start: number;
        if (trackedIsImage) {
          start = trackedRange.start;
        } else if (tracked?.positioned) {
          // Positional provenance without an intact image literal means the
          // staged marker was edited or deleted; any "[image N]" left in the
          // text is the user's own prose and must not be rewritten.
          return;
        } else {
          start = current.text.indexOf(oldLiteral);
        }
        if (start < 0) return;
        const end = start + oldLiteral.length;
        const nextText = current.text.slice(0, start) + newLiteral + current.text.slice(end);
        const nextCursor =
          current.cursor >= end
            ? current.cursor - oldLiteral.length + newLiteral.length
            : current.cursor >= start
              ? start + newLiteral.length
              : current.cursor;
        editor.write(nextText, nextCursor, "rewrite", { start, end, insertedLength: newLiteral.length });
      };

      for (const { file, kind, token } of accepted) {
        encodeQueueRef.current.push({
          generation,
          token,
          start: async () => {
            if (kind === "file") {
              // A file's read is its own failure class: snapshot the bytes once
              // into an in-memory Blob while hashing so moving the disk-backed
              // File later cannot break send-time hydration.
              try {
                const mediaType = mediaTypeForFile(file);
                const { blob, contentSha } = await snapshotBlob(file, mediaType);
                if (discarded(token)) return;
                const size = Math.max(file.size, blob.size);
                const liveOtherBudget = budgetOf(
                  store.getState().items.filter((item) => operationToken(item) !== token),
                );
                const budgetFailure = fileBudgetError(file.name, size, liveOtherBudget);
                if (budgetFailure !== undefined) {
                  discardStaged(token, selectionBatch, budgetFailure, onRejected);
                  return;
                }
                settle(token, {
                  kind: "file",
                  blob,
                  mediaType,
                  size,
                  contentSha,
                });
              } catch {
                if (discarded(token)) return;
                discardStaged(token, selectionBatch, `${file.name || "unknown"} (could not read the file)`, onRejected);
              }
              return;
            }
            try {
              const { blob, contentSha, mediaType, width, height } = await encodeImage(file);
              if (discarded(token)) return;
              const otherBudget = budgetOf(store.getState().items.filter((item) => operationToken(item) !== token));
              if (otherBudget.totalBytes + blob.size > MAX_TOTAL_ATTACHMENT_BYTES) {
                discardStaged(
                  token,
                  selectionBatch,
                  `${file.name || "unknown"} (maximum ${MAX_TOTAL_ATTACHMENT_MB} MB total)`,
                  onRejected,
                );
                return;
              }
              settle(token, {
                kind: "image",
                blob,
                mediaType,
                width,
                height,
                size: blob.size,
                contentSha,
              });
            } catch (error) {
              if (discarded(token)) return;
              // A raster image the decoder cannot handle can still travel as an
              // ordinary file while it fits the file caps: the tile stays where
              // it is and only its marker literal changes kind.
              const currentItem = store.getState().items.find((item) => operationToken(item) === token);
              const otherBudget = budgetOf(store.getState().items.filter((item) => operationToken(item) !== token));
              const fallback =
                isFallbackEncodeFailure(error) &&
                (currentItem?.kind ?? "image") === "image" &&
                file.size <= MAX_FILE_BYTES &&
                otherBudget.fileBytes + file.size <= MAX_TOTAL_FILE_BYTES &&
                otherBudget.totalBytes + file.size <= MAX_TOTAL_ATTACHMENT_BYTES;
              if (fallback && currentItem) {
                try {
                  const mediaType = mediaTypeForFile(file);
                  const { blob, contentSha } = await snapshotBlob(file, mediaType);
                  if (discarded(token)) return;
                  const settledItem = store.getState().items.find((item) => operationToken(item) === token);
                  if (!settledItem) return;
                  // Recheck live budgets after snapshotting: a concurrent file,
                  // settled image, or file growth on disk can exhaust a cap
                  // before settlement.
                  const size = Math.max(file.size, blob.size);
                  const liveOtherBudget = budgetOf(
                    store.getState().items.filter((item) => operationToken(item) !== token),
                  );
                  const budgetFailure = fileBudgetError(file.name, size, liveOtherBudget);
                  if (budgetFailure !== undefined) {
                    discardStaged(token, selectionBatch, budgetFailure, onRejected);
                    return;
                  }
                  // The tile becomes a file BEFORE its marker is rewritten, so
                  // the draft save the rewrite triggers names the occurrence as
                  // a file's, not an image's.
                  settle(token, {
                    kind: "file",
                    blob,
                    mediaType,
                    size,
                    contentSha,
                  });
                  rewriteImageMarkerAsFile(settledItem.marker);
                  return;
                } catch {
                  // Reading the source back failed too; fall through to the
                  // ordinary failure path with the decode's own reason.
                }
              }
              discardStaged(token, selectionBatch, encodeFailureMessage(file.name, error), onRejected);
            }
          },
        });
      }
      drainEncodeQueue();
    }

    if (rejections.length > 0) {
      onRejected(
        rejections.length === 1
          ? `Couldn't attach ${rejections[0]}`
          : `Couldn't attach ${rejections.length} files: ${rejections.join(", ")}`,
      );
    }
  };

  const removeItem = (marker: number, kind?: AttachmentKind) => {
    // Recorded unconditionally, whether or not this item is still pending
    // (kata kt4j) - cheap and self-cleaning either way: a pending item's
    // own decode drains this entry the instant it settles (see
    // ingestFiles' .then/.catch above), and an already-settled item's
    // removal adds an entry no in-flight decode will ever consult again.
    const removed = store
      .getState()
      .items.find((item) => item.marker === marker && (kind === undefined || (item.kind ?? "image") === kind));
    const removedKind = removed?.kind ?? kind ?? "image";
    if (removed) removedWhilePendingRef.current.add(operationToken(removed));
    // The tile leaves the store BEFORE the text write, so whichever save that
    // write performs already sees a composition without it. A save taken while
    // the tile was still there would name the marker's number as staged, and
    // the literal this strip leaves behind - a separate spelling the person
    // typed - would come back after a reload as a missing reference: a draft
    // needing no repair at all, refused.
    setItems((prev) => (removed === undefined ? prev : prev.filter((item) => item !== removed)));
    const current = editor.read();
    const stripped = stripTrackedMarker(current.text, current.cursor, marker, removedKind);
    editor.write(stripped.value, stripped.cursor ?? current.cursor, undefined, stripped.splice);
  };

  const clearSubmitted = (submittedKeys: ReadonlySet<string>) => {
    // Same ordering rule as removeItem: the items leave the store first, so the
    // writes below persist a composition that no longer carries them. A save
    // that still saw them would name their numbers as staged even though the
    // text it records no longer holds those occurrences.
    setItems((prev) => {
      const next = prev.filter((item) => !submittedKeys.has(attachmentMarkerKey(item.kind, item.marker)));
      if (next.length === 0) {
        // Restarting numbering at 1 lets a later attachment reuse marker 1.
        // Any retired marker still recorded in removedWhilePendingRef must not
        // survive that reuse: removeItem records EVERY removed marker (a
        // settled one's entry is never drained by a continuation), so a reused
        // marker's successful encode would be discarded as "already removed"
        // and the item would stay pending forever. Clear the retired set, and
        // retire the continuations that referenced it by advancing the
        // generation, so neither an old removal nor an old settle can touch
        // the reused marker. Older invalidation (reset) does the same.
        nextMarkerRef.current = 0;
        invalidateEncodes();
      }
      return next;
    });
    if (submittedKeys.size > 0) {
      // Each write describes one exact splice, so atoms between removed
      // markers retain their identities. Live editor refs update synchronously.
      // A marker already removed by a concurrent edit remains a safe no-op.
      let { text, cursor } = editor.read();
      for (const key of submittedKeys) {
        const { kind, marker } = parseAttachmentMarkerKey(key);
        const stripped = stripTrackedMarker(text, cursor, marker, kind);
        text = stripped.value;
        cursor = stripped.cursor ?? cursor;
        editor.write(text, cursor, "submission", stripped.splice);
      }
    }
  };

  const toInputAttachments = (): WebInputAttachment[] => pendingToWebInputAttachments(store.getState().items);

  const refusalReason = (): string | undefined =>
    store.getState().items.some((item) => item.pending) ? PENDING_ATTACHMENT_REFUSAL : undefined;

  return {
    get items() {
      return store.getState().items;
    },
    replaceWithSettled,
    renumberOff,
    reset,
    get hasPending() {
      return refusalReason() !== undefined;
    },
    refusalReason,
    ingestFiles,
    removeItem,
    toInputAttachments,
    clearSubmitted,
  };
}

export function useAttachments(editor: TextEditor, backingStore?: AttachmentStore): UseAttachmentsResult {
  const [localStore] = useState(() => backingStore ?? createAttachmentStore());
  const store = backingStore ?? localStore;
  const items = useStore(store, (state) => state.items);
  const operations = useMemo(() => createAttachmentOperations(editor, store), [editor, store]);
  return { ...operations, items };
}
