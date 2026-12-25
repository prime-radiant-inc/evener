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
  markerText,
  mergeDraftText,
  sharedPrefixLength,
  sharedSuffixLength,
  validMarkerRanges,
} from "@evener/appwire-client";
import { type Dispatch, type SetStateAction, useCallback } from "react";
import { useStore } from "zustand";
import { createStore } from "zustand/vanilla";
import { computeTextDigest, type WebInputAttachment } from "../../stores/attachmentHydration";
import { createSecureUUID } from "../../stores/secureUUID";
import {
  createAttachmentStore,
  type PendingAttachment,
  removeAttachmentsByStagedId,
} from "../session/composer/attachments/useAttachments";
import { patchSelectionText, type SkillEditorValue, stagedImageRangesAddedBy } from "../session/composer/skillDocument";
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

interface DraftFields {
  prompt: string;
  /** Every unstarted iPhone share this draft holds. A draft can hold several at
   * once: each share owns its own App Group copy until its own `sharePlaced`
   * lands, so a second share must not take over the first one's receipt. */
  pendingShares: readonly PendingShare[];
  skillNames: string[];
  commandNames: string[];
  mentions?: ComposerMention[];
  /** The "[image N]"/"[file N]" occurrences this draft staged, by exact UTF-16
   * position - the editing-layer record of which spellings the staged tiles
   * back, so the composer renders them as attachment pills while a literal
   * the person typed beside one stays prose. Typed changes arrive already
   * serialized from the editor; the attachment pipeline's writes reconcile
   * the record across their exact splices. */
  stagedImageRanges?: ImageMarkerRange[];
  promptRevision: number;
  selectionRestoreRevision: number;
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
  /** Keys (attachmentMarkerKey) of the attachments the saved form named and
   * storage no longer held. A reference to one of them holds Start. */
  missingAttachments: readonly string[];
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
   * marker number: an emptied store restarts numbering at 1, and a carry
   * renumbers tiles against the destination. So a tile that leaves the store by
   * any path simply stops riding the launch - no removal path has to prune this
   * list, and a later tile can never stand in for a removed one. */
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

function createDraft(cwd: string) {
  const draft = blankDraft(cwd);
  draft.fields.subscribe((fields, previous) => {
    if (
      fields.promptRevision !== previous.promptRevision ||
      fields.modelChoiceRevision !== previous.modelChoiceRevision ||
      fields.pendingStart !== previous.pendingStart
    )
      draft.saved.held = false;
    saveDraft(draft);
  });
  draft.attachments.subscribe(() => saveDraft(draft));
  return draft;
}

function blankDraft(cwd: string) {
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
      missingAttachments: [],
      omittedForm: null,
    })),
    attachments: createAttachmentStore(),
    busyRef: { current: false },
    saved: unsaved(cwd),
  };
}

export type SpawnDraft = ReturnType<typeof blankDraft>;
type DraftStores = Pick<SpawnDraft, "fields" | "attachments" | "saved">;

export const spawnDraftsStore = createStore(() => ({
  drafts: new Map<string, SpawnDraft>(),
  current: null as SpawnDraft | null,
  detachedShares: null as { ids: readonly string[]; cwd: string; url: string } | null,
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
  const mentions = form.mentions?.filter((mention) => mention.kind !== "file") ?? [];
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
    ]),
  );
}

function bodyFormKey(body: SavedSpawnBody): string {
  return startFormKey(body.cwd, body.fields, body.attachments);
}

/** What the person would lose with a record: the words, the attachments and the
 * identity of an unanswered Start. */
function compositionKey(body: SavedSpawnBody): string {
  return JSON.stringify([
    body.fields.prompt,
    body.fields.skillNames,
    body.fields.commandNames,
    body.attachments.map((item) => item.stagedId),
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
  const { pendingStart, busy } = state;
  return {
    cwd: saved.cwd,
    fields: savedFields(state),
    attachments: kept,
    pendingStart: pendingStart && {
      clientMutationId: pendingStart.clientMutationId,
      // A page that ends while the answer is outstanding leaves it unknown.
      uncertain: pendingStart.uncertain || busy,
      form: pendingStart.form,
      launch: pendingStart.launch,
    },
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
  const body = draftBody(draft);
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
  if (isCurrent) rememberOpenDraft(id);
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
  const { id, revision, url, cwd, fields, attachments, pendingStart } = record;
  const draft = createDraft(cwd);
  draft.saved.adopting = true;
  const stagedImageRanges = validMarkerRanges(fields.prompt, fields.stagedImageRanges);
  const named = new Set(attachments.map((item) => attachmentMarkerKey(item.kind, item.marker)));
  draft.fields.setState({
    ...savedFields({ ...draft.fields.getState(), ...fields }),
    stagedImageRanges,
    pendingStart: pendingStart && {
      ...pendingStart,
      uncertain: pendingStart.uncertain !== false,
      fingerprint: null,
    },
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
  Object.assign(draft.saved, { id, revision, url });
  finishAdopting(draft);
  if (attachments.length > 0) void loadAttachments(draft);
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

/** Removes every record that still holds exactly the form the hub has now
 * answered for: another tab, or a link that replaced the text, may have kept
 * one under its own id. */
function forgetStartedForm(clientMutationId: string): void {
  for (const record of savedDrafts()) {
    if (record.pendingStart?.clientMutationId !== clientMutationId) continue;
    if (record.pendingStart.form === (record.omittedForm ?? bodyFormKey(record))) removeSavedDraft(record);
  }
}

/** Settles a start that made its session: `clear` takes what was sent out of the
 * draft. Storage gets only the outcome, because another tab takes a record with
 * part of the sent message left in it for a different one and saves the sent
 * message again. */
export function settleStartedForm(draft: SpawnDraft, clientMutationId: string | undefined, clear: () => void): void {
  if (clientMutationId) forgetStartedForm(clientMutationId);
  draft.saved.adopting = true;
  try {
    clear();
  } finally {
    draft.saved.adopting = false;
  }
  saveDraft(draft);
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
  if (state.current?.cwd !== cwd && state.detachedShares) spawnDraftsStore.setState({ detachedShares: null });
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
  const pendingShares = trackShareCaptions(fields, prompt, replacedRange, draft.cwd);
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

/** The prompt after appending `addition` through mergeDraftText, and where the
 * block begins there. The prompt's trailing whitespace becomes the separator,
 * so every caption that covered it keeps only the text that stays in place. */
export function prepareShareAppend(draft: SpawnDraft, addition: string): { prompt: string; start: number } {
  const fields = draft.fields.getState();
  const kept = fields.prompt.replace(/\s+$/, "").length;
  if (kept < fields.prompt.length) draft.fields.setState({ pendingShares: shortenCaptions(fields, kept, draft.cwd) });
  const prompt = mergeDraftText(fields.prompt, addition);
  return { prompt, start: prompt.length - addition.length };
}

/** Keeps each caption only up to `kept`, the point an appended separator
 * replaced the prompt's trailing whitespace at. */
function shortenCaptions(fields: DraftFields, kept: number, cwd: string): PendingShare[] {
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
  if (detached.length > 0) recordDetachedShares(detached, cwd);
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

/** One carried share's contribution to the destination prompt. */
interface CarriedShareBlock {
  share: PendingShare;
  text: string | null;
  addition: string;
}

/** Appends a block to the destination prompt one at a time, the way a received
 * share arrives, and re-anchors each carried share at where it landed. */
function appendCarriedShares(to: SpawnDraft, blocks: readonly CarriedShareBlock[]): void {
  for (const entry of blocks) {
    const blockStart = entry.addition === "" ? null : appendShareBlock(to, entry.addition);
    to.fields.setState({
      pendingShares: [
        ...to.fields.getState().pendingShares,
        {
          id: entry.share.id,
          text: entry.text,
          start: entry.text === null ? null : blockStart,
          stagedIds: entry.share.stagedIds,
          filesBrought: entry.share.filesBrought,
        },
      ],
    });
  }
  to.fields.setState({ selectionRestoreRevision: to.fields.getState().selectionRestoreRevision + 1 });
}

/** Appends `addition` to a draft prompt and returns where it begins. */
function appendShareBlock(to: SpawnDraft, addition: string): number {
  const { prompt, start } = prepareShareAppend(to, addition);
  updateSpawnPrompt(to, prompt);
  return start;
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
    blocks.push({ share, text, addition: text });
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
  const sharedIds = new Set(moving.flatMap((share) => share.stagedIds));
  const fromItems = from.attachments.getState().items;
  const sharedItems = fromItems.filter(
    (item): item is PendingAttachment & { stagedId: string } =>
      item.stagedId !== undefined && sharedIds.has(item.stagedId),
  );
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
  // A caption-only share waits for nothing, so a blocked file share never
  // strands one on the draft the person left.
  const captionOnly = moving.filter((share) => !shareRidesFiles(share));
  if (sharedItems.some((item) => item.pending) || toItems.some((item) => item.pending)) {
    carryTextShares(from, to, source, captionOnly);
    return "pending";
  }
  const combined = [...toItems, ...sharedItems].map((item) => ({
    kind: item.kind ?? "image",
    size: item.size ?? item.blob?.size ?? 0,
  }));
  if (checkAttachmentCaps(combined) !== undefined) {
    carryTextShares(from, to, source, captionOnly);
    return "destination-full";
  }
  // The shares' numbers are renumbered against the destination's own, so a
  // moved tile can never overwrite (or be paired with) an attachment already
  // staged there.
  const renumbered = new Map<string, { marker: number; kind: (typeof sharedItems)[number]["kind"] }>();
  let nextMarker = Math.max(
    to.attachments.getState().nextMarkerRef.current,
    toItems.reduce((highest, item) => Math.max(highest, item.marker), 0),
  );
  const movedItems = sharedItems.map((item) => {
    nextMarker += 1;
    renumbered.set(item.stagedId, { marker: nextMarker, kind: item.kind });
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
  const remaining = fromItems.filter((item) => item.stagedId === undefined || !sharedIds.has(item.stagedId));
  from.attachments.setState({ items: remaining });
  if (remaining.length === 0) from.attachments.getState().nextMarkerRef.current = 0;

  const blocks = moving.map((share) => {
    const moved = share.stagedIds.flatMap((stagedId) => renumbered.get(stagedId) ?? []);
    const text = captions.get(share.id) ?? null;
    const addition = [text, ...moved.map((target) => markerText(target.marker, target.kind))]
      .filter((part): part is string => part !== null && part !== "")
      .join("\n\n");
    // The whole receipt travels with the share: a tile that left the store
    // before the move still names a file this share brought, so the launch
    // cannot place the share on the tiles that happen to survive the carry.
    return { share, text, addition };
  });
  appendCarriedShares(to, blocks);
  to.attachments.setState({ items: [...toItems, ...movedItems] });
  to.attachments.getState().nextMarkerRef.current = nextMarker;
  return "moved";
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
        recordDetachedShares(
          current.pendingShares.map((share) => share.id),
          draft.cwd,
        );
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
  spawnDraftsStore.setState({
    drafts: new Map(),
    current: null,
    detachedShares: null,
    lastPrefillURL: null,
    prefillRevision: 0,
  });
}
