import type { AppwireClientLike, ProvisionSelection } from "@evener/appwire-client";
import { connectionStore } from "./connection";
import { nextOperationRequestSeq, operationRef, publishStartedOperation } from "./hostOpsOperations";
import { type HostOpRefusal, type HostOpRequestContext, hostOpRefusal } from "./hostOpsRefusal";
import type { HostOpsStoreState, HostProvisionPlanState, OperationGet, OperationSet } from "./hostOpsTypes";
import { HOST_GATE_TIMEOUT_MS, hostsStore } from "./hosts";
import { createSecureUUID } from "./secureUUID";

const provisionPlanSequences = new Map<string, number>();

function provisionPlanSequence(name: string): number {
  return provisionPlanSequences.get(name) ?? 0;
}

const PROVISION_CONNECTION_CHANGED: HostOpRefusal = {
  kind: "unknown",
  message: "The hub connection changed while the provision request was in flight; re-plan and retry.",
};

const PROVISION_NOT_ATTACHED = "The host is not attached; connect it and re-plan before provisioning.";

function sameSelections(left: ProvisionSelection[] | undefined, right: ProvisionSelection[]): boolean {
  if (left === undefined || left.length !== right.length) return false;
  const key = (selection: ProvisionSelection) => `${selection.id}\u0000${selection.overwrite === true}`;
  return left.map(key).sort().join() === right.map(key).sort().join();
}

function publishProvision(set: OperationSet, name: string, plan: HostProvisionPlanState): void {
  set((previous) => ({ provisionPlans: { ...previous.provisionPlans, [name]: plan } }));
}

function provisionFailure(client: AppwireClientLike | null, error: unknown, context: HostOpRequestContext) {
  return connectionStore.getState().client === client ? hostOpRefusal(error, context) : PROVISION_CONNECTION_CHANGED;
}

export function resetProvisionSequences(): void {
  provisionPlanSequences.clear();
}

export function createHostProvisionActions(
  set: OperationSet,
  get: OperationGet,
  requireClient: () => AppwireClientLike,
): Pick<
  HostOpsStoreState,
  | "planProvision"
  | "connectAndPlanProvision"
  | "runProvision"
  | "discardProvisionPlan"
  | "requestProvisionHost"
  | "consumeProvisionHost"
> {
  return {
    planProvision: async (name) => {
      let client: AppwireClientLike;
      try {
        client = requireClient();
      } catch (error) {
        publishProvision(set, name, { phase: "error", refusal: hostOpRefusal(error, "plan") });
        return;
      }
      const sequence = provisionPlanSequence(name) + 1;
      provisionPlanSequences.set(name, sequence);
      publishProvision(set, name, { phase: "planning" });
      try {
        const plan = await client.request("evener/host/provision/plan", { name }, { timeoutMs: HOST_GATE_TIMEOUT_MS });
        if (provisionPlanSequence(name) !== sequence) return;
        const state: HostProvisionPlanState =
          connectionStore.getState().client === client
            ? { phase: "planned", plan, submitting: false, runRefusal: null }
            : { phase: "error", refusal: PROVISION_CONNECTION_CHANGED };
        publishProvision(set, name, state);
      } catch (error) {
        if (provisionPlanSequence(name) !== sequence) return;
        const refusal = provisionFailure(client, error, "plan");
        publishProvision(set, name, { phase: "error", refusal });
      }
    },

    connectAndPlanProvision: async (name) => {
      const sequence = provisionPlanSequence(name);
      const client = connectionStore.getState().client;
      publishProvision(set, name, { phase: "connecting" });
      try {
        await hostsStore.getState().connect(name);
      } catch (error) {
        if (provisionPlanSequence(name) !== sequence) return;
        const refusal = provisionFailure(client, error, "connect");
        publishProvision(set, name, { phase: "error", refusal });
        return;
      }
      if (provisionPlanSequence(name) !== sequence) return;
      if (connectionStore.getState().client !== client) {
        publishProvision(set, name, { phase: "error", refusal: PROVISION_CONNECTION_CHANGED });
        return;
      }
      await get().planProvision(name);
    },

    runProvision: async (name, selections) => {
      const state = get().provisionPlans[name];
      if (state?.phase !== "planned" || state.submitting) return;
      if (!state.plan.attached) {
        publishProvision(set, name, {
          ...state,
          runRefusal: { kind: "host-detached", message: PROVISION_NOT_ATTACHED },
        });
        return;
      }
      let client: AppwireClientLike;
      try {
        client = requireClient();
      } catch (error) {
        publishProvision(set, name, { ...state, runRefusal: hostOpRefusal(error) });
        return;
      }
      const sequence = provisionPlanSequence(name);
      // The same selection list's lost-response retry reuses this ID; a new one rotates it.
      const operationId =
        sameSelections(state.selections, selections) && state.runRefusal?.kind !== "conflicting-operation-id"
          ? (state.pendingOperationId ?? createSecureUUID())
          : createSecureUUID();
      const pending: HostProvisionPlanState = {
        ...state,
        submitting: true,
        pendingOperationId: operationId,
        selections,
        runRefusal: null,
      };
      publishProvision(set, name, pending);
      const failed = (refusal: HostOpRefusal) => ({ ...pending, submitting: false, runRefusal: refusal });
      const { generation, incarnationId } = state.plan;
      const requestSeq = nextOperationRequestSeq(name);
      try {
        const result = await client.request(
          "evener/host/provision/run",
          { name, operationId, generation, incarnationId, selections },
          { timeoutMs: HOST_GATE_TIMEOUT_MS },
        );
        if (connectionStore.getState().client === client) {
          const seed = operationRef(result, "provision", { host: name, generation, incarnationId });
          publishStartedOperation(set, name, seed, requestSeq);
        }
        if (provisionPlanSequence(name) !== sequence) return;
        publishProvision(
          set,
          name,
          connectionStore.getState().client === client
            ? { ...pending, submitting: false }
            : failed(PROVISION_CONNECTION_CHANGED),
        );
      } catch (error) {
        if (provisionPlanSequence(name) !== sequence) return;
        publishProvision(set, name, failed(provisionFailure(client, error, "operation")));
      }
    },

    discardProvisionPlan: (name) => {
      provisionPlanSequences.set(name, provisionPlanSequence(name) + 1);
      set((previous) => ({
        provisionPlans: Object.fromEntries(Object.entries(previous.provisionPlans).filter(([key]) => key !== name)),
      }));
    },

    requestProvisionHost: (name) => set(() => ({ pendingProvisionHost: name })),

    consumeProvisionHost: () => {
      const host = get().pendingProvisionHost;
      if (host !== null) set(() => ({ pendingProvisionHost: null }));
      return host;
    },
  };
}
