import type { AppwireClientLike } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { Component, lazy, type ReactNode, Suspense, useEffect, useState } from "react";
import { useClient } from "../../../shell/clientContext";
import {
  detectInstallPlatform,
  type InstallOffer,
  showInstallPrompt,
  useInstallOffer,
} from "../../../shell/installPrompt";
import { usePaneDocument } from "../../../shell/paneDocument";
import { connectionStore } from "../../../stores/connection";
import surfaceStyles from "../../../styles/surface.module.css";
import { Button, Card, CopyButton, EmptyState, InlineNotice, PropertyList, Skeleton } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./clients.module.css";
import { SignInsCard } from "./signIns";
import { useConnectedEffect } from "./useConnectedEffect";

const CLASS = {
  root: requireClass(styles.root, "clients.module.css", "root"),
  intro: requireClass(styles.intro, "clients.module.css", "intro"),
  facts: requireClass(styles.facts, "clients.module.css", "facts"),
  controls: requireClass(styles.controls, "clients.module.css", "controls"),
  help: requireClass(styles.help, "clients.module.css", "help"),
  steps: requireClass(styles.steps, "clients.module.css", "steps"),
  pair: requireClass(styles.pair, "clients.module.css", "pair"),
  qr: requireClass(styles.qr, "clients.module.css", "qr"),
  soundOption: requireClass(styles.soundOption, "clients.module.css", "soundOption"),
};

const LINK_EXPIRY = new Intl.DateTimeFormat("en", { hour: "numeric", minute: "2-digit" });

// A settings subsection heading: body size, since the pane title already
// says Clients.
const HEADING = `${surfaceStyles.settingsSectionHeading} ${surfaceStyles.settingsSectionHeadingBody}`;

// qrcode.react rides its own split chunk: ClientsSection itself stays in the
// Settings chunk (Settings.tsx imports it statically), but the QR renderer
// downloads only once this section actually renders. The Suspense fallback
// is scoped to the QR slot so a slow chunk shows a placeholder in this
// section only, never the whole pane.
const QRCodeSVG = lazy(() => import("qrcode.react").then((m) => ({ default: m.QRCodeSVG })));
const DeviceSetup = lazy(() => import("./devicePairing/DeviceSetup").then((m) => ({ default: m.DeviceSetup })));

// A failed chunk load rejects the lazy promise, which Suspense does not
// catch: without a boundary React unmounts the whole tree. Scope the blast
// radius to the QR slot and keep the hub link (already loaded) usable via
// the copy button.
class QRChunkBoundary extends Component<{ children: ReactNode; fallback?: ReactNode }, { failed: boolean }> {
  state = { failed: false };

  static getDerivedStateFromError(): { failed: boolean } {
    return { failed: true };
  }

  render(): ReactNode {
    if (this.state.failed) {
      return (
        this.props.fallback ?? (
          <InlineNotice tone="danger" live="status" data-reason="unavailable" title="Couldn't load the QR renderer">
            The hub link above still works — copy it instead, or reload this page to try again.
          </InlineNotice>
        )
      );
    }
    return this.props.children;
  }
}

// An unused link or pairing code stops working after ten minutes, so the ones on
// screen are replaced before that. The old ones still work for the last minute,
// for someone already copying or scanning.
const LINK_REFRESH_MS = 9 * 60_000;

/** A link that signs in whoever opens it. One with an expiry works once;
 * one without keeps working after its first use, as one sign-in. */
type HubLink = { authURL: string; origin: string; expiresAt?: number };

type PairingState =
  | { kind: "loading" }
  | ({ kind: "ready"; pairURL: string } & HubLink)
  | { kind: "unreachable"; link: HubLink | null }
  | { kind: "error"; link: HubLink | null };

/**
 * Clients offers a sign-in link for another browser or device, the browser's
 * install action, pairing for the native app, and the signed-in browsers and
 * devices. The link signs in whoever opens it, so it is requested only while this
 * authenticated section is mounted and never stored or logged here.
 */
export function ClientsSection() {
  const client = useClient();
  const [state, setState] = useState<PairingState>({ kind: "loading" });
  const [setup, setSetup] = useState<"sound" | "qr" | null>(null);
  const [linkRequest, setLinkRequest] = useState(0);
  const newLink = () => setLinkRequest((n) => n + 1);

  useConnectedEffect(
    async (isCancelled) => {
      const next = await loadPairingURL(client);
      if (!isCancelled()) setState(next);
    },
    [client, linkRequest],
  );
  useEffect(() => {
    if (state.kind === "loading") return;
    const request = () => setLinkRequest((n) => n + 1);
    const timer = state.kind === "ready" ? setTimeout(request, LINK_REFRESH_MS) : undefined;
    // A restarted hub no longer knows the unused links it gave out.
    const unsubscribe = connectionStore.subscribe((now, before) => {
      if (now.state === "ready" && before.state !== "ready") request();
    });
    return () => {
      clearTimeout(timer);
      unsubscribe();
    };
  }, [state]);

  // Setup wins over the pending lookup: sound pairing does not need the
  // link, and the form falls back to this browser's origin.
  const origin = state.kind === "ready" ? state.origin : window.location.origin;
  if (setup !== null) {
    return (
      <>
        <QRChunkBoundary
          fallback={
            <InlineNotice tone="danger" data-reason="unavailable" title="Couldn't load device setup">
              Close setup to return to pairing, or reload to try again.
            </InlineNotice>
          }
        >
          <Suspense fallback={<Skeleton lines={4} />}>
            <DeviceSetup initialOrigin={origin} method={setup} />
          </Suspense>
        </QRChunkBoundary>
        <Button size="sm" variant="secondary" onClick={() => setSetup(null)}>
          Close setup
        </Button>
      </>
    );
  }

  if (state.kind === "loading") {
    // Only the link waits on the pairing request. The install action and sound
    // pairing already know everything they need.
    return (
      <div className={CLASS.root}>
        <Card>
          <h3 className={HEADING}>This hub</h3>
          <Skeleton lines={4} />
        </Card>
        <InstallCard />
        <SoundPairing onSetup={() => setSetup("sound")} />
        <SignInsCard />
      </div>
    );
  }

  const enterHubAddress = (
    <Button size="sm" variant="secondary" onClick={() => setSetup("qr")}>
      Enter Hub address
    </Button>
  );

  if (state.kind === "unreachable") {
    return (
      <PairingFallback
        link={state.link}
        notice={
          <EmptyState
            title="Choose an address your phone can reach"
            reason="needs-configuration"
            hint="Enter the Hub address to create a QR invitation. A Hub listening only on localhost needs a network listener or a reachable reverse proxy."
            action={enterHubAddress}
          />
        }
        onNewLink={newLink}
        onSoundSetup={() => setSetup("sound")}
      />
    );
  }

  if (state.kind === "error") {
    return (
      <PairingFallback
        link={state.link}
        notice={
          <InlineNotice
            tone="danger"
            live="status"
            data-reason="unavailable"
            title="Couldn't create a mobile pairing link"
            action={enterHubAddress}
          >
            Enter the Hub address to create a QR invitation, or reload to try again.
          </InlineNotice>
        }
        onNewLink={newLink}
        onSoundSetup={() => setSetup("sound")}
      />
    );
  }
  return (
    <div className={CLASS.root}>
      <ThisHubCard authURL={state.authURL} origin={state.origin} onNewLink={newLink} />
      <InstallCard />
      <PairPhoneCard
        authURL={state.pairURL}
        onManualSetup={() => setSetup("qr")}
        onSoundSetup={() => setSetup("sound")}
      />
      <SignInsCard />
    </div>
  );
}

/** The hub address and a sign-in link, with the one copy action that saves
 * both. The link is not tied to a device: pasting it into any browser, or into
 * the phone app, signs that one in. */
function ThisHubCard({ authURL, origin, expiresAt, onNewLink }: HubLink & { onNewLink: () => void }) {
  const isPlaintextHTTP = authURL.toLowerCase().startsWith("http://");
  return (
    <Card>
      <h3 className={HEADING}>This hub</h3>
      <p className={CLASS.intro}>Open this hub on another browser or device, already signed in.</p>
      <div className={CLASS.facts}>
        <PropertyList
          layout="stacked"
          rows={[
            {
              label: "Hub address",
              value: origin,
              mono: true,
              rowProps: { "data-field": "hub-address" },
            },
            {
              label: expiresAt === undefined ? "Link with key" : "Sign-in link",
              value: authURL,
              mono: true,
              rowProps: { "data-field": "hub-link" },
            },
          ]}
        />
      </div>
      <div className={CLASS.controls}>
        <CopyButton text={authURL} label="Copy link" presentation="text" variant="primary" size="sm" />
        <Button size="sm" variant="secondary" onClick={onNewLink}>
          New link
        </Button>
      </div>
      <p className={CLASS.help} data-testid="clients-reuse-warning">
        {isPlaintextHTTP && (
          <span data-testid="clients-http-warning">
            On HTTP, anyone who can observe this network can read this link.{" "}
          </span>
        )}
        {expiresAt === undefined
          ? "Keep it private. It stops working after ten minutes unless someone signs in with it. After that it works until you sign them out below, so make a new link for each browser or device."
          : `Keep it private. It signs in one browser and stops working at ${LINK_EXPIRY.format(expiresAt)}.`}
      </p>
    </Card>
  );
}

/** The browser's own install action when it has one; exact platform steps
 * when it does not, which is every browser except Chromium, and every hub
 * not served over HTTPS. */
function InstallCard() {
  const offer = useInstallOffer();
  return (
    <Card>
      <h3 className={HEADING}>Install Evener</h3>
      <InstallOfferBody offer={offer} />
    </Card>
  );
}

function InstallOfferBody({ offer }: { offer: InstallOffer }) {
  // The offer belongs to the app window that captured it at startup (main.tsx),
  // and Chromium only shows the prompt for a prompt() call in that window. A
  // pane popped out into its own window shows the platform steps instead of a
  // button whose prompt() would reject and spend the offer.
  const paneWindow = usePaneDocument().defaultView;
  if (offer.installed) {
    return (
      <p className={CLASS.intro} data-testid="clients-installed">
        Evener is installed on this device. Open it from its own icon.
      </p>
    );
  }
  if (offer.event !== null && paneWindow === window) {
    return (
      <>
        <p className={CLASS.intro}>Open Evener in its own window with its own icon, signed in to this hub.</p>
        <div className={CLASS.controls}>
          <Button size="sm" variant="primary" onClick={() => void showInstallPrompt()}>
            Install app
          </Button>
        </div>
      </>
    );
  }
  return <InstallSteps />;
}

function InstallSteps() {
  const platform = detectInstallPlatform();
  return (
    <>
      <p className={CLASS.intro}>Open Evener from its own icon, signed in to this hub.</p>
      <ol className={CLASS.steps} data-testid="clients-install-steps" data-platform={platform}>
        {installSteps(platform).map((step) => (
          <li key={step}>{step}</li>
        ))}
      </ol>
      {window.isSecureContext === false && (
        <p className={CLASS.help}>
          Your browser's one-tap install needs HTTPS. This hub is on HTTP, so use the steps above.
        </p>
      )}
    </>
  );
}

function installSteps(platform: ReturnType<typeof detectInstallPlatform>): readonly string[] {
  switch (platform) {
    case "ios":
    case "ipados":
      return ["Tap Share in Safari.", "Tap Add to Home Screen.", "Tap Add."];
    case "android":
      return ["Open the browser menu.", "Tap Add to Home screen (or Install app)."];
    case "macos-safari":
      return ["Choose File, then Add to Dock."];
    case "chromium":
      return [
        "Open the browser menu.",
        "Choose Cast, save, and share, then Install page as app (Chrome), or Apps, then Install this site as an app (Edge).",
        "If Install page as app is missing, choose Create shortcut and turn on Open as window.",
      ];
    case "other":
      return ["Open your browser's menu.", "Choose Install app or Add to Home Screen."];
  }
}

function PairPhoneCard({
  authURL,
  onManualSetup,
  onSoundSetup,
}: {
  authURL: string;
  onManualSetup: () => void;
  onSoundSetup: () => void;
}) {
  return (
    <Card>
      <section className={CLASS.pair} aria-labelledby="pair-phone-heading">
        <h3 id="pair-phone-heading" className={HEADING}>
          Pair a phone
        </h3>
        <p className={CLASS.intro}>
          Open the Evener iPhone app and scan this code. For another phone, choose New link first.
        </p>
        <QRChunkBoundary>
          <Suspense fallback={<Skeleton lines={1} />}>
            <div className={CLASS.qr} role="img" aria-label="Pairing QR code">
              <QRCodeSVG value={authURL} includeMargin level="M" />
            </div>
          </Suspense>
        </QRChunkBoundary>
        <div className={CLASS.controls}>
          <Button size="sm" variant="secondary" onClick={onManualSetup}>
            Use another Hub address
          </Button>
        </div>
      </section>
      <SoundPairing onSetup={onSoundSetup} />
    </Card>
  );
}

function SoundPairing({ onSetup }: { onSetup: () => void }) {
  return (
    <section className={CLASS.soundOption} aria-label="Sound pairing">
      <Button size="sm" onClick={onSetup}>
        Pair using sound
      </Button>
      <p>For devices that listen for setup through a microphone.</p>
    </section>
  );
}

/** Shown when the pairing RPC cannot mint an invitation: a single-use link
 * still signs in another browser on this machine, the install action
 * needs no hub data, and sound pairing reaches a phone the QR cannot. */
function PairingFallback({
  link,
  notice,
  onNewLink,
  onSoundSetup,
}: {
  link: HubLink | null;
  notice: ReactNode;
  onNewLink: () => void;
  onSoundSetup: () => void;
}) {
  return (
    <div className={CLASS.root}>
      {link !== null && <ThisHubCard {...link} onNewLink={onNewLink} />}
      {notice}
      <InstallCard />
      <SoundPairing onSetup={onSoundSetup} />
      <SignInsCard />
    </div>
  );
}

async function loadPairingURL(client: AppwireClientLike): Promise<PairingState> {
  try {
    // The code and the link go to different devices, and each needs a sign-in of
    // its own.
    const request = () => client.request("evener/mobile/pairing", { origin: window.location.origin });
    const [link, phone] = await Promise.all([request(), request()]);
    if (link.authUrl === "" || phone.authUrl === "") return { kind: "error", link: await createSignInLink(client) };
    return {
      kind: "ready",
      authURL: link.authUrl,
      pairURL: phone.authUrl,
      origin: new URL(link.authUrl).origin,
    };
  } catch (error) {
    const link = await createSignInLink(client);
    if (error instanceof WireError && error.evenerErrorInfo === "conflict") {
      return { kind: "unreachable", link };
    }
    return { kind: "error", link };
  }
}

/** A link that signs in one browser. It works from a browser on this machine
 * even when the pairing RPC calls the hub unreachable, because a phone resolves
 * a loopback address to itself. */
async function createSignInLink(client: AppwireClientLike): Promise<HubLink | null> {
  try {
    const { path, expiresAt } = await client.request("evener/signIn/createLink", {});
    const origin = window.location.origin;
    return { authURL: new URL(path, origin).toString(), origin, expiresAt };
  } catch {
    return null;
  }
}
