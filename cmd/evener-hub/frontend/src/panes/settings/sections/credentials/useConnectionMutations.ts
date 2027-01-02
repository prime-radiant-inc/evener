import type {
  AuthTestResponse,
  InstanceCreateParams,
  InstanceEditParams,
  InstanceEntry,
  ProviderDescriptor,
} from "@evener/appwire-client";
import {
  CONNECTION_REPLACED_ERROR,
  FINGERPRINT_UNAVAILABLE_ERROR,
  fingerprintUnavailable,
} from "@evener/appwire-client";
import type { EditSupersededReconcile } from "@evener/appwire-client/state/credentials";
import type { MutableRefObject } from "react";
import { credentialsStore, isStaleListingRefusal } from "../../../../stores/credentials";
import type { FormError } from "./formError";
import {
  CONFIRM_RELOAD_FAILED_ERROR,
  type ConnectionErrorReason,
  claimHolds,
  claimOf,
  type DestinationClaim,
  destination,
  destinationChangeError,
  type EditConfirmation,
  type EditingRow,
  ENDPOINT_MOVED_ERROR,
  ENDPOINT_REQUIRED_ERROR,
  findSetup,
  hasSavedAccess,
  listedInstance,
  listingRow,
  NAME_REQUIRED_ERROR,
  needsConfiguration,
  type PendingReview,
  type Phase,
  RELOAD_FAILED_ERROR,
  SAVE_UNCONFIRMED_ERROR,
  SETTINGS_FIELDS,
  type SettingsDraft,
  sameSetting,
  settingsOf,
} from "./providerConnectionModel";
import { appliedSelfRead, confirmListingState, refreshListingAfterMutation } from "./reconcileListing";

export interface ConnectionMutationsParams {
  name: string;
  row: InstanceEntry | undefined;
  effectiveProvider: ProviderDescriptor;
  adding: boolean;
  saved: boolean;
  storedMode: boolean;
  json: boolean;
  host: boolean;
  required: boolean;
  value: string;
  busy: boolean;
  unavailable: boolean;
  confirmationOwed: boolean;
  writesRefused: boolean;
  mutationsBlocked: boolean;
  error: FormError<ConnectionErrorReason> | null;
  newName: string;
  newBaseUrl: string;
  addVars: Record<string, string>;
  editing: EditingRow;
  endpointDraft: string;
  endpointSeed: string;
  endpointClaim: DestinationClaim | undefined;
  settingsOpen: boolean;
  settingsDraft: SettingsDraft;
  settingsBaseline: SettingsDraft;
  settingsVars: Record<string, string>;
  settingsVarsBaseline: Record<string, string>;
  settingsVarRows: { key: string; label: string }[];
  settingsClaim: DestinationClaim | undefined;
  operation: MutableRefObject<number>;
  retryAttempt: MutableRefObject<number>;
  pendingRecovery: MutableRefObject<{ expectedSource?: string } | null>;
  acquisitionSource: MutableRefObject<string | undefined>;
  draftClaim: MutableRefObject<DestinationClaim | undefined>;
  confirmedStore: MutableRefObject<DestinationClaim | undefined>;
  selfMutation: MutableRefObject<boolean>;
  setPhase: (next: Phase) => void;
  clearRetry: () => void;
  current: (token: number) => boolean;
  recoverChangedEndpoint: (changed: FormError<ConnectionErrorReason>, targetName?: string) => Promise<void>;
  reviewMovedDestination: (
    claim: DestinationClaim | undefined,
    row: InstanceEntry,
    closeEditor: () => void,
  ) => Promise<boolean>;
  refreshAndCheck: (
    token: number,
    expectedSource?: string,
    targetName?: string,
    contextBaseline?: InstanceEntry,
  ) => Promise<void>;
  setError: (next: FormError<ConnectionErrorReason> | null) => void;
  setResult: (next: AuthTestResponse | null) => void;
  setReview: (next: PendingReview | null) => void;
  setConfirmationOwed: (next: boolean) => void;
  setMissingCredential: (next: boolean) => void;
  setSavedAccess: (next: boolean) => void;
  setStoredAccess: (next: boolean) => void;
  setEditing: (next: EditingRow) => void;
  setName: (next: string) => void;
  setConfigured: (next: boolean) => void;
  setHost: (next: boolean) => void;
  setEndpointClaim: (next: DestinationClaim | undefined) => void;
  setEndpointSeed: (next: string) => void;
  adoptBaseline: (next: InstanceEntry | undefined) => void;
  closeEndpointEditor: () => void;
  discardEndpointEdit: () => void;
  closeSettings: () => void;
  anchorSettings: (row: InstanceEntry | undefined, keepDraft?: boolean) => void;
}

export function useConnectionMutations(params: ConnectionMutationsParams) {
  const {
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
    setPhase,
    clearRetry,
    current,
    recoverChangedEndpoint,
    reviewMovedDestination,
    refreshAndCheck,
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
  } = params;

  /** confirmWrite runs one instance write and resolves the row it authored from
   * a listing that reflects it. The store's applied answer is authoritative. An
   * answer a newer request superseded still carries the write's own row, read
   * under the hub's write lock, but only an applied read may make that row the
   * card's baseline; without one the caller keeps its draft and says so. */
  async function confirmWrite(
    write: (reconcile: EditSupersededReconcile) => Promise<boolean>,
    targetName: string,
    includeImplicit = false,
  ): Promise<EditConfirmation> {
    let superseded: InstanceEntry | undefined;
    const applied = await write({
      onSuperseded: (response) => {
        // An edit can land on a curated implicit row; a create authors a new
        // explicit instance, so its row lookup keeps the implicit filter.
        superseded = includeImplicit
          ? response.instances.find((candidate) => candidate.name === targetName)
          : listingRow(response.instances, targetName);
      },
    });
    const authored = applied ? findSetup(targetName) : superseded;
    if (!authored) return { kind: "unconfirmed" };
    const read = await appliedSelfRead();
    if (!applied && !read) return { kind: "unconfirmed" };
    const found = findSetup(targetName);
    if (!found) return { kind: "unconfirmed" };
    return destination(found) === destination(authored) ? { kind: "confirmed", row: found } : { kind: "moved" };
  }

  function confirmEdit(editParams: InstanceEditParams): Promise<EditConfirmation> {
    return confirmWrite((reconcile) => credentialsStore.getState().edit(editParams, reconcile), editParams.name, true);
  }

  function confirmCreate(createParams: InstanceCreateParams): Promise<EditConfirmation> {
    return confirmWrite((reconcile) => credentialsStore.getState().create(createParams, reconcile), createParams.name);
  }

  /** writeFor picks the write a save against name needs: an edit when the hub
   * lists the name as an instance, a create when the row is only a
   * discovery-only setup. */
  function writeFor(
    targetName: string,
    editParams: InstanceEditParams,
    createParams: InstanceCreateParams,
  ): () => Promise<EditConfirmation> {
    return listedInstance(targetName) ? () => confirmEdit(editParams) : () => confirmCreate(createParams);
  }

  function reportUnconfirmed() {
    setConfirmationOwed(true);
    setPhase("idle");
    setError({ reason: "save-unconfirmed", message: SAVE_UNCONFIRMED_ERROR });
  }

  /** saveClaimed runs one editor save through the card's one outcome protocol.
   * The write is awaited and confirmed from a listing that reflects it before
   * anything on the card advances. A confirmed row becomes the baseline; a moved
   * destination closes the editor and re-anchors; an unconfirmed write keeps the
   * editor and its draft, and marks a confirmation as owed so no mutation can
   * be issued again until a listing read settles it. */
  async function saveClaimed(
    claim: DestinationClaim,
    targetRow: InstanceEntry,
    write: () => Promise<EditConfirmation>,
    closeEditor: () => void,
    saveFailedMessage: string,
  ): Promise<void> {
    // The row moved while the editor sat open. The value was authored against
    // the row the editor showed, so it cannot be written to the replacement;
    // drop it and re-anchor the card on what is there now.
    if (await reviewMovedDestination(claim, targetRow, closeEditor)) return;
    // A save is a new intent for this destination: an automatic retry armed by
    // an earlier check must not fire in the middle of it and retire its token.
    clearRetry();
    retryAttempt.current = 0;
    pendingRecovery.current = null;
    const token = ++operation.current;
    setPhase("saving");
    setError(null);
    setResult(null);
    selfMutation.current = true;
    try {
      const outcome = await write();
      selfMutation.current = false;
      if (!current(token)) return;
      if (outcome.kind === "unconfirmed") {
        reportUnconfirmed();
        return;
      }
      closeEditor();
      if (outcome.kind === "confirmed") {
        adoptBaseline(outcome.row);
        setPhase("idle");
        return;
      }
      await recoverChangedEndpoint({ reason: "endpoint-changed", message: ENDPOINT_MOVED_ERROR });
    } catch (err) {
      selfMutation.current = false;
      if (!current(token)) return;
      const changed = destinationChangeError(err);
      if (changed) {
        await recoverChangedEndpoint(changed);
        return;
      }
      setPhase("idle");
      setError({ reason: "save-failed", message: saveFailedMessage });
    }
  }

  async function nameIsFree(candidate: string): Promise<boolean> {
    const taken = (state: { instances: InstanceEntry[] }) =>
      state.instances.some((instance) => instance.name === candidate);
    if (taken(credentialsStore.getState())) return false;
    try {
      await credentialsStore.getState().fetchSelf();
    } catch {
      return true; // the create itself is the authority; a failed read is not a refusal
    }
    return !taken(credentialsStore.getState());
  }

  // Creating the connection is the add state's save: the row the card shows
  // afterwards is the one the listing holds, never an optimistic copy.
  async function createConnection() {
    if (writesRefused) return;
    const trimmedName = newName.trim();
    const trimmedBaseUrl = newBaseUrl.trim();
    if (!trimmedName) {
      setError({ reason: "name-required", message: NAME_REQUIRED_ERROR });
      document.getElementById("connection-name")?.focus();
      return;
    }
    if (!trimmedBaseUrl) {
      setError({ reason: "endpoint-required", message: ENDPOINT_REQUIRED_ERROR });
      document.getElementById("connection-endpoint")?.focus();
      return;
    }
    // The read is part of this operation: a dismissal or a replaced connection
    // while it runs must invalidate the continuation, so the token is taken
    // before the await and the card is busy for its duration.
    const token = ++operation.current;
    setPhase("saving");
    if (!(await nameIsFree(trimmedName))) {
      if (!current(token)) return;
      setPhase("idle");
      setError({ reason: "create-failed", message: `A connection named ${trimmedName} already exists.` });
      document.getElementById("connection-name")?.focus();
      return;
    }
    if (!current(token)) return;
    setError(null);
    setResult(null);
    selfMutation.current = true;
    let applied = false;
    const vars = Object.fromEntries(
      Object.entries(addVars)
        .map(([key, varValue]) => [key, varValue.trim()])
        .filter(([, varValue]) => varValue !== ""),
    );
    // The fingerprint the create itself authored. It is read from the create's
    // own answer before any further await - the applied listing, or the answer
    // a newer request superseded, which still carries the row the hub wrote
    // under its lock. A later listing is a different destination's word and
    // must never carry this key.
    let authoredFingerprint: string | undefined;
    let authored: InstanceEntry | undefined;
    try {
      applied = await credentialsStore.getState().create(
        {
          name: trimmedName,
          base: effectiveProvider.id,
          baseUrl: trimmedBaseUrl,
          ...(Object.keys(vars).length > 0 ? { vars } : {}),
        },
        {
          onSuperseded: (response) => {
            authored = listingRow(response.instances, trimmedName);
          },
        },
      );
      if (!current(token)) {
        selfMutation.current = false;
        return;
      }
      if (applied) authored = listingRow(credentialsStore.getState().instances, trimmedName);
      authoredFingerprint = authored?.endpointFingerprint;
      const confirmed = applied
        ? authored !== undefined
        : await confirmListingState((instances) =>
            instances.some((candidate) => candidate.name === trimmedName && !candidate.implicit),
          );
      if (!current(token)) {
        selfMutation.current = false;
        return;
      }
      selfMutation.current = false;
      if (!confirmed) {
        // The create itself landed. Keep its name and move to the card's
        // reload recovery rather than leaving add mode without a way back.
        setName(trimmedName);
        setConfigured(true);
        setPhase("idle");
        setError({
          reason: "reload-failed",
          message: `The connection was saved on the host, but the provider list could not confirm ${trimmedName}. Try again.`,
        });
        return;
      }
    } catch (err) {
      selfMutation.current = false;
      if (!current(token)) return;
      if (isStaleListingRefusal(err)) {
        setPhase("idle");
        setError({ reason: "connection-replaced", message: CONNECTION_REPLACED_ERROR });
        void refreshListingAfterMutation();
        return;
      }
      setPhase("idle");
      setError({ reason: "create-failed", message: "The connection could not be created. Your values are kept." });
      return;
    }
    if (!current(token)) return;
    const created = findSetup(trimmedName);
    clearRetry();
    retryAttempt.current = 0;
    pendingRecovery.current = null;
    acquisitionSource.current = undefined;
    setName(trimmedName);
    setConfigured(true);
    setStoredAccess(hasSavedAccess(created));
    setHost(false);
    setMissingCredential(false);
    if (!created) {
      setPhase("idle");
      setError({ reason: "reload-failed", message: RELOAD_FAILED_ERROR });
      return;
    }
    const typedKey = value.trim();
    adoptBaseline(created);
    // The key typed in the add state belongs to the endpoint just created, so
    // it is written against that row and tested with it. The authored row is
    // identified by the fingerprint its create captured under the hub's write
    // lock, never by the listing's display URL: sanitization strips query
    // parameters and userinfo, so equal-looking URLs can name different
    // endpoints and a query-bearing endpoint's own URL is not what the listing
    // shows.
    if (storedMode && typedKey) {
      const claim = claimOf(created);
      if (!claim || authoredFingerprint === undefined || claim.fingerprint !== authoredFingerprint) {
        // The create's own answer named no destination, or the reconciled row
        // is a different one. The draft belongs to the authored endpoint,
        // which no row on screen can prove: keep it for inspection, unpinned,
        // and let a later Save ask for the key again rather than assert a
        // destination the draft was never typed for.
        draftClaim.current = undefined;
        setPhase("idle");
        return;
      }
      draftClaim.current = claim;
      try {
        if (json) await credentialsStore.getState().setCredentialJson(trimmedName, typedKey, claim.fingerprint);
        else await credentialsStore.getState().setApiKey(trimmedName, typedKey, claim.fingerprint);
        if (!current(token)) return;
        confirmedStore.current = claim;
        setSavedAccess(true);
      } catch (err) {
        if (!current(token)) return;
        const changed = destinationChangeError(err);
        if (changed) {
          await recoverChangedEndpoint(changed, trimmedName);
          return;
        }
        setPhase("idle");
        setError({
          reason: "save-failed",
          message: "Credential could not be saved. Your draft is retained; retry saving.",
        });
        return;
      }
    }
    // The created row is this flow's baseline now, and the state update above
    // has not rendered yet, so pass it rather than let refreshAndCheck read the
    // pre-create baseline from this closure.
    await refreshAndCheck(token, storedMode && typedKey ? "store" : undefined, trimmedName, created);
  }

  // The card's one primary action. In the add state it creates the connection
  // first; otherwise it writes the typed credential (if any) and tests.
  async function submit() {
    if (busy || unavailable || confirmationOwed) return;
    if (adding) {
      await createConnection();
      return;
    }
    if (needsConfiguration(row)) return;
    if (!saved && storedMode && required && !value.trim()) {
      // A draft the destination moved out from under is already reported as
      // the change it is; a missing-key hint would replace that explanation.
      if (error && (error.reason === "endpoint-changed" || error.reason === "changed")) {
        document.getElementById("provider-credential")?.focus();
        return;
      }
      setMissingCredential(true);
      document.getElementById("provider-credential")?.focus();
      return;
    }
    clearRetry();
    retryAttempt.current = 0;
    pendingRecovery.current = null;
    const token = ++operation.current;
    setError(null);
    setResult(null);
    setReview(null);
    if (!saved && storedMode && !host && value.trim()) {
      const claim = draftClaim.current;
      if (!claim || !claimHolds(claim, row)) {
        adoptBaseline(row);
        setError({ reason: "endpoint-changed", message: ENDPOINT_MOVED_ERROR });
        return;
      }
      if (fingerprintUnavailable(row)) {
        setPhase("idle");
        setError({ reason: "fingerprint-unavailable", message: FINGERPRINT_UNAVAILABLE_ERROR });
        return;
      }
      setPhase("saving");
      try {
        const state = credentialsStore.getState();
        if (json) await state.setCredentialJson(name, value.trim(), claim.fingerprint);
        else await state.setApiKey(name, value.trim(), claim.fingerprint);
        if (!current(token)) return;
        confirmedStore.current = claim;
        setSavedAccess(true);
        setEditing(null);
        acquisitionSource.current = "store";
      } catch (err) {
        if (!current(token)) return;
        const changed = destinationChangeError(err);
        if (changed) {
          await recoverChangedEndpoint(changed);
          return;
        }
        setPhase("idle");
        pendingRecovery.current = null;
        setError({
          reason: "save-failed",
          message: "Credential could not be saved. Your draft is retained; retry saving.",
        });
        return;
      }
    }
    await refreshAndCheck(token, acquisitionSource.current);
  }

  // Saving the endpoint row rewrites the destination the card shows and drops
  // the test result, which was taken against the old one.
  async function saveEndpoint() {
    if (mutationsBlocked) return;
    const next = endpointDraft.trim();
    if (!row) return;
    if (!next) {
      setError({ reason: "endpoint-required", message: ENDPOINT_REQUIRED_ERROR });
      return;
    }
    if (next === endpointSeed.trim()) {
      // Nothing the editor can see changed. Close it without writing the
      // sanitized display value back over the endpoint's hidden parts.
      discardEndpointEdit();
      setError(null);
      return;
    }
    const claim = endpointClaim;
    if (!claim) return;
    const write = () => {
      return writeFor(
        row.name,
        { name: row.name, baseUrl: next, expectedEndpointFingerprint: claim.fingerprint },
        { name: row.name, base: row.base || row.providerId, baseUrl: next },
      )();
    };
    await saveClaimed(claim, row, write, closeEndpointEditor, "The endpoint could not be saved. Your value is kept.");
  }

  // The full editor is this card's own disclosure. Saving it is one edit with
  // every field, so the row the listing returns is the only source of truth.
  async function saveSettings() {
    if (mutationsBlocked) return;
    if (!row) return;
    const claim = settingsClaim;
    if (!claim) return;
    const values = {
      protocol: settingsDraft.protocol || undefined,
      surface: settingsDraft.surface || undefined,
      apiKeyEnv: settingsDraft.apiKeyEnv.trim() || undefined,
      credentialHeader: settingsDraft.credentialHeader.trim() || undefined,
      codexClientVersion: settingsDraft.codexClientVersion.trim() || undefined,
    };
    const editVars: Record<string, string> = {};
    for (const { key } of settingsVarRows) {
      const varValue = (settingsVars[key] ?? "").trim();
      if (varValue !== (settingsVarsBaseline[key] ?? "").trim()) editVars[key] = varValue;
    }
    const createVars = Object.fromEntries(
      settingsVarRows
        .map(({ key }) => [key, (settingsVars[key] ?? "").trim()])
        .filter(([, varValue]) => varValue !== ""),
    );
    const write = () => {
      // A field the user changed from the opening baseline is theirs to write.
      const changed = (field: keyof SettingsDraft) => !sameSetting(settingsDraft[field], settingsBaseline[field]);
      return writeFor(
        row.name,
        {
          name: row.name,
          ...(changed("protocol") ? { protocol: values.protocol, clearProtocol: !values.protocol } : {}),
          ...(changed("surface") ? { surface: values.surface, clearSurface: !values.surface } : {}),
          ...(changed("apiKeyEnv") ? { apiKeyEnv: values.apiKeyEnv, clearApiKeyEnv: !values.apiKeyEnv } : {}),
          ...(changed("credentialHeader")
            ? { credentialHeader: values.credentialHeader, clearCredentialHeader: !values.credentialHeader }
            : {}),
          ...(changed("codexClientVersion")
            ? { codexClientVersion: values.codexClientVersion, clearCodexClientVersion: !values.codexClientVersion }
            : {}),
          ...(Object.keys(editVars).length > 0 ? { vars: editVars } : {}),
          expectedEndpointFingerprint: claim.fingerprint,
        },
        {
          name: row.name,
          base: row.base || row.providerId,
          ...values,
          ...(Object.keys(createVars).length > 0 ? { vars: createVars } : {}),
        },
      )();
    };
    await saveClaimed(claim, row, write, closeSettings, "The settings could not be saved. Your values are kept.");
  }

  /** reloadConfirmation settles a write whose confirming listing read failed.
   * It performs a listing read only: no mutation may be issued while the card
   * owes a confirmation. A row that carries the submitted draft is adopted and
   * the editor closes; a row at a different destination goes through the same
   * destination review as a save; an absent row clears the owed confirmation and
   * re-anchors Save on the confirmed listing. */
  async function reloadConfirmation() {
    if (busy || !confirmationOwed) return;
    const token = ++operation.current;
    setPhase("refreshing");
    setError(null);
    setResult(null);
    const applied = await appliedSelfRead();
    if (!current(token)) return;
    if (!applied) {
      setPhase("idle");
      setError({ reason: "refresh-failed", message: CONFIRM_RELOAD_FAILED_ERROR });
      return;
    }
    setConfirmationOwed(false);
    setPhase("idle");
    const found = findSetup(name);
    if (!found) {
      // The write did not land. Re-anchor the open editors on the confirmed
      // listing so Save computes a fresh write against it.
      if (editing === "endpoint") setEndpointClaim(undefined);
      if (settingsOpen) anchorSettings(found, true);
      return;
    }
    // A settings write asserts the endpoint it was opened on; a moved row is
    // reviewed before anything is adopted.
    if (settingsOpen && (await reviewMovedDestination(settingsClaim, found, closeSettings))) return;
    adoptBaseline(found);
    if (editing === "endpoint") {
      if (sameSetting(found.baseUrl ?? "", endpointDraft)) {
        closeEndpointEditor();
      } else if (await reviewMovedDestination(endpointClaim, found, closeEndpointEditor)) {
        return;
      } else {
        setEndpointClaim(claimOf(found));
        setEndpointSeed(found.baseUrl ?? "");
      }
    }
    if (settingsOpen) {
      const confirmedSettings = settingsOf(found);
      const settingsMatch = SETTINGS_FIELDS.every((field) =>
        sameSetting(confirmedSettings[field], settingsDraft[field]),
      );
      const varsMatch = settingsVarRows.every(({ key }) =>
        sameSetting(found.vars?.[key] ?? "", settingsVars[key] ?? ""),
      );
      if (settingsMatch && varsMatch) {
        closeSettings();
      } else anchorSettings(found, true);
    }
  }

  return {
    submit,
    saveEndpoint,
    saveSettings,
    reloadConfirmation,
  };
}
