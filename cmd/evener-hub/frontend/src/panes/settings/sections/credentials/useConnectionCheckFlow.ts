import type { AuthTestResponse, InstanceEntry } from "@evener/appwire-client";
import {
  CONNECTION_REPLACED_ERROR,
  FINGERPRINT_UNAVAILABLE_TEST_MESSAGE,
  fingerprintUnavailable,
  safeCredentialTestResult,
} from "@evener/appwire-client";
import { type MutableRefObject, useCallback, useEffect, useRef, useState } from "react";
import { connectionStore } from "../../../../stores/connection";
import { credentialsStore, foreignListingChange, isStaleListingRefusal } from "../../../../stores/credentials";
import type { FormError } from "./formError";
import { type OAuthEditor, startOAuthFlow } from "./oauthFlow";
import {
  ACCESS_CHANGED_ERROR,
  CHANGED_ERROR,
  type ConnectionErrorReason,
  claimEndpointMoved,
  claimHolds,
  type DestinationClaim,
  destination,
  destinationChangeError,
  ENDPOINT_MOVED_ERROR,
  findSetup,
  findSetupIn,
  isAccessChangedConflict,
  needsConfiguration,
  type PendingReview,
  type Phase,
  REFRESH_FAILED_ERROR,
  RELOAD_FAILED_ERROR,
  RETRY_DELAYS_MS,
  selectionIdentity,
} from "./providerConnectionModel";
import { refreshListingAfterMutation } from "./reconcileListing";

export interface ConnectionCheckFlowParams {
  name: string;
  baseline: InstanceEntry | undefined;
  oauth: OAuthEditor | null;
  review: PendingReview | null;
  confirmationOwed: boolean;
  active: MutableRefObject<boolean>;
  phaseRef: MutableRefObject<Phase>;
  operation: MutableRefObject<number>;
  retryAttempt: MutableRefObject<number>;
  pendingRecovery: MutableRefObject<{ expectedSource?: string } | null>;
  acquisitionSource: MutableRefObject<string | undefined>;
  onConnectedRef: MutableRefObject<(name?: string) => void>;
  draftClaim: MutableRefObject<DestinationClaim | undefined>;
  confirmedStore: MutableRefObject<DestinationClaim | undefined>;
  selfMutation: MutableRefObject<boolean>;
  adoptBaselineRef: MutableRefObject<(next: InstanceEntry | undefined) => void>;
  setPhaseState: (next: Phase) => void;
  setError: (next: FormError<ConnectionErrorReason> | null) => void;
  setResult: (next: AuthTestResponse | null) => void;
  setReview: (next: PendingReview | null) => void;
  setOAuth: (next: OAuthEditor | null) => void;
  setConfigured: (next: boolean) => void;
  setSaved: (next: boolean) => void;
  setStoredAccess: (next: boolean) => void;
  changeValue: (next: string) => void;
  adoptBaseline: (next: InstanceEntry | undefined) => void;
}

export function useConnectionCheckFlow(params: ConnectionCheckFlowParams) {
  const {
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
  } = params;

  // One retry timer owned by this flow. The attempt count paces it; both are
  // cleared whenever the flow leaves, its target moves, or the outcome is
  // terminal.
  const retryTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  // Mirrors whether retryTimer is armed, for presentation only: a ref change
  // does not re-render. Cleared whenever the timer is cleared or fires.
  const [retryScheduled, setRetryScheduled] = useState(false);
  const retryRunRef = useRef<((token: number, expectedSource?: string) => Promise<void>) | null>(null);
  // What the in-flight (or completed) check was taken against: the selected
  // row's destination and access identity at the moment check() began. An
  // acquisition's own confirmed revision becomes that anchor; a later listing
  // transition that moves it retires the check, whichever mark its read
  // carries.
  const checkAnchor = useRef<string | null>(null);

  const setPhase = useCallback(
    (next: Phase) => {
      phaseRef.current = next;
      setPhaseState(next);
    },
    [phaseRef, setPhaseState],
  );

  const clearRetry = useCallback(() => {
    if (retryTimer.current !== null) {
      clearTimeout(retryTimer.current);
      retryTimer.current = null;
    }
    setRetryScheduled(false);
  }, []);

  useEffect(() => () => clearRetry(), [clearRetry]);

  const scheduleRetryRef = useRef<(expectedSource?: string) => void>(() => {});
  const scheduleRetry = useCallback(
    (expectedSource?: string) => {
      if (!active.current) return;
      clearRetry();
      const delay = RETRY_DELAYS_MS[Math.min(retryAttempt.current, RETRY_DELAYS_MS.length - 1)] ?? 15000;
      retryAttempt.current += 1;
      setRetryScheduled(true);
      retryTimer.current = setTimeout(() => {
        retryTimer.current = null;
        setRetryScheduled(false);
        if (!active.current) return;
        // A retry that comes due during a reconnect waits for the recovered
        // connection instead of spending its attempt on a request that cannot
        // land; transport recovery is what re-anchors the next read.
        if (connectionStore.getState().state !== "ready") {
          scheduleRetryRef.current(expectedSource);
          return;
        }
        // Every earlier attempt is obsolete, so the retry starts a fresh
        // operation and re-reads the listing before it contacts the provider.
        const next = ++operation.current;
        void retryRunRef.current?.(next, expectedSource);
      }, delay);
    },
    [active, clearRetry, operation, retryAttempt],
  );
  scheduleRetryRef.current = scheduleRetry;

  const invalidate = useCallback(
    (clearScheduled = true) => {
      if (clearScheduled) {
        clearRetry();
        retryAttempt.current = 0;
        pendingRecovery.current = null;
      }
      operation.current += 1;
      setPhase("idle");
      setResult(null);
      setReview(null);
      setOAuth(null);
      setError({ reason: "changed", message: CHANGED_ERROR });
    },
    [clearRetry, operation, pendingRecovery, retryAttempt, setError, setOAuth, setPhase, setResult, setReview],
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
        if (
          current.state === "ready" &&
          (replacement || recovered) &&
          pendingRecovery.current !== null &&
          retryTimer.current === null
        ) {
          retryAttempt.current = 0;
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
  }, [
    invalidate,
    oauth,
    name,
    baseline,
    review,
    scheduleRetry,
    adoptBaselineRef,
    confirmedStore,
    draftClaim,
    pendingRecovery,
    phaseRef,
    retryAttempt,
    selfMutation,
    setConfigured,
  ]);

  // A user-intent change away from the checked connection retires every
  // automatic read for it; the replacement editor or access mode owns what
  // happens next.
  function retireForIntentChange() {
    clearRetry();
    retryAttempt.current = 0;
    pendingRecovery.current = null;
    operation.current += 1;
  }

  function current(token: number) {
    return active.current && operation.current === token && connectionStore.getState().state === "ready";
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
    row: InstanceEntry,
    closeEditor: () => void,
  ): Promise<boolean> {
    if (claim === undefined || !claimEndpointMoved(claim, row)) return false;
    closeEditor();
    await recoverChangedEndpoint({ reason: "endpoint-changed", message: ENDPOINT_MOVED_ERROR });
    return true;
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
      clearRetry();
      retryAttempt.current = 0;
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
  retryRunRef.current = refreshAndCheck;

  async function signIn() {
    if (confirmationOwed) return;
    clearRetry();
    retryAttempt.current = 0;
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
  }, [acquisitionSource, pendingRecovery, setSaved, setStoredAccess]);

  const signedInRef = useRef(signedIn);
  signedInRef.current = signedIn;
  const completeOAuth = useCallback(() => signedInRef.current(), []);

  async function reloadCreated() {
    clearRetry();
    retryAttempt.current = 0;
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

  return {
    retryScheduled,
    setPhase,
    clearRetry,
    retireForIntentChange,
    current,
    recoverChangedEndpoint,
    reviewMovedDestination,
    check,
    refreshAndCheck,
    signIn,
    closeOAuth,
    oauthAuthorized,
    completeOAuth,
    reloadCreated,
  };
}
