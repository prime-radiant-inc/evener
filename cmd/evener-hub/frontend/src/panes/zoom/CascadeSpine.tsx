import type { ActivityScope } from "../../shell/statusbar/statusScope";
import { requireClass } from "../../widgets/internal/requireClass";
import { ScopeRuntimeState } from "./ActivityPeek";

import { focusAgentColumn } from "./agentName";
import styles from "./zoom.module.css";

const CLASS = {
  spinePop: requireClass(styles.spinePop, "zoom.module.css", "spinePop"),
  spineName: requireClass(styles.spineName, "zoom.module.css", "spineName"),
};

export function CascadeSpine({
  paneId,
  scope,
  requestedRef,
}: {
  requestedRef: string;
  paneId: string;
  scope: ActivityScope;
}) {
  return (
    <>
      <button
        type="button"
        className={CLASS.spinePop}
        title={scope.leaf.title}
        aria-expanded={false}
        aria-label={`Show ${scope.leaf.title}`}
        onClick={() => focusAgentColumn(paneId, requestedRef)}
      >
        <span className={CLASS.spineName}>{scope.leaf.title}</span>
      </button>
      <ScopeRuntimeState scope={scope} compact />
    </>
  );
}
