// New-session drafts, keyed by the exact working directory used by
// launch/default resolution. Each draft owns its async attachment pipeline and
// saves itself: a draft with something to lose is one record in browser storage
// (spawnDraftStorage.ts) that a later page opens again.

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
import {
  attachmentMarkerKey,
  checkAttachmentCaps,
  mergeDraftText,
  sharedPrefixLength,
  sharedSuffixLength,
  validMarkerRanges,
} from "@evener/appwire-client";
import { type Dispatch, type SetStateAction, useCallback } from "react";
import { useStore } from "zustand";
import { createStore, type StoreApi } from "zustand/vanilla";
import { computeTextDigest, type WebInputAttachment } from "../../stores/attachmentHydration";
import { createSecureUUID } from "../../stores/secureUUID";
import { createAttachmentStore, removeAttachmentsByStagedId } from "../session/composer/attachments/useAttachments";
import { patchSelectionText, type SkillEditorValue, submissionMentions } from "../session/composer/skillDocument";
import type { SessionInstanceSelection } from "./instanceAvailability";
import { resolveInitialDefaults } from "./spawnDefaults";
import {
  holdsUnkeptSettings,
  openDraftId,
  parseSavedDraft,
  readAttachmentBytes,
  readSavedDraft,
  rememberOpenDraft,
  removeSavedDraft,
  type SavedPendingStart,
  type SavedSpawnBody,
  type SavedSpawnDraft,
  type SavedSpawnFields,
  SPAWN_DRAFT_PREFIX,
  saveAttachmentBytes,
  savedDrafts,
  sweepAttachmentBytes,
  writeSavedDraft,
} from "./spawnDraftStorage";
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
  /** Keys (attachmentMarkerKey) of the attachments the saved form named and
   * storage no longer held. A reference to one of them holds Start. */
  missingAttachments: readonly string[];
  promptRevision: number;
  selectionRestoreRevision: number;
}

interface DraftFields extends PromptCompositionFields {
  harness: string;
  /** Whether the person chose this harness in the form, rather than the draft
   * starting from saved defaults. Only a choice follows a directory pick. */
  harnessChosen: boolean;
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
  /** Limit that Manager to ordinary sessions in its own Evener project. Only
   * meaningful while manager is true; false is the default Global scope and
   * is omitted from the wire. */
  projectManager: boolean;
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
  /** The key the last start went out under, and whether a press under it ended
   * without saying whether it made the session. */
  pendingStart: PendingStart | null;
  /** The digest of the saved form this draft came from, when the record had left
   * settings out (SavedSpawnDraft.omittedForm). Null once the person dismisses
   * that or the session has started. */
  omittedForm: string | null;
  /** The harness failure the last refused start returned, scoped to the host
   * and harness that attempt used so a draft that changes either stops showing
   * a failure about a launch it no longer describes. */
  startDiagnostic: (HarnessDiagnosticReport & { source: string; harness: string }) | null;
}

/** `fingerprint` is the request this page sent under the key. It is null when
 * the key came from a saved form: `form` then says whether the form is
 * unchanged, and `launch` is what the next press repeats. */
export interface PendingStart extends SavedPendingStart {
  fingerprint: string | null;
}

/** One unstarted iPhone share. Its staged tiles' bytes live in this draft until
 * the launch commits, so the launch must carry them and acknowledge the share only after `thread/start` succeeds. */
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

/** What this page knows of a draft's record in browser storage. */
interface SavedState {
  /** The working directory the draft is keyed by now. */
  cwd: string;
  id: string | null;
  revision: string | null;
  /** The composition of the last write or read, as compositionKey gives it. */
  composition: string;
  /** The last write or read, to skip writing the same again. */
  body: string;
  url: string | null;
  /** While true, changes the form made by itself are not saved. */
  held: boolean;
  /** While true, the draft is taking over what storage already holds, or is
   * between the changes that settle a start. Neither is written. */
  adopting: boolean;
  /** Attachments whose bytes this page has handed to storage. */
  storedBytes: Set<string>;
  /** Restored attachments whose bytes are still being read. */
  loading: Set<string>;
}

function unsaved(cwd: string): SavedState {
  return {
    cwd,
    id: null,
    revision: null,
    composition: "",
    body: "",
    url: null,
    held: false,
    adopting: false,
    storedBytes: new Set(),
    loading: new Set(),
  };
}

type DraftLaunchFields = Omit<DraftFields, keyof PromptCompositionFields>;

const PROMPT_COMPOSITION_KEYS = {
  prompt: true,
  pendingShares: true,
  skillNames: true,
  commandNames: true,
  mentions: true,
  stagedImageRanges: true,
  missingAttachments: true,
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
      missingAttachments: [],
    })),
    attachments: createAttachmentStore(),
  };
}

let sharedComposition = createPromptComposition();

/** Records this page's shared composer has held or written. Cleanup after a
 * start touches only these, so another folder's independent form with the same
 * words and attachments stays saved. */
const sharedCopyIds = new Set<string>();

/** Autosave subscriptions of a draft that still lives in this page. */
const draftDisposals = new WeakMap<object, () => void>();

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
    let previous = getState();
    const notify = () => {
      const next = getState();
      const last = previous;
      previous = next;
      listener(next, last);
    };
    const unsubscribers = [composition.subscribe(notify), launch.subscribe(notify)];
    return () => {
      for (const unsubscribe of unsubscribers) unsubscribe();
    };
  };
  return { getState, getInitialState: getState, setState, subscribe };
}

function createDraft(cwd: string) {
  const draft = blankDraft(cwd);
  const unsubscribeFields = draft.fields.subscribe((fields, previous) => {
    const active = spawnDraftsStore.getState().current?.fields === draft.fields;
    const launchChanged = (Object.keys(fields) as (keyof DraftFields)[]).some(
      (key) => !isPromptCompositionKey(key) && fields[key] !== previous[key],
    );
    if (!active && !launchChanged) return;
    if (
      fields.promptRevision !== previous.promptRevision ||
      fields.modelChoiceRevision !== previous.modelChoiceRevision ||
      fields.pendingStart !== previous.pendingStart
    )
      draft.saved.held = false;
    saveDraft(draft);
  });
  const unsubscribeAttachments = draft.attachments.subscribe(() => {
    if (spawnDraftsStore.getState().current?.fields === draft.fields) saveDraft(draft);
  });
  draftDisposals.set(draft.fields, () => {
    unsubscribeFields();
    unsubscribeAttachments();
  });
  return draft;
}

function blankDraft(cwd: string) {
  const defaults = resolveInitialDefaults({ serverPrefillDir: cwd });
  const savedModel = defaults.model ?? "";
  const composition = sharedComposition;
  const launch = createStore<DraftLaunchFields>(() => ({
    harness: defaults.harness ?? "",
    harnessChosen: false,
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
    projectManager: false,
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
    omittedForm: null,
  }));
  return {
    cwd,
    fields: combinedDraftFields(launch, composition.fields),
    attachments: composition.attachments,
    busyRef: { current: false },
    saved: unsaved(cwd),
  };
}

export type SpawnDraft = ReturnType<typeof blankDraft>;
type DraftStores = Pick<SpawnDraft, "fields" | "attachments" | "saved">;

export const spawnDraftsStore = createStore(() => ({
  drafts: new Map<string, SpawnDraft>(),
  current: null as SpawnDraft | null,
  detachedShares: null as { ids: readonly string[]; url: string } | null,
  lastPrefillURL: null as string | null,
  prefillRevision: 0,
}));

/** The fields a saved form keeps. Everything else is this page's own state. */
function savedFields(fields: DraftFields): SavedSpawnFields {
  return {
    prompt: fields.prompt,
    skillNames: fields.skillNames,
    commandNames: fields.commandNames,
    mentions: fields.mentions,
    stagedImageRanges: fields.stagedImageRanges,
    pendingShares: fields.pendingShares,
    harness: fields.harness,
    harnessChosen: fields.harnessChosen,
    harnessOptionChoices: fields.harnessOptionChoices,
    model: fields.model,
    modelChoiceRevision: fields.modelChoiceRevision,
    sessionInstances: fields.sessionInstances,
    reasoningEffort: fields.reasoningEffort,
    accessMode: fields.accessMode,
    source: fields.source,
    manager: fields.manager,
    projectManager: fields.manager && fields.projectManager,
    advancedOverrides: fields.advancedOverrides,
    advancedValues: fields.advancedValues,
    pluginSelection: fields.pluginSelection,
  };
}

type StartForm = Omit<
  SavedSpawnFields,
  "pendingShares" | "modelChoiceRevision" | "harnessChosen" | "stagedImageRanges"
>;
type StartFormAttachments = readonly Pick<WebInputAttachment, "marker" | "kind" | "contentSha">[];

function byName(settings: object): [string, unknown][] {
  return Object.entries(settings).sort(([left], [right]) => (left < right ? -1 : 1));
}

/** Digest of everything the person put into a form that is about to start,
 * including the settings its record leaves out: the one-way hash is all storage
 * learns of them. The hub's defaults are not in it, so a page that has not read
 * them again still recognizes the form an earlier page launched. Launch settings
 * and environment variables count by name, because the order they were entered in
 * is no part of the request. */
export function startFormKey(cwd: string, form: StartForm, attachments: StartFormAttachments): string {
  const { env, ...overrides } = form.advancedOverrides;
  // File mentions are editing-only identity, as in spawnRequestFingerprint.
  const mentions = wireMentions(form.mentions);
  return computeTextDigest(
    JSON.stringify([
      cwd,
      form.source,
      form.prompt,
      form.skillNames,
      form.commandNames,
      mentions,
      attachments.map((item) => [item.marker, item.kind ?? "image", item.contentSha]),
      form.harness,
      form.harnessOptionChoices,
      form.model,
      form.sessionInstances,
      form.reasoningEffort,
      form.accessMode,
      form.manager,
      byName(overrides),
      byName(env ?? {}),
      form.pluginSelection,
      // A legacy or Global form keeps its old digest; only the opt-in project
      // scope adds a marker.
      ...(form.manager && form.projectManager ? ["projectManager"] : []),
    ]),
  );
}

function bodyFormKey(body: SavedSpawnBody): string {
  return startFormKey(body.cwd, body.fields, body.attachments);
}

function wireMentions(mentions: readonly ComposerMention[] | undefined): readonly ComposerMention[] {
  return mentions?.filter((mention) => mention.kind !== "file") ?? [];
}

/** What the person would lose with a record: the words, the attachments and the
 * identity of an unanswered Start. */
function messageParts(
  fields: Pick<DraftFields, "prompt" | "skillNames" | "commandNames" | "mentions">,
  stagedIds: readonly string[],
): readonly unknown[] {
  const mentions =
    submissionMentions({
      text: fields.prompt,
      skillNames: fields.skillNames,
      commandNames: fields.commandNames,
      mentions: fields.mentions,
    }) ?? [];
  return [fields.prompt, fields.skillNames, fields.commandNames, mentions, stagedIds];
}

/** The shared message a launch carried, for clearing every folder's saved copy
 * once the hub has accepted it. */
export function spawnMessageKey(
  fields: Pick<DraftFields, "prompt" | "skillNames" | "commandNames" | "mentions">,
  stagedIds: readonly string[],
): string {
  return JSON.stringify(messageParts(fields, stagedIds));
}

function messageKey(body: SavedSpawnBody): string {
  return spawnMessageKey(
    body.fields,
    body.attachments.map((item) => item.stagedId),
  );
}

function compositionKey(body: SavedSpawnBody): string {
  return JSON.stringify([
    ...messageParts(
      body.fields,
      body.attachments.map((item) => item.stagedId),
    ),
    body.pendingStart?.clientMutationId,
  ]);
}

interface DraftBody extends SavedSpawnBody {
  omittedForm: string | null;
}

function draftBody({ fields, attachments, saved }: DraftStores): DraftBody {
  const state = fields.getState();
  const kept: SavedSpawnBody["attachments"] = [];
  for (const {
    stagedId,
    marker,
    kind,
    name,
    mediaType,
    width,
    height,
    size,
    contentSha,
    ...item
  } of attachments.getState().items) {
    // A tile still being prepared has no bytes to come back to.
    if (stagedId === undefined || (item.pending ? !saved.loading.has(stagedId) : item.blob === undefined)) continue;
    const next = { stagedId, marker, kind, name, mediaType, width, height, size, contentSha };
    if (checkAttachmentCaps([...kept, next].map((each) => ({ kind: each.kind, size: each.size ?? 0 }))) === undefined)
      kept.push(next);
  }
  return {
    cwd: saved.cwd,
    fields: savedFields(state),
    attachments: kept,
    pendingStart: savedPendingStart(state),
    omittedForm: state.omittedForm,
  };
}

function savedPendingStart({ pendingStart, busy }: DraftFields): SavedPendingStart | null {
  return (
    pendingStart && {
      clientMutationId: pendingStart.clientMutationId,
      // A page that ends while the answer is outstanding leaves it unknown.
      uncertain: pendingStart.uncertain || busy,
      form: pendingStart.form,
      launch: pendingStart.launch,
    }
  );
}

/** An inactive draft's launch outcome updates the stored form's own message,
 * never the shared composition another folder is editing. */
function inactiveDraftBody(draft: DraftStores): DraftBody | null {
  const stored = draft.saved.id === null ? null : readSavedDraft(draft.saved.id);
  const state = draft.fields.getState();
  if (!stored) return null;
  const fields: SavedSpawnFields = {
    ...savedFields(state),
    prompt: stored.fields.prompt,
    pendingShares: stored.fields.pendingShares,
    skillNames: stored.fields.skillNames,
    commandNames: stored.fields.commandNames,
  };
  if (stored.fields.mentions === undefined) delete fields.mentions;
  else fields.mentions = stored.fields.mentions;
  if (stored.fields.stagedImageRanges === undefined) delete fields.stagedImageRanges;
  else fields.stagedImageRanges = stored.fields.stagedImageRanges;
  return {
    cwd: stored.cwd,
    fields,
    attachments: stored.attachments,
    pendingStart: savedPendingStart(state),
    omittedForm: state.omittedForm,
  };
}

/** Whether the form still names the machine and the folder of a start that has no
 * answer yet. That machine may have carried it out, so only the person moves
 * such a form. */
export function namesUnansweredStart({ pendingStart, busy, source }: DraftFields, cwd: string): boolean {
  if (pendingStart === null || !(pendingStart.uncertain || busy)) return false;
  return pendingStart.launch.source === source && pendingStart.launch.cwd === cwd;
}

/** A form with nothing to lose. An empty form is a valid start, so one whose
 * Start has no answer yet still has its key to lose, also while the settings
 * its record left out have not all been entered again. */
function isBlankBody(body: DraftBody): boolean {
  return (
    body.fields.prompt.trim() === "" &&
    body.attachments.length === 0 &&
    (body.pendingStart === null || (body.omittedForm === null && body.pendingStart.form !== bodyFormKey(body)))
  );
}

/** Writes the draft's record, or removes it when nothing is left to lose.
 * Storage that refuses leaves the draft in this page's memory, and the next
 * change tries again. */
function saveDraft(draft: DraftStores): void {
  const { saved } = draft;
  if (saved.held || saved.adopting) return;
  const active = spawnDraftsStore.getState().current?.fields === draft.fields;
  const body = active ? draftBody(draft) : inactiveDraftBody(draft);
  if (body === null) return;
  const encoded = JSON.stringify(body);
  if (encoded === saved.body) {
    saveNewBytes(draft, body);
    return;
  }
  const stored = saved.id === null ? null : readSavedDraft(saved.id);
  if (isBlankBody(body)) {
    // A record another tab has written since holds that tab's words.
    if (stored && (stored.revision === saved.revision || compositionKey(stored) === saved.composition))
      removeSavedDraft(stored);
    Object.assign(saved, { id: null, revision: null, composition: "", body: encoded, storedBytes: new Set() });
    return;
  }
  const composition = compositionKey(body);
  if (saved.id !== null && stored?.revision !== saved.revision) {
    const theirs = stored ? compositionKey(stored) : null;
    if (theirs !== saved.composition && theirs !== composition) {
      // Another tab started, emptied or rewrote this record. A copy the person
      // has not touched here is not brought back; one they have keeps a record
      // of its own beside the other.
      if (composition === saved.composition) return;
      Object.assign(saved, { id: null, storedBytes: new Set() });
    }
  }
  const { current, lastPrefillURL } = spawnDraftsStore.getState();
  const isCurrent = current?.fields === draft.fields;
  if (isCurrent && lastPrefillURL !== null) saved.url = lastPrefillURL;
  const id = saved.id ?? createSecureUUID();
  const revision = createSecureUUID();
  const omittedForm = body.omittedForm !== null || holdsUnkeptSettings(body.fields) ? bodyFormKey(body) : undefined;
  if (!writeSavedDraft({ version: 1, id, revision, editedAt: Date.now(), url: saved.url, ...body, omittedForm }))
    return;
  const droppedBytes = [...saved.storedBytes].filter(
    (held) => !body.attachments.some((item) => item.stagedId === held),
  );
  Object.assign(saved, { id, revision, composition, body: encoded });
  if (isCurrent) {
    sharedCopyIds.add(id);
    rememberOpenDraft(id);
  }
  saveNewBytes(draft, body);
  if (droppedBytes.length > 0) {
    for (const stagedId of droppedBytes) saved.storedBytes.delete(stagedId);
    void sweepAttachmentBytes();
  }
}

function saveNewBytes({ attachments, saved }: DraftStores, body: SavedSpawnBody): void {
  const { storedBytes } = saved;
  for (const { stagedId } of body.attachments) {
    const blob = attachments.getState().items.find((item) => item.stagedId === stagedId)?.blob;
    if (saved.id === null || blob === undefined || storedBytes.has(stagedId)) continue;
    storedBytes.add(stagedId);
    saveAttachmentBytes(stagedId, blob).catch(() => storedBytes.delete(stagedId));
  }
}

/** A draft holding a saved form. Its attachments show as tiles at once and are
 * ready when their bytes have been read. */
function restoreDraft(record: SavedSpawnDraft): SpawnDraft {
  const freshComposition = spawnDraftsStore.getState().current === null;
  const { id, revision, url, cwd, fields, attachments, pendingStart } = record;
  const draft = createDraft(cwd);
  draft.saved.adopting = true;
  const restored = savedFields({ ...draft.fields.getState(), ...fields });
  const restoredPendingStart = pendingStart && {
    ...pendingStart,
    uncertain: pendingStart.uncertain !== false,
    fingerprint: null,
  };
  if (freshComposition) {
    const stagedImageRanges = validMarkerRanges(fields.prompt, fields.stagedImageRanges);
    const named = new Set(attachments.map((item) => attachmentMarkerKey(item.kind, item.marker)));
    draft.fields.setState({
      ...restored,
      stagedImageRanges,
      pendingStart: restoredPendingStart,
      missingAttachments: stagedImageRanges
        .map((range) => attachmentMarkerKey(range.kind, range.marker))
        .filter((key) => !named.has(key)),
      omittedForm: record.omittedForm ?? null,
    });
    for (const item of attachments) draft.saved.loading.add(item.stagedId);
    draft.attachments.getState().nextMarkerRef.current = Math.max(
      0,
      ...attachments.map((item) => item.marker),
      ...stagedImageRanges.map((range) => range.marker),
    );
    draft.attachments.setState({ items: attachments.map((item) => ({ ...item, pending: true })) });
    if (attachments.length > 0) void loadAttachments(draft);
  } else {
    // The composition belongs to the page, not to this folder: only the
    // folder's launch settings and pending start come back with it. Its record
    // stays bound to what storage holds, not to this page's shared composition.
    const {
      prompt: _prompt,
      pendingShares: _pendingShares,
      skillNames: _skillNames,
      commandNames: _commandNames,
      mentions: _mentions,
      stagedImageRanges: _stagedImageRanges,
      ...launchFields
    } = restored;
    draft.fields.setState({
      ...launchFields,
      pendingStart: restoredPendingStart,
      omittedForm: record.omittedForm ?? null,
    });
    rememberOpenDraft(id);
  }
  if (freshComposition) {
    Object.assign(draft.saved, { id, revision, url });
    sharedCopyIds.add(id);
  }
  finishAdopting(draft);
  return draft;
}

/** Takes the draft as it stands for what storage holds, so that only a later
 * change is written. */
function finishAdopting(draft: DraftStores): void {
  const body = draftBody(draft);
  Object.assign(draft.saved, { adopting: false, composition: compositionKey(body), body: JSON.stringify(body) });
}

const RETRY_CAP_MS = 30_000;

/** Reads a restored draft's bytes, again and again while storage cannot answer:
 * dropping a tile for that would lose an attachment that is still there. */
async function loadAttachments(draft: DraftStores, retryMs = 1000): Promise<void> {
  const { loading, storedBytes } = draft.saved;
  let bytes: Map<string, Blob>;
  try {
    bytes = await readAttachmentBytes([...loading]);
  } catch {
    setTimeout(() => void loadAttachments(draft, Math.min(retryMs * 2, RETRY_CAP_MS)), retryMs);
    return;
  }
  const missing: string[] = [];
  const items = draft.attachments.getState().items.flatMap((item) => {
    if (item.stagedId === undefined || !loading.has(item.stagedId)) return [item];
    const blob = bytes.get(item.stagedId);
    if (blob !== undefined) return [{ ...item, blob, pending: false }];
    missing.push(attachmentMarkerKey(item.kind, item.marker));
    return [];
  });
  for (const stagedId of bytes.keys()) storedBytes.add(stagedId);
  loading.clear();
  // Bytes that are not there are no edit of the person's. One made since the
  // form opened is already in the record.
  draft.saved.adopting = missing.length > 0;
  if (missing.length > 0)
    draft.fields.setState((fields) => ({ missingAttachments: [...fields.missingAttachments, ...missing] }));
  draft.attachments.setState({ items });
  if (missing.length > 0) finishAdopting(draft);
}

/** The saved form this tab showed last, or else the one edited last, of `cwd`
 * when one is named. */
function savedDraftToOpen(cwd?: string): SavedSpawnDraft | undefined {
  const candidates = savedDrafts().filter((draft) => cwd === undefined || draft.cwd === cwd);
  const open = openDraftId();
  return candidates.find((draft) => draft.id === open) ?? candidates[0];
}

/** Whether a saved form holds this iPhone share, open on this page or not. */
export function savedFormHoldsShare(shareId: string): boolean {
  return savedDrafts().some((draft) => draft.fields.pendingShares.some((share) => share.id === shareId));
}

/** Keeps what the form changes by itself out of storage until the person changes
 * the form or starts it: an offline host sends the form back to this hub, and
 * the saved form still names the host the person chose. */
export function holdDraftSaving(draft: SpawnDraft): void {
  draft.saved.held = true;
}

export function resumeDraftSaving(draft: SpawnDraft): void {
  draft.saved.held = false;
  saveDraft(draft);
}

function unbindSavedForm(saved: SavedState): void {
  Object.assign(saved, {
    id: null,
    revision: null,
    composition: "",
    body: "",
    url: null,
    storedBytes: new Set(),
  });
}

function forgetSavedForm(record: SavedSpawnDraft): void {
  sharedCopyIds.delete(record.id);
  removeSavedDraft(record);
  for (const draft of spawnDraftsStore.getState().drafts.values()) {
    if (draft.saved.id !== record.id) continue;
    unbindSavedForm(draft.saved);
  }
}

/** Removes every record that still holds exactly the form the hub has now
 * answered for: another tab, or a link that replaced the text, may have kept
 * one under its own id. */
function forgetStartedForm(clientMutationId: string): void {
  for (const record of savedDrafts()) {
    if (record.pendingStart?.clientMutationId !== clientMutationId) continue;
    if (record.pendingStart.form === (record.omittedForm ?? bodyFormKey(record))) forgetSavedForm(record);
  }
}

/** Removes other folders' copies of the sent shared message. A record with a
 * different message is independent work, and one whose Start still has no
 * answer keeps that key until its own outcome settles it. */
function forgetSavedCopiesOfMessage(submittedMessage: string): void {
  for (const record of savedDrafts()) {
    if (!sharedCopyIds.has(record.id)) continue;
    if (record.pendingStart !== null) continue;
    if (messageKey(record) !== submittedMessage) continue;
    forgetSavedForm(record);
  }
}

function siblingAwaitsCurrentForm(draft: SpawnDraft): boolean {
  for (const other of spawnDraftsStore.getState().drafts.values()) {
    if (other === draft) continue;
    const fields = other.fields.getState();
    if (fields.pendingStart === null) continue;
    const body = draftBody(other);
    if (fields.pendingStart.form !== (fields.omittedForm ?? bodyFormKey(body))) continue;
    return true;
  }
  return false;
}

/** Settles a start that made its session: `clear` takes what was sent out of the
 * draft unless another folder still awaits that shared message, whose outcome
 * owns clearing it. Storage gets only the outcome, because another tab takes a
 * record with part of the sent message left in it for a different one and
 * saves the sent message again. */
export function settleStartedForm(
  draft: SpawnDraft,
  clientMutationId: string | undefined,
  submittedMessage: string,
  clear: (preserveSharedComposition: boolean) => void,
): void {
  const preserveSharedComposition = siblingAwaitsCurrentForm(draft);
  if (clientMutationId) forgetStartedForm(clientMutationId);
  forgetSavedCopiesOfMessage(submittedMessage);
  draft.saved.adopting = true;
  try {
    clear(preserveSharedComposition);
  } finally {
    draft.saved.adopting = false;
  }
  if (!preserveSharedComposition) saveDraft(draft);
  else holdDraftSaving(draft);
}

function holdsSameMessage(left: SavedSpawnBody, right: SavedSpawnBody): boolean {
  return compositionKey({ ...left, pendingStart: null }) === compositionKey({ ...right, pendingStart: null });
}

/** Saves the message this tab shows again, under an id of its own, when another
 * tab has put a different one in its record. The tab whose write is in storage
 * keeps the record, so of two that both wrote only the other one moves. */
function keepReplacedMessage(draft: SpawnDraft, replaced: SavedSpawnDraft, record: SavedSpawnDraft): void {
  const { saved } = draft;
  const body = draftBody(draft);
  if (holdsSameMessage(record, body) || !holdsSameMessage(replaced, body)) return;
  if (readSavedDraft(record.id)?.revision === saved.revision) return;
  const own = { id: createSecureUUID(), revision: createSecureUUID() };
  if (!writeSavedDraft({ ...replaced, ...own })) return;
  Object.assign(saved, own, { storedBytes: new Set() });
  if (spawnDraftsStore.getState().current?.fields === draft.fields) rememberOpenDraft(own.id);
  saveNewBytes(draft, body);
}

// What another tab writes over a record this tab shows. A tab that shows the
// same untouched form takes the key another tab started it under, so Start here
// finds that session and makes no second one.
function followOtherTab(event: StorageEvent): void {
  if (!event.key?.startsWith(SPAWN_DRAFT_PREFIX)) return;
  const record = parseSavedDraft(event.newValue);
  if (!record) return;
  const replaced = parseSavedDraft(event.oldValue);
  for (const draft of spawnDraftsStore.getState().drafts.values()) {
    if (draft.saved.id !== record.id) continue;
    if (replaced) keepReplacedMessage(draft, replaced, record);
    if (!record.pendingStart || draft.saved.id !== record.id || draft.busyRef.current) continue;
    const body = draftBody(draft);
    if (compositionKey(body) !== draft.saved.composition) continue;
    // A copy still waiting for left-out settings is known by the digest it was
    // saved with. Start compares the whole form again before it uses the key.
    if (![body.omittedForm, bodyFormKey(body)].includes(record.pendingStart.form)) continue;
    draft.saved.adopting = true;
    draft.fields.setState({ pendingStart: { ...record.pendingStart, uncertain: true, fingerprint: null } });
    draft.saved.revision = record.revision;
    finishAdopting(draft);
  }
}

export function selectSpawnDirectory(cwd: string): SpawnDraft {
  const state = spawnDraftsStore.getState();
  let draft = state.drafts.get(cwd);
  const drafts = new Map(state.drafts);
  const record = draft ? undefined : savedDraftToOpen(cwd);
  // Composing before choosing the first folder is supported: selecting it
  // assigns the unscoped draft rather than throwing away that initial work.
  if (!draft && cwd !== "" && state.current?.cwd === "" && !(record && isBlankBody(draftBody(state.current)))) {
    draft = { ...state.current, cwd };
    drafts.delete("");
  }
  draft ??= record ? restoreDraft(record) : createDraft(cwd);
  if (draft !== state.current && draft.saved.id !== null) {
    const stored = readSavedDraft(draft.saved.id);
    if (stored && messageKey(stored) !== messageKey(draftBody(draft))) {
      sharedCopyIds.delete(draft.saved.id);
      unbindSavedForm(draft.saved);
    }
  }
  drafts.set(cwd, draft);
  spawnDraftsStore.setState({ drafts, current: draft });
  draft.saved.cwd = cwd;
  saveDraft(draft);
  if (draft.saved.id !== null) rememberOpenDraft(draft.saved.id);
  return draft;
}

/** Points a draft at the host its directory was picked on, reporting whether
 * the host changed. What the previous host vouched for (its plugin names, a
 * pending create confirmation) does not describe the new one and is dropped. A
 * draft whose launch is in flight keeps the host that launch is using. */
export function retargetSpawnDraft(draft: SpawnDraft, source: string): boolean {
  if (draft.busyRef.current || draft.fields.getState().source === source) return false;
  draft.fields.setState({
    source,
    pluginSelection: { mode: "default" },
    knownSelectionIssues: [],
    createDialogPath: null,
    createDialogHost: null,
  });
  return true;
}

/** Writes editor text and keeps the draft's selection identities in sync. */
export function updateSpawnPrompt(
  draft: SpawnDraft,
  value: string | SkillEditorValue,
  replacedRange?: { start: number; end: number },
  splice?: TextSplice,
  stagedAdded: readonly ImageMarkerRange[] = [],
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
          stagedAdded,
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
 * caption. A share that brought files always does, even when every one of them
 * has left the draft: a caption cannot stand for a file the App Group copy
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
  const displaced = drafts.get(cwd);
  if (displaced && displaced.fields !== reseeded.fields) {
    draftDisposals.get(displaced.fields)?.();
    draftDisposals.delete(displaced.fields);
  }
  drafts.set(cwd, reseeded);
  spawnDraftsStore.setState({ drafts, current: reseeded });
  reseeded.saved.cwd = cwd;
  saveDraft(reseeded);
}

/** Whether the page was loaded at the address it shows, rather than having
 * navigated there since. */
function pageLoadedHere(): boolean {
  const [entry] = performance.getEntriesByType?.("navigation") ?? [];
  return entry === undefined || entry.name === window.location.href;
}

export function applySpawnURL(onNavigation = false): void {
  const state = spawnDraftsStore.getState();
  const isNew = window.location.pathname === "/new";
  // A reload goes on with the form this tab had open: its address has given
  // that form its prefill already.
  const saved = state.current ? undefined : savedDraftToOpen();
  if (saved && isNew && saved.id === openDraftId() && saved.url === window.location.href && pageLoadedHere()) {
    spawnDraftsStore.setState({ lastPrefillURL: window.location.href });
    selectSpawnDirectory(saved.cwd);
    return;
  }
  const applyPrefill = isNew && (onNavigation || state.lastPrefillURL !== window.location.href);
  const prefill = applyPrefill ? readUrlPrefill(window.location.search) : {};
  // A bare /new restores the last in-app selection even if no launch has ever
  // saved the global working-directory default.
  const urlDir = prefill.dir?.trim();
  const cwd = urlDir || (state.current?.cwd ?? saved?.cwd ?? resolveInitialDefaults({}).workingDir ?? "");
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
        // The iPhone offers the shares again, so their captions go too.
        updateSpawnPrompt(draft, exciseShareCaptions(current.prompt, captionedShares(current.pendingShares)).prompt);
      }
      // A link's text replaces the words on screen. Their record stays, for the
      // next page that opens this directory's form.
      const { prompt } = draft.fields.getState();
      if (prompt.trim() !== "" && prefill.prompt !== prompt)
        Object.assign(draft.saved, { ...unsaved(draft.cwd), loading: draft.saved.loading });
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
  window.addEventListener("storage", followOtherTab);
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
  sharedCopyIds.clear();
  spawnDraftsStore.setState({
    drafts: new Map(),
    current: null,
    detachedShares: null,
    lastPrefillURL: null,
    prefillRevision: 0,
  });
}
