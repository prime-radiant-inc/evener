import type { AuthTestResponse, InstanceEntry, ProviderDescriptor } from "@evener/appwire-client";
import { activeSourceLabel, CONNECTION_REPLACED_ERROR, isEndpointConflict, WireError } from "@evener/appwire-client";
import { credentialsStore, isStaleListingRefusal } from "../../../../stores/credentials";
import type { FormError } from "./formError";
import type { InstanceDraft } from "./instanceEdit";

// A connection is one card in every state: the same rows, the same footer.
// Nothing here is a wizard, and nothing navigates away to edit - the full
// editor is the card's own last disclosure.
export const ENDPOINT_MOVED_ERROR =
  "This connection changed to a different endpoint. Check its destination and enter the key again.";
export const ACCESS_CHANGED_ERROR = "Access changed during the check. Checking again.";
export const CHANGED_ERROR = "Connection or configuration changed. Review access and check again.";
export const REFRESH_FAILED_ERROR =
  "Access could not be refreshed. Your saved credential is retained; retry the check.";
export const RELOAD_FAILED_ERROR =
  "The saved connection could not be loaded. Reload it or open the full editor; do not create it again.";
export const SAVE_UNCONFIRMED_ERROR =
  "The change reached the host, but the provider list could not confirm it. Your draft is kept; reload the connection to confirm it before saving again.";
export const CONFIRM_RELOAD_FAILED_ERROR =
  "The connection could not be reloaded. Check the host connection and reload it again.";
export const NAME_REQUIRED_ERROR = "Enter a name for this connection.";
export const ENDPOINT_REQUIRED_ERROR = "Enter the endpoint's base URL.";

// isAccessChangedConflict recognizes the hub refusing a check result that a
// hub-observed credential write superseded while the probe ran
// (appwire.Conflict: code -32013 with data.evenerErrorInfo "conflict"). The
// discriminant, never the code: endpointConflict shares the code and keeps its
// own destination-review handling above. This refusal is not evidence about
// the endpoint, so it must not be presented as an endpoint failure.
export function isAccessChangedConflict(err: unknown): boolean {
  return err instanceof WireError && err.evenerErrorInfo === "conflict";
}

/** Why the flow stopped, as its alert's data-reason: the connection or its
 * configuration changed under it, the check or the save was refused for a
 * destination the hub cannot fingerprint, the endpoint moved, the connection
 * was replaced, a credential write superseded the check, the check failed, the
 * refresh failed, the connection needs configuration, the save or the sign-in
 * start failed, a save reached the host but no applied listing could confirm
 * it, a create was refused, or a created or reloaded connection could not be
 * loaded. */
export type ConnectionErrorReason =
  | "changed"
  | "check-fingerprint-unavailable"
  | "fingerprint-unavailable"
  | "endpoint-changed"
  | "connection-replaced"
  | "access-changed"
  | "check-failed"
  | "refresh-failed"
  | "needs-configuration"
  | "save-failed"
  | "save-unconfirmed"
  | "sign-in-failed"
  | "reload-failed"
  | "name-required"
  | "endpoint-required"
  | "create-failed";

export interface ProviderConnectionProps {
  onClose(): void;
  onConnected(name?: string): void;
  /** Hands the user to the settings pane's credentials section, where every
   * connection is listed. The card edits its own connection in place; this is
   * only the listing. The hosting dialog owns the handoff. */
  onOpenSettings(): void;
}

// Presentation only. Authentication capabilities always come from the catalogue.
// One table owns both the display name and the optional key-help copy; the
// popular set is exactly its keys, so a name and its status cannot drift apart.
export const PROVIDERS: Record<string, { label: string; keyUrl?: string; billing?: string }> = {
  anthropic: {
    label: "Anthropic",
    keyUrl: "https://console.anthropic.com/settings/keys",
    billing: "Claude subscriptions do not include API billing. API usage is billed separately.",
  },
  openai: {
    label: "OpenAI",
    keyUrl: "https://platform.openai.com/api-keys",
    billing: "ChatGPT subscriptions do not include API billing. API usage is billed separately.",
  },
  "openai-codex": {
    label: "OpenAI Codex",
    keyUrl: "https://developers.openai.com/codex",
    billing: "Codex access comes from your ChatGPT/Codex subscription. Sign in instead of pasting a key.",
  },
  "github-copilot": {
    label: "GitHub Copilot",
    billing:
      "Copilot access comes from your GitHub Copilot subscription. Sign in with GitHub instead of pasting a key.",
  },
  google: {
    label: "Gemini",
    keyUrl: "https://aistudio.google.com/apikey",
    billing: "Gemini API billing and limits are separate from your chat subscription.",
  },
  openrouter: {
    label: "OpenRouter",
    keyUrl: "https://openrouter.ai/settings/keys",
    billing: "API billing uses your OpenRouter credits.",
  },
  // The registry entry whose setup has no usable base URL: how an endpoint
  // outside the catalogue is added. Its display name is the path, not the
  // registry's internal "OpenAI-compatible endpoint". It has no key-help copy.
  "openai-compatible": {
    label: "Custom endpoint",
  },
};
export const POPULAR_PROVIDER_IDS = new Set(Object.keys(PROVIDERS));

export function providerPresentation(row: ProviderDescriptor) {
  return Object.hasOwn(PROVIDERS, row.id) ? PROVIDERS[row.id] : undefined;
}

export function findSetupIn(
  listing: { instances: InstanceEntry[]; availableProviders: ProviderDescriptor[] },
  name: string,
): InstanceEntry | undefined {
  return (
    listing.instances.find((row) => row.name === name && !row.loadError) ??
    listing.availableProviders.find((row) => row.setup?.name === name)?.setup
  );
}

export function findSetup(name: string): InstanceEntry | undefined {
  return findSetupIn(credentialsStore.getState(), name);
}

/** listedInstance reports whether the name is an instance the hub lists, as
 * opposed to a discovery-only setup row. Only the former can be edited; the
 * latter has to author an instance with create. */
export function listedInstance(name: string): boolean {
  return credentialsStore.getState().instances.some((row) => row.name === name);
}

export function destination(row: InstanceEntry | undefined): string {
  if (!row) return "";
  return JSON.stringify([
    row.name,
    row.providerId,
    row.base,
    row.endpointFingerprint,
    row.baseUrl,
    row.protocol,
    row.surface,
    row.auth,
    row.authModes,
    row.vars,
    row.apiKeyEnv,
    row.credentialHeader,
    row.codexClientVersion,
    row.hidden,
  ]);
}

/** accessIdentity is the selected row's effective access, separate from its
 * destination: which credential source resolves, the revision of that
 * configuration, and the stored/account facts that say what access is there.
 * A listing refresh that replaces the row without moving any of these - new
 * models, warnings, or another provider's entirely separate row - has not
 * changed the evidence a check is about. */
export function accessIdentity(row: InstanceEntry | undefined): string {
  if (!row) return "";
  return JSON.stringify([
    row.activeSource,
    row.configRevision,
    row.hasStoredFile,
    row.hasStoredOAuth,
    row.storedEmail,
    row.envVar,
    row.shadowedEnvVar,
  ]);
}

export function selectionIdentity(row: InstanceEntry | undefined): string {
  return `${destination(row)}\n${accessIdentity(row)}`;
}

/** DestinationClaim is the destination a draft was authored against: the
 * endpoint fingerprint the wire asserts, and the whole destination the card
 * compares. A credential or editor draft pins one claim when it starts, and
 * every write, test and adoption while it is held goes through that claim. */
export interface DestinationClaim {
  fingerprint: string | undefined;
  baseUrl: string;
  key: string;
}

export function claimOf(row: InstanceEntry | undefined): DestinationClaim | undefined {
  return row
    ? { fingerprint: row.endpointFingerprint || undefined, baseUrl: row.baseUrl ?? "", key: destination(row) }
    : undefined;
}

export function claimHolds(claim: DestinationClaim, row: InstanceEntry | undefined): boolean {
  return row !== undefined && destination(row) === claim.key;
}

/** claimEndpointMoved reports a row whose endpoint identity is not the one the
 * claim was read from: the fingerprint when the claim carries one (the hub's
 * immutable identity), the sanitized URL otherwise. Configuration fields such
 * as protocol are not part of it, so their move does not block an edit whose
 * own write is still scoped to the endpoint the user saw. */
export function claimEndpointMoved(claim: DestinationClaim, row: InstanceEntry): boolean {
  if (claim.fingerprint !== undefined) return row.endpointFingerprint !== claim.fingerprint;
  return (row.baseUrl ?? "") !== claim.baseUrl;
}

export function listingRow(rows: InstanceEntry[], name: string): InstanceEntry | undefined {
  return rows.find((row) => row.name === name && !row.implicit);
}

export function needsConfiguration(row: InstanceEntry | undefined): boolean {
  return !row?.baseUrl || /[{}]/.test(row.baseUrl);
}

/** isStoredAccess reports whether the row's usable credential is the one in
 * the credential store, with host access overriding it. */
export function isStoredAccess(row: InstanceEntry | undefined, host: boolean): boolean {
  return !host && row?.activeSource === "store";
}

export function hasSavedAccess(row: InstanceEntry | undefined): boolean {
  return row?.activeSource === "store" || row?.activeSource === "oauth";
}

/** The refusal every write and check reports the same way: either the
 * connection was replaced under the flow, or its endpoint moved. */
export function destinationChangeError(err: unknown): FormError<ConnectionErrorReason> | null {
  const replaced = isStaleListingRefusal(err);
  if (!isEndpointConflict(err) && !replaced) return null;
  return replaced
    ? { reason: "connection-replaced", message: CONNECTION_REPLACED_ERROR }
    : { reason: "endpoint-changed", message: ENDPOINT_MOVED_ERROR };
}

/** The key row's value in the card's own vocabulary: where the credential
 * comes from, short enough to sit in a row. activeSourceLabel is the full
 * sentence a detail sheet prints, and reading it here would put a sentence in
 * a cell. */
export function credentialSourceValue(source: string, row: InstanceEntry | undefined): string {
  if (source.startsWith("env:")) return `Environment (${source.slice(4)})`;
  switch (source) {
    case "api_key":
      return "providers.toml";
    case "credential_headers":
      return "Credential header";
    case "store":
      return "Saved";
    case "oauth":
      return row?.storedEmail ? `Signed in as ${row.storedEmail}` : "Signed in";
    case "adc":
      return "Application Default Credentials";
    case "none":
      return row?.credentialRequired ? "Not set" : "Not required";
    default:
      return row ? activeSourceLabel({ ...row, activeSource: source }) : source;
  }
}

export function credentialValue(row: InstanceEntry | undefined): string {
  return credentialSourceValue(row?.activeSource ?? "none", row);
}

export interface PendingReview {
  previous: InstanceEntry | undefined;
  current: InstanceEntry;
  expectedSource: string | undefined;
}

export interface ReviewFieldChange {
  key: string;
  label: string;
  before: string;
  after: string;
}

function formatVarsSummary(vars: Record<string, string> | undefined): string {
  const entries = Object.entries(vars ?? {}).sort(([a], [b]) => a.localeCompare(b));
  return entries.map(([key, value]) => `${key}=${value}`).join(", ");
}

function formatOptionalField(value: string | undefined): string {
  return value && value.trim() !== "" ? value : "None";
}

/** Summarizes what actually moved between the baseline and reviewed row so a
 * non-URL change (protocol, auth, credential source, or stripped query params)
 * is explained instead of showing two identical URLs alone. */
export function describeReviewChange(review: PendingReview): {
  details: ReviewFieldChange[];
  hiddenEndpointChanged: boolean;
} {
  const { previous, current, expectedSource } = review;
  if (!previous) return { details: [], hiddenEndpointChanged: false };

  const details: ReviewFieldChange[] = [];
  const pushString = (key: string, label: string, before: string | undefined, after: string | undefined) => {
    if ((before ?? "") !== (after ?? "")) {
      details.push({ key, label, before: formatOptionalField(before), after: formatOptionalField(after) });
    }
  };
  pushString("name", "Name", previous.name, current.name);
  pushString("providerId", "Provider", previous.providerId, current.providerId);
  pushString("base", "Base", previous.base, current.base);
  pushString("protocol", "Protocol", previous.protocol, current.protocol);
  pushString("surface", "Surface", previous.surface, current.surface);
  pushString("auth", "Auth", previous.auth, current.auth);
  pushString("authModes", "Auth modes", (previous.authModes ?? []).join(", "), (current.authModes ?? []).join(", "));
  pushString("vars", "Vars", formatVarsSummary(previous.vars), formatVarsSummary(current.vars));
  pushString("apiKeyEnv", "API key env", previous.apiKeyEnv, current.apiKeyEnv);
  pushString("credentialHeader", "Credential header", previous.credentialHeader, current.credentialHeader);
  pushString("codexClientVersion", "Client version", previous.codexClientVersion, current.codexClientVersion);
  if (Boolean(previous.hidden) !== Boolean(current.hidden)) {
    details.push({
      key: "hidden",
      label: "Hidden",
      before: previous.hidden ? "Yes" : "No",
      after: current.hidden ? "Yes" : "No",
    });
  }
  const expected = expectedSource ?? previous.activeSource;
  if (current.activeSource !== expected) {
    details.push({
      key: "activeSource",
      label: "Access",
      before: credentialSourceValue(expected ?? "none", previous),
      after: credentialValue(current),
    });
  }

  const urlChanged = (previous.baseUrl ?? "") !== (current.baseUrl ?? "");
  const hiddenEndpointChanged =
    !urlChanged && details.length === 0 && (previous.endpointFingerprint ?? "") !== (current.endpointFingerprint ?? "");
  return { details, hiddenEndpointChanged };
}

export function resolvedAuthModes(row: ProviderDescriptor): string[] {
  return row.setup?.authModes ?? row.authModes ?? [];
}

export function authCapabilities(row: ProviderDescriptor): string {
  const modes = resolvedAuthModes(row);
  const labels = modes.flatMap((mode) => {
    if (mode === "apiKey") return ["API key"];
    if (mode === "credentialJson") return ["Credential JSON"];
    if (mode === "oauth") return ["Account sign-in"];
    if (mode === "none") return ["No credential"];
    return [];
  });
  return labels.length > 0 ? labels.join(" or ") : "Host or endpoint access";
}

export type Phase = "idle" | "saving" | "refreshing" | "checking" | "review" | "result";

// Transient failures are retried while the dialog is open: one second, then
// doubling to fifteen, and fifteen thereafter. The timer is the flow's own;
// there is no separate retry store.
export const RETRY_DELAYS_MS = [1000, 2000, 4000, 8000, 15000];

/** Which row of the card is open for editing. Only one at a time, because a
 * draft belongs to one destination and the check that follows it. */
export type EditingRow = "endpoint" | "key" | null;

export interface SettingsDraft {
  protocol: string;
  surface: string;
  apiKeyEnv: string;
  credentialHeader: string;
  codexClientVersion: string;
}

export const SETTINGS_FIELDS = [
  "protocol",
  "surface",
  "apiKeyEnv",
  "credentialHeader",
  "codexClientVersion",
] as const satisfies readonly (keyof SettingsDraft)[];

export const sameSetting = (a: string, b: string) => a.trim() === b.trim();

export const EMPTY_VAR_DRAFT: InstanceDraft = {
  name: "",
  base: "",
  baseUrl: "",
  protocol: "",
  surface: "",
  vars: {},
  apiKeyEnv: "",
  credentialHeader: "",
  codexClientVersion: "",
};

export function settingsOf(row: InstanceEntry | undefined): SettingsDraft {
  return {
    protocol: row?.protocol ?? "",
    surface: row?.surface ?? "",
    apiKeyEnv: row?.apiKeyEnv ?? "",
    credentialHeader: row?.credentialHeader ?? "",
    codexClientVersion: row?.codexClientVersion ?? "",
  };
}

export type EditConfirmation = { kind: "confirmed"; row: InstanceEntry } | { kind: "moved" } | { kind: "unconfirmed" };

export interface ConnectionStatus {
  label: string;
  tone: "neutral" | "attention" | "alive" | "danger";
  row: string;
}

/** The chip and the Status row: one place decides what the card says. */
export function connectionStatusOf(input: {
  adding: boolean;
  phase: Phase;
  result: AuthTestResponse | null;
  error: FormError<ConnectionErrorReason> | null;
  confirmationOwed: boolean;
  row: InstanceEntry | undefined;
  saved: boolean;
  host: boolean;
  required: boolean;
  modes: string[];
}): ConnectionStatus {
  const { adding, phase, result, error, confirmationOwed, row, saved, host, required, modes } = input;
  if (adding) {
    return phase === "saving"
      ? { label: "Creating", tone: "neutral", row: "Runs when you save" }
      : { label: "New", tone: "neutral", row: "Runs when you save" };
  }
  if (phase === "saving") return { label: "Saving", tone: "neutral", row: "Saving…" };
  if (phase === "refreshing") return { label: "Checking", tone: "neutral", row: "Reading the provider list…" };
  if (phase === "checking") return { label: "Testing", tone: "neutral", row: "Asking for the model list…" };
  if (phase === "review") return { label: "Review", tone: "attention", row: "Waiting for your review" };
  if (result?.status === "no_usable_models")
    return { label: "No usable models", tone: "attention", row: "Credentials work, check model access" };
  if (result?.status === "unsupported") return { label: "Unverified", tone: "attention", row: "Not testable here" };
  if (error?.reason === "check-failed") return { label: "Failed", tone: "danger", row: "Failed just now" };
  if (confirmationOwed) return { label: "Review", tone: "attention", row: "Reload to confirm" };
  if (error && (error.reason === "endpoint-changed" || error.reason === "changed"))
    return { label: "Review", tone: "attention", row: "Recheck before use" };
  if (result?.status === "success") return { label: "Connected", tone: "alive", row: "Model list reachable, just now" };
  if (row?.activeSource === "oauth") return { label: "Signed in", tone: "alive", row: credentialValue(row) };
  if (saved || host) return { label: "Saved", tone: "neutral", row: "Not tested yet" };
  if (!required) return { label: "Ready", tone: "neutral", row: "No credential required" };
  if (row?.activeSource && row.activeSource !== "none" && row.activeSource !== "store")
    return { label: "Configured", tone: "neutral", row: credentialValue(row) };
  if (modes.includes("oauth")) return { label: "Not signed in", tone: "attention", row: "Sign in to connect" };
  return { label: "Needs a key", tone: "attention", row: "Not tested yet" };
}

export function primaryActionLabel(input: {
  editing: EditingRow;
  busy: boolean;
  phase: Phase;
  adding: boolean;
  result: AuthTestResponse | null;
  saved: boolean;
  storedMode: boolean;
  host: boolean;
  required: boolean;
  value: string;
}): string {
  const { editing, busy, phase, adding, result, saved, storedMode, host, required, value } = input;
  if (editing === "endpoint") return "Save endpoint";
  if (busy) {
    if (phase === "saving") return adding ? "Creating…" : "Saving…";
    return phase === "refreshing" ? "Reading providers…" : "Testing…";
  }
  if (adding) return "Save and test";
  if (result || saved) return "Test again";
  if (storedMode && !host && (required || value.trim())) return "Save and test";
  return "Test connection";
}
