import type { AuthTestResponse, InstanceEntry, ProviderDescriptor } from "@evener/appwire-client";
import { useEffect, useRef, useState } from "react";
import { useConnectionStore } from "../../../../stores/connection";
import { useCredentialsStore } from "../../../../stores/credentials";
import { ConnectionCardView } from "./ConnectionCardView";
import type { FormError } from "./formError";
import { draftFor, varRows } from "./instanceEdit";
import { DeviceCodeDialog, OAuthRedirectDialog } from "./oauthDialogs";
import { COPILOT_AUTH_SCHEME, type OAuthEditor } from "./oauthFlow";
import {
  type ConnectionErrorReason,
  claimHolds,
  claimOf,
  connectionStatusOf,
  type DestinationClaim,
  type EditingRow,
  EMPTY_VAR_DRAFT,
  ENDPOINT_MOVED_ERROR,
  findSetup,
  hasSavedAccess,
  isStoredAccess,
  listedInstance,
  needsConfiguration,
  type PendingReview,
  type Phase,
  type ProviderConnectionProps,
  primaryActionLabel,
  providerPresentation,
  type SettingsDraft,
  settingsOf,
} from "./providerConnectionModel";
import { useConnectionCheckFlow } from "./useConnectionCheckFlow";
import { useConnectionMutations } from "./useConnectionMutations";
import { useEditorLifetime } from "./useEditorLifetime";

export function SelectedConnection({
  provider,
  onClose,
  onConnected,
  onOpenSettings,
  onChange,
}: ProviderConnectionProps & {
  provider: ProviderDescriptor;
  onChange(): void;
}) {
  const store = useCredentialsStore();
  const connection = useConnectionStore((state) => state.state);
  const [name, setName] = useState(provider.setup?.name ?? provider.id);
  const row = findSetup(name);
  const effectiveProvider = store.availableProviders.find((candidate) => candidate.id === row?.providerId) ?? provider;
  const [baseline, setBaseline] = useState(row);
  const resolvedProviderId = row?.providerId;
  const [draft, setDraft] = useState({ providerId: resolvedProviderId ?? provider.id, value: "" });
  const value = resolvedProviderId && resolvedProviderId !== draft.providerId ? "" : draft.value;
  useEffect(() => {
    if (!resolvedProviderId || draft.providerId === resolvedProviderId) return;
    draftValue.current = "";
    setDraft({ providerId: resolvedProviderId, value: "" });
  }, [resolvedProviderId, draft.providerId]);
  const [missingCredential, setMissingCredential] = useState(false);
  const [host, setHost] = useState(false);
  const [saved, setSaved] = useState(hasSavedAccess(row));
  const [storedAccess, setStoredAccess] = useState(hasSavedAccess(row));
  const [configured, setConfigured] = useState(false);
  const [oauth, setOAuth] = useState<OAuthEditor | null>(null);
  const [phase, setPhaseState] = useState<Phase>("idle");
  const phaseRef = useRef<Phase>("idle");
  const [error, setError] = useState<FormError<ConnectionErrorReason> | null>(null);
  const [result, setResult] = useState<AuthTestResponse | null>(null);
  const [review, setReview] = useState<PendingReview | null>(null);
  const errorRef = useRef<HTMLDivElement>(null);
  const operation = useRef(0);
  const retryAttempt = useRef(0);
  // What automatic work still owes the user, independent of the request token
  // that a reconnect makes obsolete: a read/check reconciliation anchored on
  // this flow's destination and expected credential source.
  const pendingRecovery = useRef<{ expectedSource?: string } | null>(null);
  // The source the acquisition actually produced ("store" for a saved key or
  // JSON, "oauth" for a sign-in, a resolved host source, or undefined). Manual
  // and automatic recovery compare against this, never against a generic
  // "saved" flag.
  const acquisitionSource = useRef<string | undefined>(
    row?.activeSource && row.activeSource !== "none" ? row.activeSource : undefined,
  );
  // The callback the check completes through. A ref keeps a check that began
  // under an earlier render from calling a stale owner callback.
  const onConnectedRef = useRef(onConnected);
  onConnectedRef.current = onConnected;
  // The destination each draft was authored against, captured when the draft
  // starts. The credential claim lives in a ref because the store subscription
  // and the save handlers must read it live, not from a render.
  const draftClaim = useRef<DestinationClaim | undefined>(undefined);
  // The typed value as it is right now, not as the render that opened a save
  // saw it. Clearing a draft and adopting a row happen in one closure.
  const draftValue = useRef("");
  // A credential write the card confirmed for a destination. A failed listing
  // refresh must not make the card forget that key.
  const confirmedStore = useRef<DestinationClaim | undefined>(undefined);
  // A write landed but no applied listing confirmed it. While this is set, no
  // mutation control is enabled and Reload connection is the only action; the
  // reload performs a listing read, never a write.
  const [confirmationOwed, setConfirmationOwed] = useState(false);
  const [endpointClaim, setEndpointClaim] = useState<DestinationClaim | undefined>(undefined);
  const [settingsClaim, setSettingsClaim] = useState<DestinationClaim | undefined>(undefined);
  const adoptBaselineRef = useRef<(next: InstanceEntry | undefined) => void>(() => {});
  // A listing the card's own create/edit installed is not a foreign change.
  // The write's asserted endpoint is what protects it from a destination that
  // moved meanwhile, so the watch stands aside until the write's continuation
  // has read the listing.
  const selfMutation = useRef(false);
  const active = useEditorLifetime();
  // The add state: a connection the hub does not list at all. Its three rows
  // are inputs; every other state shows values. A listed instance whose
  // destination is unresolved is edited in place, not created again under a
  // name the hub already holds.
  const listed = listedInstance(name);
  const adding = !listed && needsConfiguration(row) && !configured;
  const [newName, setNewName] = useState(provider.setup?.name ?? provider.id);
  const [newBaseUrl, setNewBaseUrl] = useState("");
  const [credentialCleared, setCredentialCleared] = useState(false);
  // Template variables a provider's registry entry declares. They are authored
  // here, on the add card, so a create carries them onto the instance; a
  // literal endpoint alone would drop the metadata those variables drive.
  const [addVars, setAddVars] = useState<Record<string, string>>(() =>
    Object.fromEntries(Object.keys(effectiveProvider.vars ?? {}).map((key) => [key, ""])),
  );
  // The explicit endpoint supplies BASE_URL. Keep other registry variables
  // (such as an Azure resource) editable without prompting for two URLs.
  const addVarRows = varRows({ ...EMPTY_VAR_DRAFT, vars: addVars }, effectiveProvider).filter(
    ({ key }) => key !== "BASE_URL",
  );
  const [endpointDraft, setEndpointDraft] = useState("");
  // The sanitized value the endpoint editor was opened with. The listing strips
  // query parameters and userinfo, so saving the seed back unchanged would
  // delete configuration the editor never displayed.
  const [endpointSeed, setEndpointSeed] = useState("");
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [settingsDraft, setSettingsDraft] = useState<SettingsDraft>(() => settingsOf(row));
  const [settingsBaseline, setSettingsBaseline] = useState<SettingsDraft>(() => settingsOf(row));
  const [settingsVars, setSettingsVars] = useState<Record<string, string>>({});
  const [settingsVarsBaseline, setSettingsVarsBaseline] = useState<Record<string, string>>({});
  const settingsVarRows = varRows({ ...EMPTY_VAR_DRAFT, vars: settingsVars }, effectiveProvider);
  const modes = row?.authModes ?? effectiveProvider.authModes ?? [];
  const json = modes.includes("credentialJson");
  const storedMode = json || modes.includes("apiKey");
  const required = !!row?.credentialRequired && !host;
  // A connection with nothing saved yet opens its key row: the card's first
  // job is to get one, and an "Add key" step would hide the only field the
  // user can act on.
  const needsKey = storedMode && !adding && row?.activeSource !== "store";
  const [editing, setEditing] = useState<EditingRow>(() => (needsKey ? "key" : null));
  const endpointChanged = editing === "endpoint" && endpointDraft.trim() !== endpointSeed.trim();
  const busy = phase === "saving" || phase === "refreshing" || phase === "checking";
  const presentation = providerPresentation(effectiveProvider);
  const unavailable = connection !== "ready" || store.loading;
  // The hub refuses instance mutations while its provider config is broken;
  // credential store writes are a separate path and stay available.
  const writesRefused = store.writesRefused;
  const instanceEditsBlocked = busy || writesRefused;
  // Every instance-editor mutation is gated by one fact: either the listing
  // refuses edits, or a landed write still owes its confirming read.
  const mutationsBlocked = instanceEditsBlocked || confirmationOwed;
  const providerLabel = presentation?.label ?? effectiveProvider.name ?? effectiveProvider.id;
  // Copilot setup requires a usable model roster, so its card has no
  // unverified completion. Other providers keep that escape hatch only when
  // the provider itself has no live check; a verified empty roster offers no
  // bypass.
  const unverifiedCompletionBlocked = row?.auth === COPILOT_AUTH_SCHEME;

  /** dropDraft clears the typed credential and the destination it was pinned
   * to. What is already saved is untouched; the caller decides the report. */
  function dropDraft() {
    draftClaim.current = undefined;
    draftValue.current = "";
    setDraft({ providerId: resolvedProviderId ?? effectiveProvider.id, value: "" });
    setMissingCredential(false);
  }

  /** closeEndpointEditor ends the endpoint row's edit and drops its claim. The
   * caller decides whether the save landed and what to report. */
  function closeEndpointEditor() {
    setEndpointDraft("");
    setEndpointClaim(undefined);
    setEditing(null);
  }

  // Returning to the original destination keeps any unsaved key visible
  // so the person can review or cancel it before submitting the form.
  function discardEndpointEdit() {
    closeEndpointEditor();
    if (!saved && value.trim()) setEditing("key");
  }

  /** closeSettings ends the settings disclosure's edit and drops its claim. */
  function closeSettings() {
    setSettingsOpen(false);
    setSettingsClaim(undefined);
  }

  /** adoptBaseline makes next the card's new baseline, and does it for every
   * path. A credential draft is pinned to the destination it was typed for, so
   * adopting a different destination drops the draft first and says why. The
   * key row is derived from the row actually adopted, so a stored key it still
   * resolves is saved, not missing. */
  function adoptBaseline(next: InstanceEntry | undefined) {
    const claim = draftClaim.current;
    const dropped = claim !== undefined && !claimHolds(claim, next);
    if (dropped) {
      dropDraft();
      setError({ reason: "endpoint-changed", message: ENDPOINT_MOVED_ERROR });
    }
    const confirmed = confirmedStore.current;
    const confirmedHolds = confirmed !== undefined && claimHolds(confirmed, next);
    // A listing that mirrors the write is the authority again; a claim for a
    // moved destination can never contribute.
    if (confirmed && (!confirmedHolds || isStoredAccess(next, false))) confirmedStore.current = undefined;
    // A replacement that survived the adoption is still unsaved, however the
    // adopted row sources its existing access. Only a row adopted with no
    // pending replacement derives saved state from what it resolves.
    const pending = !dropped && !saved && (draftClaim.current !== undefined || draftValue.current.trim() !== "");
    const stored = (hasSavedAccess(next) && !host) || confirmedHolds;
    setSaved(!pending && stored);
    setStoredAccess(stored);
    setBaseline(next);
  }
  adoptBaselineRef.current = adoptBaseline;

  /** savedFor reports the key row's saved state: what the row itself resolves,
   * or a credential write the card confirmed for this destination but a failed
   * listing refresh has not mirrored yet. */
  function savedFor(next: InstanceEntry | undefined, hostAccess: boolean): boolean {
    const confirmed = confirmedStore.current;
    return isStoredAccess(next, hostAccess) || (confirmed !== undefined && claimHolds(confirmed, next));
  }

  /** setSavedAccess records that the card's saved-access state is one fact, not
   * two: the key row and the closing footer always agree. */
  function setSavedAccess(next: boolean) {
    setSaved(next);
    setStoredAccess(next);
  }

  /** anchorSettings makes row the settings editor's claim and baseline. The
   * draft is reseeded only when the disclosure opens, never when a reconciled
   * save keeps the user's current values. */
  function anchorSettings(targetRow: InstanceEntry | undefined, keepDraft = false) {
    const seedValues = targetRow ? draftFor(targetRow, effectiveProvider).vars : {};
    if (!keepDraft) {
      setSettingsDraft(settingsOf(targetRow));
      setSettingsVars(seedValues);
    }
    setSettingsVarsBaseline(seedValues);
    setSettingsBaseline(settingsOf(targetRow));
    setSettingsClaim(claimOf(targetRow));
  }

  // Forward-declared so changeValue (passed into useConnectionCheckFlow) can
  // invoke clearRetry and setPhase without a circular hook dependency.
  const clearRetryRef = useRef<() => void>(() => {});
  const setPhaseRef = useRef<(next: Phase) => void>(() => {});

  function changeValue(next: string) {
    clearRetryRef.current();
    retryAttempt.current = 0;
    pendingRecovery.current = null;
    acquisitionSource.current = undefined;
    operation.current += 1;
    setCredentialCleared(false);
    draftValue.current = next;
    // A typed credential replaces host access: the flag applies only while the
    // field is empty and the card is about to test whatever the host resolves.
    if (next.trim()) {
      setHost(false);
      // A value with no claim cannot be proven against any destination, so
      // what is typed now claims the row on screen - including a select-all
      // replacement of a retained draft. A held claim is never rebound here;
      // the subscription drops the draft when its destination moves. The add
      // card has no destination yet, so its claim is pinned after the create
      // confirms the row it authored.
      if (!draftClaim.current && !adding) draftClaim.current = claimOf(row);
    } else {
      draftClaim.current = undefined;
    }
    setDraft({ providerId: resolvedProviderId ?? effectiveProvider.id, value: next });
    setMissingCredential(false);
    setSaved(false);
    setResult(null);
    setReview(null);
    setPhaseRef.current("idle");
    setError(null);
  }

  const flow = useConnectionCheckFlow({
    name,
    baseline,
    oauth,
    review,
    confirmationOwed,
    active,
    phaseRef,
    operation,
    retryAttempt,
    pendingRecovery,
    acquisitionSource,
    onConnectedRef,
    draftClaim,
    confirmedStore,
    selfMutation,
    adoptBaselineRef,
    setPhaseState,
    setError,
    setResult,
    setReview,
    setOAuth,
    setConfigured,
    setSaved,
    setStoredAccess,
    changeValue,
    adoptBaseline,
  });
  clearRetryRef.current = flow.clearRetry;
  setPhaseRef.current = flow.setPhase;

  const errorMessage = error?.message;
  useEffect(() => {
    if (errorMessage) errorRef.current?.focus();
  }, [errorMessage]);

  const mutations = useConnectionMutations({
    name,
    row,
    effectiveProvider,
    adding,
    saved,
    storedMode,
    json,
    host,
    required,
    value,
    busy,
    unavailable,
    confirmationOwed,
    writesRefused,
    mutationsBlocked,
    error,
    newName,
    newBaseUrl,
    addVars,
    editing,
    endpointDraft,
    endpointSeed,
    endpointClaim,
    settingsOpen,
    settingsDraft,
    settingsBaseline,
    settingsVars,
    settingsVarsBaseline,
    settingsVarRows,
    settingsClaim,
    operation,
    retryAttempt,
    pendingRecovery,
    acquisitionSource,
    draftClaim,
    confirmedStore,
    selfMutation,
    setPhase: flow.setPhase,
    clearRetry: flow.clearRetry,
    current: flow.current,
    recoverChangedEndpoint: flow.recoverChangedEndpoint,
    reviewMovedDestination: flow.reviewMovedDestination,
    refreshAndCheck: flow.refreshAndCheck,
    setError,
    setResult,
    setReview,
    setConfirmationOwed,
    setMissingCredential,
    setSavedAccess,
    setStoredAccess,
    setEditing,
    setName,
    setConfigured,
    setHost,
    setEndpointClaim,
    setEndpointSeed,
    adoptBaseline,
    closeEndpointEditor,
    discardEndpointEdit,
    closeSettings,
    anchorSettings,
  });

  function leave(callback: () => void) {
    flow.retireForIntentChange();
    callback();
  }

  if (oauth?.kind === "device")
    return (
      <DeviceCodeDialog
        key={oauth.flowId}
        name={oauth.name}
        provider={providerLabel}
        flowId={oauth.flowId}
        userCode={oauth.userCode}
        verificationUrl={oauth.verificationUrl}
        intervalSeconds={oauth.intervalSeconds}
        onCancel={flow.closeOAuth}
        onAuthorized={flow.oauthAuthorized}
        onSuccess={flow.completeOAuth}
        onRestart={() => void flow.signIn()}
      />
    );
  if (oauth?.kind === "oauth-redirect")
    return (
      <OAuthRedirectDialog
        key={oauth.flowId}
        name={oauth.name}
        flowId={oauth.flowId}
        authUrl={oauth.authUrl}
        onCancel={flow.closeOAuth}
        onAuthorized={flow.oauthAuthorized}
        onSuccess={flow.completeOAuth}
        onRestart={() => void flow.signIn()}
      />
    );

  const status = connectionStatusOf({
    adding,
    phase,
    result,
    error,
    confirmationOwed,
    row,
    saved,
    host,
    required,
    modes,
  });
  const primaryLabel = primaryActionLabel({
    editing,
    busy,
    phase,
    adding,
    result,
    saved,
    storedMode,
    host,
    required,
    value,
  });

  return (
    <ConnectionCardView
      name={name}
      row={row}
      adding={adding}
      providerLabel={providerLabel}
      presentation={presentation}
      status={status}
      primaryLabel={primaryLabel}
      modes={modes}
      json={json}
      storedMode={storedMode}
      required={required}
      host={host}
      saved={saved}
      storedAccess={storedAccess}
      configured={configured}
      value={value}
      missingCredential={missingCredential}
      credentialCleared={credentialCleared}
      newName={newName}
      newBaseUrl={newBaseUrl}
      addVars={addVars}
      addVarRows={addVarRows}
      editing={editing}
      endpointDraft={endpointDraft}
      endpointChanged={endpointChanged}
      settingsOpen={settingsOpen}
      settingsDraft={settingsDraft}
      settingsVars={settingsVars}
      settingsVarRows={settingsVarRows}
      busy={busy}
      unavailable={unavailable}
      writesRefused={writesRefused}
      instanceEditsBlocked={instanceEditsBlocked}
      mutationsBlocked={mutationsBlocked}
      confirmationOwed={confirmationOwed}
      retryScheduled={flow.retryScheduled}
      unverifiedCompletionBlocked={unverifiedCompletionBlocked}
      connection={connection}
      result={result}
      review={review}
      error={error}
      errorRef={errorRef}
      onClose={onClose}
      onChangeProvider={onChange}
      onConnected={onConnected}
      onOpenSettings={onOpenSettings}
      onLeave={leave}
      onSubmit={() => void mutations.submit()}
      onSaveEndpoint={() => void mutations.saveEndpoint()}
      onSaveSettings={() => void mutations.saveSettings()}
      onReloadConfirmation={() => void mutations.reloadConfirmation()}
      onReloadCreated={() => void flow.reloadCreated()}
      onSignIn={() => void flow.signIn()}
      onUseReviewedAccess={(target) => {
        acquisitionSource.current = target.activeSource;
        adoptBaseline(target);
        void flow.check(++operation.current, target);
      }}
      onNewNameChange={(next) => {
        setNewName(next);
        setError(null);
      }}
      onNewBaseUrlChange={(next) => {
        if (next.trim() !== newBaseUrl.trim() && value.trim()) {
          dropDraft();
          setCredentialCleared(true);
        }
        setNewBaseUrl(next);
        setError(null);
      }}
      onAddVarChange={(key, next) => {
        setAddVars((current) => ({ ...current, [key]: next }));
        setError(null);
      }}
      onValueChange={changeValue}
      onEndpointDraftChange={setEndpointDraft}
      onOpenEndpointEditor={() => {
        setEndpointSeed(row?.baseUrl ?? "");
        setEndpointDraft(row?.baseUrl ?? "");
        setEndpointClaim(claimOf(row));
        setEditing("endpoint");
        setError(null);
      }}
      onDiscardEndpointEdit={discardEndpointEdit}
      onUseHostAccess={() => {
        flow.retireForIntentChange();
        acquisitionSource.current = undefined;
        setHost(true);
        changeValue("");
        setResult(null);
        setReview(null);
        flow.setPhase("idle");
        setError(null);
      }}
      onCancelKeyEdit={() => {
        setEditing(null);
        setHost(false);
        changeValue("");
        const stored = savedFor(row, false);
        acquisitionSource.current = stored ? "store" : undefined;
        setSavedAccess(stored);
      }}
      onOpenKeyEditor={() => {
        if (editing === "endpoint") closeEndpointEditor();
        setEditing("key");
        setError(null);
        document.getElementById("provider-credential")?.focus();
      }}
      onSettingsOpenChange={(open) => {
        if (open) {
          anchorSettings(row);
        } else setSettingsClaim(undefined);
        setSettingsOpen(open);
      }}
      onSettingsVarChange={(key, next) => setSettingsVars((current) => ({ ...current, [key]: next }))}
      onSettingsFieldChange={(field, next) => setSettingsDraft((current) => ({ ...current, [field]: next }))}
    />
  );
}
