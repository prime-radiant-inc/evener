import type { AppwireClientLike } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { Component, lazy, type ReactNode, Suspense, useState } from "react";
import { useClient } from "../../../shell/clientContext";
import { detectInstallPlatform, showInstallPrompt, useInstallOffer } from "../../../shell/installPrompt";
import surfaceStyles from "../../../styles/surface.module.css";
import { Button, Card, CopyButton, EmptyState, InlineNotice, PropertyList, Skeleton } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./clients.module.css";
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

type PairingState =
  | { kind: "loading" }
  | { kind: "ready"; authURL: string; origin: string }
  | { kind: "unreachable" }
  | { kind: "error" };

/**
 * Clients offers the hub's key-bearing link for another browser or device,
 * the browser's install action, and pairing for the native app. The link is
 * the Hub's long-lived capability URL, so it is requested only while this
 * authenticated section is mounted and never stored or logged here.
 */
export function ClientsSection() {
  const client = useClient();
  const [state, setState] = useState<PairingState>({ kind: "loading" });
  const [setup, setSetup] = useState<"sound" | "qr" | null>(null);

  useConnectedEffect(
    async (isCancelled) => {
      const next = await loadPairingURL(client);
      if (!isCancelled()) setState(next);
    },
    [client],
  );

  if (state.kind === "loading") return <Skeleton lines={4} />;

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

  if (state.kind === "unreachable") {
    return (
      <PairingFallback
        notice={
          <EmptyState
            title="Choose an address your phone can reach"
            reason="needs-configuration"
            hint="Enter the Hub address to create a QR invitation. A Hub listening only on localhost needs a network listener or a reachable reverse proxy."
            action={
              <Button size="sm" variant="secondary" onClick={() => setSetup("qr")}>
                Enter Hub address
              </Button>
            }
          />
        }
        onSoundSetup={() => setSetup("sound")}
      />
    );
  }

  if (state.kind === "error") {
    return (
      <PairingFallback
        notice={
          <InlineNotice
            tone="danger"
            live="status"
            data-reason="unavailable"
            title="Couldn't create a mobile pairing link"
            action={
              <Button size="sm" variant="secondary" onClick={() => setSetup("qr")}>
                Enter Hub address
              </Button>
            }
          >
            Enter the Hub address to create a QR invitation, or reload to try again.
          </InlineNotice>
        }
        onSoundSetup={() => setSetup("sound")}
      />
    );
  }

  return (
    <div className={CLASS.root}>
      <ThisHubCard authURL={state.authURL} origin={state.origin} />
      <InstallCard />
      <PairPhoneCard
        authURL={state.authURL}
        onManualSetup={() => setSetup("qr")}
        onSoundSetup={() => setSetup("sound")}
      />
    </div>
  );
}

/** The hub address and its key-bearing link, with the one copy action that
 * saves both. The link is per-hub, not per-device: pasting it into any
 * browser signs that browser in. */
function ThisHubCard({ authURL, origin }: { authURL: string; origin: string }) {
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
              label: "Link with key",
              value: authURL,
              mono: true,
              rowProps: { "data-field": "hub-link" },
            },
          ]}
        />
      </div>
      <div className={CLASS.controls}>
        <CopyButton text={authURL} label="Copy link" presentation="text" variant="primary" size="sm" />
      </div>
      <p className={CLASS.help} data-testid="clients-reuse-warning">
        {isPlaintextHTTP && (
          <span data-testid="clients-http-warning">
            On HTTP, anyone who can observe this network can read this link.{" "}
          </span>
        )}
        Keep it private. It works until the Hub auth token is rotated.
      </p>
    </Card>
  );
}

/** The browser's own install action when it has one; exact platform steps
 * when it does not, which is every browser except Chromium, and every hub
 * not served over HTTPS. */
function InstallCard() {
  const offer = useInstallOffer();
  if (offer.installed) {
    return (
      <Card>
        <h3 className={HEADING}>Install Evener</h3>
        <p className={CLASS.intro} data-testid="clients-installed">
          Evener is installed on this device. Open it from its own icon.
        </p>
      </Card>
    );
  }
  return (
    <Card>
      <h3 className={HEADING}>Install Evener</h3>
      {offer.event !== null ? (
        <>
          <p className={CLASS.intro}>Open Evener in its own window with its own icon, signed in to this hub.</p>
          <div className={CLASS.controls}>
            <Button size="sm" variant="primary" onClick={() => void showInstallPrompt()}>
              Install app
            </Button>
          </div>
        </>
      ) : (
        <InstallSteps />
      )}
    </Card>
  );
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
        "Choose Install app. If it isn't listed, choose Create shortcut and turn on Open as window.",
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
        <p className={CLASS.intro}>Open the Evener iPhone app and scan this code.</p>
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
      <section className={CLASS.soundOption} aria-label="Sound pairing">
        <Button size="sm" onClick={onSoundSetup}>
          Pair using sound
        </Button>
        <p>For devices that listen for setup through a microphone.</p>
      </section>
    </Card>
  );
}

/** Sound pairing stays reachable while the link cannot be created: it is the
 * path for a phone whose hub address still needs entering. */
function PairingFallback({ notice, onSoundSetup }: { notice: ReactNode; onSoundSetup: () => void }) {
  return (
    <div className={CLASS.root}>
      {notice}
      <section className={CLASS.soundOption} aria-label="Sound pairing">
        <Button size="sm" onClick={onSoundSetup}>
          Pair using sound
        </Button>
        <p>For devices that listen for setup through a microphone.</p>
      </section>
    </div>
  );
}

async function loadPairingURL(client: AppwireClientLike): Promise<PairingState> {
  try {
    const response = await client.request("evener/mobile/pairing", { origin: window.location.origin });
    if (response.authUrl === "") return { kind: "error" };
    return { kind: "ready", authURL: response.authUrl, origin: new URL(response.authUrl).origin };
  } catch (error) {
    if (error instanceof WireError && error.evenerErrorInfo === "conflict") {
      return { kind: "unreachable" };
    }
    return { kind: "error" };
  }
}
