import { type AppwireClientLike, HOST_POLL_MS, hostRequest, type MethodTypes, WireError } from "@evener/appwire-client";
import { useCallback, useEffect, useId, useRef, useState } from "react";
import { useConnectionStore } from "../../../stores/connection";
import { OPERATION_POLL_MS } from "../../../stores/hostOps";
import { useHostAttachEpoch } from "../../../stores/hosts";
import {
  Button,
  ConfirmDialog,
  InlineNotice,
  isWebHref,
  Loader,
  PropertyList,
  SegmentedControl,
} from "../../../widgets";
import styles from "./externalHarnesses.module.css";
import { HarnessLastFailure } from "./harnessLastFailure";
import { HostScopedSurface } from "./hostScopedSurface";
import { useSettingsPoll } from "./useSettingsPoll";

type Inventory = MethodTypes["evener/harness/list"]["result"];
type Entry = Inventory["entries"][number];
type Action = keyof typeof verbs;
type MCPMode = "traditional" | "full";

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
function HarnessBody({ host, client }: { host: string; client: AppwireClientLike }) {
  const [result, setResult] = useState<Inventory | "unavailable" | null>(null);
  const unavailable = result === "unavailable";
  const inventory = unavailable ? null : result;
  const [refusal, setRefusal] = useState<"conflict" | "uncertain" | null>(null);
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState<{
    entry: Entry;
    account: string;
    host: string;
    action: "install" | "disable" | "remove";
  } | null>(null);
  const [instructions, setInstructions] = useState("");
  const modeErrorPrefix = useId();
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
      setConfirm((current) => {
        if (!current || current.host !== reply.host || current.account !== reply.account) return null;
        const entry = reply.entries.find((row) => row.id === current.entry.id);
        return entry && JSON.stringify(withoutFailure(entry)) === JSON.stringify(withoutFailure(current.entry))
          ? { ...current, entry }
          : null;
      });
    } catch {
      if (ticket !== seq.current) return;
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
      if (ticket === seq.current) setRefusal(isConflict(err) ? "conflict" : "uncertain");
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
      if (ticket === seq.current) setRefusal("uncertain");
    }
    if (ticket !== seq.current) return;
    // Even a lost reply may have updated the registry. Read the host before
    // offering another change; never replay a mutation to recover its result.
    await refresh();
    request.current = false;
    setBusy(false);
  }
  return (
    <>
      <h2>External harnesses</h2>
      <p>Manage the adapters offered in New Session. Checking opens an ACP session without sending a prompt.</p>
      {refusal && (
        <InlineNotice data-reason={refusal}>
          {refusal === "conflict"
            ? "A session is running this harness on the host, so the host refused to remove it. Stop that session, then remove again."
            : "The host did not confirm the action. Check the current installation and operation below before trying again."}
        </InlineNotice>
      )}
      {unavailable ? (
        <InlineNotice
          action={
            <Button data-action="refresh" onClick={() => void refresh()}>
              Refresh inventory
            </Button>
          }
        >
          Harness settings are unavailable on {host}. Check the host connection, version, and configuration access.
        </InlineNotice>
      ) : !inventory ? (
        <Loader label="Reading harnesses…" />
      ) : (
        <PropertyList
          rows={inventory.entries.map((entry) => {
            const needsLogin = entry.connection === "loginRequired" || entry.turnLoginRequired;
            // Pi can open an ACP session before a provider is configured.
            const piSetup = entry.id === "pi" && !!entry.loginCommand;
            const showLogin = piSetup || needsLogin;
            const operation = entry.operation;
            return {
              label: entry.label,
              wrap: true,
              rowProps: { "data-harness": entry.id },
              value: (
                <>
                  <div>
                    {entry.installed ? "Installed" : "Not installed"} ·{" "}
                    {entry.registered ? "Registered" : "Not registered"}
                  </div>
                  {connectorName(entry) && (
                    <div data-connector>
                      Connector <code>{connectorName(entry)}</code>
                      {entry.connectorVersion && (
                        <>
                          {" "}
                          <span data-connector-version>{entry.connectorVersion}</span>
                        </>
                      )}
                    </div>
                  )}
                  {entry.configuredCommand && (
                    <div data-configured-command>
                      Command <code>{entry.configuredCommand}</code>
                    </div>
                  )}
                  {entry.agent && (
                    <div data-agent>
                      Agent {entry.agent}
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
                    </div>
                  )}
                  {entry.agentPath && (
                    <div>
                      <code data-agent-path>{entry.agentPath}</code>
                    </div>
                  )}
                  {entry.shadowed?.map((copy) => (
                    <div key={`${copy.program}:${copy.path}`} data-shadowed={copy.state}>
                      {copy.program} at <code>{copy.path}</code>:{" "}
                      {copy.state === "not_executable"
                        ? "present but cannot run (no execute permission, or a broken link)"
                        : "not used, an earlier copy on the search path takes precedence"}
                    </div>
                  ))}
                  {entry.missing && (
                    <div data-missing>
                      Needs <code>{entry.missing.program}</code>.{" "}
                      {entry.missing.install && (
                        <>
                          Install it from{" "}
                          {isWebHref(entry.missing.install) ? (
                            <a href={entry.missing.install} target="_blank" rel="noreferrer">
                              {entry.missing.install}
                            </a>
                          ) : (
                            <code data-missing-install>{entry.missing.install}</code>
                          )}
                        </>
                      )}
                    </div>
                  )}
                  {entry.leftover && (
                    <div data-leftover>
                      Evener no longer uses files in this harness’s managed directory.
                      {/* Manual rows never offer Remove, so their leftover note names no
                          action the row cannot perform. */}
                      {!entry.manual && " Remove clears them."}
                    </div>
                  )}
                  {entry.registered && entry.installed && !entry.launchBlocked && (
                    <div data-launch-available>Available in New Session</div>
                  )}
                  {entry.fullModeSupported && (
                    <div className={styles.modeControl} data-mode-control data-mcp-mode={entryMode(entry)}>
                      <SegmentedControl
                        label={`${entry.label} tool mode`}
                        size="sm"
                        value={entryMode(entry)}
                        options={modeOptions}
                        disabled={busy || active(entry)}
                        aria-describedby={entry.fullModeError ? `${modeErrorPrefix}-${entry.id}` : undefined}
                        onChange={(next) => void setMode(entry, next)}
                      />
                    </div>
                  )}
                  {entry.fullModeError && (
                    <div className={styles.modeWarning} data-full-mode-error>
                      <InlineNotice id={`${modeErrorPrefix}-${entry.id}`} tone="danger">
                        {entry.fullModeError}
                      </InlineNotice>
                    </div>
                  )}
                  {entry.inspecting && <div role="status">Verifying installed components…</div>}
                  {entry.configPath && <code>{entry.configPath}</code>}
                  {!entry.installed && entry.manual && <div>Repair the executable in the manual configuration.</div>}
                  {!entry.manual && !entry.installed && entry.recipe && !entry.recipe.supported && (
                    <div data-installer-note>
                      {entry.recipe.unsupportedReason ?? "No supported installer on this host."}
                    </div>
                  )}
                  {entry.repairRequired && (
                    <div>
                      Manual repair required{entry.repairComponent ? `: ${entry.repairComponent}` : ""}. Check again
                      after repair.
                    </div>
                  )}
                  <div data-connection={entry.connection ?? "unknown"}>
                    {entry.connection === "opened"
                      ? "ACP session opened"
                      : entry.connection === "loginRequired"
                        ? "Connection check requires sign-in"
                        : entry.connection === "failed"
                          ? "Connection check failed"
                          : "Connection not checked"}
                  </div>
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
                  {entry.turnLoginRequired && <div>Sign-in required during a session turn.</div>}
                  {operation && (
                    <div role="status">
                      {stageLabel(operation.stage)}
                      {operation.stage === "failed" && operation.failedStage
                        ? `: ${stageLabel(operation.failedStage)}`
                        : ""}
                      {operation.stage === "failed" && operation.action === "install" && (
                        <>. {installRecovery(operation.failureReason)}</>
                      )}
                    </div>
                  )}
                  {showLogin && instructions === entry.id && (
                    <p>
                      Sign in with the vendor as <strong>{inventory.account}</strong> on{" "}
                      <strong>{inventory.host}</strong>.{" "}
                      {entry.loginCommand && (
                        <>
                          Run <code>{entry.loginCommand}</code> there.{" "}
                        </>
                      )}
                      {piSetup ? "Choose a provider in Pi, then try a prompt." : "Then check the connection again."}
                    </p>
                  )}
                </>
              ),
              actions: (
                <div className={styles.actions}>
                  {showLogin && (
                    <Button
                      size="sm"
                      data-action="instructions"
                      aria-expanded={instructions === entry.id}
                      onClick={() => setInstructions(instructions === entry.id ? "" : entry.id)}
                    >
                      Sign-in instructions
                    </Button>
                  )}
                  {actions(entry).map((action) => (
                    <Button
                      key={action}
                      size="sm"
                      data-action={action}
                      disabled={busy}
                      onClick={() =>
                        action === "enable" || action === "check"
                          ? void run(entry, action)
                          : setConfirm({ entry, action, host: inventory.host, account: inventory.account })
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
              ),
            };
          })}
        />
      )}
      {confirm && inventory?.entries.includes(confirm.entry) && (
        <ConfirmDialog
          open
          title={confirmTitle(confirm.entry, confirm.action)}
          confirmLabel={confirm.action === "install" ? installVerb(confirm.entry) : verbs[confirm.action]}
          destructive={confirm.action !== "install"}
          onCancel={() => setConfirm(null)}
          onConfirm={() => void run(confirm.entry, confirm.action)}
        >
          <p>
            Account: {inventory.account} · Host: {inventory.host}
          </p>
          {confirm.action === "install" ? (
            confirm.entry.recipe && (
              <PropertyList
                layout="stacked"
                rows={[
                  { label: "Packages", value: confirm.entry.recipe.packages.join(", ") },
                  { label: "Versions", value: confirm.entry.recipe.versions.join(", ") },
                  { label: "Sources", value: confirm.entry.recipe.sources.join(", ") },
                ]}
              />
            )
          ) : confirm.action === "remove" ? (
            <p>
              Evener deletes this harness’s managed directory and everything in it, including any files an earlier
              installation left behind. The enabled selection and saved sessions are unaffected.
            </p>
          ) : (
            <p>
              Running sessions and history stay intact. To resume a stopped session, you may need to enable this harness
              again.
            </p>
          )}
        </ConfirmDialog>
      )}
    </>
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
    <p role="status">Waiting for a connection to {host}.</p>
  );
}
export function ExternalHarnessesSection() {
  return <HostScopedSurface>{(host) => <ConnectedInventory host={host} />}</HostScopedSurface>;
}
