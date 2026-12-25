import { friendlyErrorMessage, type SignInEntry, WireError } from "@evener/appwire-client";
import { useCallback, useState } from "react";
import { useClient } from "../../../shell/clientContext";
import { reloadPage } from "../../../shell/pageReload";
import surfaceStyles from "../../../styles/surface.module.css";
import { Button, Card, Chip, ConfirmDialog, InlineNotice, ListRow, Skeleton } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./clients.module.css";
import { DATE_WITH_YEAR } from "./hubStamp";
import { useConnectedEffect } from "./useConnectedEffect";

const CLASS = {
  intro: requireClass(styles.intro, "clients.module.css", "intro"),
  facts: requireClass(styles.facts, "clients.module.css", "facts"),
  help: requireClass(styles.help, "clients.module.css", "help"),
  signIns: requireClass(styles.signIns, "clients.module.css", "signIns"),
};
const HEADING = `${surfaceStyles.settingsSectionHeading} ${surfaceStyles.settingsSectionHeadingBody}`;

type Load = { kind: "loading" } | { kind: "error"; message: string } | { kind: "ready"; signIns: SignInEntry[] };

/** The browsers signed in to this hub, each with the action that signs it out. */
export function SignInsCard() {
  const client = useClient();
  const [load, setLoad] = useState<Load>({ kind: "loading" });
  const [pending, setPending] = useState<SignInEntry | null>(null);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<string | null>(null);

  const read = useCallback(
    async (isCancelled: () => boolean = () => false) => {
      let next: Load;
      try {
        next = { kind: "ready", signIns: (await client.request("evener/signIn/list", {})).signIns };
      } catch (error) {
        next = { kind: "error", message: friendlyErrorMessage(error) };
      }
      if (!isCancelled()) setLoad(next);
    },
    [client],
  );
  useConnectedEffect(read, [read]);

  async function signOut(entry: SignInEntry): Promise<void> {
    setBusy(true);
    setFailure(null);
    try {
      await client.request("evener/signIn/revoke", { id: entry.id });
      if (entry.current) reloadPage();
      else await read();
    } catch (error) {
      // Signing this browser out also closes the socket the reply would come
      // back on. Only an answer from the hub means it refused.
      if (entry.current && !(error instanceof WireError)) reloadPage();
      else setFailure(friendlyErrorMessage(error));
    } finally {
      setBusy(false);
      setPending(null);
    }
  }

  const pendingName = pending?.current ? "this browser" : describeUserAgent(pending?.userAgent ?? "");
  return (
    <Card>
      <h3 className={HEADING}>Signed-in browsers</h3>
      <p className={CLASS.intro}>Sign out a browser you no longer use or have lost. Its open pages disconnect.</p>
      <div className={CLASS.facts}>
        {failure !== null && (
          <InlineNotice tone="danger" data-reason="mutation-failed" title="Couldn't sign that browser out">
            {failure}
          </InlineNotice>
        )}
        {load.kind === "loading" && <Skeleton lines={2} />}
        {load.kind === "error" && (
          <InlineNotice
            tone="danger"
            live="status"
            data-reason="load-failed"
            title="Couldn't load the signed-in browsers"
            action={
              <Button size="sm" variant="secondary" onClick={() => void read()}>
                Try again
              </Button>
            }
          >
            {load.message}
          </InlineNotice>
        )}
        {load.kind === "ready" && (
          <ul className={CLASS.signIns}>
            {load.signIns.map((entry) => {
              const name = describeUserAgent(entry.userAgent);
              return (
                <li key={entry.id}>
                  <ListRow
                    data-sign-in={entry.id}
                    aria-current={entry.current ? "true" : undefined}
                    label={name}
                    chips={entry.current ? <Chip>This browser</Chip> : undefined}
                    meta={`Last used ${DATE_WITH_YEAR.format(entry.lastUsedAt)} · Signed in ${DATE_WITH_YEAR.format(entry.createdAt)}`}
                    action={
                      <Button
                        size="sm"
                        variant="secondary"
                        aria-label={`Sign out ${name}`}
                        onClick={() => setPending(entry)}
                      >
                        Sign out
                      </Button>
                    }
                  />
                </li>
              );
            })}
          </ul>
        )}
      </div>
      <p className={CLASS.help}>
        A signed-out device can still get back in with a phone pairing code or its link, a sign-in link from an older
        version of Evener, or an app installed from one. To stop those too, replace the Hub auth token.
      </p>
      <ConfirmDialog
        open={pending !== null}
        title={`Sign out ${pendingName}?`}
        confirmLabel="Sign out"
        busy={busy}
        onConfirm={() => {
          if (pending !== null) void signOut(pending);
        }}
        onCancel={() => {
          if (!busy) setPending(null);
        }}
      >
        {pending?.current ? "You will need to sign in to use this browser again." : `${pendingName} disconnects now.`}{" "}
        An app that shares its sign-in signs out too. Apps and sign-in links from an older version of Evener still work
        until you replace the Hub auth token.
      </ConfirmDialog>
    </Card>
  );
}

// Every Chromium browser also claims to be Chrome and Safari, and Chrome on iOS
// also claims Safari, so the most specific name comes first.
const BROWSERS: readonly [RegExp, string][] = [
  [/Edg(e|A|iOS)?\//, "Edge"],
  [/OPR\//, "Opera"],
  [/Firefox\/|FxiOS\//, "Firefox"],
  [/Chrome\/|CriOS\//, "Chrome"],
  [/Safari\//, "Safari"],
];
const DEVICES: readonly [RegExp, string][] = [
  [/iPhone/, "iPhone"],
  [/iPad/, "iPad"],
  [/Android/, "Android"],
  [/Macintosh/, "Mac"],
  [/Windows/, "Windows"],
  [/CrOS/, "ChromeOS"],
  [/Linux/, "Linux"],
];

/** A short name for the browser and device in a user agent, or the user agent
 * itself when neither is recognized. */
export function describeUserAgent(userAgent: string): string {
  const browser = BROWSERS.find(([pattern]) => pattern.test(userAgent))?.[1];
  const device = DEVICES.find(([pattern]) => pattern.test(userAgent))?.[1];
  if (browser !== undefined && device !== undefined) return `${browser} on ${device}`;
  return browser ?? device ?? (userAgent || "Unknown browser");
}
