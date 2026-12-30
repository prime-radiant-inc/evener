import type { UpdateCheckResponse } from "@evener/appwire-client";
import SquareArrowOutUpRight from "lucide-react/icons/square-arrow-up-right-exit";
import { useEffect, useRef, useState } from "react";
import { usePaneDocument } from "../../../shell/paneDocument";
import { useVisibleInterval } from "../../../shell/useVisibleInterval";
import { useConnectionStore } from "../../../stores/connection";
import { hubUpdateStore, RESTART_TIMEOUT_MS, type UpdateChannel, useHubUpdateStore } from "../../../stores/hubUpdate";
import { useSettingsOverviewStore } from "../../../stores/settingsOverview";
import surfaceStyles from "../../../styles/surface.module.css";
import {
  Button,
  Card,
  Chip,
  ConfirmDialog,
  Disclosure,
  InlineNotice,
  Loader,
  SegmentedControl,
  Timestamp,
  useToasts,
} from "../../../widgets";
import { ICON_STROKE } from "../../../widgets/internal/iconStroke";
import { requireClass } from "../../../widgets/internal/requireClass";
import { formatHubStamp } from "./hubStamp";
import styles from "./hubUpdates.module.css";

const CLASS = {
  root: requireClass(styles.root, "hubUpdates.module.css", "root"),
  header: requireClass(styles.header, "hubUpdates.module.css", "header"),
  summary: requireClass(styles.summary, "hubUpdates.module.css", "summary"),
  status: requireClass(styles.status, "hubUpdates.module.css", "status"),
  details: requireClass(styles.details, "hubUpdates.module.css", "details"),
  channelControl: requireClass(styles.channelControl, "hubUpdates.module.css", "channelControl"),
  channelLabel: requireClass(styles.channelLabel, "hubUpdates.module.css", "channelLabel"),
  ledger: requireClass(styles.ledger, "hubUpdates.module.css", "ledger"),
  row: requireClass(styles.row, "hubUpdates.module.css", "row"),
  rowLabel: requireClass(styles.rowLabel, "hubUpdates.module.css", "rowLabel"),
  rowValue: requireClass(styles.rowValue, "hubUpdates.module.css", "rowValue"),
  rowDate: requireClass(styles.rowDate, "hubUpdates.module.css", "rowDate"),
  link: requireClass(styles.link, "hubUpdates.module.css", "link"),
  linkMono: requireClass(styles.linkMono, "hubUpdates.module.css", "linkMono"),
  linkQuiet: requireClass(styles.linkQuiet, "hubUpdates.module.css", "linkQuiet"),
  linkIcon: requireClass(styles.linkIcon, "hubUpdates.module.css", "linkIcon"),
  mono: requireClass(styles.mono, "hubUpdates.module.css", "mono"),
  muted: requireClass(styles.muted, "hubUpdates.module.css", "muted"),
  structuralNotice: requireClass(styles.structuralNotice, "hubUpdates.module.css", "structuralNotice"),
  footer: requireClass(styles.footer, "hubUpdates.module.css", "footer"),
  actions: requireClass(styles.actions, "hubUpdates.module.css", "actions"),
};

const HEADING = `${surfaceStyles.settingsSectionHeading} ${surfaceStyles.settingsSectionHeadingBody}`;

const CHANNEL_OPTIONS = [
  { value: "release" as const, label: "Release" },
  { value: "snapshot" as const, label: "Snapshot" },
];

function isChannel(value: string | undefined): value is UpdateChannel {
  return value === "release" || value === "snapshot";
}

function defaultChannel(buildChannel: string | undefined): UpdateChannel | null {
  if (isChannel(buildChannel)) return buildChannel;
  // A local build has no channel of its own; Release matches the hub's own
  // default for an empty channel request.
  if (buildChannel === "dev") return "release";
  return null;
}

function displayBuild(version: string | undefined): string {
  if (version === undefined || version === "") return "unknown";
  const dirty = version.endsWith("-dirty");
  const sha = dirty ? version.slice(0, -"-dirty".length) : version;
  return sha.slice(0, 7) + (dirty ? "-dirty" : "");
}

function isDirtyVersion(version: string | undefined): boolean {
  return version?.endsWith("-dirty") ?? false;
}

function isLinkableCommit(commit: string | undefined): commit is string {
  return commit !== undefined && /^[0-9a-f]{7,40}$/i.test(commit);
}

function safeRepoBase(repoUrl: string | undefined): string | null {
  if (!repoUrl) return null;
  try {
    const parsed = new URL(repoUrl);
    if (parsed.protocol !== "https:" && parsed.protocol !== "http:") return null;
    return `${parsed.origin}${parsed.pathname}`.replace(/\/+$/, "");
  } catch {
    return null;
  }
}

function commitsMatch(a: string | undefined, b: string | undefined): boolean {
  if (!a || !b || isDirtyVersion(a) || isDirtyVersion(b)) return false;
  if (a.length < 7 || b.length < 7) return false;
  return a.startsWith(b) || b.startsWith(a);
}

function deriveUpdateState(input: {
  restarting: boolean;
  restartTimedOut: boolean;
  installReconcile: boolean;
  checking: boolean;
  hasError: boolean;
  check: UpdateCheckResponse | null;
}) {
  if (input.restarting) return "restarting";
  if (input.restartTimedOut) return "restart-timed-out";
  if (input.checking) return "checking";
  if (input.installReconcile) return "install-unconfirmed";
  if (input.check?.restartPending) return "restart-pending";
  if (input.hasError) return "check-failed";
  if (input.check === null) return undefined;
  return input.check.updateAvailable || input.check.installAvailable ? "update-available" : "up-to-date";
}

function runningChipLabelFor(
  localBuild: boolean,
  buildChannel: string | undefined,
  runningReleaseTag: string | undefined,
): string | null {
  if (localBuild) return "local build";
  if (buildChannel === "snapshot") return "snapshot";
  if (buildChannel === "release" && !runningReleaseTag) return "release";
  return null;
}

// The out-of-surface mark beside an external link, the same glyph openbutton
// draws for the open affordance - here an inline decoration inside link text
// rather than a control, so it carries this section's own quiet opacity
// instead of going through OpenButton.
function ExternalArrow() {
  return (
    <SquareArrowOutUpRight
      className={CLASS.linkIcon}
      size={11}
      strokeWidth={ICON_STROKE}
      nonScalingStroke
      aria-hidden="true"
      focusable="false"
    />
  );
}

function BuildReference({
  version,
  commit,
  releaseTag,
  repoBase,
}: {
  version: string | undefined;
  commit?: string | undefined;
  releaseTag?: string | undefined;
  repoBase: string | null;
}) {
  const dirty = isDirtyVersion(version);
  const label = displayBuild(version ?? commit);
  const commitForLink = dirty ? undefined : commit && isLinkableCommit(commit) ? commit : version;
  const canLinkCommit = repoBase !== null && !dirty && isLinkableCommit(commitForLink);
  const canLinkTag = repoBase !== null && releaseTag !== undefined && releaseTag !== "";

  return (
    <>
      {canLinkTag && (
        <a
          className={CLASS.link}
          href={`${repoBase}/releases/tag/${encodeURIComponent(releaseTag)}`}
          target="_blank"
          rel="noreferrer"
        >
          {releaseTag}
          <ExternalArrow />
        </a>
      )}
      {canLinkCommit ? (
        <a
          className={CLASS.linkMono}
          href={`${repoBase}/commit/${encodeURIComponent(commitForLink)}`}
          target="_blank"
          rel="noreferrer"
        >
          {label}
          <ExternalArrow />
        </a>
      ) : (
        <span className={CLASS.mono}>{label}</span>
      )}
    </>
  );
}

function BuildTimestamp({ iso }: { iso: string | undefined }) {
  const formatted = formatHubStamp(iso, { omitCurrentYear: true });
  if (!iso || !formatted) return <span className={CLASS.rowDate} />;
  return (
    <time className={CLASS.rowDate} dateTime={iso} title={iso}>
      {formatted}
    </time>
  );
}

function LastCheckedStamp({ value }: { value: number }) {
  const [nowMs, setNowMs] = useState(() => Date.now());
  const ownerDocument = usePaneDocument();
  useVisibleInterval(() => setNowMs(Date.now()), 30_000, true, ownerDocument);
  return (
    <span className={CLASS.muted}>
      Checked <Timestamp value={value} now={Math.max(nowMs, value)} />
    </span>
  );
}

function ChannelStatusValue({
  channel,
  checking,
  hasError,
  check,
  onDiskMatchesLatest,
  localBuild,
  installAvailable,
  repoBase,
  runningCommit,
  showCompareLink,
}: {
  channel: UpdateChannel;
  checking: boolean;
  hasError: boolean;
  check: UpdateCheckResponse | null;
  onDiskMatchesLatest: boolean;
  localBuild: boolean;
  installAvailable: boolean;
  repoBase: string | null;
  runningCommit: string | undefined;
  showCompareLink: boolean;
}) {
  if (checking) return <Loader label={`Checking ${channel}…`} />;
  if (hasError) return <span className={CLASS.muted}>Unavailable</span>;
  if (check === null) return null;

  const showLatestBuild = onDiskMatchesLatest || check.updateAvailable || (localBuild && installAvailable);
  if (!showLatestBuild) {
    return (
      <Chip tone="alive" variant="quiet">
        Up to date
      </Chip>
    );
  }

  return (
    <>
      <BuildReference
        version={check.latestCommit}
        commit={check.latestCommit}
        releaseTag={check.channel === "release" ? check.latestTag : undefined}
        repoBase={repoBase}
      />
      {onDiskMatchesLatest ? (
        <Chip tone="attention">Ready on disk</Chip>
      ) : (
        <Chip tone="accent">{check.updateAvailable ? "Update available" : "Published build"}</Chip>
      )}
      {showCompareLink && repoBase !== null && runningCommit !== undefined && check.latestCommit !== undefined && (
        <a
          className={CLASS.linkQuiet}
          href={`${repoBase}/compare/${encodeURIComponent(runningCommit)}...${encodeURIComponent(check.latestCommit)}`}
          target="_blank"
          rel="noreferrer"
        >
          Compare
          <ExternalArrow />
        </a>
      )}
    </>
  );
}

/** The installed build and the channel's offer are separate choices. Only an
 * explicit install replaces a build that's already waiting for a restart. */
export function HubUpdates() {
  const hub = useSettingsOverviewStore((s) => s.data?.hub);
  const channel = useHubUpdateStore((s) => s.channel);
  const installReconcile = useHubUpdateStore((s) => s.installReconcile);
  // A lost install reply invalidates the previous offer until the store
  // reconciles it on reconnect. It may already be the installed build.
  const check = useHubUpdateStore((s) => (s.installReconcile ? null : s.check));
  const checking = useHubUpdateStore((s) => s.checking);
  const checkError = useHubUpdateStore((s) => s.checkError);
  const installing = useHubUpdateStore((s) => s.installing);
  const installError = useHubUpdateStore((s) => s.installError);
  const applying = useHubUpdateStore((s) => s.applying);
  const applyError = useHubUpdateStore((s) => s.applyError);
  const restarting = useHubUpdateStore((s) => s.restarting);
  const restartError = useHubUpdateStore((s) => s.restartError);
  const restartTimedOut = useHubUpdateStore((s) => s.restartTimedOut);
  const [confirmingRestart, setConfirmingRestart] = useState(false);
  const [lastCheckedAt, setLastCheckedAt] = useState<number | null>(null);
  const toasts = useToasts();
  const manualCheckRef = useRef(false);
  const prevCheckTrigger = useRef<{ channel: UpdateChannel | null; ready: boolean }>({
    channel: null,
    ready: false,
  });
  const announcedErrors = useRef({
    check: null as string | null,
    install: null as string | null,
    apply: null as string | null,
    restart: null as string | null,
    timedOut: false,
  });

  const buildChannel = hub?.buildChannel;
  const localBuild = buildChannel === "dev";
  const connectionState = useConnectionStore((s) => s.state);
  const seededChannel = defaultChannel(buildChannel);

  // Seed the selector from the running binary once the overview is here.
  useEffect(() => {
    if (channel === null && seededChannel !== null) {
      hubUpdateStore.getState().setChannel(seededChannel);
    }
  }, [channel, seededChannel]);

  // Run one update check whenever the selected channel changes or the socket
  // transitions to ready; dropped-install reconciliation is owned by
  // hubUpdateStore itself so every surface shares one check.
  useEffect(() => {
    const ready = connectionState === "ready";
    const prev = prevCheckTrigger.current;
    const channelChanged = channel !== prev.channel;
    const becameReady = ready && !prev.ready;
    prevCheckTrigger.current = { channel, ready };
    const shouldCheck = ready && channel !== null && (channelChanged || becameReady);
    if (shouldCheck && !hubUpdateStore.getState().checking) void hubUpdateStore.getState().runCheck();
  }, [channel, connectionState]);

  // Track check settlement time and inform manual re-checks that find no update.
  useEffect(() => {
    if (checking) return;
    if (check !== null && checkError === null && !check.checkError) {
      setLastCheckedAt(Date.now());
      if (manualCheckRef.current) {
        manualCheckRef.current = false;
        if (!check.updateAvailable && !check.installAvailable && !check.restartPending) {
          toasts.push("info", `Hub is up to date on ${check.channel}.`);
        }
      }
    } else if (checkError !== null || check?.checkError) {
      manualCheckRef.current = false;
    }
  }, [checking, check, checkError, toasts]);

  // Route transient update errors to system toasts instead of inline danger
  // blocks above the buttons. Suppress check failures while a restart is
  // actively dropping the socket.
  const effectiveCheckError = restarting ? null : (checkError ?? check?.checkError ?? null);
  useEffect(() => {
    const prev = announcedErrors.current;
    const entries: Array<["check" | "install" | "apply" | "restart", string | null, string]> = [
      ["check", effectiveCheckError, "Couldn't check for updates"],
      ["install", installError, "Update failed"],
      ["apply", applyError, "Update failed"],
      ["restart", restartError, "Restart failed"],
    ];
    for (const [slot, value, prefix] of entries) {
      if (value !== prev[slot]) {
        prev[slot] = value;
        if (value !== null) toasts.push("error", `${prefix}: ${value}`);
      }
    }
    if (restartTimedOut !== prev.timedOut) {
      prev.timedOut = restartTimedOut;
      if (restartTimedOut) {
        toasts.push("error", `Couldn't confirm the restart within ${RESTART_TIMEOUT_MS / 1000}s.`);
      }
    }
  }, [effectiveCheckError, installError, applyError, restartError, restartTimedOut, toasts]);

  if (!hub) return null;

  const running = check?.currentVersion ?? hub.commit;
  const runningCommit = check?.currentCommit ?? hub.commit;
  const runningBuildTime = check?.currentBuildTime ?? hub.buildTime;
  const runningReleaseTag = buildChannel === "release" ? (check?.currentReleaseTag ?? hub.releaseTag) : undefined;
  const onDisk = check?.onDiskCommit;
  const onDiskBuildTime = check?.onDiskBuildTime;
  const repoBase = safeRepoBase(check?.repoUrl);
  const channelError = check?.checkError ?? null;
  const hasCheckError = checkError !== null || channelError !== null;
  const restartSupported = check?.restartSupported === true;
  // An older hub omits the field entirely; a current hub that cannot restart
  // sends false. The generated type requires the field, so read it as optional
  // to tell those two cases apart. Only the absence means the deprecated
  // combined action.
  const restartCapabilityPresent =
    check !== null && (check as { restartSupported?: boolean }).restartSupported !== undefined;
  const installAvailable = check?.installAvailable ?? check?.updateAvailable ?? false;
  const legacyApply =
    check !== null && !restartCapabilityPresent && (check.applicable ?? false) && (check.updateAvailable ?? false);
  const busy = checking || installing || applying || restarting;
  const restartPending = check?.restartPending === true;
  const onDiskMatchesLatest = restartPending && commitsMatch(onDisk, check?.latestCommit);
  const showSeparateOnDiskRow = restartPending && !onDiskMatchesLatest;
  const showCompareLink =
    repoBase !== null &&
    !isDirtyVersion(running) &&
    isLinkableCommit(runningCommit) &&
    isLinkableCommit(check?.latestCommit) &&
    !commitsMatch(runningCommit, check?.latestCommit);
  const promoteRestartPrimary = restartPending && restartSupported && !legacyApply;
  const updateState = deriveUpdateState({
    restarting,
    restartTimedOut,
    installReconcile,
    checking,
    hasError: hasCheckError,
    check,
  });
  const runningChipLabel = runningChipLabelFor(localBuild, buildChannel, runningReleaseTag);
  const runningLabel = runningReleaseTag || displayBuild(running);
  const offer =
    (check?.channel === "release" && check.latestTag) || (check?.latestCommit && displayBuild(check.latestCommit));
  const staged = onDisk && displayBuild(onDisk);
  const canInstall = !hasCheckError && !restartTimedOut && (legacyApply || (installAvailable && check?.applicable));
  const alternate = restartPending && !legacyApply && canInstall;
  const installActions = canInstall && (
    <div className={CLASS.actions}>
      <Button
        variant={alternate ? "secondary" : "primary"}
        size="sm"
        disabled={busy}
        onClick={() =>
          void (legacyApply ? hubUpdateStore.getState().apply() : hubUpdateStore.getState().installAndRestart())
        }
      >
        {restartSupported || legacyApply ? "Update and restart" : "Install update"}
      </Button>
      {restartSupported && (
        <Button variant="quiet" size="sm" disabled={busy} onClick={() => void hubUpdateStore.getState().install()}>
          Install without restarting
        </Button>
      )}
    </div>
  );

  function status() {
    if (installing || applying) return <Loader label="Installing update…" />;
    switch (updateState) {
      case "checking":
        return <Loader label="Checking for updates…" />;
      case "restarting":
        return <Loader label="Restarting hub…" />;
      case "restart-timed-out":
        return "Restart unconfirmed";
      case "install-unconfirmed":
        return "Installation unconfirmed";
      case "restart-pending":
        return <span data-testid="hub-restart-pending">{staged ? `${staged} is installed` : "Restart pending"}</span>;
      case "check-failed":
        return "Couldn’t check for updates";
      case "update-available":
        return offer ? `${offer} is available` : "Update available";
      case "up-to-date":
        return "Up to date";
      default:
        return "This hub";
    }
  }

  const restartDialog = (
    <ConfirmDialog
      open={confirmingRestart}
      title={promoteRestartPrimary ? "Restart hub to apply update?" : "Restart the hub?"}
      confirmLabel="Restart hub"
      destructive={false}
      busy={restarting}
      onConfirm={() => {
        setConfirmingRestart(false);
        void hubUpdateStore.getState().restart();
      }}
      onCancel={() => setConfirmingRestart(false)}
    >
      {staged && restartPending ? `The hub will switch from ${runningLabel} to ${staged}. ` : ""}
      Open panes reconnect automatically. Running sessions keep going.
    </ConfirmDialog>
  );

  function handleManualCheck() {
    manualCheckRef.current = true;
    void hubUpdateStore.getState().runCheck();
  }

  return (
    <section className={CLASS.root} aria-labelledby="hub-updates-heading">
      <div className={CLASS.header}>
        <h3 id="hub-updates-heading" className={HEADING}>
          Updates
        </h3>
        {channel !== null && (
          <div className={CLASS.channelControl}>
            <span className={CLASS.channelLabel} aria-hidden="true">
              Channel
            </span>
            <SegmentedControl
              label="Channel"
              hideLabel
              size="sm"
              value={channel}
              onChange={(value) => hubUpdateStore.getState().setChannel(value)}
              options={CHANNEL_OPTIONS}
              disabled={busy}
            />
          </div>
        )}
      </div>
      <Card data-settings-surface="" variant="outlined" padding="none">
        <div className={CLASS.summary}>
          <div className={CLASS.status} data-testid="hub-update-status" data-state={updateState} aria-live="polite">
            <strong>{status()}</strong>
            {runningChipLabel !== null && (
              <Chip tone="neutral" variant="quiet" data-testid={localBuild ? "hub-update-dev-note" : undefined}>
                {runningChipLabel}
              </Chip>
            )}
          </div>
          <div className={CLASS.muted}>
            {restartTimedOut || installReconcile
              ? `Last seen running ${runningLabel}. ${connectionState === "ready" ? "Check again to verify the build." : "Checking automatically on reconnect."}`
              : `Running ${runningLabel}`}
            {!busy &&
              !restartTimedOut &&
              restartPending &&
              !restartSupported &&
              " · Restart the hub manually to apply the installed build."}
            {hasCheckError && restartPending && " · Couldn’t check the channel."}
          </div>
          {promoteRestartPrimary && !restartTimedOut && (
            <div className={CLASS.actions}>
              <Button variant="primary" size="sm" onClick={() => setConfirmingRestart(true)} disabled={busy}>
                Restart to apply
              </Button>
            </div>
          )}
          {alternate ? (
            <Disclosure
              id={`hub-alternate:${channel}:${onDisk}:${check?.latestCommit}`}
              ignoreBaseline
              summary={`Review ${offer || "the channel build"} instead`}
              data-testid="hub-alternate-build"
            >
              <div className={CLASS.details}>
                <span className={CLASS.muted}>
                  Installing this build replaces {staged || "the pending build"} before it runs.
                </span>
                {installActions}
              </div>
            </Disclosure>
          ) : (
            installActions
          )}
        </div>
        {check?.onDiskError !== undefined && (
          <div className={CLASS.structuralNotice}>
            <InlineNotice tone="danger">Can't read the on-disk build: {check.onDiskError}</InlineNotice>
          </div>
        )}
        {check?.applicable === true &&
          check.installTargetMatchesLaunch === false &&
          check.installTarget !== undefined && (
            <div className={CLASS.structuralNotice}>
              <InlineNotice tone="danger" data-testid="hub-install-target-mismatch">
                Install is unavailable: it would write {check.installTarget}, but this hub runs from a different binary.
                Use the managed installation.
              </InlineNotice>
            </div>
          )}
        {channel !== null && (
          <div className={CLASS.footer}>
            <div className={CLASS.actions}>
              <Button
                variant={
                  restartTimedOut || installReconcile || (hasCheckError && !promoteRestartPrimary)
                    ? "primary"
                    : "secondary"
                }
                size="sm"
                onClick={handleManualCheck}
                disabled={busy}
              >
                Check for updates
              </Button>
              {restartSupported && !restartPending && !restartTimedOut && (
                <Button variant="quiet" size="sm" onClick={() => setConfirmingRestart(true)} disabled={busy}>
                  Restart hub
                </Button>
              )}
            </div>
            {lastCheckedAt !== null && !hasCheckError && !busy && !restartTimedOut && !installReconcile && (
              <LastCheckedStamp value={lastCheckedAt} />
            )}
          </div>
        )}
        {(running || runningBuildTime || check) && (
          <div className={CLASS.details}>
            <Disclosure id="hub-build-details" ignoreBaseline summary="Build details" data-testid="hub-build-details">
              <div className={CLASS.ledger}>
                <div className={CLASS.row}>
                  <span className={CLASS.rowLabel}>Running</span>
                  <div className={CLASS.rowValue}>
                    <BuildReference
                      version={running}
                      commit={runningCommit}
                      releaseTag={runningReleaseTag}
                      repoBase={repoBase}
                    />
                  </div>
                  <BuildTimestamp iso={runningBuildTime} />
                </div>

                {showSeparateOnDiskRow && (
                  <div className={CLASS.row} data-testid="hub-on-disk-build">
                    <span className={CLASS.rowLabel}>On disk</span>
                    <div className={CLASS.rowValue}>
                      <BuildReference version={onDisk} commit={onDisk} repoBase={repoBase} />
                      <Chip tone="attention">Restart pending</Chip>
                    </div>
                    <BuildTimestamp iso={onDiskBuildTime} />
                  </div>
                )}

                {channel !== null && (
                  <div className={CLASS.row}>
                    <span className={CLASS.rowLabel}>{channel === "release" ? "Release" : "Snapshot"}</span>
                    <div className={CLASS.rowValue}>
                      <ChannelStatusValue
                        channel={channel}
                        checking={checking}
                        hasError={hasCheckError}
                        check={check}
                        onDiskMatchesLatest={onDiskMatchesLatest}
                        localBuild={localBuild}
                        installAvailable={installAvailable}
                        repoBase={repoBase}
                        runningCommit={runningCommit}
                        showCompareLink={showCompareLink}
                      />
                    </div>
                    <BuildTimestamp
                      iso={
                        checking || hasCheckError
                          ? undefined
                          : (check?.latestPublishedAt ?? (onDiskMatchesLatest ? onDiskBuildTime : undefined))
                      }
                    />
                  </div>
                )}
              </div>
            </Disclosure>
          </div>
        )}
      </Card>

      {restartDialog}
    </section>
  );
}
