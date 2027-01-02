import type { AuthTestResponse, InstanceEntry, ProviderDescriptor } from "@evener/appwire-client";
import {
  CONNECTION_REPLACED_ERROR,
  FINGERPRINT_UNAVAILABLE_ERROR,
  FINGERPRINT_UNAVAILABLE_TEST_MESSAGE,
  fingerprintUnavailable,
  safeCredentialTestResult,
} from "@evener/appwire-client";
import { type ReactNode, useCallback, useEffect, useRef, useState } from "react";
import { isIMECompositionKeydown, isTextEntryTarget } from "../../../../keybindings/dispatcher";
import { ResponsiveModal } from "../../../../shell/ResponsiveModal";
import { connectionStore, useConnectionStore } from "../../../../stores/connection";
import {
  credentialsStore,
  foreignListingChange,
  isStaleListingRefusal,
  useCredentialsStore,
} from "../../../../stores/credentials";
import { Button, Chip, InlineNotice, Input, OpenButton } from "../../../../widgets";
import { AccessReviewPanel } from "./AccessReviewPanel";
import {
  type ConnectionFact,
  ConnectionFacts,
  ConnectionSettingsDisclosure,
  connectionSettingsFields,
} from "./ConnectionFacts";
import type { FormError } from "./formError";
import { DeviceCodeDialog, OAuthRedirectDialog } from "./oauthDialogs";
import { CODEX_AUTH_SCHEME, COPILOT_AUTH_SCHEME, type OAuthEditor, startOAuthFlow } from "./oauthFlow";
import styles from "./ProviderConnection.module.css";
import {
  ACCESS_CHANGED_ERROR,
  CHANGED_ERROR,
  CONFIRM_RELOAD_FAILED_ERROR,
  type ConnectionErrorReason,
  claimEndpointMoved,
  claimHolds,
  claimOf,
  connectionStatusOf,
  credentialValue,
  type DestinationClaim,
  destination,
  destinationChangeError,
  type EditConfirmation,
  type EditingRow,
  ENDPOINT_MOVED_ERROR,
  ENDPOINT_REQUIRED_ERROR,
  findSetup,
  findSetupIn,
  hasSavedAccess,
  isAccessChangedConflict,
  isStoredAccess,
  listedInstance,
  listingRow,
  NAME_REQUIRED_ERROR,
  needsConfiguration,
  type PendingReview,
  type Phase,
  type ProviderConnectionProps,
  primaryActionLabel,
  providerPresentation,
  REFRESH_FAILED_ERROR,
  RELOAD_FAILED_ERROR,
  SAVE_UNCONFIRMED_ERROR,
  SETTINGS_FIELDS,
  type SettingsDraft,
  sameSetting,
  selectionIdentity,
  settingsOf,
} from "./providerConnectionModel";
import { nameIsFree, writeFor } from "./providerConnectionWrites";
import { appliedSelfRead, confirmListingState, refreshListingAfterMutation } from "./reconcileListing";
import { useConnectionEditors } from "./useConnectionEditors";
import { useEditorLifetime } from "./useEditorLifetime";
import { useRetryScheduler } from "./useRetryScheduler";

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
  // What the in-flight (or completed) check was taken against: the selected
  // row's destination and access identity at the moment check() began. An
  // acquisition's own confirmed revision becomes that anchor; a later listing
  // transition that moves it retires the check, whichever mark its read
  // carries.
  const checkAnchor = useRef<string | null>(null);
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
  const adoptBaselineRef = useRef<(next: InstanceEntry | undefined) => void>(() => {});
  // A listing the card's own create/edit installed is not a foreign change.
  // The write's asserted endpoint is what protects it from a destination that
  // moved meanwhile, so the watch stands aside until the write's continuation
  // has read the listing.
  const selfMutation = useRef(false);
  const active = useEditorLifetime();
  const retry = useRetryScheduler(active, operation);
  const editors = useConnectionEditors(provider.setup?.name ?? provider.id, row, effectiveProvider);

  // The add state: a connection the hub does not list at all. Its three rows
  // are inputs; every other state shows values. A listed instance whose
  // destination is unresolved is edited in place, not created again under a
  // name the hub already holds.
  const listed = listedInstance(name);
  const adding = !listed && needsConfiguration(row) && !configured;
  const modes = row?.authModes ?? effectiveProvider.authModes ?? [];
  const json = modes.includes("credentialJson");
  const storedMode = json || modes.includes("apiKey");
  const required = !!row?.credentialRequired && !host;
  // A connection with nothing saved yet opens its key row: the card's first
  // job is to get one, and an "Add key" step would hide the only field the
  // user can act on.
  const needsKey = storedMode && !adding && row?.activeSource !== "store";
  const [editing, setEditing] = useState<EditingRow>(() => (needsKey ? "key" : null));
  const endpointChanged = editing === "endpoint" && editors.endpointDraft.trim() !== editors.endpointSeed.trim();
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

  const setPhase = useCallback((next: Phase) => {
    phaseRef.current = next;
    setPhaseState(next);
  }, []);
  const { clearRetry, resetAttempt, resetRetry, isArmed, scheduleRetry } = retry;

  const invalidate = useCallback(
    (clearScheduled = true) => {
      if (clearScheduled) {
        resetRetry();
        pendingRecovery.current = null;
      }
      operation.current += 1;
      setPhase("idle");
      setResult(null);
      setReview(null);
      setOAuth(null);
      setError({ reason: "changed", message: CHANGED_ERROR });
    },
    [resetRetry, setPhase],
  );

  useEffect(() => {
    const unsubscribeConnection = connectionStore.subscribe((current, previous) => {
      if (current.client !== previous.client || current.state !== previous.state) {
        // A reconnect or replacement is not a different target: a scheduled
        // retry still re-anchors on the destination it named and reads through
        // whichever client is current when it fires. Pending read intent is not
        // a request token: the old request is obsolete, but the reconciliation
        // it owed the user is scheduled again over the recovered client.
        const replacement = current.client !== previous.client;
        const recovered = current.state === "ready" && previous.state !== "ready";
        invalidate(false);
        // A same-controller replacement is transport, not credential removal:
        // saved access and its source survive so manual recovery cannot write
        // the credential a second time. The destination comparison still
        // refuses a replacement controller's different listing.
        if (replacement) {
          setConfigured(false);
          confirmedStore.current = undefined;
          // Do not clear confirmationOwed: a write that landed still owes an
          // applied read, and the reload performs it against the new client.
        }
        if (current.state === "ready" && (replacement || recovered) && pendingRecovery.current !== null && !isArmed()) {
          resetAttempt();
          scheduleRetry(pendingRecovery.current.expectedSource);
        }
      }
    });
    const unsubscribeStore = credentialsStore.subscribe((current, previous) => {
      const selected = findSetupIn(current, name);
      // A credential draft is pinned to the destination it was typed for. The
      // listing moving that destination is the one change no later save may
      // miss: drop the draft now, and say why, before any write can use it.
      // A self-marked read is this card's own refresh, not evidence that the
      // destination moved under the draft; the save's own claim check is what
      // refuses that write.
      if (!selfMutation.current && foreignListingChange(current, previous)) {
        const claim = draftClaim.current;
        if (claim && !claimHolds(claim, selected)) adoptBaselineRef.current(selected);
      }
      // A check is evidence about the one row it anchored on, not about the
      // listing as a whole. Another provider's update - or any read that only
      // replaces arrays - must not retract it. The comparison deliberately
      // ignores list loading/error flags and row fields that do not describe
      // this target's access. It runs on self-marked transitions too: a
      // delayed acquisition refresh that carries a different revision is stale
      // evidence even though foreignListingChange would not report it.
      if (phaseRef.current === "checking" || phaseRef.current === "result") {
        if (selectionIdentity(selected) !== checkAnchor.current) invalidate();
        return;
      }
      // The review names the row it showed. It survives the same unrelated
      // replacements and retires when that row itself moves.
      if (phaseRef.current === "review") {
        if (selectionIdentity(selected) !== selectionIdentity(review?.current)) invalidate();
        return;
      }
      if (selfMutation.current) return;
      if (!foreignListingChange(current, previous)) return;
      // A mutation or sign-in start has no check to anchor on yet, so it is
      // anchored on the destination it showed: an unrelated provider's update,
      // another row's replacement or a read's loading transition does not
      // retire an acquisition the user already confirmed, while an actual move
      // of the selected destination still does. The acquisition's own expected
      // source/revision change is not a destination change. An open OAuth
      // editor follows the same rule.
      if ((phaseRef.current === "saving" || oauth !== null) && destination(selected) !== destination(baseline)) {
        invalidate();
      }
    });
    return () => {
      unsubscribeConnection();
      unsubscribeStore();
    };
  }, [invalidate, oauth, name, baseline, review, isArmed, resetAttempt, scheduleRetry]);

  const errorMessage = error?.message;
  useEffect(() => {
    if (errorMessage) errorRef.current?.focus();
  }, [errorMessage]);

  function leave(callback: () => void) {
    retireForIntentChange();
    callback();
  }

  // A user-intent change away from the checked connection retires every
  // automatic read for it; the replacement editor or access mode owns what
  // happens next.
  function retireForIntentChange() {
    resetRetry();
    pendingRecovery.current = null;
    operation.current += 1;
  }

  function current(token: number) {
    return active.current && operation.current === token && connectionStore.getState().state === "ready";
  }

  function changeValue(next: string) {
    resetRetry();
    pendingRecovery.current = null;
    acquisitionSource.current = undefined;
    operation.current += 1;
    editors.setCredentialCleared(false);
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
    setPhase("idle");
    setError(null);
  }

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
    editors.clearEndpoint();
    setEditing(null);
  }

  // Returning to the original destination keeps any unsaved key visible
  // so the person can review or cancel it before submitting the form.
  function discardEndpointEdit() {
    closeEndpointEditor();
    if (!saved && value.trim()) setEditing("key");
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

  function reportUnconfirmed() {
    setConfirmationOwed(true);
    setPhase("idle");
    setError({ reason: "save-unconfirmed", message: SAVE_UNCONFIRMED_ERROR });
  }

  async function recoverChangedEndpoint(changed: FormError<ConnectionErrorReason>, targetName = name) {
    try {
      await credentialsStore.getState().fetchSelf();
    } catch {
      // Best-effort: the alert below is the answer either way.
    }
    changeValue("");
    const recovered = findSetup(targetName);
    adoptBaseline(recovered);
    setError(changed);
  }

  /** reviewMovedDestination runs the one destination review: a claim whose
   * endpoint no longer holds closes its editor, re-reads, and reports the
   * move. Resolves true when it handled the row. */
  async function reviewMovedDestination(
    claim: DestinationClaim | undefined,
    targetRow: InstanceEntry,
    closeEditor: () => void,
  ): Promise<boolean> {
    if (claim === undefined || !claimEndpointMoved(claim, targetRow)) return false;
    closeEditor();
    await recoverChangedEndpoint({ reason: "endpoint-changed", message: ENDPOINT_MOVED_ERROR });
    return true;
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
    resetRetry();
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

  async function check(token: number, target: InstanceEntry) {
    if (!current(token)) return;
    clearRetry();
    pendingRecovery.current = { expectedSource: target.activeSource };
    if (fingerprintUnavailable(target)) {
      pendingRecovery.current = null;
      setPhase("idle");
      setError({ reason: "check-fingerprint-unavailable", message: FINGERPRINT_UNAVAILABLE_TEST_MESSAGE });
      return;
    }
    checkAnchor.current = selectionIdentity(target);
    setPhase("checking");
    setError(null);
    setReview(null);
    try {
      const response = safeCredentialTestResult(
        target.name,
        await credentialsStore.getState().testCredentials(target.name, target.endpointFingerprint),
      );
      if (!current(token)) return;
      if (response.status === "success") {
        // Retire the operation before telling the owner: whatever the owner
        // does next - including a store notification - cannot complete twice.
        pendingRecovery.current = null;
        operation.current += 1;
        onConnectedRef.current(target.name);
        return;
      }
      setResult(response);
      setPhase("result");
      setError({ reason: "check-failed", message: response.message });
      // Only an unreachable endpoint is transient evidence. A rejected
      // credential, a missing credential, broken configuration, an unsupported
      // check and a verified account with no usable models are answers about
      // the connection, and retrying them cannot change that.
      if (response.status === "endpoint_failure") scheduleRetry(target.activeSource);
      else pendingRecovery.current = null;
    } catch (err) {
      if (!current(token)) return;
      const changed = destinationChangeError(err);
      if (changed) {
        await recoverChangedEndpoint(changed);
        return;
      }
      if (isAccessChangedConflict(err)) {
        // The credential this check sent was replaced by a hub-observed write
        // while the provider was answering. The replacement is already saved;
        // the paced retry rereads the listing and checks it without saving
        // again. Clear any endpoint verdict: this endpoint did not move.
        setResult(null);
        setPhase("result");
        setError({ reason: "access-changed", message: ACCESS_CHANGED_ERROR });
        scheduleRetry(target.activeSource);
        return;
      }
      const response = safeCredentialTestResult(target.name, {
        provider: target.name,
        status: "endpoint_failure",
        message: "",
      });
      setResult(response);
      setPhase("result");
      setError({ reason: "check-failed", message: response.message });
      scheduleRetry(target.activeSource);
    }
  }

  async function refreshAndCheck(
    token: number,
    expectedSource?: string,
    targetName = name,
    contextBaseline: InstanceEntry | undefined = baseline,
  ) {
    // The source the acquisition produced belongs to the flow, not to a ref a
    // caller happened to set: a later manual retry reads it from here.
    acquisitionSource.current = expectedSource;
    setPhase("refreshing");
    setError(null);
    pendingRecovery.current = { expectedSource };
    let applied = false;
    try {
      applied = await credentialsStore.getState().fetchSelf();
      if (!current(token)) return;
      if (!applied) {
        applied = await credentialsStore.getState().fetchSelf();
        if (!current(token)) return;
      }
    } catch {
      if (!current(token)) return;
      setPhase("idle");
      setError({ reason: "refresh-failed", message: REFRESH_FAILED_ERROR });
      scheduleRetry(expectedSource);
      return;
    }
    const fresh = credentialsStore.getState();
    const target = findSetup(targetName);
    if (!applied || fresh.loading || fresh.error) {
      setPhase("idle");
      setError({ reason: "refresh-failed", message: REFRESH_FAILED_ERROR });
      scheduleRetry(expectedSource);
      return;
    }
    if (needsConfiguration(target)) {
      resetRetry();
      pendingRecovery.current = null;
      setPhase("idle");
      setError({
        reason: "needs-configuration",
        message: "This connection needs configuration before it can be checked. Open the full editor.",
      });
      return;
    }
    if (!target) {
      setPhase("idle");
      setError({ reason: "refresh-failed", message: REFRESH_FAILED_ERROR });
      scheduleRetry(expectedSource);
      return;
    }
    if (
      destination(contextBaseline) !== destination(target) ||
      target.activeSource !== (expectedSource ?? contextBaseline?.activeSource)
    ) {
      pendingRecovery.current = null;
      setReview({ previous: contextBaseline, current: target, expectedSource });
      setPhase("review");
      return;
    }
    await check(token, target);
  }
  // A retry re-runs the flow's own refresh-and-check, never the credential
  // mutation: the value on screen was already saved by the attempt that failed.
  retry.retryRunRef.current = refreshAndCheck;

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
    resetRetry();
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

  // Creating the connection is the add state's save: the row the card shows
  // afterwards is the one the listing holds, never an optimistic copy.
  async function createConnection() {
    if (writesRefused) return;
    const trimmedName = editors.newName.trim();
    const trimmedBaseUrl = editors.newBaseUrl.trim();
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
      Object.entries(editors.addVars)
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
    resetRetry();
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

  // Saving the endpoint row rewrites the destination the card shows and drops
  // the test result, which was taken against the old one.
  async function saveEndpoint() {
    if (mutationsBlocked) return;
    const next = editors.endpointDraft.trim();
    if (!row) return;
    if (!next) {
      setError({ reason: "endpoint-required", message: ENDPOINT_REQUIRED_ERROR });
      return;
    }
    if (next === editors.endpointSeed.trim()) {
      // Nothing the editor can see changed. Close it without writing the
      // sanitized display value back over the endpoint's hidden parts.
      discardEndpointEdit();
      setError(null);
      return;
    }
    const claim = editors.endpointClaim;
    if (!claim) return;
    const write = () =>
      writeFor(
        row.name,
        { name: row.name, baseUrl: next, expectedEndpointFingerprint: claim.fingerprint },
        { name: row.name, base: row.base || row.providerId, baseUrl: next },
      )();
    await saveClaimed(claim, row, write, closeEndpointEditor, "The endpoint could not be saved. Your value is kept.");
  }

  // The full editor is this card's own disclosure. Saving it is one edit with
  // every field, so the row the listing returns is the only source of truth.
  async function saveSettings() {
    if (mutationsBlocked) return;
    if (!row) return;
    const claim = editors.settingsClaim;
    if (!claim) return;
    const values = {
      protocol: editors.settingsDraft.protocol || undefined,
      surface: editors.settingsDraft.surface || undefined,
      apiKeyEnv: editors.settingsDraft.apiKeyEnv.trim() || undefined,
      credentialHeader: editors.settingsDraft.credentialHeader.trim() || undefined,
      codexClientVersion: editors.settingsDraft.codexClientVersion.trim() || undefined,
    };
    const editVars: Record<string, string> = {};
    for (const { key } of editors.settingsVarRows) {
      const varValue = (editors.settingsVars[key] ?? "").trim();
      if (varValue !== (editors.settingsVarsBaseline[key] ?? "").trim()) editVars[key] = varValue;
    }
    const createVars = Object.fromEntries(
      editors.settingsVarRows
        .map(({ key }) => [key, (editors.settingsVars[key] ?? "").trim()])
        .filter(([, varValue]) => varValue !== ""),
    );
    const write = () => {
      // A field the user changed from the opening baseline is theirs to write.
      const changed = (field: keyof SettingsDraft) =>
        !sameSetting(editors.settingsDraft[field], editors.settingsBaseline[field]);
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
    await saveClaimed(
      claim,
      row,
      write,
      editors.closeSettings,
      "The settings could not be saved. Your values are kept.",
    );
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
      if (editing === "endpoint") editors.setEndpointClaim(undefined);
      if (editors.settingsOpen) editors.anchorSettings(found, true);
      return;
    }
    // A settings write asserts the endpoint it was opened on; a moved row is
    // reviewed before anything is adopted.
    if (editors.settingsOpen && (await reviewMovedDestination(editors.settingsClaim, found, editors.closeSettings)))
      return;
    adoptBaseline(found);
    if (editing === "endpoint") {
      if (sameSetting(found.baseUrl ?? "", editors.endpointDraft)) {
        closeEndpointEditor();
      } else if (await reviewMovedDestination(editors.endpointClaim, found, closeEndpointEditor)) {
        return;
      } else {
        editors.setEndpointClaim(claimOf(found));
        editors.setEndpointSeed(found.baseUrl ?? "");
      }
    }
    if (editors.settingsOpen) {
      const confirmedSettings = settingsOf(found);
      const settingsMatch = SETTINGS_FIELDS.every((field) =>
        sameSetting(confirmedSettings[field], editors.settingsDraft[field]),
      );
      const varsMatch = editors.settingsVarRows.every(({ key }) =>
        sameSetting(found.vars?.[key] ?? "", editors.settingsVars[key] ?? ""),
      );
      if (settingsMatch && varsMatch) {
        editors.closeSettings();
      } else editors.anchorSettings(found, true);
    }
  }

  async function signIn() {
    if (confirmationOwed) return;
    resetRetry();
    pendingRecovery.current = null;
    const token = ++operation.current;
    setPhase("saving");
    setError(null);
    setResult(null);
    try {
      const editor = await startOAuthFlow(name, () => current(token));
      if (current(token)) {
        setOAuth(editor);
        setPhase("idle");
      }
    } catch (err) {
      if (current(token)) {
        setPhase("idle");
        if (isStaleListingRefusal(err)) {
          pendingRecovery.current = null;
          setError({ reason: "connection-replaced", message: CONNECTION_REPLACED_ERROR });
          void refreshListingAfterMutation();
          return;
        }
        pendingRecovery.current = null;
        setError({ reason: "sign-in-failed", message: "Sign-in could not be started. Try again." });
      }
    }
  }

  function closeOAuth() {
    pendingRecovery.current = null;
    operation.current += 1;
    setOAuth(null);
    setPhase("idle");
  }

  function signedIn() {
    setOAuth(null);
    // A completed sign-in has stored access just as a saved key does; its
    // dismissal wording and the retained access follow that fact even before
    // the check returns.
    setSaved(true);
    setStoredAccess(true);
    const token = ++operation.current;
    void refreshAndCheck(token, "oauth");
  }

  // The OAuth child confirms authorization before its first listing read. That
  // read is interruptible: a transport reconnect unmounts the child, so the
  // parent records the acquired source and its automatic-recovery ownership
  // here, before the read, rather than waiting for the child's success callback
  // that the unmount would drop.
  const oauthAuthorized = useCallback(() => {
    setSaved(true);
    setStoredAccess(true);
    acquisitionSource.current = "oauth";
    pendingRecovery.current = { expectedSource: "oauth" };
  }, []);
  const signedInRef = useRef(signedIn);
  signedInRef.current = signedIn;
  const completeOAuth = useCallback(() => signedInRef.current(), []);

  async function reloadCreated() {
    resetRetry();
    pendingRecovery.current = null;
    const token = ++operation.current;
    setPhase("refreshing");
    setError(null);
    let applied = false;
    try {
      applied = await credentialsStore.getState().fetch();
      if (!current(token)) return;
      if (!applied) {
        applied = await credentialsStore.getState().fetch();
        if (!current(token)) return;
      }
    } catch {
      if (!current(token)) return;
      setPhase("idle");
      setError({ reason: "reload-failed", message: RELOAD_FAILED_ERROR });
      return;
    }
    if (!current(token)) return;
    setPhase("idle");
    const state = credentialsStore.getState();
    const created = findSetup(name);
    if (!applied || state.loading || state.error || !created) {
      setError({ reason: "reload-failed", message: RELOAD_FAILED_ERROR });
    } else adoptBaseline(created);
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
        onCancel={closeOAuth}
        onAuthorized={oauthAuthorized}
        onSuccess={completeOAuth}
        onRestart={() => void signIn()}
      />
    );
  if (oauth?.kind === "oauth-redirect")
    return (
      <OAuthRedirectDialog
        key={oauth.flowId}
        name={oauth.name}
        flowId={oauth.flowId}
        authUrl={oauth.authUrl}
        onCancel={closeOAuth}
        onAuthorized={oauthAuthorized}
        onSuccess={completeOAuth}
        onRestart={() => void signIn()}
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

  const addFacts = (): ConnectionFact[] => [
    {
      label: "Name",
      htmlFor: "connection-name",
      value: (
        <Input
          id="connection-name"
          value={editors.newName}
          disabled={busy}
          fill
          onChange={(event) => {
            editors.setNewName(event.target.value);
            setError(null);
          }}
        />
      ),
    },
    {
      label: "Endpoint URL",
      htmlFor: "connection-endpoint",
      value: (
        <div className={styles.mono}>
          <Input
            id="connection-endpoint"
            placeholder="https://…/v1"
            value={editors.newBaseUrl}
            disabled={busy}
            fill
            onChange={(event) => {
              const next = event.target.value;
              if (next.trim() !== editors.newBaseUrl.trim() && value.trim()) {
                dropDraft();
                editors.setCredentialCleared(true);
              }
              editors.setNewBaseUrl(next);
              setError(null);
            }}
          />
        </div>
      ),
    },
    ...editors.addVarRows.map(({ key, label }) => ({
      label,
      htmlFor: `connection-var-${key}`,
      value: (
        <Input
          id={`connection-var-${key}`}
          value={editors.addVars[key] ?? ""}
          disabled={busy}
          fill
          onChange={(event) => {
            editors.setAddVars((currentVars) => ({ ...currentVars, [key]: event.target.value }));
            setError(null);
          }}
        />
      ),
    })),
    {
      label: json ? "Credential JSON" : "API key",
      htmlFor: "provider-credential",
      value: (
        <Input
          id="provider-credential"
          type="password"
          autoComplete="off"
          required={required}
          disabled={busy || !editors.newBaseUrl.trim()}
          fill
          aria-describedby={missingCredential ? "provider-credential-error" : undefined}
          value={value}
          onChange={(event) => changeValue(event.target.value)}
        />
      ),
      help: editors.credentialCleared
        ? "The endpoint changed. Enter a credential for this URL or leave it empty to use host access."
        : "Optional. Leave it empty to use the key this host resolves.",
      notice: missingCredential ? (
        <InlineNotice tone="danger" id="provider-credential-error">
          Enter a credential, or use this host&apos;s access.
        </InlineNotice>
      ) : undefined,
    },
  ];

  const savedFacts = (): ConnectionFact[] => [
    {
      label: "Endpoint",
      value:
        editing === "endpoint" ? (
          <div className={styles.mono}>
            <Input
              id="connection-endpoint"
              aria-label="Endpoint URL"
              value={editors.endpointDraft}
              disabled={busy}
              fill
              onChange={(event) => editors.setEndpointDraft(event.target.value)}
            />
          </div>
        ) : (
          <span className={styles.monoValue}>{row?.baseUrl}</span>
        ),
      help:
        endpointChanged && row?.activeSource && row.activeSource !== "none"
          ? "After saving, requests to this URL may include your current credential. Check that you trust this destination."
          : undefined,
      actions:
        editing === "endpoint" ? (
          <Button variant="quiet" size="xs" disabled={busy} onClick={discardEndpointEdit}>
            {endpointChanged ? "Discard edit" : "Cancel edit"}
          </Button>
        ) : (
          <Button
            variant="quiet"
            size="xs"
            disabled={instanceEditsBlocked}
            onClick={() => {
              editors.openEndpointEditor(row);
              setEditing("endpoint");
              setError(null);
            }}
          >
            Edit
          </Button>
        ),
    },
    ...(storedMode
      ? [
          {
            label: json ? "Credential JSON" : "API key",
            htmlFor: editing === "key" ? "provider-credential" : undefined,
            value:
              editing === "key" ? (
                <Input
                  id="provider-credential"
                  type="password"
                  autoComplete="off"
                  required={required}
                  disabled={busy}
                  fill
                  aria-describedby={missingCredential ? "provider-credential-error" : undefined}
                  value={value}
                  onChange={(event) => changeValue(event.target.value)}
                />
              ) : (
                <span data-testid={saved || host ? "credential-saved" : undefined}>
                  {saved || host ? (host ? "Host access" : credentialValue(row)) : "Not set"}
                </span>
              ),
            help:
              editing === "key" ? (
                <>
                  {result || saved ? "The old key stops working when this saves. " : ""}
                  Or{" "}
                  <Button
                    variant="link"
                    disabled={busy}
                    onClick={() => {
                      retireForIntentChange();
                      acquisitionSource.current = undefined;
                      setHost(true);
                      changeValue("");
                      setResult(null);
                      setReview(null);
                      setPhase("idle");
                      setError(null);
                    }}
                  >
                    use this host&apos;s access instead
                  </Button>
                  .
                  {host && (
                    <>
                      <br />
                      This connection will use whatever the host resolves. Authentication stays on.
                    </>
                  )}
                </>
              ) : endpointChanged ? (
                "Save or discard your endpoint edit before entering credentials."
              ) : undefined,
            notice: missingCredential ? (
              <InlineNotice tone="danger" id="provider-credential-error">
                Enter a credential, or use this host&apos;s access.
              </InlineNotice>
            ) : undefined,
            actions:
              editing === "key" ? (
                <Button
                  variant="quiet"
                  size="xs"
                  disabled={busy}
                  onClick={() => {
                    setEditing(null);
                    setHost(false);
                    changeValue("");
                    const stored = savedFor(row, false);
                    acquisitionSource.current = stored ? "store" : undefined;
                    setSavedAccess(stored);
                  }}
                >
                  Cancel edit
                </Button>
              ) : (
                <Button
                  variant="quiet"
                  size="xs"
                  disabled={busy || endpointChanged}
                  onClick={() => {
                    if (editing === "endpoint") closeEndpointEditor();
                    setEditing("key");
                    setError(null);
                    document.getElementById("provider-credential")?.focus();
                  }}
                >
                  {saved || host ? "Replace" : "Add key"}
                </Button>
              ),
          },
        ]
      : []),
    {
      label: "Status",
      value: (
        <span role="status" data-state={result?.status}>
          {status.row}
        </span>
      ),
    },
  ];

  const facts = adding ? addFacts() : savedFacts();
  // The footer's primary action. A check the host could not verify offers to
  // continue, except for Copilot setup, whose roster requirement gives it no
  // unverified completion. A verified account with no usable models is not an
  // unverified check and offers no bypass either. While waiting on a
  // destination review (and not editing the endpoint), the review card owns
  // the single primary action.
  let primaryAction: ReactNode = null;
  if (result?.status === "unsupported" && editing !== "endpoint") {
    if (!unverifiedCompletionBlocked) {
      primaryAction = (
        <Button
          data-action="continue-unverified"
          variant="secondary"
          disabled={busy}
          onClick={() => leave(() => onConnected(name))}
        >
          Continue without verification
        </Button>
      );
    }
  } else if (!review || editing === "endpoint") {
    primaryAction = (
      <Button
        type="submit"
        form="provider-connection-form"
        disabled={busy || unavailable || ((adding || editing === "endpoint") && writesRefused)}
      >
        {primaryLabel}
      </Button>
    );
  }

  return (
    <ResponsiveModal
      open
      onClose={() => leave(onClose)}
      title={adding ? "New connection" : row?.implicit === false ? name : providerLabel}
      footer={
        <>
          <Button variant="quiet" disabled={endpointChanged} onClick={() => leave(onChange)}>
            Change provider
          </Button>
          <Button variant="quiet" onClick={() => leave(onClose)}>
            {storedAccess ? "Close, access stays saved" : "Cancel"}
          </Button>
          {confirmationOwed ? (
            <Button disabled={busy} onClick={() => void reloadConfirmation()}>
              Reload connection
            </Button>
          ) : (
            primaryAction
          )}
        </>
      }
    >
      <form
        id="provider-connection-form"
        className={styles.body}
        noValidate
        onSubmit={(event) => {
          event.preventDefault();
          if (editing === "endpoint") void saveEndpoint();
          else void submit();
        }}
        onKeyDown={(event) => {
          if (event.key !== "Enter" || event.defaultPrevented) return;
          // Composition Enter confirms text, not a card save.
          if (isIMECompositionKeydown(event.nativeEvent)) return;
          const target = event.target;
          // Enter belongs to the editable field it was pressed in. A summary,
          // link, or button is a native control: intercepting it here would
          // submit the card (and could start a provider check) instead of
          // opening settings or following the link.
          if (!(target instanceof HTMLElement) || !isTextEntryTarget(target)) return;
          event.preventDefault();
          if (editing === "endpoint" && target.id === "connection-endpoint") {
            void saveEndpoint();
            return;
          }
          // Enter belongs to the editor that has focus. A settings field must
          // save the settings it was typed into, not submit a check of the
          // configuration still on the wire.
          if (target.closest("[data-settings-editor]")) {
            void saveSettings();
            return;
          }
          void submit();
        }}
      >
        <div className={styles.cardHead}>
          <span className={styles.providerName}>{providerLabel}</span>
          <Chip tone={status.tone} kind="connection-status">
            {status.label}
          </Chip>
        </div>

        <ConnectionFacts data-testid="connection-facts" rows={facts} />
        {writesRefused && (
          <p className={styles.note} data-state="writes-refused">
            Provider settings are read-only. Repair the host configuration to add or edit a connection.
          </p>
        )}

        {json && editing !== "key" && (
          <p className={styles.note}>
            Paste a service-account key or application_default_credentials.json. Existing Application Default
            Credentials can also be checked without replacing them.
          </p>
        )}

        {/* While an automatic retry for saved access or a destination review is
            pending, another acquisition is not what the flow needs: the card is
            waiting on recovery or explicit review first. */}
        {modes.includes("oauth") && !busy && !retry.retryScheduled && !review && (
          <Button disabled={busy || unavailable || confirmationOwed || endpointChanged} onClick={() => void signIn()}>
            Sign in
          </Button>
        )}
        {presentation?.keyUrl && modes.includes("apiKey") && (
          <OpenButton href={presentation.keyUrl} word="Get an API key" />
        )}
        {presentation?.billing && (
          <p className={styles.note} data-testid="billing-note">
            {presentation.billing}
          </p>
        )}

        {review && (
          <AccessReviewPanel
            review={review}
            unavailable={unavailable}
            confirmationOwed={confirmationOwed}
            onUseReviewedAccess={(target) => {
              acquisitionSource.current = target.activeSource;
              adoptBaseline(target);
              void check(++operation.current, target);
            }}
          />
        )}

        {configured && needsConfiguration(row) && (
          <div className={styles.noticeRow} data-testid="connection-configured">
            <InlineNotice
              tone="neutral"
              action={
                <Button variant="secondary" size="sm" disabled={busy} onClick={() => void reloadCreated()}>
                  Reload
                </Button>
              }
            >
              Settings were saved, but this connection is not ready.
            </InlineNotice>
          </div>
        )}

        {error && (
          <InlineNotice tone="danger" tabIndex={-1} ref={errorRef} data-reason={error.reason}>
            {error.message}
          </InlineNotice>
        )}
        {retry.retryScheduled && storedAccess && (
          <InlineNotice live="status" data-retry="scheduled">
            Access is saved. An automatic retry is scheduled; you can also retry now.
          </InlineNotice>
        )}
        {connection !== "ready" && (
          <p role="status" data-state="reconnecting">
            Waiting for the Evener host to reconnect.
          </p>
        )}

        {!adding && (
          <ConnectionSettingsDisclosure
            open={editors.settingsOpen}
            onOpenChange={(open) => {
              if (open) {
                editors.anchorSettings(row);
              } else editors.setSettingsClaim(undefined);
              editors.setSettingsOpen(open);
            }}
            data-testid="connection-settings"
            fields={
              editors.settingsOpen
                ? connectionSettingsFields({
                    idPrefix: "connection",
                    variableRows: editors.settingsVarRows,
                    values: {
                      vars: editors.settingsVars,
                      ...editors.settingsDraft,
                      codexClientVersion:
                        row?.auth === CODEX_AUTH_SCHEME ? editors.settingsDraft.codexClientVersion : undefined,
                    },
                    disabled: instanceEditsBlocked,
                    copy: {
                      apiKeyEnvLabel: "API key env",
                      credentialHeaderPlaceholder: "Authorization=Bearer $VAR or $(get-token)",
                    },
                    onVariableChange: (key, next) =>
                      editors.setSettingsVars((currentVars) => ({ ...currentVars, [key]: next })),
                    onFieldChange: (field, next) =>
                      editors.setSettingsDraft((currentDraft) => ({ ...currentDraft, [field]: next })),
                  })
                : []
            }
            actions={
              <>
                <Button variant="quiet" size="sm" disabled={busy} onClick={() => leave(onOpenSettings)}>
                  Manage all connections
                </Button>
                <Button variant="secondary" size="sm" disabled={mutationsBlocked} onClick={() => void saveSettings()}>
                  Save settings
                </Button>
              </>
            }
          />
        )}
      </form>
    </ResponsiveModal>
  );
}
