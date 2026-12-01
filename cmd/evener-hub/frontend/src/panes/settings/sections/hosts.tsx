import {
  friendlyErrorMessage,
  HOST_CHANGED_MESSAGE,
  HOST_ENTRY_FIELD_TEXT,
  HOST_POLL_MS,
  type HostDiagnostic,
  type HostEntry,
  type HostHealAction,
  type HostPlan,
  type HostRow,
  hostChangedSinceOpened,
  hostFieldError,
  type NormalizedHostDiagnostic,
  normalizeHostDiagnostic,
  resolveAttachDiagnostic,
  rootsFromText,
  rootsToText,
} from "@evener/appwire-client";
import { type ReactNode, useEffect, useMemo, useRef, useState } from "react";
import { useIsMobile } from "../../../shell/useIsMobile";
import { connectionStore, readyConnectionTransition, useConnectionStore } from "../../../stores/connection";
import {
  clearedOutcomeLine,
  deployRefusalAction,
  type HostOpRecovery,
  type HostOpRefusal,
  hostOperationView,
  hostOpRefusal,
  hostOpsStore,
  operationNeedsRead,
  operationReadPending,
  operationShownOnHost,
  planNoTokenAction,
  restartRefusalAction,
  retryArmResolved,
  retryOutcomeLine,
  TEARDOWN_RECOVER_STATEMENT,
  teardownRecoverRefusalAction,
  teardownRetryRefusalAction,
  useHostOpsStore,
} from "../../../stores/hostOps";
import { hostsStore, useHostsStore } from "../../../stores/hosts";
import { type HubUpdateStoreState, hubUpdateStore, useHubUpdateStore } from "../../../stores/hubUpdate";
import { fnv1a32 } from "../../../stores/shardedMap";
import {
  Button,
  Chip,
  CodeBlock,
  ConfirmDialog,
  Dialog,
  Disclosure,
  EmptyState,
  FormRow,
  InlineNotice,
  Input,
  ListRow,
  Loader,
  PropertyList,
  type PropertyListRow,
  Sheet,
  Textarea,
  useFocusRehome,
  useToasts,
  VisuallyHidden,
} from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./hosts.module.css";
import { SectionGate } from "./sectionGate";
import { Code } from "./settingsField";
import { useConnectedEffect } from "./useConnectedEffect";
import { useSettingsPoll } from "./useSettingsPoll";

// How often the section reads a tracked operation's record while it is
// mounted (S15). The read is a cheap controller-local store read that never
// dials (08b §6, §10), and an operation runs for minutes, so one second keeps
// the row's progress line fresh without hammering the hub; unlike the row poll
// there is no separate slow cadence to settle for, because the read is exact
// and bounded (one record by id).
export const OPERATION_POLL_MS = 1000;

const CLASS = {
  root: requireClass(styles.root, "hosts.module.css", "root"),
  help: requireClass(styles.help, "hosts.module.css", "help"),
  list: requireClass(styles.list, "hosts.module.css", "list"),
  form: requireClass(styles.form, "hosts.module.css", "form"),
  planFields: requireClass(styles.planFields, "hosts.module.css", "planFields"),
  planNotice: requireClass(styles.planNotice, "hosts.module.css", "planNotice"),
  buttonRow: requireClass(styles.buttonRow, "hosts.module.css", "buttonRow"),
  sheetBody: requireClass(styles.sheetBody, "hosts.module.css", "sheetBody"),
  chipRow: requireClass(styles.chipRow, "hosts.module.css", "chipRow"),
  operation: requireClass(styles.operation, "hosts.module.css", "operation"),
  sheetActions: requireClass(styles.sheetActions, "hosts.module.css", "sheetActions"),
  sheetDivider: requireClass(styles.sheetDivider, "hosts.module.css", "sheetDivider"),
  diagnostic: requireClass(styles.diagnostic, "hosts.module.css", "diagnostic"),
};

export interface HostsSectionProps {
  /** Unused - kept so this component's signature matches every other
   * dispatched settings section (see Settings.tsx's SECTION_COMPONENTS map). */
  sectionId: string;
}

type HostDialogState = { mode: "add" } | { mode: "edit"; row: HostRow } | null;

function stateChip(row: HostRow, connecting: boolean) {
  if (row.removed) return <Chip tone="neutral">removed</Chip>;
  // connecting is the row's combined in-progress state, derived once by the
  // caller: a locally triggered attach or a server-reported midAttach.
  if (connecting) return <Chip tone="attention">connecting</Chip>;
  if (row.attached) return <Chip tone="alive">online</Chip>;
  return <Chip tone="neutral">offline</Chip>;
}

// The last attach's failure explains why a host is detached and Connect is
// back; on an attached or connecting host it is stale. The row and the sheet
// both show it under this one rule, normalized so only its summary sits
// inline and the raw text stays in the sheet's Technical details.
function shownAttachDiagnostic(row: HostRow, connecting: boolean): NormalizedHostDiagnostic | null {
  if (row.attached || connecting) return null;
  return normalizeHostDiagnostic(row.lastAttachError, row.lastAttachDiagnostic);
}

function rowDetail(row: HostRow, connecting: boolean): string | null {
  const parts: string[] = [];
  if (row.address) parts.push(row.address);
  // Version/OS/arch are the last-known facts the wire contract keeps on
  // offline rows, so they render detached too — the state chip carries the
  // live/offline state, and dropping them here would hide facts the moment
  // a host goes offline.
  if (row.hubVersion) parts.push(`hub ${row.hubVersion}`);
  if (row.os || row.arch) parts.push([row.os, row.arch].filter(Boolean).join("/"));
  // The row's origin names the file it lives in: the machine-managed hub.toml
  // for every host (registry spec 08 §6). Render the server's own value so the
  // pane cannot drift from the wire's answer.
  if (row.origin) parts.push(row.origin);
  const attachDiagnostic = shownAttachDiagnostic(row, connecting);
  if (attachDiagnostic !== null) parts.push(attachDiagnostic.summary);
  return parts.length > 0 ? parts.join(" · ") : null;
}

type HostOperationView = ReturnType<typeof hostOperationView>;

// rowMeta: the list row's one meta line. The operation's own line leads it - a
// failure's normalized summary, or a stopped read's notice - so the reason is
// on the list rather than only in the sheet; the raw technical detail never
// appears here, only behind the sheet's Technical details.
function rowMeta(row: HostRow, connecting: boolean, operationView: HostOperationView | null): string | undefined {
  const parts = [
    operationView?.unavailable ?? operationView?.diagnostic?.summary ?? operationView?.line ?? null,
    rowDetail(row, connecting),
  ];
  const meta = parts.filter((part): part is string => part !== null).join(" · ");
  return meta === "" ? undefined : meta;
}

function remnantOpen(row: HostRow): boolean {
  return (row.openRemnantId ?? "") !== "";
}

// hostTrouble: what the list announces about one host without its sheet open -
// a failed operation, a stopped operation read, an open remnant blocking
// Deploy. Each entry's reason is its data-reason hook.
function hostTrouble(
  row: HostRow,
  operationView: HostOperationView | null,
): { reason: "operation-failed" | "operation-unavailable" | "remnant-open"; text: string }[] {
  const trouble: { reason: "operation-failed" | "operation-unavailable" | "remnant-open"; text: string }[] = [];
  if (operationView?.tone === "danger") {
    const summary = operationView.diagnostic?.summary ?? operationView.line;
    const line = summary === null ? "" : `: ${summary}`;
    trouble.push({ reason: "operation-failed", text: `${row.name}: ${operationView.label}${line}` });
  }
  if (operationView !== null && operationView.unavailable !== null) {
    trouble.push({ reason: "operation-unavailable", text: `${row.name}: ${operationView.unavailable}` });
  }
  if (remnantOpen(row)) {
    trouble.push({ reason: "remnant-open", text: `${row.name}: teardown pending, open the host to repair it` });
  }
  return trouble;
}

/**
 * Settings -> Hosts (component 08 slice 1): the host registry surface. Rows
 * come from evener/host/list with truthful online state (attached rows read
 * the live channel, offline rows render last-known state, never dialing);
 * Add opens the full-entry Add/Edit dialog over evener/host/add, and a row's
 * Edit reopens the same dialog over evener/host/update with the name held
 * fixed — it is the immutable target, so edit mode only ever changes the
 * entry's other fields; Connect drives the same evener/host/attach the spawn
 * picker uses, with a retry affordance on failure; Remove confirms over
 * evener/host/remove. Every host lives in the machine-managed hub.toml and is
 * editable and removable here; the file's banner tells the operator that the
 * hub rewrites it in place and that comments and formatting are not
 * preserved.
 */
export function HostsSection(_props: HostsSectionProps) {
  const load = useHostsStore((s) => s.load);
  // The tracked operations, keyed by host name: each row renders its own
  // operation's progress/terminal state (S15).
  const operations = useHostOpsStore((s) => s.operations);
  const toasts = useToasts();
  const [dialog, setDialog] = useState<HostDialogState>(null);
  const [connecting, setConnecting] = useState<ReadonlySet<string>>(() => new Set());
  const [pendingRemove, setPendingRemove] = useState<HostRow | null>(null);
  const [removing, setRemoving] = useState(false);
  // The row each deploy-pipeline dialog was opened for. Non-null mounts the
  // dialog; the row is the snapshot the operator acted on, which is exactly
  // the intended (generation, incarnation id) pair Restart carries. A heal
  // opens the confirmation already admitting the legacy upgrade path.
  const [deployTarget, setDeployTarget] = useState<{ row: HostRow; allowLegacyUpgrade: boolean } | null>(null);
  const [restartTarget, setRestartTarget] = useState<HostRow | null>(null);
  // The NAME whose remnant repair dialog is open, and the action it started
  // from (the escalated row's recover affordance opens the attestation form).
  // Only the name is captured: the dialog renders the LIVE row, so a
  // poll-driven escalation or a changed remnant reaches it without a reload.
  const [repairTarget, setRepairTarget] = useState<{ name: string; action: "retry" | "recover" } | null>(null);
  // The NAME whose detail sheet is open. Only the name is held, like the
  // repair target: the sheet renders the LIVE row, so a poll's change reaches
  // it, and a row that disappears closes it.
  const [selectedName, setSelectedName] = useState<string | null>(null);
  // Last Connect RPC refusal per host, kept so HostSheet still renders a
  // concise summary and collapsed Technical details when a retryable SSH
  // failure (such as an untrusted host key) settles without recording an
  // EventFailed diagnostic on the row. Cleared on retry, attach, or removal.
  const [connectRefusals, setConnectRefusals] = useState<
    Record<string, { raw: string; baseline: HostDiagnostic | null; generation: number; incarnationId: string }>
  >({});

  useConnectedEffect(() => hostsStore.getState().fetch(), []);

  // Re-read while the section is mounted: host rows change out-of-band — an
  // external attach completes unobserved, the SSH supervisor's background
  // reconnect settles, a detached host's channel drops — and no controller-side
  // host lifecycle notification exists on the wire to subscribe to
  // (evener/host/notification relays the remote hub's own config
  // notifications, not this controller's attach lifecycle), so the pane must
  // poll. Gating the poll on a row reporting mid-attach alone would leave
  // the other out-of-band transitions stale: a detached host would stay
  // "online" with no Connect button until some local action re-read. The quiet refresh never
  // flashes the loading state and keeps the last rows on failure, so the idle
  // poll is invisible; the poll is owned by the component like HubResidents'
  // and stops when the section unmounts.
  // Both polls below are rendering clocks: the rows and their operation
  // progress lines are what they refresh, and the work they describe (an
  // attach, a deploy) continues on the hub whether or not this tab is
  // watching. A hidden tab pauses them and the first visible frame re-reads,
  // so the rows are current the moment the reader looks. Both watch the
  // settings pane's own document: a Settings pane moved to a popout must keep
  // refreshing while the opener's tab is hidden.
  useSettingsPoll(HOST_POLL_MS, () => void hostsStore.getState().refresh());

  // The operation poll (S15): every tracked operation that still owes a read is
  // read once per tick, so its row renders progress through the terminal state
  // (registry spec 08 §13, deploy-pipeline spec 08b §6). A settled record is
  // skipped — terminal state ends the loop — while a terminal seed from a
  // replay is still read once for the retained body. Unmount clears the
  // interval and cancels any in-flight read's publish.
  useSettingsPoll(OPERATION_POLL_MS, () => {
    const tracked = hostOpsStore.getState().operations;
    for (const name of Object.keys(tracked)) {
      const operation = tracked[name];
      // A ref suppressed from the row (an older incarnation after a
      // same-name re-add) is still read to its terminal state: render
      // suppression is the row's decision, and stopping the poll here would
      // leave the ref non-terminal forever.
      if (operation === undefined || !operationNeedsRead(operation) || operationReadPending(name, operation.id)) {
        continue;
      }
      void hostOpsStore.getState().pollOperation(name);
    }
  });

  // Unmount still cancels any in-flight read's publish, exactly as before.
  useEffect(
    () => () => {
      for (const name of Object.keys(hostOpsStore.getState().operations)) {
        hostOpsStore.getState().stopOperationPoll(name);
      }
    },
    [],
  );

  // A repair dialog can only render for a live row that still names a remnant:
  // when either goes away, drop the target so a LATER remnant on the name never
  // auto-opens a dialog the operator did not ask for. (The dialog's own unmount
  // cleanup drops its repair entry.)
  const repairTargetName = repairTarget?.name;
  useEffect(() => {
    if (repairTargetName === undefined) return;
    const row =
      load.phase === "ready" ? load.hosts.find((candidate) => candidate.name === repairTargetName) : undefined;
    if (row === undefined || (row.openRemnantId ?? "") === "") setRepairTarget(null);
  }, [repairTargetName, load]);

  // A sheet is only as alive as its host (design-system §10): when the row
  // leaves the listing, the sheet closes rather than offering actions on it.
  useEffect(() => {
    if (selectedName === null || load.phase !== "ready") return;
    if (!load.hosts.some((candidate) => candidate.name === selectedName)) setSelectedName(null);
  }, [selectedName, load]);

  // Drop stored Connect refusals once the host attaches, leaves the listing,
  // or rolls to a new incarnation.
  useEffect(() => {
    if (load.phase !== "ready") return;
    setConnectRefusals((current) => {
      const names = Object.keys(current);
      if (names.length === 0) return current;
      let changed = false;
      const next: typeof current = {};
      for (const name of names) {
        const entry = current[name];
        const live = load.hosts.find((candidate) => candidate.name === name);
        if (
          entry !== undefined &&
          live !== undefined &&
          !live.attached &&
          !live.removed &&
          live.generation === entry.generation &&
          live.incarnationId === entry.incarnationId
        ) {
          next[name] = entry;
        } else {
          changed = true;
        }
      }
      return changed ? next : current;
    });
  }, [load]);

  // The server-reported midAttach rides the local connecting state: an attach
  // already in progress renders the same chip and keeps Connect disabled until
  // it settles, instead of showing an enabled Connect on a row the server says
  // is mid-attach.
  function isConnecting(row: HostRow): boolean {
    return connecting.has(row.name) || row.midAttach;
  }

  async function handleAdd(entry: HostEntry): Promise<void> {
    await hostsStore.getState().add(entry);
    toasts.push("success", `Added ${entry.name}`);
  }

  // row is the snapshot the dialog opened on, so the edit echoes the pair of
  // the row the person saw, never a newer one a poll brought in since.
  async function handleEdit(row: HostRow, entry: HostEntry): Promise<void> {
    await hostsStore.getState().update({
      name: row.name,
      entry,
      expected: { generation: row.generation, incarnationId: row.incarnationId },
    });
    toasts.push("success", `Updated ${row.name}`);
  }

  async function handleConnect(row: HostRow): Promise<void> {
    if (connecting.has(row.name)) return;
    const latestLoadedRow = (): HostRow | undefined => {
      const load = hostsStore.getState().load;
      return load.phase === "ready" ? load.hosts.find((candidate) => candidate.name === row.name) : undefined;
    };
    const clearRefusal = () => {
      setConnectRefusals((current) => {
        if (!(row.name in current)) return current;
        const { [row.name]: _, ...rest } = current;
        return rest;
      });
    };
    const baseline = (latestLoadedRow() ?? row).lastAttachDiagnostic ?? null;
    clearRefusal();
    setConnecting((current) => new Set(current).add(row.name));
    try {
      await hostsStore.getState().connect(row.name);
      clearRefusal();
      toasts.push("success", `Connected to ${row.name}`);
    } catch (err) {
      // The row keeps its Connect button: the failure toast carries only the
      // concise summary while Technical details stay folded inside the sheet.
      // Retain the raw refusal so HostSheet still offers Technical details when
      // a retryable SSH failure leaves the refreshed row without a diagnostic.
      const raw = friendlyErrorMessage(err);
      const latestRow = latestLoadedRow();
      const targetRow = latestRow ?? row;
      const diag = !targetRow.attached
        ? resolveAttachDiagnostic(targetRow, raw, baseline)
        : normalizeHostDiagnostic(raw);
      if (!targetRow.attached) {
        setConnectRefusals((current) => ({
          ...current,
          [row.name]: {
            raw,
            baseline,
            generation: targetRow.generation,
            incarnationId: targetRow.incarnationId,
          },
        }));
      }
      toasts.push("error", `Connect ${row.name} failed: ${diag?.summary ?? raw}`);
    } finally {
      setConnecting((current) => {
        if (!current.has(row.name)) return current;
        const next = new Set(current);
        next.delete(row.name);
        return next;
      });
      const latestRow = latestLoadedRow() ?? row;
      void hostOpsStore.getState().loadLatestOperation({
        name: latestRow.name,
        generation: latestRow.generation,
        incarnationId: latestRow.incarnationId,
      });
    }
  }

  async function handleRemove(): Promise<void> {
    if (pendingRemove === null) return;
    const row = pendingRemove;
    setRemoving(true);
    try {
      await hostsStore.getState().remove(row.name);
      setPendingRemove(null);
      toasts.push("success", `Removed ${row.name}`);
    } catch (err) {
      toasts.push("error", `Remove ${row.name} failed: ${friendlyErrorMessage(err)}`);
    } finally {
      setRemoving(false);
    }
  }

  if (load.phase !== "ready") {
    return (
      <SectionGate
        loading={load.phase === "loading"}
        error={load.phase === "error" ? load.message : null}
        title="Couldn't load hosts"
        onRetry={() => void hostsStore.getState().fetch()}
      />
    );
  }

  // The live row the repair dialog renders: resolved by name on every render,
  // so the poll's escalation/remnant changes reach an open dialog, and a row
  // whose remnant disappeared unmounts the dialog honestly.
  const repairRow =
    repairTarget === null ? undefined : load.hosts.find((candidate) => candidate.name === repairTarget.name);
  const selectedRow =
    selectedName === null ? undefined : load.hosts.find((candidate) => candidate.name === selectedName);
  const selectedOperation = selectedRow === undefined ? undefined : operations[selectedRow.name];
  const selectedOperationView =
    selectedRow === undefined ||
    selectedOperation === undefined ||
    !operationShownOnHost(selectedOperation, selectedRow)
      ? null
      : hostOperationView(selectedOperation);
  const listOperationViews = load.hosts.map((row) => {
    const operation = operations[row.name];
    return {
      row,
      operationView:
        operation === undefined || !operationShownOnHost(operation, row) ? null : hostOperationView(operation),
    };
  });

  return (
    <div className={CLASS.root}>
      <p className={CLASS.help}>
        Remote hubs this controller can attach to. Add a host with its SSH address; open a host to connect, deploy,
        restart, edit or remove it. Hosts live in <Code>hub.toml</Code>, which the hub manages and rewrites in place —
        comments and formatting in that file are not preserved.
      </p>
      <div>
        <Button
          size="sm"
          onClick={() => {
            setDialog({ mode: "add" });
          }}
        >
          Add host
        </Button>
      </div>
      {/* The list's own polite live region: a host's trouble is announced
          whether or not its sheet is open. Visually hidden - each row shows
          the same state in its chips and meta line. */}
      <VisuallyHidden>
        <span role="status">
          {listOperationViews.flatMap(({ row, operationView }) =>
            hostTrouble(row, operationView).map((entry) => (
              <span key={`${row.name}:${entry.reason}`} data-host={row.name} data-reason={entry.reason}>
                {`${entry.text}. `}
              </span>
            )),
          )}
        </span>
      </VisuallyHidden>
      {load.hosts.length === 0 ? (
        <EmptyState title="No hosts yet" hint="Add a host to attach this controller to a remote hub." />
      ) : (
        <ul className={CLASS.list}>
          {listOperationViews.map(({ row, operationView }) => {
            // design-system §10: the row carries identity and status only - its
            // state, its operation's state, one meta line - and opens the
            // host's sheet, where every action lives.
            return (
              <li key={row.name}>
                <ListRow
                  label={row.name}
                  chips={
                    <>
                      {stateChip(row, isConnecting(row))}
                      {operationView !== null && <Chip tone={operationView.tone}>{operationView.label}</Chip>}
                      {remnantOpen(row) && <Chip tone="attention">teardown pending</Chip>}
                    </>
                  }
                  meta={rowMeta(row, isConnecting(row), operationView)}
                  onSelect={() => setSelectedName(row.name)}
                />
              </li>
            );
          })}
        </ul>
      )}
      {selectedRow !== undefined && (
        <HostSheet
          // A different host is a different sheet: its own heal refusal must
          // not carry over to the next host's diagnostics.
          key={selectedRow.name}
          row={selectedRow}
          connecting={isConnecting(selectedRow)}
          connectRefusal={connectRefusals[selectedRow.name]}
          operationView={selectedOperationView}
          operationState={selectedOperation?.state}
          onClose={() => setSelectedName(null)}
          onConnect={() => void handleConnect(selectedRow)}
          onDeploy={() => setDeployTarget({ row: selectedRow, allowLegacyUpgrade: false })}
          onLegacyUpgrade={() => setDeployTarget({ row: selectedRow, allowLegacyUpgrade: true })}
          onRestart={() => setRestartTarget(selectedRow)}
          onEdit={() => setDialog({ mode: "edit", row: selectedRow })}
          onRemove={() => setPendingRemove(selectedRow)}
          onRepair={(action) => setRepairTarget({ name: selectedRow.name, action })}
        />
      )}
      {dialog !== null && (
        <HostEntryDialog
          // The key is what makes an edit dialog start from its row: a dialog
          // opened for a different host (or for Add after an Edit) is a fresh
          // mount with fresh field state, never the previous host's values.
          key={dialog.mode === "edit" ? `edit:${dialog.row.name}` : "add"}
          mode={dialog.mode}
          row={dialog.mode === "edit" ? dialog.row : undefined}
          onClose={() => setDialog(null)}
          onSubmit={async (entry) => {
            if (dialog.mode === "edit") await handleEdit(dialog.row, entry);
            else await handleAdd(entry);
          }}
        />
      )}
      <ConfirmDialog
        open={pendingRemove !== null}
        title={pendingRemove !== null ? `Remove ${pendingRemove.name}?` : "Remove host?"}
        confirmLabel="Remove"
        busy={removing}
        onConfirm={() => void handleRemove()}
        onCancel={() => {
          if (!removing) setPendingRemove(null);
        }}
      >
        {`Remove "${pendingRemove?.name}"? Its channel drops and the entry is gone until re-added. Sessions on the remote host itself are untouched.`}
      </ConfirmDialog>
      {deployTarget !== null && (
        <DeployDialog
          // Keyed per host and admission, like the Add/Edit dialog: a dialog
          // opened for a different host, or for the legacy path after the
          // standard one, is a fresh mount that plans against its own row.
          key={`deploy:${deployTarget.row.name}:${deployTarget.allowLegacyUpgrade ? "legacy" : "standard"}`}
          row={deployTarget.row}
          initialAllowLegacyUpgrade={deployTarget.allowLegacyUpgrade}
          onClose={() => {
            hostOpsStore.getState().discardPlan(deployTarget.row.name);
            // The dialog owns its remnant repair state: closing it drops the
            // arm/refusal it rendered, so a later remnant starts clean.
            hostOpsStore.getState().clearRepair(deployTarget.row.name);
            setDeployTarget(null);
          }}
          onEdit={(row) => {
            // The heal opens the entry editor instead of the confirmation:
            // one dialog at a time, and the plan's token names the entry the
            // editor is about to change.
            hostOpsStore.getState().discardPlan(row.name);
            hostOpsStore.getState().clearRepair(row.name);
            setDeployTarget(null);
            setDialog({ mode: "edit", row });
          }}
        />
      )}
      {restartTarget !== null && (
        <RestartDialog
          key={`restart:${restartTarget.name}`}
          row={restartTarget}
          onClose={() => {
            hostOpsStore.getState().discardRestart(restartTarget.name);
            hostOpsStore.getState().clearRepair(restartTarget.name);
            setRestartTarget(null);
          }}
        />
      )}
      {repairTarget !== null && repairRow !== undefined && (repairRow.openRemnantId ?? "") !== "" && (
        <RemnantRepairDialog
          // Keyed per (name, remnant): a dialog opened for another remnant is a
          // fresh mount, so no stale form state carries across repairs.
          key={`repair:${repairRow.name}:${repairRow.openRemnantId}`}
          row={repairRow}
          initialAction={repairTarget.action}
          onClose={() => {
            hostOpsStore.getState().clearRepair(repairTarget.name);
            setRepairTarget(null);
          }}
        />
      )}
    </div>
  );
}

interface HostSheetProps {
  row: HostRow;
  connecting: boolean;
  connectRefusal?: { raw: string; baseline: HostDiagnostic | null };
  operationView: HostOperationView | null;
  /** The tracked operation's wire state, rendered as the operation block's
   * `data-state`. */
  operationState: string | undefined;
  onClose: () => void;
  onConnect: () => void;
  onDeploy: () => void;
  onLegacyUpgrade: () => void;
  onRestart: () => void;
  onEdit: () => void;
  onRemove: () => void;
  onRepair: (action: "retry" | "recover") => void;
}

/**
 * HostSheet is one host's detail sheet (design-system §10): its state, its
 * tracked operation's progress, and every per-host action - Connect, Deploy,
 * Restart, Edit, the remnant repairs, and Remove below a divider. The actions'
 * own dialogs open over it.
 */
// hostFacts: the host's last-known facts for its sheet, each value wrapping
// and the row tagged with data-field so tests find a fact without reading its
// label.
function hostFacts(row: HostRow): PropertyListRow[] {
  const platform = [row.os, row.arch].filter(Boolean).join("/");
  const facts: [string, string, string | undefined, boolean][] = [
    ["address", "Address", row.address, true],
    ["hub-version", "Hub version", row.hubVersion, true],
    ["platform", "Platform", platform || undefined, false],
    ["origin", "Origin", row.origin, true],
  ];
  return facts
    .filter(([, , value]) => value !== undefined && value !== "")
    .map(([field, label, value, mono]) => ({
      label,
      mono,
      wrap: true,
      value,
      rowProps: { "data-field": field },
    }));
}

interface HostDiagnosticNoticeProps {
  diagnostic: NormalizedHostDiagnostic | null;
  /** Stable disclosure identity for the surface: one host surface's Technical
   * details is the same reader choice across re-renders, and a different
   * surface's is not. The rendered failure's own identity is appended to it. */
  disclosureId: string;
  /** Optional machine-readable refusal kind carried on InlineNotice as
   * `data-reason` when the notice renders a dialog refusal. */
  reason?: string;
  /** Optional one-click heal control rendered beneath the summary. */
  action?: ReactNode;
}

/** The failure's own identity: a replacement failure is a different
 * disclosure (so it starts folded), while re-rendering the same failure keeps
 * the reader's expansion. Detail can be large, so hash the content rather than
 * spelling it into the disclosure id. */
function diagnosticIdentity(code: string, summary: string, detail: string | null): string {
  return fnv1a32(JSON.stringify([code, summary, detail])).toString(16);
}

/**
 * HostDiagnosticNotice renders one normalized diagnostic the design system's
 * way: the clean summary in a danger notice, optional inline heal control, and
 * the verbatim raw detail folded behind a collapsed Technical details
 * disclosure.
 */
function HostDiagnosticNotice({ diagnostic, disclosureId, reason, action }: HostDiagnosticNoticeProps) {
  const identity = useMemo(
    () => diagnosticIdentity(diagnostic?.code ?? "", diagnostic?.summary ?? "", diagnostic?.detail ?? null),
    [diagnostic?.code, diagnostic?.summary, diagnostic?.detail],
  );
  if (diagnostic === null) return null;
  return (
    <div className={CLASS.diagnostic}>
      <InlineNotice tone="danger" data-reason={reason}>
        {diagnostic.summary}
      </InlineNotice>
      {action}
      {diagnostic.detail !== null && (
        <Disclosure id={`${disclosureId}:${identity}`} summary="Technical details" data-testid={disclosureId}>
          <CodeBlock text={diagnostic.detail} />
        </Disclosure>
      )}
    </div>
  );
}

/** healLabel maps each closed HostHealAction kind to its button copy. */
function healLabel(heal: HostHealAction): string {
  switch (heal.kind) {
    case "adopt-running-path":
      return "Adopt running path";
    case "restart-controller":
      return "Restart this hub";
    case "update-controller":
      return "Update this hub";
    case "upgrade-legacy-binary":
      return "Plan legacy SSH upgrade";
    case "edit-host":
      return "Edit host";
    default:
      return "Repair host";
  }
}

interface HealActionButtonProps {
  row: HostRow;
  heal: HostHealAction;
  /** Adopting inside the confirmation re-plans so the fresh plan is shown. */
  replan: boolean;
  onEdit: () => void;
  onLegacyUpgrade: () => void;
  /** A new attempt supersedes the previous attempt's refusal. */
  onAttemptStart: () => void;
  onRefused: (refusal: HostOpRefusal) => void;
}

const CONTROLLER_OP_IN_PROGRESS = "A controller hub update or restart is already in progress.";
const CONTROLLER_RESTART_TIMED_OUT = "The hub did not come back within the restart wait; reload to check its status.";

function hubUpdateBusy(state: HubUpdateStoreState): boolean {
  return state.installing || state.restarting || state.applying;
}

function hubUpdateFailureRefusal(state: HubUpdateStoreState, includeInstall: boolean): HostOpRefusal | null {
  const failure = (includeInstall ? state.installError : null) ?? state.restartError ?? state.checkError;
  if (failure !== null) return { kind: "unknown", message: failure };
  if (state.restartTimedOut) return { kind: "unknown", message: CONTROLLER_RESTART_TIMED_OUT };
  return null;
}

function controllerUpdateInlineNotice(
  state: HubUpdateStoreState,
  connectionReady: boolean,
): { tone: "danger" | undefined; message: string } | null {
  if (state.installReconcile) {
    if (state.checking) {
      return { tone: undefined, message: "Verifying controller hub update after reconnect…" };
    }
    if (state.checkError !== null) {
      return { tone: "danger", message: state.checkError };
    }
    if (!connectionReady) {
      return {
        tone: "danger",
        message: "Connection dropped while installing the hub update; verifying hub status once reconnected…",
      };
    }
    return {
      tone: "danger",
      message: "The previous controller update could not be verified; retry the update check before trying again.",
    };
  }
  if (!state.checking && state.check?.restartPending) {
    return {
      tone: undefined,
      message: "A controller hub update is staged on disk; click Restart this hub to finish updating.",
    };
  }
  return null;
}

/**
 * HealActionButton renders one diagnostic's concrete repair: adopt the running
 * path, restart or check+update this controller hub, open/plan the legacy SSH
 * upgrade, or edit the host entry. Unknown kinds render nothing.
 */
function stagedBuildMatchesLatest(check: NonNullable<HubUpdateStoreState["check"]>): boolean {
  const latest = (check.latestCommit ?? "").trim();
  const onDisk = (check.onDiskCommit ?? "").trim();
  // Mirror server selfupdate.CommitIsCurrent and reject dirty local builds so
  // host-initiated repairs only take the restart-only shortcut when the staged
  // binary is confirmed to match the channel's latest published commit.
  return onDisk.length >= 7 && !onDisk.endsWith("-dirty") && latest !== "" && latest.startsWith(onDisk);
}

function checkReadyForStagedRestart(check: HubUpdateStoreState["check"]): boolean {
  if (check === null) return false;
  if ((check.checkError ?? "").trim() !== "") return false;
  if (check.installAvailable === true) return false;
  return check.restartPending === true && stagedBuildMatchesLatest(check);
}

function HealActionButton({
  row,
  heal,
  replan,
  onEdit,
  onLegacyUpgrade,
  onAttemptStart,
  onRefused,
}: HealActionButtonProps) {
  const [busy, setBusy] = useState(false);
  const connectionReady = useConnectionStore((s) => s.state === "ready");
  const updateState = useHubUpdateStore();
  const targetPath = heal.targetPath ?? "";
  const isUpdateHeal = heal.kind === "update-controller";

  // Derive controller-update heal state directly from hubUpdateStore:
  // reconciliation is owned by the store itself, so unmounting/remounting
  // never misses a reconnect check and a failed check stays retryable inline
  // without repeating the single-shot evener/upgrade RPC.
  const unresolvedInstall = isUpdateHeal && updateState.installReconcile;
  const checkMatchesDefaultChannel =
    updateState.channel === null ||
    (updateState.check !== null &&
      updateState.check.buildChannel !== "" &&
      updateState.channel === updateState.check.buildChannel);
  const stagedRestartReady =
    isUpdateHeal &&
    !unresolvedInstall &&
    !updateState.checking &&
    checkMatchesDefaultChannel &&
    checkReadyForStagedRestart(updateState.check);
  const sharedUpdateNotice = isUpdateHeal ? controllerUpdateInlineNotice(updateState, connectionReady) : null;

  async function adopt(): Promise<void> {
    setBusy(true);
    try {
      await hostOpsStore.getState().adoptRunningPath(row, targetPath, replan);
    } catch (error) {
      onRefused(hostOpRefusal(error));
    } finally {
      setBusy(false);
    }
  }

  async function restartController(): Promise<void> {
    if (hubUpdateBusy(hubUpdateStore.getState())) {
      onRefused({ kind: "unknown", message: CONTROLLER_OP_IN_PROGRESS });
      return;
    }
    setBusy(true);
    try {
      await hubUpdateStore.getState().restart();
      const refusal = hubUpdateFailureRefusal(hubUpdateStore.getState(), false);
      if (refusal !== null) onRefused(refusal);
    } catch (error) {
      onRefused(hostOpRefusal(error));
    } finally {
      setBusy(false);
    }
  }

  async function retryReconcileCheck(): Promise<void> {
    if (hubUpdateBusy(hubUpdateStore.getState()) || hubUpdateStore.getState().checking) return;
    setBusy(true);
    try {
      await hubUpdateStore.getState().runCheck();
    } catch (error) {
      onRefused(hostOpRefusal(error));
    } finally {
      setBusy(false);
    }
  }

  async function updateController(): Promise<void> {
    if (hubUpdateBusy(hubUpdateStore.getState())) {
      onRefused({ kind: "unknown", message: CONTROLLER_OP_IN_PROGRESS });
      return;
    }
    setBusy(true);
    try {
      // Always use the controller's default channel for host-initiated repairs
      // so inspecting another channel in Settings -> Hub -> Updates cannot
      // silently switch or downgrade the controller.
      hubUpdateStore.getState().setChannel(null);
      await hubUpdateStore.getState().runCheck();
      const checked = hubUpdateStore.getState();
      if (checked.checkError !== null) {
        onRefused({ kind: "unknown", message: checked.checkError });
        return;
      }
      const check = checked.check;
      if (check === null) {
        onRefused({ kind: "unknown", message: "Could not check this hub for updates." });
        return;
      }
      if (!check.applicable) {
        onRefused({
          kind: "unknown",
          message: "This hub build cannot self-update automatically; update and restart it manually.",
        });
        return;
      }
      const installable = check.installAvailable ?? check.updateAvailable;
      if (!installable) {
        const responseCheckError = (check.checkError ?? "").trim();
        if (responseCheckError !== "") {
          onRefused({ kind: "unknown", message: responseCheckError });
          return;
        }
        if (check.restartPending && stagedBuildMatchesLatest(check)) {
          await hubUpdateStore.getState().restart();
          const refusal = hubUpdateFailureRefusal(hubUpdateStore.getState(), false);
          if (refusal !== null) onRefused(refusal);
          return;
        }
        if (check.updateAvailable) {
          if (!check.installTargetMatchesLaunch) {
            const managedTarget = (check.installTarget ?? "").trim();
            const targetDetail = managedTarget === "" ? "" : ` (${managedTarget})`;
            onRefused({
              kind: "unknown",
              message: `An update is available, but this hub is running outside its managed installation${targetDetail}; start it from the managed installation or update it manually.`,
            });
            return;
          }
          onRefused({
            kind: "unknown",
            message:
              "An update is available, but automatic installation is not available for this hub build; update it manually.",
          });
          return;
        }
        onRefused({ kind: "unknown", message: "This hub is already up to date on its configured channel." });
        return;
      }
      await hubUpdateStore.getState().installAndRestart();
      const after = hubUpdateStore.getState();
      if (after.installReconcile) return;
      const refusal = hubUpdateFailureRefusal(after, true);
      if (refusal !== null) onRefused(refusal);
    } catch (error) {
      onRefused(hostOpRefusal(error));
    } finally {
      setBusy(false);
    }
  }

  let updateHandler = () => void updateController();
  let updateLabel = healLabel(heal);
  let updateDisabled = false;
  if (unresolvedInstall) {
    updateHandler = () => void retryReconcileCheck();
    if (updateState.checking) {
      updateLabel = "Checking…";
      updateDisabled = true;
    } else if (!connectionReady) {
      updateLabel = "Waiting to reconnect…";
      updateDisabled = true;
    } else {
      updateLabel = "Retry update check";
    }
  } else if (stagedRestartReady) {
    updateHandler = () => void restartController();
    updateLabel = "Restart this hub";
  }

  const handlers: Record<string, (() => void) | undefined> = {
    "adopt-running-path": targetPath === "" ? undefined : () => void adopt(),
    "restart-controller": () => void restartController(),
    "update-controller": updateHandler,
    "upgrade-legacy-binary": onLegacyUpgrade,
    "edit-host": onEdit,
  };
  const handler = handlers[heal.kind];
  if (handler === undefined) return null;

  return (
    <>
      <Button
        size="sm"
        variant="quiet"
        disabled={busy || updateDisabled}
        onClick={() => {
          // The new attempt's outcome replaces whatever the last one said, so a
          // refusal from an earlier click never sits beside a later success.
          onAttemptStart();
          handler();
        }}
      >
        {busy ? "Repairing…" : isUpdateHeal ? updateLabel : healLabel(heal)}
      </Button>
      {sharedUpdateNotice !== null && (
        <InlineNotice
          tone={sharedUpdateNotice.tone}
          live={sharedUpdateNotice.tone === "danger" ? undefined : "off"}
          data-reason={sharedUpdateNotice.tone === "danger" ? "unknown" : undefined}
        >
          {sharedUpdateNotice.message}
        </InlineNotice>
      )}
    </>
  );
}

function HostSheet({
  row,
  connecting,
  connectRefusal,
  operationView,
  operationState,
  onClose,
  onConnect,
  onDeploy,
  onLegacyUpgrade,
  onRestart,
  onEdit,
  onRemove,
  onRepair,
}: HostSheetProps) {
  const isMobile = useIsMobile();
  // Connecting unmounts the Connect button that holds the keyboard; keep focus
  // inside the sheet rather than dropping it to <body>.
  const focusRoot = useRef<HTMLDivElement>(null);
  useFocusRehome(focusRoot);
  useEffect(() => {
    // Re-hydrate when attachment flips (for example a background reconnect
    // provisioning the host) so superseded failures clear without reopening.
    void row.attached;
    const hydrate = () => {
      void hostOpsStore.getState().loadLatestOperation({
        name: row.name,
        generation: row.generation,
        incarnationId: row.incarnationId,
      });
    };
    const initial = connectionStore.getState();
    if (initial.state === "ready" && initial.client !== null) {
      hydrate();
    }
    return connectionStore.subscribe((next, previous) => {
      if (readyConnectionTransition(next, previous)) hydrate();
    });
  }, [row.name, row.generation, row.incarnationId, row.attached]);
  // The remnant repair affordance (registry spec 08 §13): a host whose name
  // holds an open remnant carries teardown-retry (escalating to
  // teardown-recover past the bound).
  const repairable = remnantOpen(row);
  const attachDiagnostic =
    row.attached || connecting ? null : resolveAttachDiagnostic(row, connectRefusal?.raw, connectRefusal?.baseline);
  const attachHeal = attachDiagnostic?.heal ?? null;
  const operationHeal = operationView?.diagnostic?.heal ?? null;
  // A refused heal belongs beside the diagnostic that offered it, not in a
  // toast: the person stays on the surface that can fix it.
  const [healError, setHealError] = useState<HostOpRefusal | null>(null);
  const renderHeal = (heal: HostHealAction | null): ReactNode =>
    heal === null || row.removed ? undefined : (
      <HealActionButton
        row={row}
        heal={heal}
        replan={false}
        onEdit={onEdit}
        onLegacyUpgrade={onLegacyUpgrade}
        onAttemptStart={() => setHealError(null)}
        onRefused={setHealError}
      />
    );
  let operationNotice = null;
  if (operationView !== null) {
    if (operationView.tone === "danger" && operationView.diagnostic !== null) {
      operationNotice = (
        <HostDiagnosticNotice
          diagnostic={operationView.diagnostic}
          disclosureId={`host-operation-diagnostic:${row.name}`}
          action={renderHeal(operationHeal)}
        />
      );
    } else if (operationView.line !== null) {
      operationNotice = (
        <InlineNotice
          tone={operationView.tone === "danger" ? "danger" : undefined}
          live={operationView.tone === "danger" ? undefined : "off"}
        >
          {operationView.line}
        </InlineNotice>
      );
    }
  }
  return (
    <Sheet open onClose={onClose} title={row.name} side={isMobile ? "bottom" : "right"}>
      <div ref={focusRoot} className={CLASS.sheetBody}>
        <div className={CLASS.chipRow}>{stateChip(row, connecting)}</div>
        {/* The row's meta is one truncated line; the sheet states the host's
            retained facts in full, wrapping, so a long address stays readable. */}
        <PropertyList rows={hostFacts(row)} />
        {/* The last attach's own failure, so a background attach that fails
            while the sheet is open explains why Connect is back. */}
        <HostDiagnosticNotice
          diagnostic={attachDiagnostic}
          disclosureId={`host-attach-diagnostic:${row.name}`}
          action={renderHeal(attachHeal)}
        />
        {operationView !== null && (
          // The operation's progress/terminal state (registry spec 08 §13): the
          // chip names the state, the line is the record's own prose - a
          // failure's 04b message verbatim - and a stopped read says so
          // instead of stalling.
          <div className={CLASS.operation} data-testid="host-operation" data-state={operationState}>
            <div className={CLASS.chipRow}>
              <Chip tone={operationView.tone}>{operationView.label}</Chip>
            </div>
            {operationNotice}
            {operationView.replay !== null && (
              <InlineNotice live="off" data-testid="host-operation-replay">
                {operationView.replay}
              </InlineNotice>
            )}
            {operationView.unavailable !== null && (
              <InlineNotice tone="danger">{operationView.unavailable}</InlineNotice>
            )}
          </div>
        )}
        {healError !== null && (
          <InlineNotice tone="danger" data-reason={healError.kind}>
            {healError.message}
          </InlineNotice>
        )}
        <div className={CLASS.sheetActions}>
          {!row.attached && !row.removed && (
            <Button variant="quiet" disabled={connecting} onClick={onConnect}>
              {connecting ? "Connecting…" : "Connect"}
            </Button>
          )}
          {/* Deploy and Restart render for every host: a detached live host is
              a legitimate target (plan answers `unattached` with a
              Connect-first affordance, and restart attach-firsts under its own
              gate), while a tombstone disables both and never fires (registry
              spec 08 §13). */}
          <Button variant="quiet" disabled={row.removed} onClick={onDeploy}>
            Deploy
          </Button>
          <Button variant="quiet" disabled={row.removed} onClick={onRestart}>
            Restart
          </Button>
          {!row.removed && (
            <Button variant="quiet" onClick={onEdit}>
              Edit
            </Button>
          )}
          {repairable && (
            <Button variant="quiet" onClick={() => onRepair("retry")}>
              Teardown retry
            </Button>
          )}
          {repairable && row.escalationAgeSec !== undefined && (
            <Button variant="quiet" onClick={() => onRepair("recover")}>
              Recover remnant
            </Button>
          )}
        </div>
        {!row.removed && (
          <>
            <hr className={CLASS.sheetDivider} />
            <div className={CLASS.sheetActions}>
              <Button variant="danger" onClick={onRemove}>
                Remove
              </Button>
            </div>
          </>
        )}
      </div>
    </Sheet>
  );
}

// HostEntryDialog is the one Add/Edit dialog (spec §3.5, §13): every mutable
// HostConfig field under the wire's own spelling — the spelling a refusal's
// field uses, so a message lands on the input it names — plus slice 1's Key path
// control. Add carries the name; Edit does not, because a name is immutable and
// the host being edited is named in the title. A refusal the hub blames on an
// input is placed in that row's own error slot; anything else is form-level.
interface HostEntryDialogProps {
  mode: "add" | "edit";
  row?: HostRow;
  onClose: () => void;
  onSubmit: (entry: HostEntry) => Promise<void>;
}

function HostEntryDialog({ mode, row, onClose, onSubmit }: HostEntryDialogProps) {
  const [name, setName] = useState("");
  const [address, setAddress] = useState(row?.address ?? "");
  const [user, setUser] = useState(row?.user ?? "");
  const [keyPath, setKeyPath] = useState(row?.keyPath ?? "");
  const [evenerPath, setEvenerPath] = useState(row?.evenerPath ?? "");
  const [configPath, setConfigPath] = useState(row?.configPath ?? "");
  const [addr, setAddr] = useState(row?.addr ?? "");
  const [roots, setRoots] = useState(rootsToText(row?.roots));
  const [busy, setBusy] = useState(false);
  // `reason` is the refusal kind when the hub says the host moved under the
  // dialog, rendered as the form alert's `data-reason`.
  const [error, setError] = useState<{ field: string | null; message: string; reason?: "stale-entry" } | null>(null);

  // A backend refusal may name an input this mode deliberately omits (notably
  // immutable name in Edit). Only rendered fields get an inline slot; every
  // other blamed field falls back to the form-level alert instead of vanishing.
  const renderedFields = new Set<string>([
    ...(mode === "add" ? ["name"] : []),
    "address",
    "user",
    "keyPath",
    "evenerPath",
    "configPath",
    "addr",
    "roots",
  ]);

  const fieldError = (field: string): string | undefined =>
    error !== null && error.field === field ? error.message : undefined;
  const formError = error !== null && error.field === null ? error : null;
  // Submission stays available for invalid values so the hub remains the one
  // validator and can blame the precise input. It is disabled only in flight.

  async function handleSubmit(): Promise<void> {
    setBusy(true);
    setError(null);
    try {
      await onSubmit({
        ...(mode === "add" ? { name: name.trim() } : {}),
        address: address.trim(),
        user: user.trim(),
        keyPath: keyPath.trim(),
        evenerPath: evenerPath.trim(),
        configPath: configPath.trim(),
        addr: addr.trim(),
        roots: rootsFromText(roots),
      });
      onClose();
    } catch (err) {
      // Remove's posture, carried over: the failure is shown, never swallowed.
      // A refusal that names an input goes on that input; everything else is
      // form-level.
      const field = hostFieldError(err);
      const hostChanged = hostChangedSinceOpened(err);
      setError({
        field: field !== undefined && renderedFields.has(field) ? field : null,
        message: hostChanged ? HOST_CHANGED_MESSAGE : friendlyErrorMessage(err),
        ...(hostChanged ? { reason: "stale-entry" as const } : {}),
      });
    } finally {
      setBusy(false);
    }
  }

  const prefix = `hosts-${mode}`;
  return (
    <Dialog
      open
      onClose={() => {
        if (!busy) onClose();
      }}
      title={mode === "add" ? "Add host" : `Edit ${row?.name ?? ""}`.trim()}
      footer={
        <>
          <Button variant="quiet" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" disabled={busy} onClick={() => void handleSubmit()}>
            {busy ? "Saving…" : mode === "add" ? "Add host" : "Save"}
          </Button>
        </>
      }
    >
      <div className={CLASS.form}>
        {mode === "add" && (
          <FormRow
            label="Name"
            htmlFor={`${prefix}-name`}
            help="The source ID used in refs and URLs. A name is fixed once the host exists."
            error={fieldError("name")}
          >
            <Input id={`${prefix}-name`} value={name} onChange={(e) => setName(e.target.value)} autoComplete="off" />
          </FormRow>
        )}
        <FormRow
          label={HOST_ENTRY_FIELD_TEXT.address.label}
          htmlFor={`${prefix}-address`}
          help={HOST_ENTRY_FIELD_TEXT.address.help}
          error={fieldError("address")}
        >
          <Input
            id={`${prefix}-address`}
            value={address}
            onChange={(e) => setAddress(e.target.value)}
            autoComplete="off"
          />
        </FormRow>
        <FormRow
          label={HOST_ENTRY_FIELD_TEXT.user.label}
          htmlFor={`${prefix}-user`}
          help={HOST_ENTRY_FIELD_TEXT.user.help}
          error={fieldError("user")}
        >
          <Input id={`${prefix}-user`} value={user} onChange={(e) => setUser(e.target.value)} autoComplete="off" />
        </FormRow>
        <FormRow
          label={HOST_ENTRY_FIELD_TEXT.keyPath.label}
          htmlFor={`${prefix}-key`}
          help={HOST_ENTRY_FIELD_TEXT.keyPath.help}
          error={fieldError("keyPath")}
        >
          <Input id={`${prefix}-key`} value={keyPath} onChange={(e) => setKeyPath(e.target.value)} autoComplete="off" />
        </FormRow>
        <FormRow
          label={HOST_ENTRY_FIELD_TEXT.evenerPath.label}
          htmlFor={`${prefix}-evener`}
          help={HOST_ENTRY_FIELD_TEXT.evenerPath.help}
          error={fieldError("evenerPath")}
        >
          <Input
            id={`${prefix}-evener`}
            value={evenerPath}
            onChange={(e) => setEvenerPath(e.target.value)}
            autoComplete="off"
          />
        </FormRow>
        <FormRow
          label={HOST_ENTRY_FIELD_TEXT.configPath.label}
          htmlFor={`${prefix}-config`}
          help={HOST_ENTRY_FIELD_TEXT.configPath.help}
          error={fieldError("configPath")}
        >
          <Input
            id={`${prefix}-config`}
            value={configPath}
            onChange={(e) => setConfigPath(e.target.value)}
            autoComplete="off"
          />
        </FormRow>
        <FormRow
          label={HOST_ENTRY_FIELD_TEXT.addr.label}
          htmlFor={`${prefix}-addr`}
          help={HOST_ENTRY_FIELD_TEXT.addr.help}
          error={fieldError("addr")}
        >
          <Input id={`${prefix}-addr`} value={addr} onChange={(e) => setAddr(e.target.value)} autoComplete="off" />
        </FormRow>
        <FormRow
          label={HOST_ENTRY_FIELD_TEXT.roots.label}
          htmlFor={`${prefix}-roots`}
          help={HOST_ENTRY_FIELD_TEXT.roots.help}
          error={fieldError("roots")}
        >
          <Textarea id={`${prefix}-roots`} value={roots} onChange={(e) => setRoots(e.target.value)} rows={3} />
        </FormRow>
        {formError !== null && (
          <InlineNotice tone="danger" data-reason={formError.reason}>
            {formError.message}
          </InlineNotice>
        )}
      </div>
    </Dialog>
  );
}

// --- the deploy-pipeline dialogs (S14) ---------------------------------------

interface HostOpDialogProps {
  row: HostRow;
  onClose: () => void;
}

interface DeployDialogProps extends HostOpDialogProps {
  /** The entry editor a heal opens without leaving the operator on a plan
   * whose token names the entry being changed. */
  onEdit: (row: HostRow) => void;
  /** The legacy-binary heal opens the confirmation already admitting the
   * pre-endpoint upgrade path. */
  initialAllowLegacyUpgrade?: boolean;
}

const RECOVERY_LABEL: Record<Exclude<HostOpRecovery, "none">, string> = {
  replan: "Retry plan",
  retry: "Retry deploy",
  connect: "Connect and plan",
};

/**
 * The Deploy confirmation (registry spec 08 §13): opening it calls
 * `evener/host/plan` and renders the controller-minted, token-bound plan;
 * confirming submits exactly that token with a client operation ID, never a
 * plan the operator has not seen. A no-token response branches on its reason
 * (`unattached` Connects first, the retry arms re-plan, `remnant-open` names
 * the blocking remnant with neither affordance, the terminal arms disable the
 * confirmation). A token/stale refusal re-plans in the store, so the dialog
 * re-renders the fresh confirmation with the refusal's own sentence.
 */
function planNoTokenDiagnostic(
  name: string,
  staleFacts: { reason?: string; message?: string },
  diagnostic?: HostDiagnostic | null,
): NormalizedHostDiagnostic | null {
  if (diagnostic !== undefined && diagnostic !== null) {
    return normalizeHostDiagnostic(staleFacts.message, diagnostic);
  }
  if (staleFacts.reason === "handler-absent") {
    const raw = staleFacts.message?.trim() ?? "";
    const summary = `Host "${name}" runs an older evener hub that predates the deploy probe; upgrade the host's build before planning.`;
    return {
      code: "handler-absent",
      summary,
      detail: raw !== "" && raw !== summary ? raw : null,
      heal: null,
    };
  }
  return normalizeHostDiagnostic(staleFacts.message);
}

function deployPlanRows(plan: HostPlan): Array<{ label: string; value: string; wrap: boolean }> {
  const isRemoteInstaller = plan.strategy === "remote-installer";
  const isLegacyUpgrade = plan.strategy === "legacy-ssh-upgrade";
  const isMutableSnapshot = (isRemoteInstaller || isLegacyUpgrade) && plan.channel === "snapshot";
  const revision = plan.targetRevision || plan.controllerRevision;
  const methodLabel = isLegacyUpgrade ? "Legacy SSH upgrade" : isRemoteInstaller ? "Remote installer" : null;
  return [
    { label: "Target host", value: plan.host, wrap: true },
    ...(methodLabel !== null ? [{ label: "Install method", value: methodLabel, wrap: true }] : []),
    ...(plan.channel ? [{ label: "Channel", value: plan.channel, wrap: true }] : []),
    {
      label: isMutableSnapshot ? "Observed snapshot tip" : "Target revision",
      value: isMutableSnapshot ? `${revision} (tip observed when planning; may advance before installation)` : revision,
      wrap: true,
    },
    ...(plan.targetRevision && plan.targetRevision !== plan.controllerRevision
      ? [{ label: "Controller revision", value: plan.controllerRevision, wrap: true }]
      : []),
    { label: "Remote target path", value: plan.targetPath, wrap: true },
    { label: "Restart follows", value: plan.restartFollows ? "yes" : "no", wrap: true },
    { label: "Running build", value: plan.runningVersion, wrap: true },
    {
      label: "Facts captured",
      value: `${plan.factsCapturedAt} (${plan.factsAgeSec}s ago)`,
      wrap: true,
    },
  ];
}

function DeployDialog({ row, onClose, onEdit, initialAllowLegacyUpgrade = false }: DeployDialogProps) {
  const name = row.name;
  const liveRow = useHostsStore((s) =>
    s.load.phase === "ready" ? (s.load.hosts.find((candidate) => candidate.name === name) ?? row) : row,
  );
  const state = useHostOpsStore((s) => s.plans[name]);
  const [busy, setBusy] = useState(false);
  const [healError, setHealError] = useState<HostOpRefusal | null>(null);
  const toasts = useToasts();

  useEffect(() => {
    // Opening the dialog calls evener/host/plan (§13). The dialog is keyed per
    // host and admission, so one opening is exactly one plan mint.
    void hostOpsStore.getState().plan(name, initialAllowLegacyUpgrade ? { allowLegacyUpgrade: true } : undefined);
  }, [name, initialAllowLegacyUpgrade]);

  useEffect(() => () => hostOpsStore.getState().clearLegacyUpgrade(name), [name]);

  async function submit(action: "deploy" | "legacy-upgrade" | HostOpRecovery): Promise<void> {
    setBusy(true);
    setHealError(null);
    try {
      if (action === "deploy" || action === "retry") {
        await hostOpsStore.getState().deploy(name);
        if (hostOpsStore.getState().plans[name]?.phase === "started") {
          // 08b §10: a freshly created record reports `pending`; any other state
          // is the existing record a dedup hit answered. A replay may be
          // running, not just terminal, and the toast must not claim a fresh
          // start the row would contradict.
          const record = hostOpsStore.getState().operations[name];
          if (record !== undefined && record.state !== "pending") {
            toasts.push("info", `Deploy ${name} repeated its existing operation (${record.state}).`);
          } else {
            toasts.push("success", `Deploy started for ${name}`);
          }
          onClose();
        }
        return;
      }
      if (action === "legacy-upgrade") {
        await hostOpsStore.getState().plan(name, { allowLegacyUpgrade: true });
        return;
      }
      if (action === "replan") {
        await hostOpsStore.getState().plan(name);
        return;
      }
      if (action === "connect") {
        await hostOpsStore.getState().connectAndPlan(name);
      }
    } finally {
      setBusy(false);
    }
  }

  const planned = state?.phase === "planned" ? state : null;
  const noToken = state?.phase === "no-token" ? state : null;
  const refusal = state?.phase === "error" ? state.refusal : (planned?.refusal ?? null);
  let recovery: HostOpRecovery = "none";
  if (state?.phase === "error") recovery = state.recovery;
  else if (planned !== null && planned.refusal !== null) recovery = deployRefusalAction(planned.refusal.kind);
  const noTokenRecovery =
    noToken !== null
      ? planNoTokenAction(noToken.staleFacts.reason, noToken.terminal, noToken.staleFacts.attached)
      : "none";
  const noTokenDiagnostic =
    noToken === null ? null : planNoTokenDiagnostic(name, noToken.staleFacts, noToken.diagnostic);
  const noTokenHeal = noTokenDiagnostic?.heal ?? null;
  const errorDiagnostic =
    state?.phase !== "error"
      ? null
      : state.connectBaseline !== undefined && !liveRow.attached
        ? resolveAttachDiagnostic(liveRow, state.refusal.message, state.connectBaseline)
        : normalizeHostDiagnostic(state.refusal.message);
  const errorHeal = errorDiagnostic?.heal ?? null;
  const legacyUpgradeEligible =
    noToken !== null &&
    noToken.remnantId === null &&
    noTokenHeal?.kind !== "upgrade-legacy-binary" &&
    (noToken.staleFacts.reason === "handler-absent" ||
      noToken.staleFacts.reason === "endpoint-migration" ||
      noToken.staleFacts.reason === "unattached");

  function renderHealAction(heal: HostHealAction | null) {
    if (heal === null) return undefined;
    return (
      <HealActionButton
        row={liveRow}
        heal={heal}
        replan
        onEdit={() => onEdit(liveRow)}
        onLegacyUpgrade={() => void submit("legacy-upgrade")}
        onAttemptStart={() => setHealError(null)}
        onRefused={setHealError}
      />
    );
  }

  return (
    <Dialog
      open
      onClose={() => {
        if (!busy) onClose();
      }}
      title={`Deploy ${name}`}
      footer={
        <>
          <Button variant="quiet" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            disabled={busy || planned === null || planned.refusal !== null}
            onClick={() => void submit("deploy")}
          >
            {busy ? "Deploying…" : "Deploy"}
          </Button>
        </>
      }
    >
      {state === undefined || state.phase === "planning" ? (
        <Loader label={`Planning deploy for ${name}…`} />
      ) : noToken !== null ? (
        <div className={CLASS.planFields}>
          <HostDiagnosticNotice
            diagnostic={noTokenDiagnostic}
            disclosureId={`deploy-no-token-diagnostic:${name}`}
            action={renderHealAction(noTokenHeal)}
          />
          {healError !== null && (
            <InlineNotice tone="danger" data-reason={healError.kind}>
              {healError.message}
            </InlineNotice>
          )}
          {noToken.remnantId !== null && (
            <>
              <InlineNotice tone="danger" live="off">
                {`Blocking remnant ${noToken.remnantId}: resume it with teardown-retry before deploying.`}
              </InlineNotice>
              {/* §13: remnant-open surfaces the blocking remnantId with a
                  teardown-retry affordance — never Connect, never re-plan (a
                  re-plan mints nothing while the remnant is open). */}
              <RemnantRepairControls
                // A different remnant is a different repair: a fresh mount
                // resets the collected attestation with it.
                key={`repair-controls:${noToken.remnantId}`}
                name={name}
                remnantId={noToken.remnantId}
                escalated={row.escalationAgeSec !== undefined}
                onContinue={() => void submit("replan")}
              />
            </>
          )}
          {legacyUpgradeEligible && (
            <Button size="sm" variant="quiet" disabled={busy} onClick={() => void submit("legacy-upgrade")}>
              Plan legacy SSH upgrade
            </Button>
          )}
          {noTokenRecovery !== "none" && (
            <Button size="sm" variant="quiet" disabled={busy} onClick={() => void submit(noTokenRecovery)}>
              {RECOVERY_LABEL[noTokenRecovery]}
            </Button>
          )}
        </div>
      ) : planned !== null ? (
        <div className={CLASS.planFields}>
          {planned.notice !== null && (
            <p className={CLASS.planNotice} data-testid="host-replan-notice">
              {planned.notice}
            </p>
          )}
          {/* The operator is confirming exactly these values, so each wraps in
              full rather than truncating the part that matters. */}
          <PropertyList rows={deployPlanRows(planned.plan)} />
          {refusal !== null && (
            <HostDiagnosticNotice
              diagnostic={normalizeHostDiagnostic(refusal.message)}
              disclosureId={`deploy-confirm-diagnostic:${name}`}
              reason={refusal.kind}
            />
          )}
          {refusal?.kind === "remnant-open" && refusal.remnantId !== undefined && (
            <RemnantRepairControls
              key={`repair-controls:${refusal.remnantId}`}
              name={name}
              remnantId={refusal.remnantId}
              escalated={row.escalationAgeSec !== undefined}
              onContinue={() => void submit("replan")}
            />
          )}
          {recovery !== "none" && (
            <Button size="sm" variant="quiet" disabled={busy} onClick={() => void submit(recovery)}>
              {RECOVERY_LABEL[recovery]}
            </Button>
          )}
        </div>
      ) : state.phase === "error" ? (
        <div className={CLASS.planFields}>
          <HostDiagnosticNotice
            diagnostic={errorDiagnostic}
            disclosureId={`deploy-error-diagnostic:${name}`}
            reason={state.refusal.kind}
            action={renderHealAction(errorHeal)}
          />
          {healError !== null && (
            <InlineNotice tone="danger" data-reason={healError.kind}>
              {healError.message}
            </InlineNotice>
          )}
          {state.recovery !== "none" && (
            <Button size="sm" variant="quiet" disabled={busy} onClick={() => void submit(state.recovery)}>
              {RECOVERY_LABEL[state.recovery]}
            </Button>
          )}
        </div>
      ) : (
        <p className={CLASS.planNotice}>Deploy started.</p>
      )}
    </Dialog>
  );
}

/**
 * The Restart confirmation: opening it pins the intended (generation,
 * incarnation id) pair to the row the operator acted on, and confirming opens
 * the restart operation for exactly that pair (08b §6, §10). A stale-entry
 * refusal re-reads the registry and retries once with the pair it answers; a
 * held gate's operation or an open remnant renders its concrete message with
 * the retry disabled (the open/wait and teardown-retry affordances are
 * S15/S16's).
 */
function RestartDialog({ row, onClose }: HostOpDialogProps) {
  const name = row.name;
  const attempt = useHostOpsStore((s) => s.restarts[name]);
  const [busy, setBusy] = useState(false);
  const toasts = useToasts();

  useEffect(() => {
    hostOpsStore.getState().beginRestart(name, { generation: row.generation, incarnationId: row.incarnationId });
  }, [name, row.generation, row.incarnationId]);

  async function finishRestart(): Promise<void> {
    if (hostOpsStore.getState().restarts[name]?.phase === "started") {
      // The replay arm, as in the deploy dialog: a non-pending state is 08b
      // §10's dedup-hit discriminator, never a fresh start.
      const record = hostOpsStore.getState().operations[name];
      if (record !== undefined && record.state !== "pending") {
        toasts.push("info", `Restart ${name} repeated its existing operation (${record.state}).`);
      } else {
        toasts.push("success", `Restart started for ${name}`);
      }
      onClose();
    }
  }

  async function handleRestart(): Promise<void> {
    setBusy(true);
    try {
      await hostOpsStore.getState().restart(name);
      await finishRestart();
    } finally {
      setBusy(false);
    }
  }

  async function handleConnectAndRestart(): Promise<void> {
    setBusy(true);
    try {
      await hostOpsStore.getState().connectAndRestart(name);
    } finally {
      setBusy(false);
    }
  }

  async function handleReSeedRestart(): Promise<void> {
    // The continuation a resolved remnant earns: re-seed the confirmation
    // against the pair the registry now answers, under a fresh operation ID.
    setBusy(true);
    try {
      await hostOpsStore.getState().reSeedRestart(name);
    } finally {
      setBusy(false);
    }
  }

  const refusal = attempt?.refusal ?? null;
  // The recovery the refusal earns (restartRefusalAction): the bare Restart
  // stays disabled exactly when a plain repeat would refuse again or loop -
  // the fenced/busy arms and the detached host, whose way out is Connect.
  const recovery: HostOpRecovery = refusal !== null ? restartRefusalAction(refusal.kind) : "retry";
  const blocked = recovery === "none" || recovery === "connect";
  return (
    <Dialog
      open
      onClose={() => {
        if (!busy) onClose();
      }}
      title={`Restart ${name}?`}
      footer={
        <>
          <Button variant="quiet" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            // No attempt to submit yet (the seeding effect has not run, or the
            // dialog is mid-reopen): restart() is a no-op without one, so the
            // button must not read as an enabled action.
            disabled={busy || attempt === undefined || blocked}
            onClick={() => void handleRestart()}
          >
            {busy ? "Restarting…" : "Restart"}
          </Button>
        </>
      }
    >
      <p className={CLASS.help}>
        {`Restarting "${name}" drops its channel while the hub restarts and reattaches; sessions on the remote host itself are untouched.`}
      </p>
      {refusal !== null && (
        <>
          <HostDiagnosticNotice
            diagnostic={normalizeHostDiagnostic(refusal.message)}
            disclosureId={`restart-refusal-diagnostic:${name}`}
            reason={refusal.kind}
          />
          {refusal.kind === "remnant-open" && refusal.remnantId !== undefined && (
            <RemnantRepairControls
              key={`repair-controls:${refusal.remnantId}`}
              name={name}
              remnantId={refusal.remnantId}
              escalated={row.escalationAgeSec !== undefined}
              onContinue={() => void handleReSeedRestart()}
              continueLabel="Continue restart"
            />
          )}
          {recovery === "connect" && (
            <Button size="sm" variant="quiet" disabled={busy} onClick={() => void handleConnectAndRestart()}>
              Connect and restart
            </Button>
          )}
        </>
      )}
    </Dialog>
  );
}

// --- the remnant repair surfaces (S16) ---------------------------------------

/**
 * RemnantRepairControls renders one name's remnant repair state and its
 * affordances (registry spec 08 §6/§11): the `teardown-retry` action, the
 * escalated `teardown-recover` form with the wire's exact attestation fields
 * (operator / statement / observedAt), the arm or refusal the hub answered —
 * each rendered arm-by-arm, never an aggregate success. Shared by the row's
 * repair dialog and the deploy/restart confirmations' remnant-open arms.
 */
function RemnantRepairControls({
  name,
  remnantId,
  escalated,
  initialRecovering = false,
  onContinue,
  continueLabel = "Plan again",
}: {
  name: string;
  remnantId: string;
  escalated: boolean;
  initialRecovering?: boolean;
  onContinue?: () => void;
  continueLabel?: string;
}) {
  const storedRepair = useHostOpsStore((s) => s.repairs[name]);
  // The stored entry belongs to ONE remnant: a different remnant on the name
  // renders neutral, never the previous remnant's arm, refusal, or outcome.
  const repair = storedRepair !== undefined && storedRepair.remnantId === remnantId ? storedRepair : undefined;
  const [recovering, setRecovering] = useState(initialRecovering);
  const [operator, setOperator] = useState("");
  // The statement starts at the wire's pinned literal; the hub remains the one
  // validator, so an edited value is submitted and refused concretely rather
  // than silently corrected here.
  const [statement, setStatement] = useState(TEARDOWN_RECOVER_STATEMENT);
  // The observation instant the attestation records: prefilled with now (the
  // hub validates it as RFC3339 within its maximum age), editable.
  const [observedAt, setObservedAt] = useState(() => new Date().toISOString());
  const [busy, setBusy] = useState(false);

  const submitting = repair?.phase === "retrying" || repair?.phase === "recovering";
  const resolved = repair?.phase === "cleared" || (repair?.phase === "retried" && retryArmResolved(repair.result));
  const failedArm = repair?.phase === "retried" && !retryArmResolved(repair.result);
  const refusal = repair?.phase === "refused" ? repair.refusal : null;
  // Which repair a refusal came from: a refused recovery resumes the RECOVERY
  // (its collected attestation is the submission), never a bare teardown retry.
  const refusedAction: "retry" | "recover" = repair?.phase === "refused" ? repair.action : "retry";
  const resumeAllowed =
    !submitting &&
    !resolved &&
    (refusal === null ||
      (refusedAction === "recover"
        ? teardownRecoverRefusalAction(refusal.kind) === "retry"
        : teardownRetryRefusalAction(refusal.kind) === "retry"));
  const resumeLabel =
    refusedAction === "recover"
      ? "Retry recovery"
      : refusal !== null || failedArm
        ? "Retry teardown"
        : "Teardown retry";
  // The unknown/purged remnant id has no repair action at all: the only way
  // out is re-grounding on the list, so the surface offers exactly that.
  const unknownRemnant = refusal?.kind === "teardown-unknown-key";
  // The escalation comes from the row's stamp, or from the retry arm itself
  // when it ran past the bound (the removed arms under-stamp the row fields).
  const escalatedNow = escalated || (repair?.phase === "retried" && repair.result.escalationAgeSec !== undefined);
  // The recover escalation obeys the recover's own refusal actions too, and is
  // never offered beside the resume of a refused recovery (that resume IS the
  // recovery, attestation and all).
  const recoverAllowed =
    escalatedNow &&
    !submitting &&
    !resolved &&
    !recovering &&
    (refusal === null || (refusedAction === "retry" && teardownRecoverRefusalAction(refusal.kind) === "retry"));

  async function submitRetry(): Promise<void> {
    setBusy(true);
    try {
      await hostOpsStore.getState().teardownRetry(name, remnantId);
    } finally {
      setBusy(false);
    }
  }

  async function submitRecover(): Promise<void> {
    setBusy(true);
    try {
      await hostOpsStore.getState().teardownRecover(name, remnantId, {
        operator: operator.trim(),
        statement: statement.trim(),
        observedAt: observedAt.trim(),
      });
    } finally {
      setBusy(false);
    }
  }

  async function resumeRefusedAction(): Promise<void> {
    if (refusedAction === "recover") {
      await submitRecover();
      return;
    }
    await submitRetry();
  }

  async function rereadUnknownRemnant(): Promise<void> {
    // The refusal names a remnant id the hub no longer knows: re-read the list
    // so the row converges, and drop the refusal so the operator can act on
    // whatever the list now names instead of closing and reopening into the
    // same refusal.
    setBusy(true);
    try {
      await hostsStore.getState().reReadForced();
      hostOpsStore.getState().clearRepairRefusal(name);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className={CLASS.planFields}>
      {repair?.phase === "retrying" && <Loader label={`Retrying teardown for remnant ${remnantId}…`} />}
      {repair?.phase === "recovering" && <Loader label={`Recovering remnant ${remnantId}…`} />}
      {refusal !== null && (
        <HostDiagnosticNotice
          diagnostic={normalizeHostDiagnostic(refusal.message)}
          disclosureId={`repair-refusal-diagnostic:${name}`}
          reason={refusal.kind}
        />
      )}
      {repair?.phase === "retried" && (
        <>
          <p className={CLASS.planNotice}>{retryOutcomeLine(repair.result)}</p>
          {repair.result.hostRemoved && (
            <p className={CLASS.planNotice}>The host remains a removed tombstone until it is re-added.</p>
          )}
        </>
      )}
      {repair?.phase === "cleared" && (
        <>
          <p className={CLASS.planNotice}>{clearedOutcomeLine(repair.result)}</p>
          {repair.result.hostKind === "removed" && (
            <p className={CLASS.planNotice}>The host remains a removed tombstone until it is re-added.</p>
          )}
        </>
      )}

      {recovering && !resolved ? (
        <div className={CLASS.form}>
          <p className={CLASS.planNotice}>
            The audited recovery requires the wire's attestation: operator, statement, and the observed time of the
            out-of-band verification.
          </p>
          <FormRow
            label="Operator"
            htmlFor={`hosts-repair-operator-${name}`}
            help="The authenticated operator making the clearance decision."
          >
            <Input
              id={`hosts-repair-operator-${name}`}
              value={operator}
              onChange={(e) => setOperator(e.target.value)}
              autoComplete="off"
            />
          </FormRow>
          <FormRow
            label="Statement"
            htmlFor={`hosts-repair-statement-${name}`}
            help="The only statement the wire accepts for a cleared remnant."
          >
            <Input
              id={`hosts-repair-statement-${name}`}
              value={statement}
              onChange={(e) => setStatement(e.target.value)}
              autoComplete="off"
            />
          </FormRow>
          <FormRow
            label="Observed at"
            htmlFor={`hosts-repair-observed-${name}`}
            help="When the operator confirmed the remnant's target absent, RFC3339."
          >
            <Input
              id={`hosts-repair-observed-${name}`}
              value={observedAt}
              onChange={(e) => setObservedAt(e.target.value)}
              autoComplete="off"
            />
          </FormRow>
          <div className={CLASS.buttonRow}>
            <Button size="sm" variant="quiet" disabled={busy} onClick={() => setRecovering(false)}>
              Cancel
            </Button>
            <Button size="sm" variant="primary" disabled={busy} onClick={() => void submitRecover()}>
              {busy ? "Recovering…" : "Recover remnant"}
            </Button>
          </div>
        </div>
      ) : (
        <>
          {escalatedNow && !resolved && (
            <p className={CLASS.planNotice}>Past the escalation bound: recovering requires the audited attestation.</p>
          )}
          <div className={CLASS.buttonRow}>
            {resumeAllowed && (
              <Button size="sm" variant="quiet" disabled={busy} onClick={() => void resumeRefusedAction()}>
                {busy ? "Retrying…" : resumeLabel}
              </Button>
            )}
            {recoverAllowed && (
              <Button size="sm" variant="quiet" disabled={busy} onClick={() => setRecovering(true)}>
                Recover remnant
              </Button>
            )}
            {unknownRemnant && (
              <Button size="sm" variant="quiet" disabled={busy} onClick={() => void rereadUnknownRemnant()}>
                Re-read host list
              </Button>
            )}
            {resolved && onContinue !== undefined && (
              <Button size="sm" variant="quiet" disabled={busy} onClick={onContinue}>
                {continueLabel}
              </Button>
            )}
          </div>
        </>
      )}
    </div>
  );
}

/** RemnantRepairDialog is the row's repair surface: the shared controls under
 * a dialog, so a slow teardown and its arm have room to render. */
function RemnantRepairDialog({
  row,
  initialAction,
  onClose,
}: {
  row: HostRow;
  initialAction: "retry" | "recover";
  onClose: () => void;
}) {
  const remnantId = row.openRemnantId ?? "";
  // The dialog owns the name's repair entry: every exit drops it, including an
  // unmount because the live row's remnant disappeared (the parent closes over
  // the same clear for its own close path).
  useEffect(() => () => hostOpsStore.getState().clearRepair(row.name), [row.name]);
  return (
    <Dialog
      open
      onClose={onClose}
      title={`Repair remnant ${remnantId}`}
      footer={
        <Button variant="quiet" onClick={onClose}>
          Close
        </Button>
      }
    >
      <RemnantRepairControls
        name={row.name}
        remnantId={remnantId}
        escalated={row.escalationAgeSec !== undefined}
        initialRecovering={initialAction === "recover"}
      />
    </Dialog>
  );
}
