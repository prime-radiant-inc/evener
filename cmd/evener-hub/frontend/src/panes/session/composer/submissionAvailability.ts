import { sendQueueDecisionFor } from "../../../stores/liveControls";
import type { ResumeOnlySignals } from "../../../stores/recoveryFence";

/** Presentation only: liveControls remains the browser's admission owner. */
export function composerAvailability(
  target: Parameters<typeof sendQueueDecisionFor>[0],
  pendingSend: Parameters<typeof sendQueueDecisionFor>[1],
  restartObligated: boolean,
  signals: ResumeOnlySignals,
): { canSend: boolean; canQueue: boolean } {
  const decision = sendQueueDecisionFor(target, pendingSend, restartObligated, signals);
  return { canSend: decision.action === "send", canQueue: decision.action === "queue" };
}
