import { type AttentionFacts, attentionNeedsYou, attentionState, normalizeWireState } from "@evener/appwire-client";
import type { CadenceState } from "../widgets";

// Cadence's family for a wire state: the raw ThreadStatus.type or a navigation
// summary's NormalizeState value (attentionState reads both).
export function cadenceStateFor(wireState: string, facts: AttentionFacts = {}): CadenceState {
  const attention = attentionState(wireState, facts);
  if (attentionNeedsYou(attention)) return "needs-you";
  // A waiting rest will wake on its own. Running children are work in flight
  // on its behalf, so it draws the working signal; a rest that only a job or
  // an armed watch will wake stays in the idle family and draws none.
  if (attention === "waiting") return facts.runningChildren ? "working" : "idle";
  switch (attention) {
    case "failed":
      return "failed";
    case "working":
      return "working";
    case "shutDown":
      // notLoaded has no session to end: it rests like idle.
      return normalizeWireState(wireState) === "ended" ? "ended" : "idle";
    default:
      return "idle";
  }
}

// The states worth spending a StatusDot on in compact session chrome (rail
// rows, pane tabs, ancestor spines): a session is working, needs a human, or
// failed. Quiet sessions have no glyph, so work and attention stay easy to scan.
export const SIGNAL_STATES: ReadonlySet<CadenceState> = new Set<CadenceState>(["working", "needs-you", "failed"]);
