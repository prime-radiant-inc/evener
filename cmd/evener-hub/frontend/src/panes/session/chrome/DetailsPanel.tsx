// DetailsPanelBody: the About body shared by Overview and Details. Goal
// and progress lead; usage, timing, workspace and identity follow. Launch
// settings stay collapsed. Goal edits require an explicit Save or Clear so
// blur never starts a turn.
//
// Omit unmeasured accounting. A known branch always has a Repo row, even
// when the session cannot identify its repo. Empty groups are dropped.

import type { ThreadModel } from "@evener/appwire-client";
import {
  accessFacts,
  effortReadout,
  loadedPluginNames,
  sessionActionError,
  sessionEffortLevels,
  sessionToolNames,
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
import type { GitLocation } from "../../../shell/gitLocation";
import { cadenceStateFor } from "../../../shell/sessionStatus";
import { threadsStore } from "../../../stores/threads";
import {
  Button,
  Chevron,
  CopyButton,
  Disclosure,
  PropertyList,
  type PropertyListRow,
  STATE_LABELS,
  Textarea,
  useDismissOnOutsidePress,
  useToasts,
} from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./detailspanel.module.css";
import {
  distinctProjectPath,
  SESSION_ABOUT_DIM_CLASS,
  SESSION_ABOUT_GROUP_CLASS,
  SessionAboutGroup,
  SessionAboutPropertyGroup,
  SessionAboutStack,
  SessionGoalHeader,
  SessionGoalReadOnlyGroup,
  SessionHostValue,
  SessionModelValue,
  type SessionProgress,
  SessionProgressGroup,
  SessionStateValue,
  SessionTimingGroup,
  SessionUsageGroup,
  sessionDetailRow,
  sessionGitRows,
  sessionManagerLabel,
  sessionManagerScope,
} from "./SessionAboutParts";
import { modelLabel } from "./statusFormat";
import { useSessionHost } from "./useSessionHost";

export interface DetailsPanelBodyProps {
  model: ThreadModel;
  now: number;
  progress?: SessionProgress;
  showHeadings?: boolean;
  branch?: string;
  updatedAt?: string;
  /** Git facts observed together from a local session's cwd on this hub. */
  resolvedGit?: GitLocation;
}

const CLASS = {
  goalBody: requireClass(styles.goalBody, "detailspanel.module.css", "goalBody"),
  goalActions: requireClass(styles.goalActions, "detailspanel.module.css", "goalActions"),
  goalActionEnd: requireClass(styles.goalActionEnd, "detailspanel.module.css", "goalActionEnd"),
  launchTitle: requireClass(styles.launchTitle, "detailspanel.module.css", "launchTitle"),
};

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

  if (!canEdit) return <SessionGoalReadOnlyGroup objective={objective} status={goalStatus} />;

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
    <section ref={groupRef} className={SESSION_ABOUT_GROUP_CLASS} data-goal-group="" aria-label="Goal">
      {!editing && !hasGoal ? (
        <Button
          variant="quiet"
          size="sm"
          onClick={() => {
            setDraft("");
            setEditingWithMotion(true);
            requestAnimationFrame(() => textareaRef.current?.focus());
          }}
        >
          ＋ Add a goal
        </Button>
      ) : (
        <SessionGoalHeader status={hasGoal ? goalStatus : ""} />
      )}
      <div ref={bodyRef} className={CLASS.goalBody} hidden={!editing && !hasGoal}>
        <div data-testid="session-details-goal" data-editing={editing ? "true" : undefined}>
          <Textarea
            ref={textareaRef}
            fill
            autoGrow
            minLines={2}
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
    </section>
  );
}

function sessionInventoryRow(
  label: string,
  names: string[] | null,
  testId: string,
  field?: "tools",
): PropertyListRow | null {
  if (!names) return null;
  return sessionDetailRow(
    label,
    names.length > 0 ? names.join(", ") : <span className={SESSION_ABOUT_DIM_CLASS}>None</span>,
    { testId, field },
  );
}

/** Overview supplies activity counts. The standalone Details pane omits them. */
export function DetailsPanelBody({
  model,
  now,
  progress,
  showHeadings,
  resolvedGit,
  branch = model.gitBranch,
  updatedAt = model.updatedAt,
}: DetailsPanelBodyProps) {
  const [launchOpen, setLaunchOpen] = useState(false);
  // biome-ignore lint/correctness/useExhaustiveDependencies: model.ref resets the launch disclosure when switching sessions
  useEffect(() => {
    setLaunchOpen(false);
  }, [model.ref]);
  const objective = model.goal?.objective?.trim() ?? "";
  const goalStatus = model.goal?.status?.trim() ?? "";
  const projectPath = distinctProjectPath(model);
  const access = accessFacts(model);
  const plugins = loadedPluginNames(model);
  const tools = sessionToolNames(model);
  const host = useSessionHost(model.ref);
  const effortLevels = sessionEffortLevels(model.reasoningEffortLevels, model.supportsReasoning);
  const effort =
    effortLevels.length > 0
      ? effortReadout(model.reasoningEffort ?? "", effortLevels, model.defaultReasoningEffort)
      : null;
  const workspaceRows = [
    ...sessionGitRows(branch, model.gitOriginUrl, resolvedGit),
    model.cwd
      ? sessionDetailRow(
          "Directory",
          model.cwd.length > 36 ? `…/${model.cwd.split("/").filter(Boolean).at(-1)}` : model.cwd,
          {
            testId: "session-details-cwd",
            mono: true,
            title: model.cwd,
            copyAction: <CopyButton text={model.cwd} label="Copy working directory" size="xs" />,
          },
        )
      : null,
    projectPath ? sessionDetailRow("Project", projectPath, { testId: "session-details-project", mono: true }) : null,
    host ? sessionDetailRow("Host", <SessionHostValue host={host} />, { testId: "session-details-host" }) : null,
  ];

  const cadence = cadenceStateFor(model.status.type, {
    askPending: model.askPending,
    approvalPending: model.pendingEscalations.length > 0,
    awaitingAnswer: model.awaitingAnswer,
  });
  const stateLabel = model.status.type === "notLoaded" ? "Not loaded" : STATE_LABELS[cadence];
  const managerScope = sessionManagerScope(model.manager, model.projectManager);
  const sessionRows = [
    sessionDetailRow(
      "State",
      <SessionStateValue
        state={cadence}
        text={model.askPending ? "Needs you" : model.awaitingAnswer ? "Awaiting reply" : stateLabel}
      />,
      { testId: "session-details-state", field: "state" },
    ),
    sessionDetailRow(
      "Model",
      <SessionModelValue label={modelLabel(model.modelProvider, model.model)} effort={effort} />,
      { testId: "session-details-model", mono: true },
    ),
    managerScope
      ? sessionDetailRow("Role", <span data-scope={managerScope}>{sessionManagerLabel(managerScope)}</span>, {
          testId: "session-details-manager",
        })
      : null,
  ];

  const launchRows = [
    sessionDetailRow("Session ID", model.threadId, {
      testId: "session-details-id",
      field: "id",
      mono: true,
      title: model.threadId,
      copyAction: <CopyButton text={model.threadId} label="Copy session ID" size="xs" />,
    }),

    access ? sessionDetailRow("Sandbox", access.mode, { testId: "session-details-sandbox" }) : null,
    access ? sessionDetailRow("Network", access.network, { testId: "session-details-network" }) : null,
    sessionInventoryRow("Plugins", plugins, "session-details-plugins"),
    sessionInventoryRow("Tools", tools, "session-details-tools", "tools"),
  ].filter((row): row is PropertyListRow => row !== null);

  return (
    <SessionAboutStack>
      <GoalSection
        sessionRef={model.ref}
        objective={objective}
        goalStatus={goalStatus}
        canEdit={model.capabilities.goal}
      />

      {progress ? <SessionProgressGroup heading={showHeadings} {...progress} /> : null}

      <SessionAboutPropertyGroup heading={showHeadings} label="Session" rows={sessionRows} />
      <SessionTimingGroup createdAt={model.createdAt} updatedAt={updatedAt} work={model} now={now} />
      <SessionUsageGroup heading={showHeadings} model={model} />
      <SessionAboutPropertyGroup heading={showHeadings} label="Workspace" rows={workspaceRows} />

      {launchRows.length > 0 ? (
        <SessionAboutGroup kind="launch" label="Launch settings">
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
