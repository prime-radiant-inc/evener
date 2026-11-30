// Extracts a TurnSeparator's displayable parts from a TurnModel.
//
// TurnModel.usage/cost are typed `unknown` in protocol/model.ts (reducer.ts
// passes the wire's Turn.usage/Turn.cost straight through without re-typing
// them - see wireToTurnModel), so both are narrowed at the point of use. Their
// REAL runtime shape, per protocol/types.gen.ts's own Turn interface, is
// `usage?: EvenerUsage` ({inputTokens?, outputTokens?, cacheReadTokens?,
// totalTokens?}) and `cost?: string` (already formatted server-side, e.g.
// "$0.0234"). turnUsageTokens (chrome/detailsAccounting.ts) owns the usage
// narrowing, shared with the session-details panel's own token derivation so
// the two surfaces read one turn's tokens by exactly one rule.

import type { TranscriptMetadataVisibility, TurnModel } from "@evener/appwire-client";
import { formatDurationMs, formatTokenCount } from "@evener/appwire-client";
import { turnUsageTokens } from "../../chrome/detailsAccounting";

export interface TurnMetaParts {
  duration?: string;
  tokens?: string;
  cost?: string;
}

// turnMetaParts mirrors legacy's own turnMetaParts (renderer-format.js:666-675):
// each of duration/tokens/cost is present only when the turn actually
// carries real data for it - fields may be absent (a turn still in
// progress, or a source that never reports cost), and this never fabricates
// a placeholder for a missing one.
export function turnMetaParts(turn: TurnModel): TurnMetaParts {
  const parts: TurnMetaParts = {};

  if (typeof turn.durationMs === "number") {
    parts.duration = formatDurationMs(turn.durationMs);
  }

  const usage = turnUsageTokens(turn);
  if (usage) {
    parts.tokens = `↑${formatTokenCount(usage.inputTokens)} ↓${formatTokenCount(usage.outputTokens)}`;
  }

  if (typeof turn.cost === "string" && turn.cost !== "") {
    parts.cost = turn.cost;
  }

  return parts;
}

/** The parts a TurnSeparator actually shows under the reader's metadata
 * preferences. The row planner shares this so a disabled separator gets no
 * footer row, rather than an estimated row that measures to nothing. */
export function visibleTurnMeta(turn: TurnModel, metadata: TranscriptMetadataVisibility): TurnMetaParts {
  const parts = turnMetaParts(turn);
  const visible: TurnMetaParts = {};
  if (metadata.roundTimings && parts.duration !== undefined) visible.duration = parts.duration;
  if (metadata.tokenCounts && parts.tokens !== undefined) visible.tokens = parts.tokens;
  if (metadata.estimatedCost && parts.cost !== undefined) visible.cost = parts.cost;
  return visible;
}

export function hasVisibleTurnMeta(turn: TurnModel, metadata: TranscriptMetadataVisibility): boolean {
  const visible = visibleTurnMeta(turn, metadata);
  return visible.duration !== undefined || visible.tokens !== undefined || visible.cost !== undefined;
}
