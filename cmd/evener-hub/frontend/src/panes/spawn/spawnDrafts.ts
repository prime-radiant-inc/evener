// New-session drafts live only for this page's lifetime, keyed by the exact
// working directory used by launch/default resolution. No image bytes or
// unsent prompts are persisted. Each draft owns its async attachment pipeline.

import type {
  AdvancedValues,
  ComposerMention,
  LaunchConfigLayer,
  PluginSelectionError,
  PluginSelectionState,
} from "@evener/appwire-client";
import {
  checkAttachmentCaps,
  markerText,
  mergeDraftText,
  sharedPrefixLength,
  sharedSuffixLength,
} from "@evener/appwire-client";
import { type Dispatch, type SetStateAction, useCallback } from "react";
import { useStore } from "zustand";
import { createStore } from "zustand/vanilla";
import { createAttachmentStore, removeAttachmentsByMarker } from "../session/composer/attachments/useAttachments";
import { patchSelectionText, type SkillEditorValue } from "../session/composer/skillDocument";
import { resolveInitialDefaults } from "./spawnDefaults";
import { readUrlPrefill } from "./urlPrefill";

interface DraftFields {
  prompt: string;
  /** Every unstarted iPhone share this draft holds. A draft can hold several at
   * once: each share owns its own App Group copy until its own `sharePlaced`
   * lands, so a second share must not take over the first one's receipt. */
  pendingShares: readonly PendingShare[];
  skillNames: string[];
  commandNames: string[];
  mentions?: ComposerMention[];
  promptRevision: number;
  selectionRestoreRevision: number;
  harness: string;
  model: string;
  /** How many explicit model choices this draft has recorded. A draft starts at
   * 1 when its model came from saved defaults and at 0 otherwise; every
   * explicit choice - even one that repeats the current value or clears it -
   * increments it. Automatic discovery/fallback never does. Comparing this
   * revision, rather than the model string, is what lets an onboarding
   * completion tell a preserved choice from an untouched first run. */
  modelChoiceRevision: number;
  /** The source/harness/cwd scope in which this draft entered provider setup.
   * It suppresses the uncredentialed-default fallback for that exact scope and
   * asks for an explicit model there. Draft-owned so it survives a pane
   * remount, and never persisted: it is not an onboarding-completed flag. */
  providerConnectionScope: { source: string; harness: string; cwd: string } | null;
  /** The model value the uncredentialed-default fallback installed into `model`
   * for THIS draft, or null when `model` did not come from it. Provenance is a
   * property of the draft, not of the mounted form: SpawnForm is a singleton
   * reused across drafts (no key) and is unmounted/remounted with the pane, so
   * a form-local marker leaked one draft's provenance onto an identical model
   * string in another draft and vanished on remount. */
  defaultModelFallback: string | null;
  staleModelNotice: string | null;
  reasoningEffort: string;
  accessMode: string;
  /** Launch source id for this draft (Component 06b's host picker). "local"
   * is the default and is omitted from the wire by startThread. */
  source: string;
  /** Start this session as a Manager of the sessions its hub can reach. A
   * start-time property (the daemon persists it; nothing turns it off), so it
   * belongs to the launch draft and is omitted from the wire when false. */
  manager: boolean;
  advancedOverrides: LaunchConfigLayer;
  advancedValues: AdvancedValues;
  pluginSelection: PluginSelectionState;
  knownSelectionIssues: PluginSelectionError[];
  /** Path-validation messages for advancedValues, keyed by wireField. Owned by
   * the draft alongside the `invalid` flag it explains: a validation that
   * settles while the draft is inactive (or a pane remount) must still be able
   * to show why the field is excluded from launchOverrides when it returns. */
  advancedErrors: Record<string, string>;
  busy: boolean;
  busyStartedAt: number | null;
  /** The pending "Create directory and start?" confirmation, and the host that
   * PREFLIGHTED the path it names. The two
   * travel together because the confirmation is an action against one host:
   * the dialog can outlive the selection that opened it (the manifest's
   * `online` flag is live), and a confirm that fires against a different host
   * is a different action than the one the user was offered. Kept in the draft
   * rather than component state for the same reason the path is: a pane
   * remount restores the dialog, so the binding has to survive it too. */
  createDialogPath: string | null;
  createDialogHost: string | null;
  pendingStart: { clientMutationId: string; fingerprint: string } | null;
}

/** One unstarted iPhone share. Its staged tiles' bytes live only in this
 * page's attachment store until the launch commits, so the launch must carry
 * them and acknowledge the share only after `thread/start` succeeds. */
export interface PendingShare {
  id: string;
  /** The caption this share placed in the prompt and its offset there, or null
   * when it brought none or the person has since deleted it. */
  text: string | null;
  start: number | null;
  /** Every attachment marker this share staged. A launch acknowledges the share
   * only when every one of them still rides it: a tile removed since leaves its
   * marker here, so the share stays pending instead of claiming a placement it
   * no longer has. */
  markers: readonly number[];
  /** Whether every file this share brought is still with it. Ingest failures
   * and a carry that could not move a file leave it false; markers alone say
   * the rest, because removing a tile leaves its marker in `markers`. */
  complete: boolean;
}

/** The caption as the prompt still shows it, or null when it is gone. A block
 * appended after it replaces its trailing whitespace with the separator, so a
 * caption that still shows everything but that whitespace is still placed. */
function captionAt(prompt: string, start: number | null, text: string | null): string | null {
  if (start === null || text === null) return null;
  if (prompt.slice(start, start + text.length) === text) return text;
  const shown = text.replace(/\s+$/, "");
  if (shown === "" || shown === text) return null;
  return prompt.slice(start, start + shown.length) === shown ? shown : null;
}

function createDraft(cwd: string) {
  const defaults = resolveInitialDefaults({ serverPrefillDir: cwd });
  const savedModel = defaults.model ?? "";
  return {
    cwd,
    fields: createStore<DraftFields>(() => ({
      prompt: "",
      pendingShares: [],
      skillNames: [],
      commandNames: [],
      promptRevision: 0,
      selectionRestoreRevision: 0,
      harness: defaults.harness ?? "",
      model: savedModel,
      modelChoiceRevision: savedModel.trim() === "" ? 0 : 1,
      providerConnectionScope: null,
      defaultModelFallback: null,
      staleModelNotice: null,
      reasoningEffort: defaults.reasoningEffort ?? "",
      accessMode: defaults.accessMode ?? "",
      source: "local",
      manager: false,
      advancedOverrides: {},
      advancedValues: {},
      pluginSelection: { mode: "default" },
      knownSelectionIssues: [],
      advancedErrors: {},
      busy: false,
      busyStartedAt: null,
      createDialogPath: null,
      createDialogHost: null,
      pendingStart: null,
    })),
    attachments: createAttachmentStore(),
    busyRef: { current: false },
  };
}

export type SpawnDraft = ReturnType<typeof createDraft>;

export const spawnDraftsStore = createStore(() => ({
  drafts: new Map<string, SpawnDraft>(),
  current: null as SpawnDraft | null,
  detachedShares: null as { ids: readonly string[]; cwd: string; url: string } | null,
  lastPrefillURL: null as string | null,
  prefillRevision: 0,
}));

export function selectSpawnDirectory(cwd: string): SpawnDraft {
  const state = spawnDraftsStore.getState();
  if (state.current?.cwd !== cwd && state.detachedShares) spawnDraftsStore.setState({ detachedShares: null });
  let draft = state.drafts.get(cwd);
  const drafts = new Map(state.drafts);
  // Composing before choosing the first folder is supported: selecting it
  // assigns the unscoped draft rather than throwing away that initial work.
  if (!draft && cwd !== "" && state.current?.cwd === "") {
    draft = { ...state.current, cwd };
    drafts.delete("");
  }
  draft ??= createDraft(cwd);
  drafts.set(cwd, draft);
  spawnDraftsStore.setState({ drafts, current: draft });
  return draft;
}

/** Writes editor text and keeps the draft's selection identities in sync. */
export function updateSpawnPrompt(
  draft: SpawnDraft,
  value: string | SkillEditorValue,
  replacedRange?: { start: number; end: number },
): void {
  const fields = draft.fields.getState();
  const prompt = typeof value === "string" ? value : value.text;
  const selections =
    typeof value === "string"
      ? patchSelectionText(
          {
            text: fields.prompt,
            skillNames: fields.skillNames,
            commandNames: fields.commandNames,
            mentions: fields.mentions,
          },
          prompt,
        )
      : value;
  const pendingShares = trackShareCaptions(fields, prompt, replacedRange, draft.cwd);
  draft.fields.setState({
    prompt,
    skillNames: selections.skillNames,
    commandNames: selections.commandNames ?? [],
    mentions: selections.mentions,
    promptRevision: fields.promptRevision + 1,
    pendingShares,
  });
}

/** Records shares whose caption the person deleted, so a redelivery cannot
 * stage them again. Ids accumulate: two shares deleted in separate edits both
 * need their receipt, and one must not overwrite the other. */
function recordDetachedShares(ids: readonly string[], cwd: string): void {
  const current = spawnDraftsStore.getState().detachedShares;
  const samePage = current !== null && current.cwd === cwd && current.url === window.location.href;
  spawnDraftsStore.setState({
    detachedShares: {
      ids: [...new Set([...(samePage ? current.ids : []), ...ids])],
      cwd,
      url: window.location.href,
    },
  });
}

/** Re-anchors (or retires) every pending share's caption around an edit. A
 * caption the edit removed keeps its share - and the files staged for it - but
 * loses its range; a caption-only share whose text is gone is detached so a
 * redelivery cannot stage it twice. */
function trackShareCaptions(
  fields: DraftFields,
  prompt: string,
  replacedRange: { start: number; end: number } | undefined,
  cwd: string,
): readonly PendingShare[] {
  if (!fields.pendingShares.some((share) => share.start !== null && share.text !== null)) return fields.pendingShares;
  // A block appended after this prompt replaces the prompt's trailing
  // whitespace with its separator, so the edit is an append at that boundary
  // rather than a change inside the last caption.
  const trimmedLength = fields.prompt.replace(/\s+$/, "").length;
  if (trimmedLength < fields.prompt.length && prompt.startsWith(fields.prompt.slice(0, trimmedLength))) {
    const detached: string[] = [];
    const pendingShares = fields.pendingShares.flatMap((share) => {
      if (share.start === null || share.text === null) return [share];
      if (share.start >= trimmedLength) {
        if (shareRidesFiles(share)) return [{ ...share, text: null, start: null }];
        detached.push(share.id);
        return [];
      }
      const text = prompt.slice(share.start, Math.min(share.start + share.text.length, trimmedLength));
      return [{ ...share, text, start: share.start }];
    });
    if (detached.length > 0) recordDetachedShares(detached, cwd);
    return pendingShares;
  }
  const prefix = replacedRange?.start ?? sharedPrefixLength(fields.prompt, prompt);
  const oldEnd = replacedRange?.end ?? fields.prompt.length - sharedSuffixLength(fields.prompt, prompt, prefix);
  const delta = prompt.length - fields.prompt.length;
  const detached: string[] = [];
  const pendingShares = fields.pendingShares.flatMap((share) => {
    if (share.start === null || share.text === null) return [share];
    const shareEnd = share.start + share.text.length;
    if (oldEnd <= share.start) return [{ ...share, start: share.start + delta }];
    if (prefix >= shareEnd) return [share];
    const removedWholeShare = prefix <= share.start && oldEnd >= shareEnd;
    const start = Math.min(prefix, share.start);
    const text = prompt.slice(start, oldEnd >= shareEnd ? oldEnd + delta : shareEnd + delta);
    if (!removedWholeShare && text !== "") return [{ ...share, text, start }];
    // The caption is gone, but files this share still rides keep the share
    // pending: a partial app-group copy is not a placement.
    if (shareRidesFiles(share)) return [{ ...share, text: null, start: null }];
    detached.push(share.id);
    return [];
  });
  if (detached.length > 0) recordDetachedShares(detached, cwd);
  return pendingShares;
}

export type ShareCarryOutcome = "moved" | "not-needed" | "pending" | "destination-full";

/** The prompt with a pending share's caption cut out, or null when the caption
 * it names no longer survives in that prompt. The blank line that separated
 * the caption from the person's own text goes with it. */
function exciseShareCaption(prompt: string, shareStart: number | null, shareText: string | null): string | null {
  const shown = captionAt(prompt, shareStart, shareText);
  if (shown === null || shareStart === null) return null;
  const removeStart =
    shareStart >= 2 && prompt.slice(shareStart - 2, shareStart) === "\n\n" ? shareStart - 2 : shareStart;
  return prompt.slice(0, removeStart) + prompt.slice(shareStart + shown.length);
}

type CaptionedShare = PendingShare & { text: string; start: number };

/** The shares whose caption is still placed in the source prompt, ordered so an
 * excision leaves every earlier offset valid. */
function captionedShares(shares: readonly PendingShare[]): CaptionedShare[] {
  return shares
    .filter((share): share is CaptionedShare => share.text !== null && share.start !== null)
    .sort((left, right) => right.start - left.start);
}

/** Cuts each share's caption out of `prompt`, from the end backwards. A caption
 * the person already deleted maps to null; its share still travels without one. */
function exciseShareCaptions(
  prompt: string,
  shares: readonly CaptionedShare[],
): { prompt: string; captions: Map<string, string | null> } {
  const captions = new Map<string, string | null>();
  let remaining = prompt;
  for (const share of shares) {
    const excised = exciseShareCaption(remaining, share.start, share.text);
    captions.set(share.id, excised === null ? null : share.text);
    if (excised !== null) remaining = excised;
  }
  return { prompt: remaining, captions };
}

/** One carried share's contribution to the destination prompt. */
interface CarriedShareBlock {
  share: PendingShare;
  text: string | null;
  addition: string;
  markers: readonly number[];
  complete: boolean;
}

/** Appends every block to the destination prompt and re-anchors the shares at
 * the offsets they landed on. */
function appendCarriedShares(to: SpawnDraft, blocks: readonly CarriedShareBlock[]): void {
  // A block keeps its own trailing whitespace: the separator between two
  // blocks replaces it, exactly as appending them one at a time would, and the
  // last block has no separator after it.
  const last = blocks.map((entry) => entry.addition !== "").lastIndexOf(true);
  const joined = blocks.map((entry, index) => ({
    entry,
    block: index === last ? entry.addition : entry.addition.replace(/\s+$/, ""),
  }));
  const addition = joined
    .map((entry) => entry.block)
    .filter((block) => block !== "")
    .join("\n\n");
  const destination = to.fields.getState();
  const withShare = addition === "" ? destination.prompt : mergeDraftText(destination.prompt, addition);
  if (addition !== "") updateSpawnPrompt(to, withShare);
  const appendedAt = addition === "" ? destination.prompt.length : withShare.length - addition.length;
  let offset = 0;
  const placed = joined.map((entry) => {
    const start = entry.entry.text === null || entry.block === "" ? null : appendedAt + offset;
    if (entry.block !== "") offset += entry.block.length + 2;
    return {
      id: entry.entry.share.id,
      text: entry.entry.text,
      start,
      markers: entry.entry.markers,
      complete: entry.entry.complete,
    };
  });
  to.fields.setState({
    pendingShares: [...to.fields.getState().pendingShares, ...placed],
    selectionRestoreRevision: destination.selectionRestoreRevision + 1,
  });
}

/** Moves every unstarted iPhone share the destination does not already hold
 * with a user-selected launch project while keeping each project's independent
 * prompt selections. */
export function carryPendingShare(from: SpawnDraft, to: SpawnDraft): ShareCarryOutcome {
  if (from === to || from.fields === to.fields || from.busyRef.current) return "not-needed";
  const source = from.fields.getState();
  const held = new Set(to.fields.getState().pendingShares.map((share) => share.id));
  const moving = source.pendingShares.filter((share) => !held.has(share.id));
  if (moving.length === 0) return "not-needed";
  return moving.some(shareRidesFiles)
    ? carryFileShares(from, to, source, moving)
    : carryTextShares(from, to, source, moving);
}

/** Records that a tile a pending share staged is gone. The share can no longer
 * claim its own placement, and the marker leaves its list so a later attachment
 * that reuses the number cannot stand in for the file the person removed. */
export function dropPendingShareFile(draft: SpawnDraft, marker: number): void {
  const fields = draft.fields.getState();
  if (!fields.pendingShares.some((share) => share.markers.includes(marker))) return;
  draft.fields.setState({
    pendingShares: fields.pendingShares.map((share) =>
      share.markers.includes(marker)
        ? { ...share, markers: share.markers.filter((candidate) => candidate !== marker), complete: false }
        : share,
    ),
  });
}

/** The shares a launch has not acknowledged yet. Acknowledging a share retires
 * its App Group copy, so an id the launch placed must leave the draft. */
export function withoutPlacedShares(
  shares: readonly PendingShare[],
  placedIds: readonly string[],
): readonly PendingShare[] {
  if (placedIds.length === 0) return shares;
  const placed = new Set(placedIds);
  return shares.filter((share) => !placed.has(share.id));
}

/** Whether a share's receipt rides the files it brought rather than only its
 * caption. An incomplete share counts: something it brought is missing, so no
 * caption can stand for it. */
function shareRidesFiles(share: PendingShare): boolean {
  return !share.complete || share.markers.length > 0;
}

/** Moves caption-only shares: each caption leaves the source prompt and is
 * appended to the destination's, which keeps its own pending shares. */
function carryTextShares(
  from: SpawnDraft,
  to: SpawnDraft,
  source: DraftFields,
  moving: readonly PendingShare[],
): ShareCarryOutcome {
  const { prompt, captions } = exciseShareCaptions(source.prompt, captionedShares(moving));
  const blocks: CarriedShareBlock[] = [];
  for (const share of moving) {
    const text = captions.get(share.id);
    if (text == null) continue;
    blocks.push({ share, text, addition: text, markers: share.markers, complete: share.complete });
  }
  if (blocks.length === 0) return "not-needed";
  const carried = new Set(blocks.map((entry) => entry.share.id));
  from.fields.setState({ pendingShares: source.pendingShares.filter((share) => !carried.has(share.id)) });
  updateSpawnPrompt(from, prompt);
  appendCarriedShares(to, blocks);
  return "moved";
}

/** Moves file-bearing shares to the launch project the person chose. The staged
 * tiles live only in this page's memory, so they travel with the shares rather
 * than being stranded on the draft that was left. */
function carryFileShares(
  from: SpawnDraft,
  to: SpawnDraft,
  source: DraftFields,
  moving: readonly PendingShare[],
): ShareCarryOutcome {
  // Only the shares' own tiles travel: anything staged on the draft for other
  // work stays with it, and the destination keeps its own attachments.
  const sharedMarkers = new Set(moving.flatMap((share) => share.markers));
  const fromItems = from.attachments.getState().items;
  const sharedItems = fromItems.filter((item) => sharedMarkers.has(item.marker));
  // No tile survived to move (every one was removed, or ingest kept none): the
  // file-bearing shares stay where they are, but the captions still travel.
  if (sharedItems.length === 0)
    return carryTextShares(
      from,
      to,
      source,
      moving.filter((share) => !shareRidesFiles(share)),
    );
  const toItems = to.attachments.getState().items;
  // An in-flight encode's continuation still points at its own store; moving
  // the tile now would settle it into a draft the person has left.
  if (sharedItems.some((item) => item.pending) || toItems.some((item) => item.pending)) return "pending";
  const combined = [...toItems, ...sharedItems].map((item) => ({
    kind: item.kind ?? "image",
    size: item.size ?? item.blob?.size ?? 0,
  }));
  if (checkAttachmentCaps(combined) !== undefined) return "destination-full";
  // The shares' numbers are renumbered against the destination's own, so a
  // moved tile can never overwrite (or be paired with) an attachment already
  // staged there.
  const renumbered = new Map<number, { marker: number; kind: (typeof sharedItems)[number]["kind"] }>();
  let nextMarker = Math.max(
    to.attachments.getState().nextMarkerRef.current,
    toItems.reduce((highest, item) => Math.max(highest, item.marker), 0),
  );
  const movedItems = sharedItems.map((item) => {
    nextMarker += 1;
    renumbered.set(item.marker, { marker: nextMarker, kind: item.kind });
    return { ...item, marker: nextMarker };
  });
  // A caption the person already deleted simply has none.
  const { prompt: excisedPrompt, captions } = exciseShareCaptions(source.prompt, captionedShares(moving));
  let prompt = excisedPrompt;
  for (const item of sharedItems) prompt = prompt.replace(markerText(item.marker, item.kind), "");
  // Clear these before the prompt update so its own share-text tracking reads
  // shares that are moving, not ones the person deleted.
  from.fields.setState({ pendingShares: source.pendingShares.filter((share) => !moving.includes(share)) });
  updateSpawnPrompt(from, prompt);
  const remaining = fromItems.filter((item) => !sharedMarkers.has(item.marker));
  from.attachments.setState({ items: remaining });
  if (remaining.length === 0) from.attachments.getState().nextMarkerRef.current = 0;

  const blocks = moving.map((share) => {
    const moved = share.markers.flatMap((marker) => renumbered.get(marker) ?? []);
    const text = captions.get(share.id) ?? null;
    const addition = [text, ...moved.map((target) => markerText(target.marker, target.kind))]
      .filter((part): part is string => part !== null && part !== "")
      .join("\n\n");
    return {
      share,
      text,
      addition,
      markers: moved.map((target) => target.marker),
      // A share that lost a tile keeps its receipt pending: the launch cannot
      // place a file the share brought but the draft no longer carries.
      complete: share.complete && moved.length === share.markers.length,
    };
  });
  appendCarriedShares(to, blocks);
  to.attachments.setState({ items: [...toItems, ...movedItems] });
  to.attachments.getState().nextMarkerRef.current = nextMarker;
  return "moved";
}

/** Whether a launch of `prompt` carrying `submittedMarkers` places `share`. A
 * share that brought files is placed only when every one of them still rides
 * the launch - `complete` carries the ones a carry could not move; a
 * caption-only share is placed when its caption survives. */
export function shareIsPlaced(share: PendingShare, prompt: string, submittedMarkers: ReadonlySet<number>): boolean {
  if (shareRidesFiles(share)) return share.complete && share.markers.every((marker) => submittedMarkers.has(marker));
  return captionAt(prompt, share.start, share.text) !== null;
}

/** The controller's own default working directory: the ?dir= prefill when this
 * page is on /new, else the sticky global working-dir default (floor §1.9).
 * This is the directory a fresh LOCAL mount seeds, so a switch back to the
 * local host re-seeds exactly this - and a remote host never does. */
export function controllerDefaultDirectory(): string {
  const prefill = window.location.pathname === "/new" ? readUrlPrefill(window.location.search) : {};
  const urlDir = prefill.dir?.trim();
  return urlDir || resolveInitialDefaults({}).workingDir || "";
}

/** Moves the LIVE draft to a new working directory, keeping its fields (prompt,
 * model, plugin selection, advanced options) and its attachment pipeline: a
 * host switch re-seeds the directory from the selected host and must not
 * discard what the person typed - the same reseed-vs-discard rule the
 * host-scoped launch panes follow for their own draft (LaunchConfigForm's
 * owner reseed). Not-current drafts and drafts already at `cwd` are no-ops,
 * so a superseded or late answer can never move a draft the reader has left. */
export function reseedSpawnDirectory(draft: SpawnDraft, cwd: string): void {
  const state = spawnDraftsStore.getState();
  if (state.current !== draft || draft.cwd === cwd) return;
  const drafts = new Map(state.drafts);
  drafts.delete(draft.cwd);
  // The live draft wins the target key: a draft already sitting there (from a
  // visit to that directory) is the stale one.
  const reseeded = { ...draft, cwd };
  drafts.set(cwd, reseeded);
  spawnDraftsStore.setState({ drafts, current: reseeded });
}

export function applySpawnURL(onNavigation = false): void {
  const state = spawnDraftsStore.getState();
  const isNew = window.location.pathname === "/new";
  const applyPrefill = isNew && (onNavigation || state.lastPrefillURL !== window.location.href);
  const prefill = applyPrefill ? readUrlPrefill(window.location.search) : {};
  // A bare /new restores the last in-app selection even if no launch has ever
  // saved the global working-directory default.
  const urlDir = prefill.dir?.trim();
  const cwd = urlDir || (state.current?.cwd ?? resolveInitialDefaults({}).workingDir ?? "");
  const draft = selectSpawnDirectory(cwd);
  if (applyPrefill) {
    if (prefill.prompt) {
      const current = draft.fields.getState();
      spawnDraftsStore.setState({ detachedShares: null });
      if (current.pendingShares.length > 0) {
        recordDetachedShares(
          current.pendingShares.map((share) => share.id),
          draft.cwd,
        );
        // The shares' own tiles go with them; unrelated attachments stay.
        const markers = current.pendingShares.flatMap((share) => share.markers);
        if (markers.length > 0) removeAttachmentsByMarker(draft.attachments, new Set(markers));
        draft.fields.setState({ pendingShares: [] });
      }
      setDraftField(draft, "prompt", prefill.prompt);
      draft.fields.setState({ skillNames: [], commandNames: [], mentions: undefined });
    }
    // The rail's project-copy launch hands its host over as ?host=; Spawn's
    // host picker owns the fallback when that host is unknown or offline.
    if (prefill.host) setDraftField(draft, "source", prefill.host);
    spawnDraftsStore.setState({ lastPrefillURL: window.location.href, prefillRevision: state.prefillRevision + 1 });
  }
}

// The same-URL suppression above is valid only while the route never leaves
// /new: returning to an explicit /new?dir=... URL is a fresh request that
// must re-apply its prefill. The pane cannot observe such a departure while
// it is unmounted (a single-pane host mounts only the active route), so the
// marker's invalidation lives at module scope, alongside the store it
// protects. A remount with no intervening navigation fires no popstate and
// keeps the marker, so its suppression of a redundant re-apply survives.
if (typeof window !== "undefined") {
  window.addEventListener("popstate", () => {
    const state = spawnDraftsStore.getState();
    if (window.location.pathname === "/new") {
      if (state.detachedShares && state.detachedShares.url !== window.location.href)
        spawnDraftsStore.setState({ detachedShares: null });
      return;
    }
    if (state.lastPrefillURL !== null || state.detachedShares)
      spawnDraftsStore.setState({ lastPrefillURL: null, detachedShares: null });
  });
}

export function setDraftField<K extends keyof DraftFields>(
  draft: SpawnDraft,
  key: K,
  update: SetStateAction<DraftFields[K]>,
): void {
  const state = draft.fields.getState();
  const value =
    typeof update === "function" ? (update as (previous: DraftFields[K]) => DraftFields[K])(state[key]) : update;
  if (Object.is(state[key], value)) return;
  draft.fields.setState({
    [key]: value,
    ...(key === "prompt" || key === "skillNames" || key === "commandNames" || key === "mentions"
      ? { promptRevision: state.promptRevision + 1 }
      : {}),
  });
}

/** Records an explicit model choice on the draft. Increments even when the
 * caller re-chooses the current value or chooses empty, because the value the
 * person picked is not what identifies the choice - the act is. */
export function markModelChoice(draft: SpawnDraft): void {
  setDraftField(draft, "modelChoiceRevision", (revision) => revision + 1);
}

export function useDraftField<K extends keyof DraftFields>(
  draft: SpawnDraft,
  key: K,
): [DraftFields[K], Dispatch<SetStateAction<DraftFields[K]>>] {
  const value = useStore(draft.fields, (state) => state[key]);
  const setValue = useCallback((next: SetStateAction<DraftFields[K]>) => setDraftField(draft, key, next), [draft, key]);
  return [value, setValue];
}

export function resetSpawnDraftsForTests(): void {
  spawnDraftsStore.setState({
    drafts: new Map(),
    current: null,
    detachedShares: null,
    lastPrefillURL: null,
    prefillRevision: 0,
  });
}
