// ProvisionDialog walks one host through provisioning: connect a bare host,
// select what may land, then follow the durable operation to its per-item
// report. Plan/operation state lives in hostOpsStore; closing never cancels.
import type {
  AuthDeviceStartResponse,
  HostRow,
  ProvisionItemResult,
  ProvisionPlanItem,
  ProvisionReport,
  ProvisionSelection,
} from "@evener/appwire-client";
import { errorText } from "@evener/appwire-client";
import { type ReactNode, useEffect, useMemo, useRef, useState } from "react";
import { deviceStartOnHost } from "../../../stores/credentials";
import { hostOpsStore, operationShownOnHost, operationStateSettled, useHostOpsStore } from "../../../stores/hostOps";
import { Button, Chip, type ChipTone, Dialog, Disclosure, InlineNotice, Loader, Switch } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { DeviceCodeDialog } from "./credentials/oauthDialogs";
import styles from "./hostProvision.module.css";

const CLASS = {
  body: requireClass(styles.body, "hostProvision.module.css", "body"),
  summary: requireClass(styles.summary, "hostProvision.module.css", "summary"),
  sectionBody: requireClass(styles.sectionBody, "hostProvision.module.css", "sectionBody"),
  item: requireClass(styles.item, "hostProvision.module.css", "item"),
  trailing: requireClass(styles.trailing, "hostProvision.module.css", "trailing"),
  progress: requireClass(styles.progress, "hostProvision.module.css", "progress"),
  reportList: requireClass(styles.reportList, "hostProvision.module.css", "reportList"),
  reportRow: requireClass(styles.reportRow, "hostProvision.module.css", "reportRow"),
  reportCopy: requireClass(styles.reportCopy, "hostProvision.module.css", "reportCopy"),
  reportReason: requireClass(styles.reportReason, "hostProvision.module.css", "reportReason"),
  footerActions: requireClass(styles.footerActions, "hostProvision.module.css", "footerActions"),
};
const CATEGORIES = [
  ["providers", "Providers"],
  ["credentials", "Credentials"],
  ["plugins", "Plugins & marketplaces"],
  ["agentsDoc", "AGENTS.md"],
  ["launchDefaults", "Launch defaults"],
  ["userFiles", "User files"],
] as const;
const COUNT_ROWS = [
  ["added", "alive", "added"],
  ["updated", "alive", "updated"],
  ["unchanged", "neutral", "unchanged"],
  ["skipped", "neutral", "skipped"],
  ["failed", "danger", "failed"],
  ["actionNeeded", "attention", "sign-in needed"],
] as const satisfies ReadonlyArray<readonly [keyof ProvisionReport, ChipTone, string]>;
const OPERATION_TONES: Record<string, ChipTone> = {
  complete: "alive",
  failed: "danger",
  interrupted: "danger",
};
const ACTION_TONES: Record<string, ChipTone> = {
  add: "accent",
  update: "attention",
  conflict: "attention",
  "action-needed": "attention",
  failed: "danger",
  added: "alive",
  updated: "alive",
  "signed-in": "alive",
};

type SelectionMap = Record<string, boolean>;
type SignInFlow = { instanceName: string } & AuthDeviceStartResponse;
function seedSelection(items: ProvisionPlanItem[], only: ReadonlySet<string> | null): SelectionMap {
  const selected: SelectionMap = {};
  for (const item of items) {
    const safe = item.canSelect && item.action !== "conflict" && item.kind !== "credential-json";
    selected[item.id] = only === null ? safe && item.defaultSelected : only.has(item.id) && safe;
  }
  return selected;
}
function blocked(item: ProvisionPlanItem, byId: ReadonlyMap<string, ProvisionPlanItem>, selected: SelectionMap) {
  return (item.dependsOn ?? []).some((id) => {
    const dependency = byId.get(id);
    if (dependency === undefined) return false;
    if (!dependency.canSelect) return dependency.action !== "unchanged";
    if (dependency.action === "conflict") return selected[id] !== true;
    return id.startsWith("provider:") && selected[id] !== true;
  });
}
function toggled(
  items: ProvisionPlanItem[],
  byId: ReadonlyMap<string, ProvisionPlanItem>,
  selected: SelectionMap,
  item: ProvisionPlanItem,
  next: boolean,
): SelectionMap {
  const updated = { ...selected };
  const walk = (candidate: ProvisionPlanItem, down: boolean) => {
    if (down) {
      for (const child of items)
        if ((child.dependsOn ?? []).includes(candidate.id)) {
          updated[child.id] = false;
          walk(child, true);
        }
    } else {
      for (const id of candidate.dependsOn ?? []) {
        const dependency = byId.get(id);
        if (dependency?.canSelect === true && dependency.action !== "conflict") {
          updated[id] = true;
          walk(dependency, false);
        }
      }
    }
  };
  updated[item.id] = next;
  walk(item, !next);
  return updated;
}
function actionNeededReady(
  item: ProvisionPlanItem,
  byId: ReadonlyMap<string, ProvisionPlanItem>,
  ready: (id: string) => boolean,
): boolean {
  if (item.action !== "action-needed" || item.instanceName === undefined) return false;
  return (item.dependsOn ?? []).every((id) => {
    const dependency = byId.get(id);
    return dependency === undefined || dependency.action === "unchanged" || ready(id);
  });
}
function actionNeededReadyOnHost(item: ProvisionPlanItem, byId: ReadonlyMap<string, ProvisionPlanItem>): boolean {
  return actionNeededReady(item, byId, () => false);
}
function actionNeededReadyWithSelections(
  item: ProvisionPlanItem,
  byId: ReadonlyMap<string, ProvisionPlanItem>,
  selectedIds: ReadonlySet<string>,
): boolean {
  return actionNeededReady(item, byId, (id) => selectedIds.has(id));
}
function selectionsFrom(
  items: ProvisionPlanItem[],
  selected: SelectionMap,
  byId: ReadonlyMap<string, ProvisionPlanItem>,
): ProvisionSelection[] {
  const selectable = items.filter(
    (item) => item.canSelect && selected[item.id] === true && !blocked(item, byId, selected),
  );
  if (selectable.length === 0) return [];
  const selectedIds = new Set(selectable.map((item) => item.id));
  const selections: ProvisionSelection[] = selectable.map((item) =>
    item.action === "conflict" ? { id: item.id, overwrite: true } : { id: item.id },
  );
  for (const item of items) {
    if (actionNeededReadyWithSelections(item, byId, selectedIds)) selections.push({ id: item.id });
  }
  return selections;
}
function occurrenceKeys(values: string[]): string[] {
  const counts = new Map<string, number>();
  return values.map((value) => {
    const count = (counts.get(value) ?? 0) + 1;
    counts.set(value, count);
    return count === 1 ? value : `${value}#${count}`;
  });
}
function actionTone(action: string): ChipTone {
  return ACTION_TONES[action] ?? "neutral";
}
export interface ProvisionDialogProps {
  row: HostRow;
  autoConnect?: boolean;
  initialView?: "plan" | "operation";
  onDeployHost: () => void;
  onClose: () => void;
}
export function ProvisionDialog({
  row,
  autoConnect = false,
  initialView = "plan",
  onDeployHost,
  onClose,
}: ProvisionDialogProps) {
  const name = row.name;
  const planState = useHostOpsStore((state) => state.provisionPlans[name]);
  const operation = useHostOpsStore((state) => state.operations[name]);
  const plan = planState?.phase === "planned" ? planState.plan : null;
  const [view, setView] = useState<"plan" | null>(null);
  const [selected, setSelected] = useState<SelectionMap>({});
  const retryIds = useRef<Set<string> | null>(null);
  const [signIn, setSignIn] = useState<SignInFlow | null>(null);
  const [signInError, setSignInError] = useState<string | null>(null);
  const [operationChecked, setOperationChecked] = useState(false);
  const byId = useMemo(() => new Map((plan?.items ?? []).map((item) => [item.id, item])), [plan]);
  const selections = useMemo(
    () => (plan === null ? [] : selectionsFrom(plan.items, selected, byId)),
    [plan, selected, byId],
  );
  const itemsByCategory = useMemo(() => {
    const grouped = new Map<string, ProvisionPlanItem[]>();
    for (const item of plan?.items ?? []) grouped.set(item.category, [...(grouped.get(item.category) ?? []), item]);
    return grouped;
  }, [plan]);
  const canSubmit = planState?.phase === "planned" && !planState.submitting && plan?.attached && selections.length > 0;
  useEffect(() => {
    if (initialView === "operation" || planState !== undefined) return;
    if (autoConnect) void hostOpsStore.getState().connectAndPlanProvision(name);
    else void hostOpsStore.getState().planProvision(name);
  }, [name, autoConnect, initialView, planState]);
  const phase = planState?.phase;
  useEffect(() => {
    if (phase === "error") retryIds.current = null;
    if (plan === null || !plan.attached) return;
    const only = retryIds.current;
    retryIds.current = null;
    setSelected(seedSelection(plan.items, only));
  }, [plan, phase]);
  const recoveredRun =
    planState?.phase === "planned" &&
    planState.pendingOperationId !== undefined &&
    operation !== undefined &&
    operation.kind === "provision" &&
    operation.clientOperationId === planState.pendingOperationId &&
    operationShownOnHost(operation, row);
  const reporting = phase === "running" || recoveredRun || (initialView === "operation" && view !== "plan");
  const reinspectDisabled = phase === "planning" || (phase === "planned" && planState?.submitting === true);
  useEffect(() => {
    if (!reporting || operation !== undefined) return;
    let cancelled = false;
    setOperationChecked(false);
    void hostOpsStore
      .getState()
      .loadLatestOperation({ name, generation: row.generation, incarnationId: row.incarnationId })
      .finally(() => {
        if (!cancelled) setOperationChecked(true);
      });
    return () => {
      cancelled = true;
    };
  }, [reporting, operation, name, row.generation, row.incarnationId]);
  const activeOperation = operation !== undefined && operation.gone !== true && !operationStateSettled(operation.state);
  function close() {
    const current = hostOpsStore.getState().provisionPlans[name];
    const settled = operation !== undefined && operationStateSettled(operation.state);
    const activeRun = current?.phase === "running" || recoveredRun;
    if (current !== undefined && (!activeRun || settled)) hostOpsStore.getState().discardProvisionPlan(name);
    onClose();
  }
  function reinspect() {
    retryIds.current = null;
    void hostOpsStore.getState().planProvision(name);
  }
  function submit() {
    if (selections.length === 0 || planState?.phase !== "planned" || planState.submitting) return;
    void hostOpsStore.getState().runProvision(name, selections);
  }
  async function startSignIn(instanceName: string) {
    setSignInError(null);
    try {
      const response = await deviceStartOnHost(name, instanceName);
      if (response.fallback === true) {
        setSignInError(`Device-code sign-in is unavailable on ${name}; sign in on that host.`);
        return;
      }
      setSignIn({ instanceName, ...response });
    } catch (error) {
      setSignInError(`Couldn't start sign-in on ${name}: ${errorText(error)}`);
    }
  }
  function retryFailed(provision: ProvisionReport) {
    retryIds.current = new Set(
      (provision.items ?? []).filter((item) => item.action === "failed").map((item) => item.id),
    );
    setView("plan");
    void hostOpsStore.getState().planProvision(name);
  }
  function operationBody(): ReactNode {
    if (operation === undefined) {
      if (!operationChecked) return <Loader label={`Loading ${name}'s provision operation…`} />;
      return (
        <InlineNotice
          tone="neutral"
          data-testid="provision-operation-missing"
          action={
            <Button
              size="sm"
              data-testid="provision-replan"
              onClick={() => {
                setView("plan");
                void hostOpsStore.getState().planProvision(name);
              }}
            >
              Plan a new provision
            </Button>
          }
        >
          No provision operation is recorded for {name}. Plan a new provision to inspect its configuration.
        </InlineNotice>
      );
    }
    const provision = operation.provision;
    const inFlight = operation.gone !== true && !operationStateSettled(operation.state);
    const progressCounts = new Map<string, number>();
    return (
      <div className={CLASS.body}>
        <div className={CLASS.summary}>
          <Chip tone={OPERATION_TONES[operation.state] ?? "attention"}>{operation.state}</Chip>
          {provision !== undefined &&
            COUNT_ROWS.map(([key, chipTone, label]) =>
              provision[key] > 0 ? <Chip key={key} tone={chipTone}>{`${provision[key]} ${label}`}</Chip> : null,
            )}
        </div>
        {inFlight && <Loader label={`Provisioning ${name}…`} />}
        {operation.progress.length > 0 && (
          <ul className={CLASS.progress}>
            {operation.progress.map((entry) => {
              const base = `${entry.ts}:${entry.message}`;
              const count = (progressCounts.get(base) ?? 0) + 1;
              progressCounts.set(base, count);
              return <li key={count === 1 ? base : `${base}#${count}`}>{entry.message}</li>;
            })}
          </ul>
        )}
        {provision !== undefined && (
          <ul className={CLASS.reportList}>
            {(provision.items ?? []).map((result: ProvisionItemResult) => {
              const instanceName = result.instanceName;
              return (
                <li key={result.id} className={CLASS.reportRow} data-testid={`provision-report-item-${result.id}`}>
                  <div className={CLASS.reportCopy}>
                    <span>{result.label}</span>
                    {result.reason !== undefined && <span className={CLASS.reportReason}>{result.reason}</span>}
                  </div>
                  <div className={CLASS.trailing}>
                    {result.action === "action-needed" && instanceName !== undefined && (
                      <Button size="sm" variant="secondary" onClick={() => void startSignIn(instanceName)}>
                        Sign in on {instanceName}
                      </Button>
                    )}
                    <Chip tone={actionTone(result.action)}>{result.action}</Chip>
                  </div>
                </li>
              );
            })}
          </ul>
        )}
        {signInError !== null && <InlineNotice tone="danger">{signInError}</InlineNotice>}
      </div>
    );
  }
  function planBody(state: Extract<NonNullable<typeof planState>, { phase: "planned" }>): ReactNode {
    const current = state.plan;
    if (!current.attached) {
      return (
        <div className={CLASS.body}>
          <InlineNotice
            tone="neutral"
            action={
              <Button
                data-testid="provision-connect"
                onClick={() => void hostOpsStore.getState().connectAndPlanProvision(name)}
              >
                Connect & inspect
              </Button>
            }
          >
            {name} is offline. Connect to install or attach Evener and inspect its current configuration.
          </InlineNotice>
        </div>
      );
    }
    const warnings = current.warnings ?? [];
    const warningKeys = occurrenceKeys(warnings);
    return (
      <div className={CLASS.body}>
        {!current.remoteSupportsBundle && (
          <InlineNotice
            tone="neutral"
            action={
              <Button size="sm" data-testid="provision-upgrade" onClick={onDeployHost}>
                Deploy latest build
              </Button>
            }
          >
            {name} runs an older hub build. Deploy the latest build to provision providers and user files; credentials,
            plugins, AGENTS.md, and launch defaults work now.
          </InlineNotice>
        )}
        {state.runRefusal !== null && <InlineNotice tone="danger">{state.runRefusal.message}</InlineNotice>}
        {warnings.length > 0 && (
          <InlineNotice tone="neutral" title="Inspection warnings" data-testid="provision-warnings">
            <ul className={CLASS.reportList}>
              {warningKeys.map((key, index) => (
                <li key={key}>{warnings[index]}</li>
              ))}
            </ul>
          </InlineNotice>
        )}
        {signInError !== null && <InlineNotice tone="danger">{signInError}</InlineNotice>}
        {CATEGORIES.map(([id, title]) => (
          <Disclosure
            key={id}
            id={`provision-${name}-${id}`}
            defaultOpen
            data-testid={`provision-category-${id}`}
            summary={title}
          >
            <div className={CLASS.sectionBody}>
              {(itemsByCategory.get(id) ?? []).map((item) => {
                const isBlocked = blocked(item, byId, selected);
                const checked = item.canSelect && !isBlocked && selected[item.id] === true;
                const description = [item.reason, item.advisory].filter(Boolean).join(" ");
                const instanceName = item.instanceName;
                return (
                  <div className={CLASS.item} key={item.id} data-testid={`provision-plan-item-${item.id}`}>
                    <Switch
                      label={item.label}
                      description={description === "" ? undefined : description}
                      checked={checked}
                      disabled={!item.canSelect || isBlocked}
                      onChange={(next) =>
                        setSelected((currentSelected) => toggled(current.items, byId, currentSelected, item, next))
                      }
                    />
                    <div className={CLASS.trailing}>
                      {instanceName !== undefined && actionNeededReadyOnHost(item, byId) && (
                        <Button size="sm" variant="secondary" onClick={() => void startSignIn(instanceName)}>
                          Sign in on {instanceName}
                        </Button>
                      )}
                      <Chip tone={actionTone(item.action)} kind="provision-action">
                        {item.action}
                      </Chip>
                    </div>
                  </div>
                );
              })}
            </div>
          </Disclosure>
        ))}
      </div>
    );
  }
  let body: ReactNode;
  if (reporting) body = operationBody();
  else if (planState === undefined) body = <Loader label={`Inspecting ${name}'s configuration…`} />;
  else {
    switch (planState.phase) {
      case "connecting":
      case "planning":
        body = (
          <Loader
            label={
              planState.phase === "connecting"
                ? `Connecting and installing Evener on ${name}…`
                : `Inspecting ${name}'s configuration…`
            }
          />
        );
        break;
      case "error":
        body = (
          <InlineNotice
            tone="danger"
            action={
              <Button size="sm" onClick={() => void hostOpsStore.getState().planProvision(name)}>
                Retry
              </Button>
            }
          >
            {planState.refusal.message}
          </InlineNotice>
        );
        break;
      case "planned":
        body = planBody(planState);
        break;
    }
  }
  const provision = operation?.provision;
  const footer = reporting ? (
    <div className={CLASS.footerActions}>
      {!activeOperation && provision !== undefined && provision.failed > 0 && (
        <Button variant="secondary" data-testid="provision-retry-failed" onClick={() => retryFailed(provision)}>
          Retry {provision.failed} failed {provision.failed === 1 ? "item" : "items"}
        </Button>
      )}
      <Button onClick={close}>{activeOperation ? "Close" : "Done"}</Button>
    </div>
  ) : (
    <div className={CLASS.footerActions}>
      <Button variant="quiet" onClick={close}>
        Cancel
      </Button>
      <Button variant="quiet" data-testid="provision-reinspect" onClick={reinspect} disabled={reinspectDisabled}>
        Re-inspect
      </Button>
      <Button data-testid="provision-submit" onClick={submit} disabled={!canSubmit}>
        Provision {name} ({selections.length} {selections.length === 1 ? "item" : "items"})
      </Button>
    </div>
  );
  return (
    <>
      <Dialog open onClose={close} title={`Provision ${name}`} footer={footer}>
        {body}
      </Dialog>
      {signIn !== null && (
        <DeviceCodeDialog
          key={signIn.flowId}
          name={signIn.instanceName}
          flowId={signIn.flowId}
          userCode={signIn.userCode}
          verificationUrl={signIn.verificationUrl}
          intervalSeconds={signIn.intervalSeconds}
          host={name}
          onCancel={() => setSignIn(null)}
          onSuccess={() => setSignIn(null)}
          onRestart={() => void startSignIn(signIn.instanceName)}
        />
      )}
    </>
  );
}
