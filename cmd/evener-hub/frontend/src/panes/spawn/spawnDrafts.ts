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
  shareId: string | null;
  shareText: string | null;
  shareStart: number | null;
  /** Whether the pending share also staged files or images. Their bytes live
   * only in this page's attachment store until the launch commits, so the
   * launch must carry them and acknowledge the share only after `thread/start`
   * succeeds. */
  shareHasFiles: boolean;
  /** The attachment markers the share's files were staged with. A launch
   * acknowledges the share only when every one of them still rides it. */
  shareAttachmentMarkers: readonly number[];
  /** Whether every file of the pending share was staged; a partial share is
   * never acknowledged. */
  shareFilesComplete: boolean;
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

/** A draft's share fields once no share is pending. */
export const NO_SHARE: Pick<
  DraftFields,
  "shareId" | "shareHasFiles" | "shareText" | "shareStart" | "shareAttachmentMarkers" | "shareFilesComplete"
> = {
  shareId: null,
  shareHasFiles: false,
  shareText: null,
  shareStart: null,
  shareAttachmentMarkers: [],
  shareFilesComplete: false,
};

function createDraft(cwd: string) {
  const defaults = resolveInitialDefaults({ serverPrefillDir: cwd });
  const savedModel = defaults.model ?? "";
  return {
    cwd,
    fields: createStore<DraftFields>(() => ({
      prompt: "",
      ...NO_SHARE,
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
  detachedShare: null as { id: string; cwd: string; url: string } | null,
  lastPrefillURL: null as string | null,
  prefillRevision: 0,
}));

export function selectSpawnDirectory(cwd: string): SpawnDraft {
  const state = spawnDraftsStore.getState();
  if (state.current?.cwd !== cwd && state.detachedShare) spawnDraftsStore.setState({ detachedShare: null });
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
  let shareStart = fields.shareStart;
  let shareText = fields.shareText;
  let shareId = fields.shareId;
  let shareHasFiles = fields.shareHasFiles;
  let shareAttachmentMarkers = fields.shareAttachmentMarkers;
  let shareFilesComplete = fields.shareFilesComplete;
  if (shareStart !== null && fields.shareText !== null) {
    const prefix = replacedRange?.start ?? sharedPrefixLength(fields.prompt, prompt);
    const oldEnd = replacedRange?.end ?? fields.prompt.length - sharedSuffixLength(fields.prompt, prompt, prefix);
    const shareEnd = shareStart + fields.shareText.length;
    if (oldEnd <= shareStart) shareStart += prompt.length - fields.prompt.length;
    else if (prefix < shareEnd) {
      const removedWholeShare = prefix <= shareStart && oldEnd >= shareEnd;
      const newEnd = oldEnd + prompt.length - fields.prompt.length;
      shareStart = Math.min(prefix, shareStart);
      shareText = prompt.slice(
        shareStart,
        oldEnd >= shareEnd ? newEnd : shareEnd + prompt.length - fields.prompt.length,
      );
      if (removedWholeShare || shareText === "") {
        if (shareHasFiles) {
          // The caption is gone, but its staged files still ride this launch.
          shareText = null;
          shareStart = null;
        } else {
          if (shareId) {
            spawnDraftsStore.setState({ detachedShare: { id: shareId, cwd: draft.cwd, url: window.location.href } });
          }
          shareId = null;
          shareHasFiles = false;
          shareText = null;
          shareStart = null;
          shareAttachmentMarkers = [];
          shareFilesComplete = false;
        }
      }
    }
  }
  draft.fields.setState({
    prompt,
    skillNames: selections.skillNames,
    commandNames: selections.commandNames ?? [],
    mentions: selections.mentions,
    promptRevision: fields.promptRevision + 1,
    shareId,
    shareText,
    shareStart,
    shareHasFiles,
    shareAttachmentMarkers,
    shareFilesComplete,
  });
}

export type ShareCarryOutcome = "moved" | "not-needed" | "pending" | "destination-full";

/** The prompt with a pending share's caption cut out, or null when the caption
 * it names no longer survives in that prompt. The blank line that separated
 * the caption from the person's own text goes with it. */
function exciseShareCaption(prompt: string, shareStart: number | null, shareText: string | null): string | null {
  if (shareText === null || shareStart === null) return null;
  if (prompt.slice(shareStart, shareStart + shareText.length) !== shareText) return null;
  const removeStart =
    shareStart >= 2 && prompt.slice(shareStart - 2, shareStart) === "\n\n" ? shareStart - 2 : shareStart;
  return prompt.slice(0, removeStart) + prompt.slice(shareStart + shareText.length);
}

/** Moves an unstarted iPhone share with a user-selected launch project while
 * keeping each project's independent prompt selections. */
export function carryPendingShare(from: SpawnDraft, to: SpawnDraft): ShareCarryOutcome {
  if (from === to || from.fields === to.fields || from.busyRef.current) return "not-needed";
  const source = from.fields.getState();
  if (!source.shareId) return "not-needed";
  const destination = to.fields.getState();
  if (destination.shareId !== null && destination.shareId !== source.shareId) return "not-needed";
  if (source.shareHasFiles) return carryFileShare(from, to, source, destination);
  if (!source.shareText || source.shareStart === null) return "not-needed";

  const { shareText } = source;
  const remaining = exciseShareCaption(source.prompt, source.shareStart, shareText);
  if (remaining === null) return "not-needed";
  updateSpawnPrompt(from, remaining);
  from.fields.setState(NO_SHARE);
  if (destination.shareId === source.shareId) return "moved";

  const withShare = mergeDraftText(destination.prompt, shareText);
  updateSpawnPrompt(to, withShare);
  to.fields.setState({
    shareId: source.shareId,
    shareHasFiles: false,
    shareText,
    shareStart: withShare.length - shareText.length,
    shareFilesComplete: false,
  });
  return "moved";
}

/** Moves a file-bearing share to the launch project the person chose. The
 * staged tiles live only in this page's memory, so they travel with the share
 * rather than being stranded on the draft that was left. */
function carryFileShare(
  from: SpawnDraft,
  to: SpawnDraft,
  source: DraftFields,
  destination: DraftFields,
): ShareCarryOutcome {
  // Only the share's own tiles travel: anything staged on the draft for other
  // work stays with it, and the destination keeps its own attachments.
  const sharedMarkers = new Set(source.shareAttachmentMarkers);
  const fromItems = from.attachments.getState().items;
  const sharedItems = fromItems.filter((item) => sharedMarkers.has(item.marker));
  if (sharedItems.length === 0) return "not-needed";
  const toItems = to.attachments.getState().items;
  // An in-flight encode's continuation still points at its own store; moving
  // the tile now would settle it into a draft the person has left.
  if (sharedItems.some((item) => item.pending) || toItems.some((item) => item.pending)) return "pending";
  const combined = [...toItems, ...sharedItems].map((item) => ({
    kind: item.kind ?? "image",
    size: item.size ?? item.blob?.size ?? 0,
  }));
  if (checkAttachmentCaps(combined) !== undefined) return "destination-full";
  // The share's numbers are renumbered against the destination's own, so a
  // moved tile can never overwrite (or be paired with) an attachment already
  // staged there.
  let nextMarker = Math.max(
    to.attachments.getState().nextMarkerRef.current,
    toItems.reduce((highest, item) => Math.max(highest, item.marker), 0),
  );
  const movedItems = sharedItems.map((item) => {
    nextMarker += 1;
    return { ...item, marker: nextMarker };
  });
  const excised = exciseShareCaption(source.prompt, source.shareStart, source.shareText);
  const shareText = excised === null ? null : source.shareText;
  let prompt = excised ?? source.prompt;
  const oldLiterals = sharedItems.map((item) => markerText(item.marker, item.kind));
  for (const literal of oldLiterals) prompt = prompt.replace(literal, "");
  // Clear these before the prompt update so its own share-text tracking reads a
  // share that is moving, not one the person deleted.
  from.fields.setState(NO_SHARE);
  updateSpawnPrompt(from, prompt);
  const remaining = fromItems.filter((item) => !sharedMarkers.has(item.marker));
  from.attachments.setState({ items: remaining });
  if (remaining.length === 0) from.attachments.getState().nextMarkerRef.current = 0;
  if (destination.shareId === source.shareId) return "moved";

  const newLiterals = movedItems.map((item) => markerText(item.marker, item.kind));
  const addition = [shareText, ...newLiterals]
    .filter((part): part is string => part !== null && part !== "")
    .join("\n\n");
  const withShare = mergeDraftText(destination.prompt, addition);
  updateSpawnPrompt(to, withShare);
  to.fields.setState({
    shareId: source.shareId,
    shareHasFiles: true,
    shareText,
    shareStart: shareText === null ? null : withShare.length - addition.length,
    shareAttachmentMarkers: movedItems.map((item) => item.marker),
    shareFilesComplete: source.shareFilesComplete,
    selectionRestoreRevision: destination.selectionRestoreRevision + 1,
  });
  to.attachments.setState({ items: [...toItems, ...movedItems] });
  to.attachments.getState().nextMarkerRef.current = nextMarker;
  return "moved";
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
      spawnDraftsStore.setState({ detachedShare: null });
      if (current.shareId) {
        spawnDraftsStore.setState({
          detachedShare: { id: current.shareId, cwd: draft.cwd, url: window.location.href },
        });
        // The share's own tiles go with it; unrelated attachments stay.
        if (current.shareAttachmentMarkers.length > 0)
          removeAttachmentsByMarker(draft.attachments, new Set(current.shareAttachmentMarkers));
        draft.fields.setState(NO_SHARE);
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
      if (state.detachedShare && state.detachedShare.url !== window.location.href)
        spawnDraftsStore.setState({ detachedShare: null });
      return;
    }
    if (state.lastPrefillURL !== null || state.detachedShare)
      spawnDraftsStore.setState({ lastPrefillURL: null, detachedShare: null });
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
    detachedShare: null,
    lastPrefillURL: null,
    prefillRevision: 0,
  });
}
