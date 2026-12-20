// oauthDialogs.tsx: the 2 OAuth continuation editors (parity-m7-settings.md
// §7g/§7h), opened by CredentialsSection's shared "Sign in…"/"Refresh OAuth"
// handler depending on whether evener/auth/device/start signals `fallback`.
//
// DeviceCodeDialog owns its own poll loop entirely internally (a single
// effect keyed by flowId, cleaned up on unmount) rather than a module-level
// timer the legacy uses - CredentialsSection renders this dialog with
// `key={flowId}` so a brand-new flow always gets a fresh mount (and the
// previous flow's effect cleanup already ran, cancelling its timer) before
// this one starts - the same safety property the legacy's own per-tick
// "is openEditor still this exact flow" staleness check exists for, via
// React's own idiomatic mechanism instead of a hand-rolled flag.

import type { AuthDevicePollResponse } from "@evener/appwire-client";
import { CONNECTION_REPLACED_ERROR, errorText } from "@evener/appwire-client";
import { type FormEvent, useEffect, useRef, useState } from "react";
import { openInNewTab } from "../../../../shell/openInNewTab";
import { credentialsStore, devicePollOnHost, fetchHost, isStaleListingRefusal } from "../../../../stores/credentials";
import { Button, CopyButton, Dialog, FormRow, Input, OpenButton, useFocusRehome, useToasts } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import styles from "./oauthDialogs.module.css";
import { refreshListingAfterMutation } from "./reconcileListing";
import { useEditorLifetime } from "./useEditorLifetime";

const CLASS = {
  body: requireClass(styles.body, "oauthDialogs.module.css", "body"),
  help: requireClass(styles.help, "oauthDialogs.module.css", "help"),
  actions: requireClass(styles.actions, "oauthDialogs.module.css", "actions"),
  code: requireClass(styles.code, "oauthDialogs.module.css", "code"),
  status: requireClass(styles.status, "oauthDialogs.module.css", "status"),
  url: requireClass(styles.url, "oauthDialogs.module.css", "url"),
};

const RESTARTED_ERROR = "This sign-in could not be checked against its endpoint — start again.";

export type RedirectFormOutcome = "done" | "restart";

export interface OAuthRedirectFormProps {
  name: string;
  authUrl: string;
  /** The redirect URL field's id, distinct for each caller's dialog. */
  redirectUrlId: string;
  openLabel: string;
  submitAction?: string;
  cancelAction?: string;
  autoComplete?: string;
  /** Completes the sign-in with the pasted URL. Resolve "restart" when the hub
   * discarded the flow unchecked; throw on failure. */
  onSubmit: (redirectUrl: string, isActive: () => boolean) => Promise<RedirectFormOutcome>;
  /** Maps a submit failure to the inline error, or null when the caller
   * already handled it. */
  onError: (err: unknown, isActive: () => boolean) => string | null;
  onRestart: () => void;
  onCancel: () => void;
  onSuccess?: () => void;
  /** Locks Cancel and dialog dismissal while completion is in flight, so a
   * provider sign-in cannot be dismissed between saving credentials and
   * reporting the completed authorization. */
  disableCancelWhileBusy?: boolean;
}

/** The browser-redirect flow's paste-back editor: shared by Settings sign-in
 * callers, each supplying its own completion and error mapping. */
export function OAuthRedirectForm({
  name,
  authUrl,
  redirectUrlId,
  openLabel,
  submitAction,
  cancelAction,
  autoComplete,
  onSubmit,
  onError,
  onRestart,
  onCancel,
  onSuccess,
  disableCancelWhileBusy,
}: OAuthRedirectFormProps) {
  const [value, setValue] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  // True once the hub discarded this flow unchecked: Finish would resubmit a
  // flow that no longer exists, so the editor offers Start again instead.
  const [discarded, setDiscarded] = useState(false);
  const submitting = useRef(false);
  const active = useEditorLifetime();
  const formRef = useRef<HTMLFormElement>(null);
  useFocusRehome(formRef);
  const cancelLocked = disableCancelWhileBusy === true && busy;

  async function handleSubmit(event: FormEvent<HTMLFormElement>): Promise<void> {
    event.preventDefault();
    if (submitting.current) return;
    const trimmed = value.trim();
    if (!trimmed) {
      onCancel(); // empty submit silently cancels, no RPC - matches Set-key's identical rule
      return;
    }
    submitting.current = true;
    setBusy(true);
    setError(null);
    try {
      const outcome = await onSubmit(trimmed, () => active.current);
      if (!active.current) return;
      if (outcome === "restart") {
        setDiscarded(true);
        setError(RESTARTED_ERROR);
        onRestart();
        return;
      }
      onSuccess?.();
    } catch (err) {
      if (!active.current) return;
      const message = onError(err, () => active.current);
      if (message !== null) setError(message);
    } finally {
      submitting.current = false;
      if (active.current) setBusy(false);
    }
  }

  return (
    <Dialog
      open
      onClose={() => {
        if (!cancelLocked) onCancel();
      }}
      title={`Sign in to ${name}`}
    >
      <form ref={formRef} className={CLASS.body} onSubmit={(event) => void handleSubmit(event)}>
        <p className={CLASS.help}>
          Authorize in browser, then paste the full redirect URL back here.{" "}
          <OpenButton href={authUrl} word={openLabel} />
        </p>
        <FormRow label="Redirect URL" htmlFor={redirectUrlId} error={error ?? undefined}>
          <Input
            id={redirectUrlId}
            value={value}
            onChange={(event) => setValue(event.target.value)}
            placeholder="https://…"
            disabled={busy || discarded}
            autoComplete={autoComplete}
          />
        </FormRow>
        <div className={CLASS.actions}>
          {discarded ? (
            <Button type="button" onClick={onRestart}>
              Start again
            </Button>
          ) : (
            <Button type="submit" data-action={submitAction} disabled={busy}>
              Finish
            </Button>
          )}
          <Button type="button" variant="quiet" data-action={cancelAction} disabled={cancelLocked} onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </form>
    </Dialog>
  );
}

export interface OAuthRedirectDialogProps {
  name: string;
  flowId: string;
  authUrl: string;
  onCancel: () => void;
  /** Called once authorization is confirmed and before the interruptible
   * listing reconciliation: a guided parent records the acquired source and
   * its recovery ownership here, so a transport change during that read does
   * not lose the handoff. Shared Settings callers omit it. */
  onAuthorized?: () => void;
  onSuccess: () => void;
  /** Starts the sign-in again. The hub calls for it when it discarded the flow
   * unchecked, which saved nothing. */
  onRestart: () => void;
}

/** The browser-redirect fallback flow's paste-back editor. */
export function OAuthRedirectDialog({
  name,
  flowId,
  authUrl,
  onCancel,
  onAuthorized,
  onSuccess,
  onRestart,
}: OAuthRedirectDialogProps) {
  const toast = useToasts();

  return (
    <OAuthRedirectForm
      name={name}
      authUrl={authUrl}
      redirectUrlId="oauth-redirect-url"
      openLabel="Re-open authorize URL"
      onSubmit={async (redirectUrl, isActive) => {
        const completed = await credentialsStore.getState().loginComplete(name, flowId, redirectUrl);
        if (!isActive()) return "done";
        if (completed.restart === true) {
          // Nothing was saved. The error stays up if the replacement start is
          // refused and this editor remains.
          return "restart";
        }
        onAuthorized?.();
        await refreshListingAfterMutation();
        if (!isActive()) return "done";
        toast.push("success", `Signed in to ${name}`);
        return "done";
      }}
      onError={(err, isActive) => {
        if (!isActive()) return null;
        // A completion the store refused because the listing on screen belongs
        // to a replaced connection (requireWritableClient): the flow this
        // editor is completing was started on the connection that is gone, so
        // nothing was sent. The pasted URL is not a secret and is kept, so
        // Finish is the retry once this connection's listing lands; what it
        // must not do is show the store's own words or report a failed sign-in.
        if (isStaleListingRefusal(err)) {
          toast.push("warning", CONNECTION_REPLACED_ERROR);
          void credentialsStore
            .getState()
            .fetch()
            .catch(() => {});
          return CONNECTION_REPLACED_ERROR;
        }
        const message = errorText(err);
        toast.push("error", `Sign-in failed: ${message}`);
        return message;
      }}
      onRestart={onRestart}
      onCancel={onCancel}
      onSuccess={onSuccess}
      disableCancelWhileBusy
    />
  );
}

export interface DeviceCodeDialogProps {
  name: string;
  /** The provider this flow signs in to, when the caller knows it. Shared
   * Settings callers name only the instance, so the listing resolves it. */
  provider?: string;
  flowId: string;
  userCode: string;
  verificationUrl: string;
  intervalSeconds: number;
  /** When set, this dialog signs in an instance ON that remote host: it polls
   * through evener/host/request (component 07d), refreshes THAT host's own
   * listing, and shows the verification URL as text so the user can complete it
   * from any device (there is no browser on the host). Absent - the controller's
   * own listing - this is exactly today's dialog, using the credential store's
   * plain devicePoll. */
  host?: string;
  onCancel: () => void;
  /** See OAuthRedirectDialogProps.onAuthorized. */
  onAuthorized?: () => void;
  onSuccess: () => void;
  /** "Start again" - re-runs the same start-flow handler CredentialsSection
   * uses for the row's own "Sign in…" button. */
  onRestart: () => void;
}

/** The device-code flow's editor: shows the code to copy, polls for
 * authorization, and offers Start again once expired/errored. */
export function DeviceCodeDialog({
  name,
  provider,
  flowId,
  userCode,
  verificationUrl,
  intervalSeconds,
  host,
  onCancel,
  onAuthorized,
  onSuccess,
  onRestart,
}: DeviceCodeDialogProps) {
  const [copied, setCopied] = useState(false);
  const [copyFailed, setCopyFailed] = useState(false);
  const [expired, setExpired] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // True while this connection's listing is what the store is waiting for: the
  // poll is being refused, not answered, and the status line says so.
  const [waitingForConnection, setWaitingForConnection] = useState(false);
  const toast = useToasts();
  const active = useEditorLifetime();
  // The poll loop restarts the flow from inside its effect, and callers pass
  // onRestart as an inline closure: reading it through a ref keeps a parent
  // re-render from restarting the poll timer.
  const onRestartRef = useRef(onRestart);
  onRestartRef.current = onRestart;
  // A device flow signs in to one provider, and the dialog's copy has to name
  // that provider rather than one fixed vendor. A remote host's listing is not
  // this client's, so its dialog resolves nothing from the local listing; the
  // host itself is already named in the title and help.
  const providerLabel = provider ?? providerFromListing(name, host === undefined);

  useEffect(() => {
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    // The refusal clears when a listing this connection read is applied, and the
    // usual one is the reconnect's own restore read. One ask is not enough: that
    // read can fail too (the connection dropped again while it was in flight),
    // and a latch that never re-asks would leave every later tick refused with
    // nothing on screen to say so. The in-flight flag keeps a slow read from
    // being asked for twice; the next refused tick asks again.
    let askInFlight = false;
    const delayMs = Math.max(1, intervalSeconds || 5) * 1000;
    // Which hub this flow is driven against: the selected remote host through
    // evener/host/request (component 07d), or this hub's own credential store.
    // Both are the same two RPCs - only the address differs - so the poll loop,
    // its cadence, and its stop conditions stay one implementation.
    const pollOnce = (id: string): Promise<AuthDevicePollResponse> =>
      host === undefined ? credentialsStore.getState().devicePoll(name, id) : devicePollOnHost(host, name, id);

    async function tick(): Promise<void> {
      let resp: AuthDevicePollResponse;
      try {
        resp = await pollOnce(flowId);
      } catch (err) {
        // A poll the store refused because the rows it read on screen belong to
        // a replaced connection (requireWritableClient) is not a poll outcome:
        // the flow lives on the hub, not in this client, and the refusal is the
        // store holding the client back until the replacement's own listing
        // lands. Retry on the normal cadence - the auth state the hub reports
        // once the listing is back is the authority on whether the flow
        // survived - rather than ending a flow that may still be authorizable
        // with "Start again".
        if (isStaleListingRefusal(err)) {
          if (!askInFlight) {
            askInFlight = true;
            void credentialsStore
              .getState()
              .fetch()
              .catch(() => {})
              .finally(() => {
                askInFlight = false;
              });
          }
          // The wait is named rather than silent: the poll keeps retrying, but
          // "Waiting for you to authorize…" would claim the hub is being polled
          // when this client cannot reach it yet.
          if (!cancelled) setWaitingForConnection(true);
          if (!cancelled && active.current) timer = setTimeout(() => void tick(), delayMs);
          return;
        }
        // Mirrors the verified legacy behavior exactly (templates/partials/
        // credentials.html:83-89): a poll-request error attaches its message
        // and does NOT reschedule - polling stops here, same as "expired".
        if (!cancelled) setError(errorText(err));
        return;
      }
      if (cancelled || !active.current) return;
      // The hub answered, so this client is polling the connection again and
      // the status line goes back to what the flow itself is doing.
      setWaitingForConnection(false);
      if (resp.state === "authorized") {
        // The authorization is confirmed before this read: hand ownership over
        // first so a reconnect during the read cannot lose the completion.
        onAuthorized?.();
        // The listing that proves the sign-in is the one belonging to the hub
        // that ran the flow: the remote host's own partition, never this hub's.
        if (host === undefined) {
          await refreshListingAfterMutation();
        } else {
          await fetchHost(host);
        }
        if (cancelled || !active.current) return;
        toast.push("success", host === undefined ? `Signed in to ${name}` : `Signed in to ${name} on ${host}`);
        onSuccess();
        return;
      }
      if (resp.state === "expired") {
        setExpired(true);
        setError("Code expired — start again.");
        return;
      }
      if (resp.state === "restart") {
        // The hub could not check this flow against its endpoint and discarded
        // it without saving anything: begin a fresh flow instead of waiting.
        // The dialog ends like an expired code, so a refused replacement start
        // leaves Start again rather than a poll that never comes.
        setExpired(true);
        setError(RESTARTED_ERROR);
        onRestartRef.current();
        return;
      }
      timer = setTimeout(() => void tick(), delayMs);
    }

    timer = setTimeout(() => void tick(), delayMs);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
    // onSuccess/toast.push depended on honestly (not suppressed): both are
    // genuinely stable references in this app (onSuccess is a useCallback'd
    // closeEditor at the one real call site, CredentialsSection.tsx; toast.push
    // is useToasts()'s own re-export of a module-level function) - an unstable
    // caller-supplied onSuccess WOULD restart this poll's timer on every
    // parent re-render, which is the actual bug this dependency list guards
    // against, not just a lint nicety.
  }, [name, flowId, intervalSeconds, host, onAuthorized, onSuccess, toast.push, active]);

  function handleOpenVerificationUrl(): void {
    try {
      openInNewTab(verificationUrl);
    } catch (err) {
      // openInNewTab refuses a verification URL that does not parse or is not
      // http(s) by throwing - the loud refusal is what keeps a hostile
      // `javascript:` URL from running in this origin (shell/openInNewTab.ts).
      // React never hands an event-handler throw to an error boundary, so
      // without this catch the refusal would leave a button that silently
      // does nothing; the toast is what makes it visible to the user.
      toast.push("error", `Couldn't open the verification page: ${errorText(err)}`);
    }
  }

  const done = expired || error !== null;
  // What the status line reports, as its data-state: the code expired, the
  // poll failed, the poll waits on this connection's listing, the copy failed,
  // or the flow waits on the user to authorize.
  const status = expired
    ? "expired"
    : error !== null
      ? "error"
      : waitingForConnection
        ? "waiting-for-connection"
        : copyFailed
          ? "copy-failed"
          : "waiting-for-authorization";
  const statusText =
    error ??
    (waitingForConnection
      ? "Waiting for the connection to be restored…"
      : copyFailed
        ? "Couldn't copy automatically — select the code above and copy it, then continue."
        : "Waiting for you to authorize…");

  // A remote-host flow names the host, a resolved provider names itself, and
  // without one the copy stays generic.
  let helpText: string;
  if (host !== undefined) {
    helpText = `Copy this code, then open the verification URL below on any device and paste it to authorize the sign-in to ${name} on ${host}:`;
  } else if (providerLabel === undefined) {
    helpText = "Copy this code, then open the verification page and paste it to authorize:";
  } else {
    helpText = `Copy this code, then continue to ${providerLabel} and paste it to authorize:`;
  }

  return (
    <Dialog open onClose={onCancel} title={host === undefined ? `Sign in to ${name}` : `Sign in to ${name} on ${host}`}>
      <div className={CLASS.body}>
        <p className={CLASS.help}>{helpText}</p>
        <p className={CLASS.code}>{userCode}</p>
        {/* The URL as text, not only behind the button: the sign-in happens on a
            machine that is not this one, and the user has to be able to read or
            copy the address to reach it from wherever they are. */}
        {host !== undefined && <p className={CLASS.url}>{verificationUrl}</p>}
        <p className={CLASS.status} role="status" aria-live="polite" data-state={status}>
          {statusText}
        </p>
        <div className={CLASS.actions}>
          {done ? (
            <Button type="button" onClick={onRestart}>
              Start again
            </Button>
          ) : (
            <>
              <CopyButton
                text={userCode}
                label="Copy code"
                presentation="text"
                onResult={(ok) => {
                  if (!active.current) return;
                  setCopied(true);
                  setCopyFailed(!ok);
                }}
              />
              <Button type="button" disabled={!copied} onClick={handleOpenVerificationUrl}>
                {providerLabel === undefined ? "Open verification page" : `Continue to ${providerLabel}`}
              </Button>
            </>
          )}
          <Button type="button" variant="quiet" onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </div>
    </Dialog>
  );
}

/** providerFromListing resolves the provider label behind an instance name from
 * the credential listing, when the caller supplied only the instance. */
function providerFromListing(name: string, lookUp: boolean): string | undefined {
  if (!lookUp) return undefined;
  const state = credentialsStore.getState();
  const providerId = state.instances.find((candidate) => candidate.name === name)?.providerId;
  if (providerId === undefined) return undefined;
  return state.availableProviders.find((candidate) => candidate.id === providerId)?.name ?? providerId;
}
