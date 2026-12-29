import { type AppwireClientLike, HOST_POLL_MS, hostRequest, type MethodTypes, WireError } from "@evener/appwire-client";
import { useCallback, useEffect, useId, useRef, useState } from "react";
import { useIsMobile } from "../../../shell/useIsMobile";
import { useConnectionStore } from "../../../stores/connection";
import { OPERATION_POLL_MS } from "../../../stores/hostOps";
import { useHostAttachEpoch } from "../../../stores/hosts";
import surfaceStyles from "../../../styles/surface.module.css";
import {
  Button,
  Chip,
  ConfirmDialog,
  Disclosure,
  EmptyState,
  InlineNotice,
  isWebHref,
  ListRow,
  Loader,
  PropertyList,
  type PropertyListRow,
  SegmentedControl,
  Sheet,
  ShellCommandBlock,
  useFocusRehome,
} from "../../../widgets";
import styles from "./externalHarnesses.module.css";
import { HarnessLastFailure } from "./harnessLastFailure";
import { HostScopedSurface } from "./hostScopedSurface";
import { useSettingsPoll } from "./useSettingsPoll";

type Inventory = MethodTypes["evener/harness/list"]["result"];
type Entry = Inventory["entries"][number];
type Action = keyof typeof verbs;
type MCPMode = "traditional" | "full";

const PANE_HEADING = `${surfaceStyles.settingsSectionHeading} ${surfaceStyles.settingsSectionHeadingPaneTitle}`;
const BODY_HEADING = `${surfaceStyles.settingsSectionHeading} ${surfaceStyles.settingsSectionHeadingBody}`;

const modeOptions = [
  { value: "traditional" as const, label: "Traditional" },
  { value: "full" as const, label: "Full (Evener tools)" },
];

function entryMode(entry: Entry): MCPMode {
  return entry.mcpMode === "full" ? "full" : "traditional";
}

// A recorded failure is display-only, so it never dismisses an open confirm.
const withoutFailure = ({ lastFailure: _, ...rest }: Entry) => rest;
const verbs = {
  install: "Install connector",
  enable: "Enable",
  disable: "Stop offering",
  check: "Check connection",
  remove: "Remove",
};
const stages: Record<string, string> = {
  queued: "Queued",
  installing: "Installing",
  enabling: "Enabling",
  disabling: "Removing selection",
  checking: "Checking connection",
  removing: "Removing",
  complete: "Complete",
  failed: "Failed",
};
function active(entry: Entry) {
  const stage = entry.operation?.stage;
  return entry.inspecting || (stage !== undefined && stage !== "complete" && stage !== "failed");
}
// isConflict recognizes the hub's definite refusal of an action because a live
// session runs the harness (appwire.Conflict: data.evenerErrorInfo "conflict",
// appwire/errors.go). The discriminator, never the shared code, so a sibling
// conflict keeps its own handling.
function isConflict(err: unknown) {
  return err instanceof WireError && err.evenerErrorInfo === "conflict";
}
function actions(entry: Entry): Action[] {
  if (active(entry)) return [];
  const result: Action[] = [];
  if (entry.repairRequired) result.push("check");
  if (!entry.manual && entry.registered) result.push("disable");
  if (entry.installed && !entry.repairRequired) {
    if (entry.builtIn && !entry.registered && !entry.manual) result.push("enable");
    if (entry.registered) result.push("check");
  }
  // Evener installs only the connector, so a resolved agent never hides
  // Install and a missing agent never makes the connector present. Installed
  // also gates it: a hub running an older release never sends the connector
  // field, and an installed row from that host must not offer an install the
  // host cannot perform.
  if (!entry.manual && !entry.installed && !entry.repairRequired && entry.recipe?.supported && !entry.connector)
    result.push("install");
  // A damaged managed publication is removable too: Remove is how an operator
  // clears a connector repair cannot fix.
  if (!entry.manual && (entry.connector || entry.launchBlocked || entry.leftover || entry.repairRequired)) {
    result.push("remove");
  }
  return result;
}
function connectorName(entry: Entry) {
  const path = entry.connector ?? "";
  return path.slice(path.lastIndexOf("/") + 1) || entry.recipe?.packages[0] || "";
}
// Current built-in rows always report the resolved agent's source. A hub on
// the previous release never sends it, and its install downloads the full
// bundle and enables the selection, so the connector-only wording would
// misdescribe what that host does.
function installVerb(entry: Entry) {
  return entry.agentSource ? verbs.install : "Install and enable";
}
function confirmTitle(entry: Entry, action: "install" | "disable" | "remove") {
  if (action === "install") return `${installVerb(entry)} ${entry.agentSource ? "for " : ""}${entry.label}?`;
  return `${verbs[action]} ${entry.label}?`;
}
function stageLabel(stage: string) {
  return Object.hasOwn(stages, stage) ? stages[stage] : "Setup";
}
function installRecovery(reason: string | undefined) {
  switch (reason) {
    case "disk_full":
      return "Free space on the selected host, then retry.";
    case "download":
      return "The download did not finish. Check the selected host’s network connection and access to the package source, then retry.";
    case "verification":
      return "The package failed verification. If retrying does not help, report the harness and package version.";
    default:
      return "Retry. If setup fails again, ask the host administrator to check the installation.";
  }
}
function connectionLabel(connection: string | undefined) {
  if (connection === "opened") return "ACP session opened";
  if (connection === "loginRequired") return "Connection check requires sign-in";
  if (connection === "failed") return "Connection check failed";
  return "Connection not checked";
}
function rowMeta(entry: Entry): string | undefined {
  const parts: string[] = [];
  if (entry.configuredCommand) {
    parts.push(entry.configuredCommand);
  } else {
    if (entry.agent) {
      parts.push(entry.agentVersion ? `${entry.agent} ${entry.agentVersion}` : entry.agent);
    }
    const connector = connectorName(entry);
    if (connector) {
      parts.push(entry.connectorVersion ? `${connector} ${entry.connectorVersion}` : connector);
    }
  }
  // A missing program already has a dedicated status chip.
  if (!entry.missing && !entry.manual && !entry.installed && entry.recipe && !entry.recipe.supported) {
    parts.push(entry.recipe.unsupportedReason ?? "no supported installer");
  }
  return parts.length > 0 ? parts.join(" · ") : undefined;
}
function harnessChips(entry: Entry) {
  const needsLogin = entry.connection === "loginRequired" || entry.turnLoginRequired;
  const launchable = entry.registered && entry.installed && !entry.launchBlocked;
  return (
    <>
      {active(entry) ? (
        <Chip tone="attention" kind="operation">
          {entry.inspecting ? "Verifying…" : stageLabel(entry.operation?.stage ?? "")}
        </Chip>
      ) : launchable ? (
        <Chip tone="alive" kind="status" data-launch-available>
          Available
        </Chip>
      ) : entry.installed ? (
        <Chip tone="neutral" kind="status">
          Installed
        </Chip>
      ) : (
        <Chip tone="neutral" kind="status">
          Not installed
        </Chip>
      )}
      {(entry.repairRequired || entry.launchBlocked) && (
        <Chip tone="danger" kind="repair">
          Repair required
        </Chip>
      )}
      {entry.fullModeSupported && entryMode(entry) === "full" && (
        <Chip tone="neutral" variant="quiet" kind="mode">
          Full tools
        </Chip>
      )}
      {entry.manual && (
        <Chip tone="neutral" variant="quiet" kind="source">
          Manual
        </Chip>
      )}
      {entry.fullModeError && (
        <Chip tone="danger" kind="full-mode-error">
          Upgrade required
        </Chip>
      )}
      {needsLogin && (
        <Chip tone="attention" kind="login">
          Sign-in required
        </Chip>
      )}
      {entry.missing && (
        <Chip tone="attention" kind="missing">
          Needs {entry.missing.program}
        </Chip>
      )}
      {(entry.lastFailure || entry.connection === "failed" || entry.operation?.stage === "failed") && (
        <Chip tone="danger" kind="failure">
          Failed
        </Chip>
      )}
    </>
  );
}
function harnessFacts(entry: Entry): PropertyListRow[] {
  const rows: PropertyListRow[] = [
    {
      label: "Status",
      wrap: true,
      value: (
        <>
          {entry.installed ? "Installed" : "Not installed"} · {entry.registered ? "Registered" : "Not registered"}
        </>
      ),
    },
    {
      label: "Connection",
      wrap: true,
      rowProps: { "data-connection": entry.connection ?? "unknown" },
      value: connectionLabel(entry.connection),
    },
  ];
  const connector = connectorName(entry);
  if (connector) {
    rows.push({
      label: "Connector",
      wrap: true,
      rowProps: { "data-connector": "" },
      value: (
        <>
          <code className={styles.inlineCode}>{connector}</code>
          {entry.connectorVersion && (
            <>
              {" "}
              <span data-connector-version>{entry.connectorVersion}</span>
            </>
          )}
        </>
      ),
    });
  }
  if (entry.configuredCommand) {
    rows.push({
      label: "Command",
      mono: true,
      wrap: true,
      rowProps: { "data-configured-command": "" },
      value: <code className={styles.inlineCode}>{entry.configuredCommand}</code>,
    });
  }
  if (entry.agent) {
    rows.push({
      label: "Agent",
      wrap: true,
      rowProps: { "data-agent": "" },
      value: (
        <>
          {entry.agent}
          {entry.agentVersion && (
            <>
              {" "}
              <span data-agent-version>{entry.agentVersion}</span>
            </>
          )}
          {entry.agentSource && (
            <>
              {" "}
              <span data-agent-source>({entry.agentSource})</span>
            </>
          )}
        </>
      ),
    });
  }
  if (entry.agentPath) {
    rows.push({
      label: "Agent path",
      mono: true,
      wrap: true,
      value: (
        <code className={styles.inlineCode} data-agent-path>
          {entry.agentPath}
        </code>
      ),
    });
  }
  if (entry.configPath) {
    rows.push({
      label: "Registry",
      mono: true,
      wrap: true,
      value: <code className={styles.inlineCode}>{entry.configPath}</code>,
    });
  }
  if (entry.shadowed && entry.shadowed.length > 0) {
    rows.push({
      label: "Shadowed",
      wrap: true,
      value: (
        <div className={styles.shadowedList}>
          {entry.shadowed.map((copy) => (
            <div key={`${copy.program}:${copy.path}`} data-shadowed={copy.state}>
              {copy.program} at <code className={styles.inlineCode}>{copy.path}</code>:{" "}
              {copy.state === "not_executable"
                ? "present but cannot run (no execute permission, or a broken link)"
                : "not used, an earlier copy on the search path takes precedence"}
            </div>
          ))}
        </div>
      ),
    });
  }
  return rows;
}
function actionVariant(action: Action): "primary" | "secondary" | "quiet" {
  if (action === "install" || action === "enable") return "primary";
  if (action === "disable") return "quiet";
  return "secondary";
}
function RefusalNotice({ refusal }: { refusal: "conflict" | "uncertain" }) {
  return (
    <InlineNotice tone="danger" data-reason={refusal}>
      {refusal === "conflict"
        ? "A session is running this harness on the host, so the host refused to remove it. Stop that session, then remove again."
        : "The host did not confirm the action. Check the current installation and operation below before trying again."}
    </InlineNotice>
  );
}
function HarnessSheetBody({
  entry,
  inventory,
  host,
  client,
  busy,
  refusal,
  onRun,
  onConfirm,
  onSetMode,
}: {
  entry: Entry;
  inventory: Inventory;
  host: string;
  client: AppwireClientLike;
  busy: boolean;
  refusal: "conflict" | "uncertain" | null;
  onRun: (entry: Entry, action: Action) => void;
  onConfirm: (entry: Entry, action: "install" | "disable" | "remove") => void;
  onSetMode: (entry: Entry, mode: MCPMode) => void;
}) {
  const modeErrorId = useId();
  const [loginOpen, setLoginOpen] = useState(false);

  const needsLogin = entry.connection === "loginRequired" || entry.turnLoginRequired;
  // Pi can open an ACP session before a provider is configured.
  const piSetup = entry.id === "pi" && !!entry.loginCommand;
  const showLogin = piSetup || needsLogin;
  const operation = entry.operation;
  const available = actions(entry);
  const primaryActions = available.filter((action) => action !== "remove");
  const canRemove = available.includes("remove");

  return (
    <div className={styles.sheetBody} data-harness-detail={entry.id}>
      <div className={styles.statusRow}>{harnessChips(entry)}</div>
      {refusal && <RefusalNotice refusal={refusal} />}
      {entry.inspecting && <InlineNotice live="status">Verifying installed components…</InlineNotice>}
      {operation && (
        <InlineNotice tone={operation.stage === "failed" ? "danger" : "neutral"} live="status">
          {stageLabel(operation.stage)}
          {operation.stage === "failed" && operation.failedStage ? `: ${stageLabel(operation.failedStage)}` : ""}
          {operation.stage === "failed" && operation.action === "install" && (
            <>. {installRecovery(operation.failureReason)}</>
          )}
        </InlineNotice>
      )}
      {entry.missing && (
        <InlineNotice live="off" data-missing>
          Needs <code className={styles.inlineCode}>{entry.missing.program}</code>.{" "}
          {entry.missing.install && (
            <>
              Install it from{" "}
              {isWebHref(entry.missing.install) ? (
                <a className={styles.link} href={entry.missing.install} target="_blank" rel="noreferrer">
                  {entry.missing.install}
                </a>
              ) : (
                <code className={styles.inlineCode} data-missing-install>
                  {entry.missing.install}
                </code>
              )}
            </>
          )}
        </InlineNotice>
      )}
      {!entry.installed && entry.manual && (
        <InlineNotice tone="danger" live="off">
          Repair the executable in the manual configuration.
        </InlineNotice>
      )}
      {!entry.manual && !entry.installed && entry.recipe && !entry.recipe.supported && (
        <InlineNotice live="off" data-installer-note>
          {entry.recipe.unsupportedReason ?? "No supported installer on this host."}
        </InlineNotice>
      )}
      {entry.repairRequired && (
        <InlineNotice tone="danger" live="off">
          Manual repair required{entry.repairComponent ? `: ${entry.repairComponent}` : ""}. Check again after repair.
        </InlineNotice>
      )}
      {entry.leftover && (
        <InlineNotice live="off" data-leftover>
          Evener no longer uses files in this harness’s managed directory.
          {/* Manual rows never offer Remove, so their leftover note names no
              action the row cannot perform. */}
          {!entry.manual && " Remove clears them."}
        </InlineNotice>
      )}
      {entry.turnLoginRequired && <InlineNotice live="off">Sign-in required during a session turn.</InlineNotice>}
      {entry.fullModeSupported && (
        <div className={styles.sheetSection} data-mode-control data-mcp-mode={entryMode(entry)}>
          <SegmentedControl
            label={`${entry.label} tool mode`}
            size="sm"
            value={entryMode(entry)}
            options={modeOptions}
            disabled={busy || active(entry)}
            aria-describedby={entry.fullModeError ? modeErrorId : undefined}
            onChange={(next) => onSetMode(entry, next)}
          />
          <p className={styles.caption}>
            Full mode replaces the harness’s built-in prompt and tools with Evener’s tools over MCP.
          </p>
          {entry.fullModeError && (
            <div data-full-mode-error>
              <InlineNotice id={modeErrorId} tone="danger">
                {entry.fullModeError}
              </InlineNotice>
            </div>
          )}
        </div>
      )}
      <PropertyList rows={harnessFacts(entry)} />
      {showLogin && (
        <div data-action="instructions">
          <Disclosure summary="Sign-in instructions" open={loginOpen} onOpenChange={setLoginOpen}>
            <div className={styles.loginBody}>
              <p className={styles.caption}>
                Sign in with the vendor as <strong>{inventory.account}</strong> on <strong>{inventory.host}</strong>.{" "}
                {piSetup ? "Choose a provider in Pi, then try a prompt." : "Then check the connection again."}
              </p>
              {entry.loginCommand && <ShellCommandBlock command={entry.loginCommand} />}
            </div>
          </Disclosure>
        </div>
      )}
      {entry.lastFailure && (
        <HarnessLastFailure
          key={`${entry.id}:${entry.lastFailure.time ?? ""}`}
          client={client}
          host={host}
          hostName={inventory.host}
          id={entry.id}
          failure={entry.lastFailure}
        />
      )}
      {primaryActions.length > 0 && (
        <div className={styles.sheetActions}>
          <h3 className={BODY_HEADING}>Actions</h3>
          <div className={styles.actionRow}>
            {primaryActions.map((action) => (
              <Button
                key={action}
                size="sm"
                variant={actionVariant(action)}
                data-action={action}
                disabled={busy}
                onClick={() =>
                  action === "enable" || action === "check" ? onRun(entry, action) : onConfirm(entry, action)
                }
              >
                {action === "check" && (needsLogin || entry.repairRequired)
                  ? "Check again"
                  : action === "install"
                    ? installVerb(entry)
                    : verbs[action]}
              </Button>
            ))}
          </div>
        </div>
      )}
      {canRemove && (
        <>
          <hr className={styles.sheetDivider} />
          <div className={styles.sheetActions}>
            <div className={styles.actionRow}>
              <Button
                size="sm"
                variant="dangerQuiet"
                data-action="remove"
                disabled={busy}
                onClick={() => onConfirm(entry, "remove")}
              >
                {verbs.remove}
              </Button>
            </div>
          </div>
        </>
      )}
    </div>
  );
}
function HarnessBody({ host, client }: { host: string; client: AppwireClientLike }) {
  const isMobile = useIsMobile();
  const focusRoot = useRef<HTMLElement>(null);
  useFocusRehome(focusRoot);
  const [result, setResult] = useState<Inventory | "unavailable" | null>(null);
  const unavailable = result === "unavailable";
  const inventory = unavailable ? null : result;
  const [refusal, setRefusal] = useState<{ entryId: string; reason: "conflict" | "uncertain" } | null>(null);
  const [busy, setBusy] = useState(false);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [confirm, setConfirm] = useState<{
    entry: Entry;
    account: string;
    host: string;
    action: "install" | "disable" | "remove";
  } | null>(null);
  const seq = useRef(0);
  const request = useRef(false);
  const reading = useRef(false);
  const refresh = useCallback(async () => {
    if (reading.current) return;
    reading.current = true;
    const ticket = ++seq.current;
    try {
      const reply = await hostRequest(client, host, "evener/harness/list", {});
      if (ticket !== seq.current) return;
      setResult(reply);
      setSelectedId((current) =>
        current !== null && reply.entries.some((entry) => entry.id === current) ? current : null,
      );
      setConfirm((current) => {
        if (!current || current.host !== reply.host || current.account !== reply.account) return null;
        const entry = reply.entries.find((row) => row.id === current.entry.id);
        return entry && JSON.stringify(withoutFailure(entry)) === JSON.stringify(withoutFailure(current.entry))
          ? { ...current, entry }
          : null;
      });
    } catch {
      if (ticket !== seq.current) return;
      setSelectedId(null);
      setConfirm(null);
      setResult("unavailable");
    } finally {
      if (ticket === seq.current) reading.current = false;
    }
  }, [client, host]);
  useEffect(() => {
    void refresh();
    return () => {
      ++seq.current;
      reading.current = false;
      request.current = false;
    };
  }, [refresh]);
  useSettingsPoll(inventory?.entries.some(active) ? OPERATION_POLL_MS : HOST_POLL_MS, () => {
    if (!request.current) void refresh();
  });
  async function run(entry: Entry, action: Action) {
    if (request.current || !actions(entry).includes(action)) return;
    request.current = true;
    reading.current = false;
    setBusy(true);
    setConfirm(null);
    setRefusal(null);
    const ticket = ++seq.current;
    try {
      await hostRequest(client, host, "evener/harness/action", { id: entry.id, action });
    } catch (err) {
      // A live session running the harness is a definite refusal, not an
      // unknown outcome: the hub stamps the conflict discriminator on it.
      if (ticket === seq.current) {
        setRefusal({ entryId: entry.id, reason: isConflict(err) ? "conflict" : "uncertain" });
      }
    }
    if (ticket !== seq.current) return;
    // Even a lost reply may have started the operation. Read the host before
    // offering another action; never replay a mutation to recover its result.
    await refresh();
    request.current = false;
    setBusy(false);
  }
  async function setMode(entry: Entry, mode: MCPMode) {
    if (request.current || !entry.fullModeSupported || active(entry) || mode === entryMode(entry)) return;
    request.current = true;
    reading.current = false;
    setBusy(true);
    setConfirm(null);
    setRefusal(null);
    const ticket = ++seq.current;
    try {
      await hostRequest(client, host, "evener/harness/setMode", { id: entry.id, mode });
    } catch {
      if (ticket === seq.current) setRefusal({ entryId: entry.id, reason: "uncertain" });
    }
    if (ticket !== seq.current) return;
    // Even a lost reply may have updated the registry. Read the host before
    // offering another change; never replay a mutation to recover its result.
    await refresh();
    request.current = false;
    setBusy(false);
  }
  const selectedEntry =
    selectedId !== null && inventory ? inventory.entries.find((entry) => entry.id === selectedId) : undefined;
  const activeConfirm = confirm && inventory?.entries.includes(confirm.entry) ? confirm : null;
  const sheetRefusal = selectedEntry && refusal?.entryId === selectedEntry.id ? refusal.reason : null;
  return (
    <section ref={focusRoot} className={styles.page}>
      <h2 className={PANE_HEADING}>External harnesses</h2>
      <p className={styles.help}>
        Manage adapters for new sessions. A check opens an ACP session without sending a prompt.
      </p>
      {refusal && !selectedEntry && <RefusalNotice refusal={refusal.reason} />}
      {unavailable ? (
        <InlineNotice
          tone="danger"
          live="status"
          action={
            <Button size="sm" data-action="refresh" onClick={() => void refresh()}>
              Refresh inventory
            </Button>
          }
        >
          Harness settings are unavailable on {host}. Check the host connection, version, and configuration access.
        </InlineNotice>
      ) : !inventory ? (
        <Loader label="Reading harnesses…" />
      ) : inventory.entries.length === 0 ? (
        <EmptyState
          size="compact"
          title="No external harnesses"
          hint="Install a supported connector or register a harness in acp-harnesses.toml on this host."
        />
      ) : (
        <ul className={styles.list} aria-label="External harnesses">
          {inventory.entries.map((entry) => (
            <li key={entry.id} data-harness={entry.id}>
              <ListRow
                label={<span data-harness-name="">{entry.label}</span>}
                chips={harnessChips(entry)}
                meta={rowMeta(entry)}
                onSelect={() => setSelectedId(entry.id)}
              />
            </li>
          ))}
        </ul>
      )}
      <Sheet
        open={selectedEntry !== undefined && inventory !== null}
        onClose={() => {
          setConfirm(null);
          setRefusal((current) => (current?.entryId === selectedId ? null : current));
          setSelectedId(null);
        }}
        title={selectedEntry?.label ?? ""}
        side={isMobile ? "bottom" : "right"}
        size="wide"
      >
        {selectedEntry && inventory && (
          <HarnessSheetBody
            key={selectedEntry.id}
            entry={selectedEntry}
            inventory={inventory}
            host={host}
            client={client}
            busy={busy}
            refusal={sheetRefusal}
            onRun={(entry, action) => void run(entry, action)}
            onConfirm={(entry, action) =>
              setConfirm({ entry, action, host: inventory.host, account: inventory.account })
            }
            onSetMode={(entry, mode) => void setMode(entry, mode)}
          />
        )}
      </Sheet>
      <ConfirmDialog
        open={activeConfirm !== null}
        title={activeConfirm ? confirmTitle(activeConfirm.entry, activeConfirm.action) : ""}
        confirmLabel={
          activeConfirm
            ? activeConfirm.action === "install"
              ? installVerb(activeConfirm.entry)
              : verbs[activeConfirm.action]
            : ""
        }
        destructive={activeConfirm ? activeConfirm.action !== "install" : false}
        onCancel={() => setConfirm(null)}
        onConfirm={() => {
          if (activeConfirm) void run(activeConfirm.entry, activeConfirm.action);
        }}
      >
        {activeConfirm && inventory && (
          <div className={styles.confirmBody}>
            <p className={styles.confirmMeta}>
              Account: {inventory.account} · Host: {inventory.host}
            </p>
            {activeConfirm.action === "install" ? (
              activeConfirm.entry.recipe && (
                <PropertyList
                  layout="stacked"
                  rows={[
                    { label: "Packages", value: activeConfirm.entry.recipe.packages.join(", "), mono: true },
                    { label: "Versions", value: activeConfirm.entry.recipe.versions.join(", "), mono: true },
                    { label: "Sources", value: activeConfirm.entry.recipe.sources.join(", "), mono: true },
                  ]}
                />
              )
            ) : activeConfirm.action === "remove" ? (
              <p className={styles.help}>
                Evener deletes this harness’s managed directory and everything in it, including any files an earlier
                installation left behind. The enabled selection and saved sessions are unaffected.
              </p>
            ) : (
              <p className={styles.help}>
                Running sessions and history stay intact. To resume a stopped session, you may need to enable this
                harness again.
              </p>
            )}
          </div>
        )}
      </ConfirmDialog>
    </section>
  );
}
function ConnectedInventory({ host }: { host: string }) {
  const client = useConnectionStore((state) => state.client);
  const ready = useConnectionStore((state) => state.state === "ready");
  const epoch = useHostAttachEpoch(host);
  const [owner, setOwner] = useState({ client, serial: 0 });
  if (owner.client !== client) setOwner({ client, serial: owner.serial + 1 });
  return client && ready ? (
    <HarnessBody key={`${owner.serial}:${epoch}`} host={host} client={client} />
  ) : (
    <p className={styles.status} role="status">
      Waiting for a connection to {host}.
    </p>
  );
}
export function ExternalHarnessesSection() {
  return <HostScopedSurface>{(host) => <ConnectedInventory host={host} />}</HostScopedSurface>;
}
