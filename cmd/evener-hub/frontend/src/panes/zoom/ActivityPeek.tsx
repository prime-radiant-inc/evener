import { type ReactElement, useState } from "react";
import { ACTIVITY_TABS, activityTabSpec } from "../../shell/activitybar/activityTabs";
import { cadenceStateFor, SIGNAL_STATES } from "../../shell/sessionStatus";
import type { ActivityScope, ActivityTab } from "../../shell/statusbar/statusScope";
import { CloseIcon, CountButton, type CountButtonOrientation, IconButton, Popover, StatusDot } from "../../widgets";
import { DisclosurePersistenceContext } from "../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../widgets/internal/requireClass";
import { ActivityBodyClock } from "../session/chrome/activityTime";
import { enterAgentCascade } from "./actions";
import styles from "./zoom.module.css";

const CLASS = {
  peek: requireClass(styles.peek, "zoom.module.css", "peek"),
  peekHead: requireClass(styles.peekHead, "zoom.module.css", "peekHead"),
  peekBody: requireClass(styles.peekBody, "zoom.module.css", "peekBody"),
  activityControls: requireClass(styles.activityControls, "zoom.module.css", "activityControls"),
  state: requireClass(styles.state, "zoom.module.css", "state"),
  stateIndicator: requireClass(styles.stateIndicator, "zoom.module.css", "stateIndicator"),
  stateLabel: requireClass(styles.stateLabel, "zoom.module.css", "stateLabel"),
};

export function ActivityPeek({
  paneId,
  scope,
  tab,
  open,
  onClose,
  trigger,
}: {
  paneId: string;
  scope: ActivityScope;
  tab: ActivityTab;
  open: boolean;
  onClose: () => void;
  trigger: ReactElement;
}) {
  const spec = activityTabSpec(tab);
  const Body = spec.Body;
  return (
    <Popover open={open} onClose={onClose} trigger={trigger} closeOnScroll={false} data-testid="activity-peek">
      <div className={CLASS.peek} role="dialog" aria-label={`${spec.label} for ${scope.leaf.title}`}>
        <header className={CLASS.peekHead}>
          <strong>
            {spec.label} · {scope.leaf.title}
          </strong>
          <IconButton label="Close activity peek" icon={<CloseIcon />} variant="quiet" size="sm" onClick={onClose} />
        </header>
        <div className={CLASS.peekBody}>
          <DisclosurePersistenceContext.Provider value={JSON.stringify(["cascade-peek", paneId, scope.leaf.ref, tab])}>
            <ActivityBodyClock>
              {(now) => (
                <Body
                  scope={scope}
                  now={now}
                  onDrill={(_sub, chain) => {
                    enterAgentCascade(chain, paneId, scope.leaf.ref);
                    onClose();
                  }}
                />
              )}
            </ActivityBodyClock>
          </DisclosurePersistenceContext.Provider>
        </div>
      </div>
    </Popover>
  );
}

export function ScopeActivityControls({
  paneId,
  scope,
  compact = false,
  orientation = "row",
}: {
  paneId: string;
  scope: ActivityScope;
  /** The header and phone column drop the visible label; the accessible name
   * still carries the category and count. */
  compact?: boolean;
  /** The 52px spine stacks each counter's glyph over its count. */
  orientation?: CountButtonOrientation;
}) {
  const [tab, setTab] = useState<ActivityTab | null>(null);
  return (
    <div className={CLASS.activityControls} data-testid="cascade-activity-controls">
      {ACTIVITY_TABS.filter((spec) => spec.glyph !== null).map((spec) => (
        <ActivityPeek
          key={spec.id}
          paneId={paneId}
          scope={scope}
          tab={spec.id}
          open={tab === spec.id}
          onClose={() => setTab(null)}
          trigger={
            <CountButton
              glyph={spec.glyph}
              label={spec.label}
              count={spec.chipCount(scope.counts)}
              accessibleLabel={`${spec.chipLabel(scope.counts)} - peek at ${scope.leaf.ref}`}
              compact={compact}
              orientation={orientation}
              pressed={tab === spec.id}
              aria-haspopup="dialog"
              onClick={() => setTab(tab === spec.id ? null : spec.id)}
            />
          }
        />
      ))}
    </div>
  );
}

export function ScopeRuntimeState({ scope, compact = false }: { scope: ActivityScope; compact?: boolean }) {
  const state = scope.activity?.runtime?.status.type;
  const label =
    state === "notLoaded" ? "Not loaded" : state ? state.charAt(0).toUpperCase() + state.slice(1) : "State unknown";
  if (compact) {
    const signal = cadenceStateFor(state ?? "", {
      askPending: scope.leaf.ask_pending === true,
      approvalPending: scope.leaf.approval_pending === true,
      awaitingAnswer: scope.leaf.awaiting_answer === true,
    });
    // The compact spine's own exact runtime label is the single status name
    // assistive tech should hear: the shared session-list glyph stays for its
    // shape and motion, but it renders decoratively so a screen reader never
    // gets its family label (e.g. "Working") in addition to the runtime text
    // (e.g. "Active"). See docs/web-ui/design-system.md's cascade-spine rules.
    return (
      <span className={CLASS.stateIndicator} data-runtime-state={state ?? "unknown"} title={label}>
        {SIGNAL_STATES.has(signal) && <StatusDot state={signal} decorative />}
        <span className={CLASS.stateLabel} data-runtime-label>
          {label}
        </span>
      </span>
    );
  }
  return (
    <span className={CLASS.state} data-runtime-state={state ?? "unknown"}>
      {state === "active" ? "Working" : label}
    </span>
  );
}
