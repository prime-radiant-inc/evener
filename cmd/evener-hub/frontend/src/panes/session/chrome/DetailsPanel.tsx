// DetailsPanelBody: the shared About body holding a session's goal, live
// accounting, workspace, identity, and collapsible launch settings.
//
// Five calm, pill-free groups separated by hairlines:
// 1. Goal (inline-editable everywhere when model.capabilities.goal is true,
//    using the same seamless Textarea node at rest and in edit so text never
//    shifts; explicit Save/Clear/Cancel so idle sessions are never kicked by
//    accident on blur).
// 2. Usage (context readout + 2x2 metric grid).
// 3. Workspace (Directory with CopyButton, Project, Branch, Host — showing
//    host state only when offline so healthy sessions keep one status dot).
// 4. Session (THE single StatusDot on State, Model + inline effort, Session ID
//    with CopyButton, Role, Started, Updated).
// 5. Launch settings (collapsed Disclosure for Sandbox, Network, Plugins).
//
// EVERY accounting and location row is omitted when its value is absent: the
// wire omits what was never measured, and rendering "~$0.00" or "0s" for an
// unmeasured session would be inventing data. An empty group is dropped.

import type { ThreadModel } from "@evener/appwire-client";
import {
  accessFacts,
  effortReadout,
  formatTokenCount,
  loadedPluginNames,
  sessionActionError,
  sessionEffortLevels,
} from "@evener/appwire-client";
import {
  type KeyboardEvent as ReactKeyboardEvent,
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import { animate, spatialTransition, useReducedMotion } from "../../../motion";
import { cadenceStateFor } from "../../../shell/sessionStatus";
import { threadsStore } from "../../../stores/threads";
import {
  Button,
  Chevron,
  CopyButton,
  Disclosure,
  Meter,
  PropertyList,
  type PropertyListRow,
  Textarea,
  useDismissOnOutsidePress,
  useToasts,
} from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { formatTimestamp, sessionTokens, tokenUnitLabel } from "./detailsAccounting";
import styles from "./detailspanel.module.css";
import {
  SESSION_ABOUT_GROUP_CLASS,
  SessionAboutGroup,
  SessionAboutPropertyGroup,
  SessionAboutStack,
  SessionHostValue,
  SessionMetricGrid,
  SessionModelValue,
  SessionStateValue,
  sessionDetailRow,
} from "./SessionAboutParts";
import {
  assumedWindowMark,
  contextTone,
  effectiveContextStatus,
  formatWorkDuration,
  modelLabel,
  totalWorkMillis,
} from "./statusFormat";
import { useSessionHost } from "./useSessionHost";

export interface DetailsPanelBodyProps {
  model: ThreadModel;
  now: number;
  /** Branch resolved at view time from the session's cwd on this hub - the
   * About tab's and the desktop Details pane's fallback for local sessions,
   * whose read paths never populated the wire's gitInfo. The model's own
   * gitBranch wins when present; empty means "looked, nothing to show" and
   * renders no row. */
  resolvedBranch?: string;
}

const CLASS = {
  goalHead: requireClass(styles.goalHead, "detailspanel.module.css", "goalHead"),
  goalLabel: requireClass(styles.goalLabel, "detailspanel.module.css", "goalLabel"),
  goalBlocked: requireClass(styles.goalBlocked, "detailspanel.module.css", "goalBlocked"),
  goalNote: requireClass(styles.goalNote, "detailspanel.module.css", "goalNote"),
  goalBody: requireClass(styles.goalBody, "detailspanel.module.css", "goalBody"),
  goalField: requireClass(styles.goalField, "detailspanel.module.css", "goalField"),
  goalReadOnly: requireClass(styles.goalReadOnly, "detailspanel.module.css", "goalReadOnly"),
  goalActions: requireClass(styles.goalActions, "detailspanel.module.css", "goalActions"),
  goalActionEnd: requireClass(styles.goalActionEnd, "detailspanel.module.css", "goalActionEnd"),
  contextRow: requireClass(styles.contextRow, "detailspanel.module.css", "contextRow"),
  contextLead: requireClass(styles.contextLead, "detailspanel.module.css", "contextLead"),
  contextGauge: requireClass(styles.contextGauge, "detailspanel.module.css", "contextGauge"),
  contextPercent: requireClass(styles.contextPercent, "detailspanel.module.css", "contextPercent"),
  contextRemaining: requireClass(styles.contextRemaining, "detailspanel.module.css", "contextRemaining"),
  dim: requireClass(styles.dim, "detailspanel.module.css", "dim"),
  launchTitle: requireClass(styles.launchTitle, "detailspanel.module.css", "launchTitle"),
};

// A finished session has no live context occupancy to report: the hub builds
// an exited session's thread from its persisted SessionMeta, which carries
// work time, cumulative usage, and cost but no context figures at all
// (cmd/evener-hub/app_threadread.go's pastEntryThread). The wire's zeroes there
// mean "not measured", so the row is omitted rather than shown reading empty.
// Matches the TUI drawer's own ContextPressure > 0 guard.
function isEndedStatus(type: string): boolean {
  return type === "ended" || type === "closed";
}

function GoalSection({
  sessionRef,
  objective,
  goalStatus,
  canEdit,
}: {
  sessionRef: string;
  objective: string;
  goalStatus: string;
  canEdit: boolean;
}) {
  const toasts = useToasts();
  const reducedMotion = useReducedMotion();
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState(objective);
  const [saving, setSaving] = useState(false);
  const groupRef = useRef<HTMLElement>(null);
  const bodyRef = useRef<HTMLDivElement>(null);
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const priorHeightRef = useRef<number | null>(null);
  const userTransitionRef = useRef(false);

  // Reset inline edit state when switching sessions.
  // biome-ignore lint/correctness/useExhaustiveDependencies: sessionRef is the identity switch that drops an abandoned local edit
  useEffect(() => {
    userTransitionRef.current = false;
    setEditing(false);
    setSaving(false);
  }, [sessionRef]);

  const setEditingWithMotion = useCallback((next: boolean) => {
    priorHeightRef.current = bodyRef.current?.offsetHeight ?? null;
    userTransitionRef.current = true;
    setEditing(next);
  }, []);

  // Spatial height morph (docs/web-ui/motion.md §5): mirrors PromptCard's
  // fold/unfold so only user-initiated conversion to/from edit animates.
  // biome-ignore lint/correctness/useExhaustiveDependencies: editing is the deliberate trigger that measures and animates the new height
  useLayoutEffect(() => {
    const body = bodyRef.current;
    const shouldAnimate = userTransitionRef.current;
    userTransitionRef.current = false;
    if (!body) return undefined;
    const clearInlineSize = () => {
      body.style.removeProperty("height");
      body.style.removeProperty("overflow");
    };
    clearInlineSize();
    const from = priorHeightRef.current;
    priorHeightRef.current = null;
    if (!shouldAnimate || reducedMotion || from === null) return undefined;
    const to = body.offsetHeight;
    if (Math.abs(to - from) < 1) return undefined;
    body.style.height = `${from}px`;
    body.style.overflow = "hidden";
    const animation = animate(body, { height: `${to}px` }, spatialTransition());
    animation.finished.then(clearInlineSize).catch(() => {
      // A newer toggle interrupted this animation and owns the height now.
    });
    return () => {
      animation.stop();
      clearInlineSize();
    };
  }, [editing, reducedMotion]);

  const cancelEdit = useCallback(() => {
    if (saving) return;
    setEditingWithMotion(false);
    textareaRef.current?.blur();
  }, [saving, setEditingWithMotion]);

  // Never auto-save on outside click: setting a non-empty goal kicks an idle
  // session immediately. Dismiss on click (not pointerdown) so collapsing this
  // in-flow editor never shifts controls below it out from under the pointer.
  useDismissOnOutsidePress({
    ownerDocument: groupRef.current?.ownerDocument ?? document,
    enabled: editing && !saving,
    when: "click",
    isInside: (target) =>
      target !== null &&
      typeof target === "object" &&
      "nodeType" in target &&
      Boolean(groupRef.current?.contains(target as Node)),
    onDismiss: cancelEdit,
  });

  const hasGoal = objective.length > 0;
  const statusKey = goalStatus.toLowerCase();
  // Keep one status indicator in About: suppress the default "active" echo and
  // show only exception/terminal goal states (blocked, complete, etc.).
  const showExceptionStatus = Boolean(hasGoal && goalStatus && statusKey !== "active");

  if (!canEdit && !hasGoal) return null;

  const trimmedDraft = draft.trim();
  const unchangedActive = hasGoal && (statusKey === "active" || statusKey === "") && trimmedDraft === objective;
  const saveDisabled = saving || trimmedDraft === "" || unchangedActive;

  async function commitGoal(nextObjective: string) {
    if (saving) return;
    setSaving(true);
    try {
      await threadsStore.getState().setGoal(sessionRef, nextObjective);
      setEditingWithMotion(false);
      textareaRef.current?.blur();
    } catch (err) {
      toasts.push("error", sessionActionError("Couldn't set goal", err));
    } finally {
      setSaving(false);
    }
  }

  function handleSave() {
    if (saveDisabled) return;
    void commitGoal(trimmedDraft);
  }

  function handleClear() {
    if (saving || !hasGoal) return;
    void commitGoal("");
  }

  function handleKeyDown(event: ReactKeyboardEvent<HTMLTextAreaElement>) {
    if (event.key === "Escape") {
      // Claim Escape so Overview itself stays open while closing only the editor.
      event.preventDefault();
      event.stopPropagation();
      cancelEdit();
      return;
    }
    if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) {
      event.preventDefault();
      handleSave();
    }
  }

  return (
    <section ref={groupRef} className={SESSION_ABOUT_GROUP_CLASS} aria-label="Goal">
      <div className={CLASS.goalHead}>
        <span className={CLASS.goalLabel}>Goal</span>
        {showExceptionStatus ? (
          <span
            className={statusKey === "blocked" ? CLASS.goalBlocked : CLASS.goalNote}
            data-testid="session-details-goal-status"
            data-state={statusKey}
          >
            {goalStatus}
          </span>
        ) : null}
      </div>

      {canEdit ? (
        <div ref={bodyRef} className={CLASS.goalBody}>
          <div
            className={CLASS.goalField}
            data-testid="session-details-goal"
            data-editing={editing ? "true" : undefined}
          >
            <Textarea
              ref={textareaRef}
              seamless
              fill
              autoGrow
              minLines={1}
              value={editing ? draft : objective}
              placeholder="Add a goal…"
              aria-label={hasGoal ? "Session goal" : "Add a session goal"}
              disabled={saving}
              onFocus={() => {
                if (!editing) {
                  setDraft(objective);
                  setEditingWithMotion(true);
                }
              }}
              onChange={(event) => setDraft(event.target.value)}
              onKeyDown={handleKeyDown}
            />
          </div>
          {editing ? (
            <div className={CLASS.goalActions}>
              {hasGoal ? (
                <Button variant="quiet" size="xs" onClick={handleClear} disabled={saving}>
                  Clear
                </Button>
              ) : null}
              <div className={CLASS.goalActionEnd}>
                <Button variant="quiet" size="xs" onClick={cancelEdit} disabled={saving}>
                  Cancel
                </Button>
                <Button variant="primary" size="xs" onClick={handleSave} disabled={saveDisabled}>
                  {hasGoal ? "Save" : "Set goal"}
                </Button>
              </div>
            </div>
          ) : null}
        </div>
      ) : (
        <p className={CLASS.goalReadOnly} data-testid="session-details-goal">
          {objective}
        </p>
      )}
    </section>
  );
}

/** Shared details body used by the Overview About tab, mobile Sheet, and
 * standalone Details pane. */
export function DetailsPanelBody({ model, now, resolvedBranch = "" }: DetailsPanelBodyProps) {
  const [launchOpen, setLaunchOpen] = useState(false);
  // biome-ignore lint/correctness/useExhaustiveDependencies: model.ref resets the launch disclosure when switching sessions
  useEffect(() => {
    setLaunchOpen(false);
  }, [model.ref]);
  const status = effectiveContextStatus(model);
  const objective = model.goal?.objective?.trim() ?? "";
  const goalStatus = model.goal?.status?.trim() ?? "";
  const showContext = status.ceiling > 0 && !isEndedStatus(model.status.type);
  const remaining = status.remaining;
  const percent = Math.round(status.pressure * 100);
  const capacityMark = status.hasCustomThreshold ? "" : assumedWindowMark(model.contextAssumed);
  const customThresholdWindowNote = model.contextAssumed
    ? " (window unknown)"
    : ` (${formatTokenCount(model.contextWindow)} window)`;
  const windowSuffix = status.hasCustomThreshold ? customThresholdWindowNote : "";

  const workMs = totalWorkMillis(model.workMillis, model.activeTurnStartedAt, now);
  const tokens = sessionTokens(model);
  // A derived sum over a windowed transcript covers only the turns in hand
  // (thread/read's itemLimit), so its label says exactly that rather than
  // passing a partial figure off as the session's total (tokenUnitLabel,
  // shared with the native transcript footer).
  const tokensLabel = tokenUnitLabel(tokens?.scope);
  const createdAt = formatTimestamp(model.createdAt);
  const updatedAt = formatTimestamp(model.updatedAt);
  // A project path identical to the cwd is the common case (a session in its
  // own project root); repeating it under a second label says nothing.
  const projectPath = model.projectPath && model.projectPath !== model.cwd ? model.projectPath : undefined;
  const branch = model.gitBranch || resolvedBranch;
  // Absent and zero both render nothing: absent is "nobody counted", and a
  // counted zero is not news (model.ts, failedToolCalls).
  const failedToolCalls = model.failedToolCalls ?? 0;
  const access = accessFacts(model);
  const plugins = loadedPluginNames(model);
  const host = useSessionHost(model.ref);
  const effortLevels = sessionEffortLevels(model.reasoningEffortLevels, model.supportsReasoning);
  const effort =
    effortLevels.length > 0
      ? effortReadout(model.reasoningEffort ?? "", effortLevels, model.defaultReasoningEffort)
      : null;
  const queueDepth = model.queue?.depth ?? 0;

  const usageMetrics = [
    model.cost
      ? {
          key: "cost",
          label: "Cost",
          testId: "session-details-cost",
          value: model.cost,
        }
      : null,
    workMs > 0
      ? {
          key: "work",
          label: "Work time",
          testId: "session-details-work-time",
          value: formatWorkDuration(workMs),
        }
      : null,
    tokens
      ? {
          key: "tokens",
          label: tokensLabel,
          testId: "session-details-tokens",
          scope: tokens.scope,
          capitalizeLabel: true,
          value: (
            <>
              <span>↑{formatTokenCount(tokens.inputTokens)}</span>
              <span>↓{formatTokenCount(tokens.outputTokens)}</span>
            </>
          ),
        }
      : null,
    failedToolCalls > 0
      ? {
          key: "failed",
          label: "Failed tools",
          testId: "session-details-failed-tool-calls",
          value: String(failedToolCalls),
        }
      : null,
    queueDepth > 0
      ? {
          key: "queue",
          label: "Queue",
          testId: "session-details-queue",
          value: `${queueDepth} queued`,
        }
      : null,
  ].filter((item): item is NonNullable<typeof item> => item !== null);

  const showUsage = showContext || usageMetrics.length > 0;

  const workspaceRows = [
    model.cwd
      ? sessionDetailRow("Directory", model.cwd, {
          testId: "session-details-cwd",
          mono: true,
          wrap: true,
          title: model.cwd,
          copyAction: <CopyButton text={model.cwd} label="Copy working directory" size="xs" />,
        })
      : null,
    projectPath
      ? sessionDetailRow("Project", projectPath, { testId: "session-details-project", mono: true, wrap: true })
      : null,
    branch ? sessionDetailRow("Branch", branch, { testId: "session-details-branch", mono: true, wrap: true }) : null,
    host ? sessionDetailRow("Host", <SessionHostValue host={host} />, { testId: "session-details-host" }) : null,
  ];

  const sessionRows = [
    sessionDetailRow(
      "State",
      <SessionStateValue
        state={cadenceStateFor(model.status.type, { askPending: model.askPending })}
        text={model.status.type}
      />,
      { testId: "session-details-state" },
    ),
    sessionDetailRow(
      "Model",
      <SessionModelValue label={modelLabel(model.modelProvider, model.model)} effort={effort} />,
      { testId: "session-details-model", mono: true, wrap: true },
    ),
    sessionDetailRow("Session ID", model.threadId, {
      testId: "session-details-id",
      mono: true,
      wrap: true,
      title: model.threadId,
      copyAction: <CopyButton text={model.threadId} label="Copy session ID" size="xs" />,
    }),
    model.manager ? sessionDetailRow("Role", "Manager", { testId: "session-details-manager" }) : null,
    createdAt ? sessionDetailRow("Started", createdAt, { testId: "session-details-created" }) : null,
    updatedAt ? sessionDetailRow("Updated", updatedAt, { testId: "session-details-updated" }) : null,
  ];

  const launchRows = [
    access ? sessionDetailRow("Sandbox", access.mode, { testId: "session-details-sandbox" }) : null,
    access ? sessionDetailRow("Network", access.network, { testId: "session-details-network" }) : null,
    plugins
      ? sessionDetailRow("Plugins", plugins.length > 0 ? plugins.join(", ") : <span className={CLASS.dim}>None</span>, {
          testId: "session-details-plugins",
        })
      : null,
  ].filter((row): row is PropertyListRow => row !== null);

  return (
    <SessionAboutStack>
      <GoalSection
        sessionRef={model.ref}
        objective={objective}
        goalStatus={goalStatus}
        canEdit={model.capabilities.goal}
      />

      {showUsage ? (
        <SessionAboutGroup label="Usage">
          {showContext ? (
            <div className={CLASS.contextRow} data-testid="session-details-context">
              <div className={CLASS.contextLead}>
                <span className={CLASS.contextGauge}>
                  <Meter
                    variant="ring"
                    label={`Context: ${formatTokenCount(model.contextUsed)} of ${capacityMark}${formatTokenCount(status.ceiling)} tokens used, ${percent} percent`}
                    value={model.contextUsed}
                    max={status.ceiling}
                    tone={contextTone(status.pressure)}
                  />
                </span>
                <span className={CLASS.contextPercent}>{percent}%</span>
                <span className={CLASS.dim}>
                  {formatTokenCount(model.contextUsed)} / {capacityMark}
                  {formatTokenCount(status.ceiling)}
                  {windowSuffix}
                </span>
              </div>
              <span className={CLASS.contextRemaining}>
                {capacityMark}
                {formatTokenCount(remaining)} left
              </span>
            </div>
          ) : null}

          <SessionMetricGrid items={usageMetrics} />
        </SessionAboutGroup>
      ) : null}

      <SessionAboutPropertyGroup label="Workspace" rows={workspaceRows} />

      <SessionAboutPropertyGroup label="Session" rows={sessionRows} />

      {launchRows.length > 0 ? (
        <SessionAboutGroup label="Launch settings">
          <Disclosure
            open={launchOpen}
            onOpenChange={setLaunchOpen}
            variant="quiet"
            summary={<span className={CLASS.launchTitle}>Launch settings</span>}
            leading={(open) => <Chevron open={open} />}
          >
            <PropertyList layout="inline" rows={launchRows} />
          </Disclosure>
        </SessionAboutGroup>
      ) : null}
    </SessionAboutStack>
  );
}
