import type { AppwireClientLike, HostTeardownRecoverResult, MethodTypes } from "@evener/appwire-client";
import { connectionStore } from "./connection";
import { type HostOpRefusal, hostOpRefusal } from "./hostOpsRefusal";
import type {
  HostOpsStoreState,
  HostRemnantRepair,
  HostTeardownClearView,
  HostTeardownRetryView,
  OperationSet,
} from "./hostOpsTypes";
import { HOST_GATE_TIMEOUT_MS, hostsStore } from "./hosts";

type HostTeardownRetryResult = MethodTypes["evener/host/teardown-retry"]["result"];

const repairSequences = new Map<string, number>();

function repairSequence(name: string): number {
  return repairSequences.get(name) ?? 0;
}

/** retryViewOf projects one `teardown-retry` arm (registry spec 08 §11's six
 * outcome x hostKind arms) onto the view the surfaces render. */
function retryViewOf(result: HostTeardownRetryResult, fallbackRemnantId: string): HostTeardownRetryView {
  const view: HostTeardownRetryView = {
    outcome: result.outcome,
    remnantId: result.remnantId === "" ? fallbackRemnantId : result.remnantId,
    hostKind: result.hostKind,
    hostName: result.host.name,
    hostRemoved: result.host.removed === true,
  };
  if (result.escalationAgeSec !== undefined) view.escalationAgeSec = result.escalationAgeSec;
  if ("seam" in result && result.seam !== undefined) view.seam = result.seam;
  return view;
}

/** clearViewOf projects `teardown-recover`'s single `recovered-cleared` arm. */
function clearViewOf(result: HostTeardownRecoverResult, fallbackRemnantId: string): HostTeardownClearView {
  return {
    remnantId: result.remnantId === "" ? fallbackRemnantId : result.remnantId,
    clearedName: result.clearedName,
    clearedAt: result.clearedAt,
    hostKind: result.hostKind,
  };
}

/** repairConnectionChangedRefusal is the refusal a repair records when its
 * connection was replaced while the request was out: the response describes
 * the hub that was, and the arm is never a silent stall. */
function repairConnectionChangedRefusal(call: "teardown-retry" | "teardown-recover"): HostOpRefusal {
  return {
    kind: "unknown",
    message: `The hub connection changed while the ${call} request was in flight; retry the repair.`,
  };
}

function repairRefusalState(remnantId: string, action: "retry" | "recover", refusal: HostOpRefusal): HostRemnantRepair {
  return { phase: "refused", remnantId, action, refusal };
}

/** The refusal both repair actions publish when called with no remnant id:
 * nothing was submitted, and saying so beats a silent no-op. */
function missingRemnantIdRefusal(action: "retry" | "recover"): HostOpRefusal {
  return {
    kind: "unknown",
    message: `No remnant id is named for this repair; re-read the host list and ${action === "retry" ? "retry" : "recover"} again.`,
  };
}

export function resetRepairSequences(): void {
  repairSequences.clear();
}

export function createHostRepairActions(
  set: OperationSet,
  requireClient: () => AppwireClientLike,
): Pick<HostOpsStoreState, "teardownRetry" | "teardownRecover" | "clearRepair" | "clearRepairRefusal"> {
  return {
    teardownRetry: async (name, remnantId) => {
      const id = remnantId.trim();
      if (id === "") {
        // Nothing to submit and nothing to name: publish the refusal instead of
        // a silent no-op the operator cannot see. (The dialog is gated on a
        // non-empty id too; this is the store's own guard.)
        set((previous) => ({
          repairs: { ...previous.repairs, [name]: repairRefusalState(id, "retry", missingRemnantIdRefusal("retry")) },
        }));
        return;
      }
      let client: AppwireClientLike;
      try {
        client = requireClient();
      } catch (error) {
        // Attach the refusal only while no repair submission is in flight: an
        // in-flight request owns the displayed state and publishes its own arm.
        set((previous) => {
          const current = previous.repairs[name];
          if (current?.phase === "retrying" || current?.phase === "recovering") return previous;
          return {
            repairs: { ...previous.repairs, [name]: repairRefusalState(id, "retry", hostOpRefusal(error, "teardown")) },
          };
        });
        return;
      }
      const sequence = repairSequence(name) + 1;
      repairSequences.set(name, sequence);
      set((previous) => ({ repairs: { ...previous.repairs, [name]: { phase: "retrying", remnantId: id } } }));
      try {
        const result = await client.request(
          "evener/host/teardown-retry",
          { remnantId: id },
          { timeoutMs: HOST_GATE_TIMEOUT_MS },
        );
        // A newer repair request owns the state now: this response publishes
        // nothing. A REPLACED connection is next: the response describes the hub
        // that was, so record that instead of silently stalling the panel.
        if (repairSequence(name) !== sequence) return;
        if (connectionStore.getState().client !== client) {
          set((previous) => ({
            repairs: {
              ...previous.repairs,
              [name]: repairRefusalState(id, "retry", repairConnectionChangedRefusal("teardown-retry")),
            },
          }));
          return;
        }
        const view = retryViewOf(result, id);
        set((previous) => ({
          repairs: { ...previous.repairs, [name]: { phase: "retried", remnantId: id, result: view } },
        }));
        // EVERY accepted arm converges the rows, the failure arm included: a
        // committed-with-teardown-failure response can still have moved the row
        // (a tombstone, updated escalation data), and the row-level affordance
        // must reflect it. reReadForced issues a NEW read rather than joining an
        // in-flight poll that predates this response; best-effort, like S15's
        // post-operation refresh.
        void hostsStore
          .getState()
          .reReadForced()
          .catch(() => undefined);
      } catch (error) {
        if (repairSequence(name) !== sequence) return;
        const refusal =
          connectionStore.getState().client === client
            ? hostOpRefusal(error, "teardown")
            : repairConnectionChangedRefusal("teardown-retry");
        set((previous) => ({ repairs: { ...previous.repairs, [name]: repairRefusalState(id, "retry", refusal) } }));
      }
    },

    teardownRecover: async (name, remnantId, attestation) => {
      const id = remnantId.trim();
      if (id === "") {
        set((previous) => ({
          repairs: {
            ...previous.repairs,
            [name]: repairRefusalState(id, "recover", missingRemnantIdRefusal("recover")),
          },
        }));
        return;
      }
      let client: AppwireClientLike;
      try {
        client = requireClient();
      } catch (error) {
        set((previous) => {
          const current = previous.repairs[name];
          if (current?.phase === "retrying" || current?.phase === "recovering") return previous;
          return {
            repairs: {
              ...previous.repairs,
              [name]: repairRefusalState(id, "recover", hostOpRefusal(error, "teardown")),
            },
          };
        });
        return;
      }
      const sequence = repairSequence(name) + 1;
      repairSequences.set(name, sequence);
      set((previous) => ({ repairs: { ...previous.repairs, [name]: { phase: "recovering", remnantId: id } } }));
      try {
        const result = await client.request(
          "evener/host/teardown-recover",
          {
            remnantId: id,
            attestation: {
              operator: attestation.operator,
              statement: attestation.statement,
              observedAt: attestation.observedAt,
            },
          },
          { timeoutMs: HOST_GATE_TIMEOUT_MS },
        );
        if (repairSequence(name) !== sequence) return;
        if (connectionStore.getState().client !== client) {
          set((previous) => ({
            repairs: {
              ...previous.repairs,
              [name]: repairRefusalState(id, "recover", repairConnectionChangedRefusal("teardown-recover")),
            },
          }));
          return;
        }
        set((previous) => ({
          repairs: {
            ...previous.repairs,
            [name]: { phase: "cleared", remnantId: id, result: clearViewOf(result, id) },
          },
        }));
        // The cleared remnant changes the row (it disappears from the list):
        // converge it now rather than waiting for the pane's own poll.
        void hostsStore
          .getState()
          .reReadForced()
          .catch(() => undefined);
      } catch (error) {
        if (repairSequence(name) !== sequence) return;
        const refusal =
          connectionStore.getState().client === client
            ? hostOpRefusal(error, "teardown")
            : repairConnectionChangedRefusal("teardown-recover");
        set((previous) => ({ repairs: { ...previous.repairs, [name]: repairRefusalState(id, "recover", refusal) } }));
      }
    },

    clearRepair: (name) => {
      repairSequences.set(name, repairSequence(name) + 1);
      set((previous) => {
        const repairs = { ...previous.repairs };
        delete repairs[name];
        return { repairs };
      });
    },

    clearRepairRefusal: (name) => {
      // Fence-only clear: a live retry/recover keeps its sequence, so its arm
      // still publishes when it lands. Only a settled refusal is dropped.
      set((previous) => {
        const current = previous.repairs[name];
        if (current === undefined || current.phase !== "refused") return previous;
        const repairs = { ...previous.repairs };
        delete repairs[name];
        return { repairs };
      });
    },
  };
}
