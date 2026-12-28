import type { MutationIntent } from "./mutationOutbox";

export function idSequence(prefix = "mutation"): () => string {
  let next = 0;
  return () => `${prefix}-${++next}`;
}

export function interruptIntent(targetRef: string): MutationIntent {
  return {
    targetRef,
    method: "turn/interrupt",
    payload: { ref: targetRef },
    attachments: [],
    optimisticDisplay: { method: "turn/interrupt" },
  };
}

/** Deletes the production mutation-outbox database from the global
 * `indexedDB`, failing when another open connection blocks the deletion. */
export async function deleteMutationDatabase(): Promise<void> {
  await new Promise<void>((resolve, reject) => {
    const request = indexedDB.deleteDatabase("evener-mutation-outbox");
    request.addEventListener("success", () => resolve(), { once: true });
    request.addEventListener("error", () => reject(request.error), { once: true });
    request.addEventListener("blocked", () => reject(new Error("mutation database deletion blocked")), {
      once: true,
    });
  });
}
