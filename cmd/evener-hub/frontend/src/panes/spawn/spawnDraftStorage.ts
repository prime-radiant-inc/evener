// What the New session form keeps in the browser. One localStorage record holds
// one form: its text, choices, attachment descriptions and the identity of a
// Start that has no answer yet. Attachment bytes cannot live there, so they sit
// in IndexedDB under the staging id the record names. Environment values and
// inline MCP server definitions can hold credentials and are never written; the
// record says that they were left out. Every access is guarded:
// storage that refuses costs only persistence, never the form.
import type {
  AdvancedValues,
  ComposerMention,
  ImageMarkerRange,
  LaunchConfigLayer,
  PluginSelectionState,
} from "@evener/appwire-client";
import { IDBConnection, requestResult, transactionCompletion } from "../../stores/idbConnection";
import { parseStorageJSON, readStorageRaw, removeStorageRaw, writeStorageJSON } from "../../stores/localStoragePort";
import type { PendingAttachment } from "../session/composer/attachments/useAttachments";
import type { SessionInstanceSelection } from "./instanceAvailability";
import type { PendingShare } from "./spawnDrafts";
import type { SpawnLaunch } from "./startThread";

export const SPAWN_DRAFT_PREFIX = "evener.spawn.draft.v1.";
// Which record this tab's form shows. sessionStorage survives a reload and is
// not shared between tabs.
const OPEN_DRAFT_KEY = "evener.spawn.draft.open.v1";

export interface SavedPendingStart {
  clientMutationId: string;
  /** Whether a press under this key ended, or was cut off, without saying
   * whether it made the session. */
  uncertain: boolean;
  /** Digest of the form the press launched (startFormKey). */
  form: string;
  /** What the press sent beside the composition. The hub refuses a key that
   * comes back with another request, and part of the request comes from hub
   * defaults that may not have loaded again yet. A record's copy lacks the
   * settings storage never holds; completeLaunch puts the form's back. */
  launch: SpawnLaunch;
}

export type SavedAttachment = Pick<
  PendingAttachment,
  "marker" | "kind" | "name" | "mediaType" | "width" | "height" | "size" | "contentSha"
> & { stagedId: string };

/** The person's own fields of the form. */
export interface SavedSpawnFields {
  prompt: string;
  skillNames: string[];
  commandNames: string[];
  mentions?: ComposerMention[];
  stagedImageRanges?: ImageMarkerRange[];
  pendingShares: readonly PendingShare[];
  harness: string;
  harnessChosen: boolean;
  harnessOptionChoices: { source: string; harness: string; values: Record<string, string> } | null;
  model: string;
  modelChoiceRevision: number;
  sessionInstances: SessionInstanceSelection | null;
  reasoningEffort: string;
  accessMode: string;
  source: string;
  manager: boolean;
  advancedOverrides: LaunchConfigLayer;
  advancedValues: AdvancedValues;
  pluginSelection: PluginSelectionState;
}

/** A record without the identity its write gives it. */
export interface SavedSpawnBody {
  cwd: string;
  fields: SavedSpawnFields;
  attachments: SavedAttachment[];
  pendingStart: SavedPendingStart | null;
}

export interface SavedSpawnDraft extends SavedSpawnBody {
  version: 1;
  id: string;
  /** Names this exact write, so a tab can tell its own record from one another
   * tab has written since. */
  revision: string;
  editedAt: number;
  /** The /new address whose prefill this form already took. */
  url: string | null;
  /** Present when the form held settings this record leaves out, or still waits
   * for them after a reload: the digest of the form as it stood (startFormKey),
   * which the fields here no longer give. */
  omittedForm?: string;
}

/** The launch settings storage never holds, by wire field: environment values
 * and inline MCP server definitions. */
const UNKEPT_SETTINGS = ["env", "mcps"] as const;

function withoutUnkept<T extends object>(settings: T): T {
  return Object.fromEntries(
    Object.entries(settings).filter(([field]) => !UNKEPT_SETTINGS.some((unkept) => unkept === field)),
  ) as T;
}

/** Whether the form holds a setting its record has to leave out. */
export function holdsUnkeptSettings(fields: Pick<SavedSpawnFields, "advancedOverrides" | "advancedValues">): boolean {
  return UNKEPT_SETTINGS.some((field) =>
    [fields.advancedOverrides[field], fields.advancedValues[field]?.value].some(
      (value) => Object.keys(value ?? {}).length > 0,
    ),
  );
}

/** A saved launch with the settings its record left out, taken from the form
 * whose digest matches it. A launch without overrides sent none of them. */
export function completeLaunch(launch: SpawnLaunch, overrides: LaunchConfigLayer): SpawnLaunch {
  if (launch.launchOverrides === undefined) return launch;
  const launchOverrides = { ...launch.launchOverrides };
  if (overrides.env !== undefined) launchOverrides.env = overrides.env;
  if (overrides.mcps !== undefined) launchOverrides.mcps = overrides.mcps;
  return { ...launch, launchOverrides };
}

/** The record as storage may hold it. */
function storable(draft: SavedSpawnDraft): SavedSpawnDraft {
  const { fields, pendingStart } = draft;
  return {
    ...draft,
    fields: {
      ...fields,
      advancedOverrides: withoutUnkept(fields.advancedOverrides),
      advancedValues: withoutUnkept(fields.advancedValues),
    },
    pendingStart: pendingStart && {
      ...pendingStart,
      launch: {
        ...pendingStart.launch,
        // An emptied layer stays: it says that the launch carried overrides.
        launchOverrides: pendingStart.launch.launchOverrides && withoutUnkept(pendingStart.launch.launchOverrides),
      },
    },
  };
}

/** Whether a record in storage still holds a setting storage never should: an
 * earlier version of this page wrote them. */
export function needsWithholding(draft: SavedSpawnDraft): boolean {
  return JSON.stringify(storable(draft)) !== JSON.stringify(draft);
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isSavedSpawnDraft(value: unknown): value is SavedSpawnDraft {
  if (!isObject(value) || value.version !== 1 || !isObject(value.fields)) return false;
  const { fields, pendingStart } = value;
  return (
    [value.id, value.revision, value.cwd].every((text) => typeof text === "string") &&
    typeof value.editedAt === "number" &&
    (value.omittedForm === undefined || typeof value.omittedForm === "string") &&
    Array.isArray(value.attachments) &&
    value.attachments.every(
      (item) => isObject(item) && typeof item.stagedId === "string" && Number.isSafeInteger(item.marker),
    ) &&
    (pendingStart === null ||
      (isObject(pendingStart) &&
        typeof pendingStart.clientMutationId === "string" &&
        typeof pendingStart.form === "string" &&
        isObject(pendingStart.launch))) &&
    [fields.prompt, fields.harness, fields.model, fields.reasoningEffort, fields.accessMode, fields.source].every(
      (text) => typeof text === "string",
    ) &&
    [fields.skillNames, fields.commandNames, fields.pendingShares].every(Array.isArray) &&
    [fields.advancedOverrides, fields.advancedValues, fields.pluginSelection].every(isObject)
  );
}

export function parseSavedDraft(raw: string | null): SavedSpawnDraft | null {
  const value = parseStorageJSON(raw);
  return isSavedSpawnDraft(value) ? value : null;
}

export function readSavedDraft(id: string): SavedSpawnDraft | null {
  return parseSavedDraft(readStorageRaw(`${SPAWN_DRAFT_PREFIX}${id}`));
}

function listSavedDrafts(): { drafts: SavedSpawnDraft[]; complete: boolean } {
  const drafts: SavedSpawnDraft[] = [];
  let complete = true;
  try {
    for (let index = 0; index < localStorage.length; index += 1) {
      const key = localStorage.key(index);
      if (!key?.startsWith(SPAWN_DRAFT_PREFIX)) continue;
      const draft = parseSavedDraft(localStorage.getItem(key));
      if (draft) drafts.push(draft);
      else complete = false;
    }
  } catch {
    complete = false;
  }
  return { drafts, complete };
}

/** Every saved form, the one edited last first. */
export function savedDrafts(): SavedSpawnDraft[] {
  return listSavedDrafts().drafts.sort((left, right) => right.editedAt - left.editedAt);
}

/** Writes the record without the settings storage never holds. Whether it is
 * now in storage. */
export function writeSavedDraft(draft: SavedSpawnDraft): boolean {
  return writeStorageJSON(`${SPAWN_DRAFT_PREFIX}${draft.id}`, storable(draft)) !== null;
}

export function removeSavedDraft(draft: SavedSpawnDraft): void {
  removeStorageRaw(`${SPAWN_DRAFT_PREFIX}${draft.id}`);
  if (draft.attachments.length > 0) void sweepAttachmentBytes();
}

export function openDraftId(): string | null {
  try {
    return sessionStorage.getItem(OPEN_DRAFT_KEY);
  } catch {
    return null;
  }
}

export function rememberOpenDraft(id: string): void {
  try {
    if (sessionStorage.getItem(OPEN_DRAFT_KEY) !== id) sessionStorage.setItem(OPEN_DRAFT_KEY, id);
  } catch {
    // The form then reopens on the record edited last.
  }
}

const BYTES_STORE = "bytes";
const STORAGE_WAIT_MS = 10_000;

let connection: { factory: IDBFactory; database: IDBConnection } | null = null;

function bytesDatabase(): IDBConnection | null {
  const factory = globalThis.indexedDB;
  if (!factory) return null;
  if (connection?.factory !== factory) {
    const failure = () => new Error("New session attachments are unavailable");
    connection = {
      factory,
      database: new IDBConnection({
        indexedDB: factory,
        databaseName: "evener-spawn-draft-attachments",
        databaseVersion: 1,
        waitMs: STORAGE_WAIT_MS,
        upgrade: (database) => database.createObjectStore(BYTES_STORE),
        errors: { open: failure, superseded: failure, timeout: failure },
        // A refused store shows as an attachment that did not come back.
        reportDiagnostic: () => {},
      }),
    };
  }
  return connection.database;
}

/** Rejects when storage refuses the bytes. */
export async function saveAttachmentBytes(stagedId: string, blob: Blob): Promise<void> {
  const database = await bytesDatabase()?.open();
  if (!database) throw new Error("IndexedDB is unavailable");
  const transaction = database.transaction(BYTES_STORE, "readwrite");
  const done = transactionCompletion(transaction, "abort");
  transaction.objectStore(BYTES_STORE).put(blob, stagedId);
  await done;
}

/** The bytes storage holds for each id; an id it does not hold is absent.
 * Rejects when storage cannot be read, which says nothing about the bytes. */
export async function readAttachmentBytes(stagedIds: readonly string[]): Promise<Map<string, Blob>> {
  const found = new Map<string, Blob>();
  const database = await bytesDatabase()?.open();
  if (!database) return found;
  const store = database.transaction(BYTES_STORE, "readonly").objectStore(BYTES_STORE);
  const blobs = await Promise.all(stagedIds.map((id) => requestResult<Blob | undefined>(store.get(id))));
  for (const [index, blob] of blobs.entries()) {
    const id = stagedIds[index];
    if (blob !== undefined && id !== undefined) found.set(id, blob);
  }
  return found;
}

/** Deletes the bytes no saved form names. A record is written before its bytes,
 * so bytes another tab is saving right now are already named. */
export async function sweepAttachmentBytes(): Promise<void> {
  try {
    const database = await bytesDatabase()?.open();
    if (!database) return;
    const transaction = database.transaction(BYTES_STORE, "readwrite");
    const done = transactionCompletion(transaction, "abort");
    const store = transaction.objectStore(BYTES_STORE);
    const ids = await requestResult(store.getAllKeys());
    const { drafts, complete } = listSavedDrafts();
    const named = new Set(drafts.flatMap((draft) => draft.attachments.map((item) => item.stagedId)));
    // A record this page cannot read may name any of them.
    if (complete) for (const id of ids) if (!named.has(String(id))) store.delete(id);
    await done;
  } catch {
    // The next sweep takes them.
  }
}
