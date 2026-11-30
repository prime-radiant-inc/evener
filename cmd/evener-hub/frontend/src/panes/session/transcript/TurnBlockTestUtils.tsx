// Test-only adapter that renders one turn through the production item-level
// planner and row views. Tests that exercise a single turn import this in
// place of the removed per-turn component; nothing in production imports it.
import {
  displayTurnStatus,
  entryDisplayKey,
  type ProjectedTurn,
  projectThread,
  type ThreadModel,
  type TurnModel,
} from "@evener/appwire-client";
import {
  type TranscriptRenderContextValue,
  useTranscriptRenderContext,
} from "../../../transcriptDisplay/renderContext";
import { requireClass } from "../../../widgets/internal/requireClass";
import {
  TranscriptIntentGroupRowView,
  TranscriptItemRowView,
  TranscriptQuietYieldGroupRowView,
  TranscriptSeenDividerRowView,
  TranscriptSystemGroupRowView,
  TranscriptToolRunRowView,
  TranscriptTurnFooterRowView,
} from "./TurnBlock";
import { transcriptRowsForProjection } from "./transcriptRows";
import styles from "./turnblock.module.css";

export interface TurnBlockTestProps {
  turn: ProjectedTurn | TurnModel;
  sessionRef?: string;
  exchangeOpeners?: ReadonlySet<string>;
  exchangeClosers?: ReadonlySet<string>;
  agentLabel?: string;
  showSeenDivider?: boolean;
  viewAnchorIndex?: number;
  showTurnSeparator?: boolean;
  renderContext?: TranscriptRenderContextValue;
  thread?: ThreadModel;
}

function isProjectedTurn(turn: ProjectedTurn | TurnModel): turn is ProjectedTurn {
  return "source" in turn && "entries" in turn && "visibleItems" in turn;
}

// A direct TurnModel reaches the renderer unfiltered, exactly as the removed
// per-turn component handed it over: the projector's visibility rules belong
// to a projection the caller did not pass.
function directProjectedTurn(turn: TurnModel): ProjectedTurn {
  const entries = turn.items.map((item, sourceIndex) => ({
    kind: "item" as const,
    id: item.id,
    turnId: turn.id,
    sourceIndex,
    item,
    isMessage: item.type === "userMessage" || item.type === "agentMessage",
  }));
  return { id: turn.id, source: turn, entries, visibleItems: turn.items };
}

export function TurnBlock({
  turn,
  sessionRef,
  exchangeOpeners,
  exchangeClosers,
  agentLabel,
  showSeenDivider = false,
  viewAnchorIndex,
  showTurnSeparator = true,
  renderContext,
  thread,
}: TurnBlockTestProps) {
  const context = useTranscriptRenderContext();
  const source = isProjectedTurn(turn) ? turn.source : turn;
  const projection = projectThread({ turns: [source] } as unknown as ThreadModel, context.config);
  const projectedTurn = isProjectedTurn(turn) ? turn : directProjectedTurn(source);
  const rows = transcriptRowsForProjection(
    { ...projection, turns: [projectedTurn] },
    showSeenDivider ? projectedTurn.id : undefined,
  );
  return (
    <div
      className={requireClass(styles.turn, "turnblock.module.css", "turn")}
      data-testid="turn-block"
      data-turn-id={source.id}
      data-turn-status={displayTurnStatus(source, thread ?? {})}
    >
      {rows.map((row, rowIndex) => {
        const viewProps = {
          index: viewAnchorIndex ?? rowIndex,
          sessionRef,
          renderContext: renderContext ?? context,
          thread,
          exchangeOpeners,
          exchangeClosers,
          agentLabel,
        };
        switch (row.kind) {
          case "item":
            return <TranscriptItemRowView key={entryDisplayKey(row.entry)} row={row} {...viewProps} />;
          case "toolRun":
            return <TranscriptToolRunRowView key={row.id} row={row} {...viewProps} />;
          case "systemGroup":
            return <TranscriptSystemGroupRowView key={row.id} row={row} {...viewProps} />;
          case "intentGroup":
            return <TranscriptIntentGroupRowView key={row.id} row={row} {...viewProps} />;
          case "quietYieldGroup":
            return <TranscriptQuietYieldGroupRowView key={row.id} row={row} {...viewProps} />;
          case "turnFooter":
            return (
              <TranscriptTurnFooterRowView
                key={row.id}
                row={showTurnSeparator ? row : { ...row, showTurnSeparator: false }}
                {...viewProps}
              />
            );
          case "seenDivider":
            return <TranscriptSeenDividerRowView key={row.id} row={row} {...viewProps} />;
        }
        return null;
      })}
    </div>
  );
}
