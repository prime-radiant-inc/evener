// New-session drafts live only for this page's lifetime. Per-project launch
// settings are keyed by the exact working directory used by launch/default
// resolution, while the first-message composition (prompt, staged attachments
// and iPhone shares) is one shared composer state across projects and hosts.
// No image bytes or unsent prompts are persisted. The shared composition owns
// the async attachment pipeline.

import type {
  AdvancedValues,
  ComposerMention,
  HarnessDiagnosticReport,
  ImageMarkerRange,
  LaunchConfigLayer,
  PluginSelectionError,
  PluginSelectionState,
  TextSplice,
} from "@evener/appwire-client";
import { mergeDraftText, sharedPrefixLength, sharedSuffixLength } from "@evener/appwire-client";
import { type Dispatch, type SetStateAction, useCallback } from "react";
import { useStore } from "zustand";
import { createStore, type StoreApi } from "zustand/vanilla";
import { createAttachmentStore, removeAttachmentsByStagedId } from "../session/composer/attachments/useAttachments";
import { patchSelectionText, type SkillEditorValue, stagedImageRangesAddedBy } from "../session/composer/skillDocument";
import type { SessionInstanceSelection } from "./instanceAvailability";
import { resolveInitialDefaults } from "./spawnDefaults";
import { readUrlPrefill } from "./urlPrefill";

interface PromptCompositionFields {
  prompt: string;
  /** Every unstarted iPhone share the composer holds. The composer can hold
   * several at once: each share owns its own App Group copy until its own
   * `sharePlaced` lands, so a second share must not take over the first one's
   * receipt. */
  pendingShares: readonly PendingShare[];
  skillNames: string[];
  commandNames: string[];
  mentions?: ComposerMention[];
  /** The "[image N]"/"[file N]" occurrences the composer staged, by exact UTF-16
   * position - the editing-layer record of which spellings the staged tiles
   * back, so the composer renders them as attachment pills while a literal
   * the person typed beside one stays prose. Typed changes arrive already
   * serialized from the editor; the attachment pipeline's writes reconcile
   * the record across their exact splices. */
  stagedImageRanges?: ImageMarkerRange[];
  promptRevision: number;
  selectionRestoreRevision: number;
}

interface DraftFields extends PromptCompositionFields {
  harness: string;
  /** Explicit ACP harness selector choices (e.g. model, effort), scoped to the
   * host and harness they were chosen for so compact-web pane unmounts keep the
   * draft's selections intact while switching host or harness drops them. */
  harnessOptionChoices: { source: string; harness: string; values: Record<string, string> } | null;
  model: string;
  /** Draft-only instance overrides for the selected host; absent entries follow hub defaults. */
  sessionInstances: SessionInstanceSelection | null;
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
  /** The harness failure the last refused start returned, scoped to the host
   * and harness that attempt used so a draft that changes either stops showing
   * a failure about a launch it no longer describes. */
  startDiagnostic: (HarnessDiagnosticReport & { source: string; harness: string }) | null;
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
  /** Every staged tile identity this share brought, kept for the share's whole
   * life. `stagedId` is minted once per staging and never reused, unlike a
   * marker number: an emptied store restarts numbering at 1. So a tile that
   * leaves the store by any path simply stops riding the launch - no removal
   * path has to prune this list, and a later tile can never stand in for a
   * removed one. */
  stagedIds: readonly string[];
  /** How many files this share brought. Ingest leaves this above
   * `stagedIds.length` when it rejected a file, and such a share can never
   * report placement: its App Group copy still holds a file the session did not
   * receive. It is counted once, when the share is staged, and never revised. */
  filesBrought: number;
}

/** The caption when the prompt still shows it, else null. */
function captionAt(prompt: string, start: number | null, text: string | null): string | null {
  if (start === null || text === null) return null;
  return prompt.slice(start, start + text.length) === text ? text : null;
}

type DraftLaunchFields = Omit<DraftFields, keyof PromptCompositionFields>;

const PROMPT_COMPOSITION_KEYS = {
  prompt: true,
  pendingShares: true,
  skillNames: true,
  commandNames: true,
  mentions: true,
  stagedImageRanges: true,
  promptRevision: true,
  selectionRestoreRevision: true,
} satisfies Record<keyof PromptCompositionFields, true>;

function isPromptCompositionKey(key: keyof DraftFields): key is keyof PromptCompositionFields {
  return Object.hasOwn(PROMPT_COMPOSITION_KEYS, key);
}

function createPromptComposition() {
  return {
    fields: createStore<PromptCompositionFields>(() => ({
      prompt: "",
      pendingShares: [],
      skillNames: [],
      commandNames: [],
      promptRevision: 0,
      selectionRestoreRevision: 0,
    })),
    attachments: createAttachmentStore(),
  };
}

let sharedComposition = createPromptComposition();

/** Presents one draft's own launch settings together with the composer's shared
 * first-message composition through the same store interface. */
function combinedDraftFields(
  launch: StoreApi<DraftLaunchFields>,
  composition: StoreApi<PromptCompositionFields>,
): StoreApi<DraftFields> {
  const getState = (): DraftFields => ({ ...launch.getState(), ...composition.getState() });
  const setState: StoreApi<DraftFields>["setState"] = (partial, replace) => {
    if (replace) throw new Error("replace setState is not supported on a spawn draft");
    const next = typeof partial === "function" ? partial(getState()) : partial;
    const compositionPatch: Record<string, unknown> = {};
    const launchPatch: Record<string, unknown> = {};
    for (const key of Object.keys(next) as (keyof DraftFields)[]) {
      if (isPromptCompositionKey(key)) compositionPatch[key] = next[key];
      else launchPatch[key] = next[key];
    }
    if (Object.keys(compositionPatch).length > 0)
      composition.setState(compositionPatch as Partial<PromptCompositionFields>);
    if (Object.keys(launchPatch).length > 0) launch.setState(launchPatch as Partial<DraftLaunchFields>);
  };
  const subscribe: StoreApi<DraftFields>["subscribe"] = (listener) => {
    const unsubscribers = [
      composition.subscribe(listener as unknown as Parameters<typeof composition.subscribe>[0]),
      launch.subscribe(listener as unknown as Parameters<typeof launch.subscribe>[0]),
    ];
    return () => {
      for (const unsubscribe of unsubscribers) unsubscribe();
    };
  };
  return { getState, getInitialState: getState, setState, subscribe };
}

function createDraft(cwd: string) {
  const defaults = resolveInitialDefaults({ serverPrefillDir: cwd });
  const savedModel = defaults.model ?? "";
  const composition = sharedComposition;
  const launch = createStore<DraftLaunchFields>(() => ({
    harness: defaults.harness ?? "",
    harnessOptionChoices: null,
    model: savedModel,
    sessionInstances: null,
    modelChoiceRevision: savedModel.trim() === "" ? 0 : 1,
    providerConnectionScope: null,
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
    startDiagnostic: null,
  }));
  return {
    cwd,
    fields: combinedDraftFields(launch, composition.fields),
    attachments: composition.attachments,
    busyRef: { current: false },
  };
}

export type SpawnDraft = ReturnType<typeof createDraft>;

export const spawnDraftsStore = createStore(() => ({
  drafts: new Map<string, SpawnDraft>(),
  current: null as SpawnDraft | null,
  detachedShares: null as { ids: readonly string[]; url: string } | null,
  lastPrefillURL: null as string | null,
  prefillRevision: 0,
}));

export function selectSpawnDirectory(cwd: string): SpawnDraft {
  const state = spawnDraftsStore.getState();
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
  splice?: TextSplice,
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
            stagedImageRanges: fields.stagedImageRanges ?? [],
          },
          prompt,
          splice,
          stagedImageRangesAddedBy(prompt, splice),
        )
      : value;
  const pendingShares = trackShareCaptions(fields, prompt, replacedRange);
  draft.fields.setState({
    prompt,
    skillNames: selections.skillNames,
    commandNames: selections.commandNames ?? [],
    mentions: selections.mentions,
    stagedImageRanges: selections.stagedImageRanges ?? [],
    promptRevision: fields.promptRevision + 1,
    pendingShares,
  });
}

/** Records shares whose caption the person deleted, so a redelivery cannot
 * stage them again. Ids accumulate: two shares deleted in separate edits both
 * need their receipt, and one must not overwrite the other. */
function recordDetachedShares(ids: readonly string[]): void {
  const current = spawnDraftsStore.getState().detachedShares;
  const samePage = current !== null && current.url === window.location.href;
  spawnDraftsStore.setState({
    detachedShares: {
      ids: [...new Set([...(samePage ? current.ids : []), ...ids])],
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
): readonly PendingShare[] {
  if (!fields.pendingShares.some((share) => share.start !== null && share.text !== null)) return fields.pendingShares;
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
  if (detached.length > 0) recordDetachedShares(detached);
  return pendingShares;
}

/** The prompt after appending `addition` through mergeDraftText, and where the
 * block begins there. The prompt's trailing whitespace becomes the separator,
 * so every caption that covered it keeps only the text that stays in place. */
export function prepareShareAppend(draft: SpawnDraft, addition: string): { prompt: string; start: number } {
  const fields = draft.fields.getState();
  const kept = fields.prompt.replace(/\s+$/, "").length;
  if (kept < fields.prompt.length) draft.fields.setState({ pendingShares: shortenCaptions(fields, kept) });
  const prompt = mergeDraftText(fields.prompt, addition);
  return { prompt, start: prompt.length - addition.length };
}

/** Keeps each caption only up to `kept`, the point an appended separator
 * replaced the prompt's trailing whitespace at. */
function shortenCaptions(fields: DraftFields, kept: number): PendingShare[] {
  const detached: string[] = [];
  const shares = fields.pendingShares.flatMap((share) => {
    if (share.start === null || share.text === null) return [share];
    if (share.start + share.text.length <= kept) return [share];
    if (share.start >= kept) {
      // The caption lived only in the whitespace the separator replaced.
      if (shareRidesFiles(share)) return [{ ...share, text: null, start: null }];
      detached.push(share.id);
      return [];
    }
    return [{ ...share, text: share.text.slice(0, kept - share.start) }];
  });
  if (detached.length > 0) recordDetachedShares(detached);
  return shares;
}

/** The shares a launch has not acknowledged yet. Acknowledging a share retires
 * its App Group copy, so an id the launch placed must leave the composer. */
export function withoutPlacedShares(
  shares: readonly PendingShare[],
  placedIds: readonly string[],
): readonly PendingShare[] {
  if (placedIds.length === 0) return shares;
  const placed = new Set(placedIds);
  return shares.filter((share) => !placed.has(share.id));
}

/** Whether a share's receipt rides the files it brought rather than only its
 * caption. A share that brought files always does, even when every one of them
 * has left the composer: a caption cannot stand for a file the App Group copy
 * still holds. */
function shareRidesFiles(share: PendingShare): boolean {
  return share.filesBrought > 0;
}

/** Whether a launch of `prompt` carrying `submittedStagedIds` places `share`. A
 * share that brought files is placed only when every one of them has a staged
 * identity and every one of those identities rides the launch: a tile removed
 * by any path is absent from `submittedStagedIds`, and a file ingest rejected
 * has no identity at all. A share that brought no files is placed when its
 * caption survives. */
export function shareIsPlaced(share: PendingShare, prompt: string, submittedStagedIds: ReadonlySet<string>): boolean {
  if (shareRidesFiles(share))
    return (
      share.stagedIds.length === share.filesBrought &&
      share.stagedIds.every((stagedId) => submittedStagedIds.has(stagedId))
    );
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
        recordDetachedShares(current.pendingShares.map((share) => share.id));
        // The shares' own tiles go with them; unrelated attachments stay.
        const stagedIds = current.pendingShares.flatMap((share) => share.stagedIds);
        if (stagedIds.length > 0) removeAttachmentsByStagedId(draft.attachments, new Set(stagedIds));
        draft.fields.setState({ pendingShares: [] });
      }
      setDraftField(draft, "prompt", prefill.prompt);
      // The prefill is fresh prose: it stages nothing, so the replaced
      // prompt's staged record must not survive to mark a literal in it.
      draft.fields.setState({ skillNames: [], commandNames: [], mentions: undefined, stagedImageRanges: [] });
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
  sharedComposition = createPromptComposition();
  spawnDraftsStore.setState({
    drafts: new Map(),
    current: null,
    detachedShares: null,
    lastPrefillURL: null,
    prefillRevision: 0,
  });
}
