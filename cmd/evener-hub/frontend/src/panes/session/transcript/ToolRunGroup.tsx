// One row standing in for a run of settled, uneventful tool calls (critique
// R9; toolRuns.ts decides what a run is). It is the shared Disclosure, so its
// open state lives in the shared disclosureStore: a reader's choice survives
// re-projection and the transcript's expand/collapse-all baselines reach it.
//
// The body is MOUNTED ONLY WHILE OPEN: a folded run exists to spare the
// reader (and the render) the rows it stands for, and a closed run that still
// mounted every tool body would spare neither. TurnBlock gives the whole run
// ONE anchor that lists its members, so a closed run is one position in the
// scroll coordinator's list. An open run mounts every member, and each member
// carries its own anchor, so a prepend that grows the body above the reader
// can resolve the call they were reading.

import type { ProjectedEntry, ThreadModel, TurnModel } from "@evener/appwire-client";
import { scopedDisclosureId } from "@evener/appwire-client";
import type { HTMLAttributes } from "react";
import {
  disclosureScopeForSession,
  expandDetailsByDefault,
  type TranscriptRenderContextValue,
  useTranscriptRenderContext,
} from "../../../transcriptDisplay/renderContext";
import { Chevron, Disclosure } from "../../../widgets";
import { disclosureDefault } from "../../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../../widgets/internal/requireClass";
import { ToolCallItem } from "./ToolCallItem";
import { toolRendererFor } from "./toolRenderers";
import { runLabel, type ToolRun } from "./toolRuns";
import styles from "./toolrungroup.module.css";
import { threadFingerprintForItem } from "./types";

const CLASS = {
  summary: requireClass(styles.summary, "toolrungroup.module.css", "summary"),
  railChevron: requireClass(styles.railChevron, "toolrungroup.module.css", "railChevron"),
  label: requireClass(styles.label, "toolrungroup.module.css", "label"),
  body: requireClass(styles.body, "toolrungroup.module.css", "body"),
};

export interface ToolRunGroupProps {
  run: ToolRun;
  /** The turn the folded calls belong to, threaded so an expanded row sees
   * exactly what it would have seen unfolded. */
  turn: TurnModel;
  sessionRef?: string;
  renderContext?: TranscriptRenderContextValue;
  thread?: ThreadModel;
  /** Anchors for the mounted members of an open run. */
  memberAnchorFor?: (entry: ProjectedEntry) => MemberAnchorAttributes | undefined;
}

export type MemberAnchorAttributes = HTMLAttributes<HTMLDivElement> & {
  readonly [key: `data-${string}`]: string | number | boolean | undefined;
};

export function ToolRunGroup(props: ToolRunGroupProps) {
  const { run, sessionRef, renderContext, thread } = props;
  const context = useTranscriptRenderContext();
  const { config } = context;
  const scope = disclosureScopeForSession(context, sessionRef);
  const disclosureKey = scopedDisclosureId(scope, run.id);
  // A reader who has asked for expanded details has asked to see the calls,
  // so the run opens with everything else at that level.
  const fallback = expandDetailsByDefault(config) || disclosureDefault(scope, run.id, false);
  return (
    <Disclosure
      id={disclosureKey}
      defaultOpen={fallback}
      data-testid="tool-run"
      summaryClassName={CLASS.summary}
      leading={(open) => (
        <span className={CLASS.railChevron} aria-hidden="true">
          <Chevron open={open} />
        </span>
      )}
      summary={<span className={CLASS.label}>{runLabel(run, toolRendererFor, { cwd: thread?.cwd })}</span>}
    >
      <ToolRunBody {...props} renderContext={renderContext ?? context} />
    </Disclosure>
  );
}

function ToolRunBody({ run, turn, sessionRef, renderContext, thread, memberAnchorFor }: ToolRunGroupProps) {
  return (
    <div className={CLASS.body}>
      {run.entries.map((entry) => (
        // The wrapper is the member's row for Find too: the call's item id
        // rides on the element that owns the anchor, so a hit inside an open
        // run marks and scrolls to the anchored row rather than a bare
        // inner node.
        <div key={entry.id} data-item-id={entry.id} {...memberAnchorFor?.(entry)}>
          <ToolCallItem
            item={entry.item}
            turn={turn}
            // Every folded entry is a settled call by construction
            // (toolRuns.ts's foldable), so none of them is live.
            live={false}
            sessionRef={sessionRef}
            renderContext={renderContext}
            thread={thread}
            threadFingerprint={threadFingerprintForItem(
              entry.item,
              thread,
              toolRendererFor(entry.item.toolName ?? "").summarySuffix?.(entry.item, thread),
            )}
          />
        </div>
      ))}
    </div>
  );
}
