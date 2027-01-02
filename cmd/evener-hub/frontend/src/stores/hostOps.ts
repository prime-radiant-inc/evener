// hostOps.ts is the Hosts settings section's deploy-pipeline store (component
// 08 slice S14): the per-host plan/deploy state behind the section's Deploy
// action and its plan confirmation dialog, plus the Restart attempt state.
// Plan/deploy/restart are the deploy-pipeline spec's methods (08b §6, §10):
// `plan` mints the single-use confirmation token from fresh facts, `deploy`
// consumes exactly that displayed token with a client operation ID, and
// `restart` opens a durable operation for the intended (generation,
// incarnation id) pair.
//
// The registry contract this renders lives in registry spec 08 §13: opening the
// Deploy dialog calls `evener/host/plan` and renders the controller-minted plan;
// the confirmation submits exactly the displayed plan; a token refusal (expired,
// superseded, or binding-mismatched) re-plans and re-renders before any retry;
// and the no-token arm branches on `reason` with a per-reason affordance.
//
// A started operation's record is retained under `operations`; S15's polling
// reads it by (name, controller-assigned id) and the row renders progress
// through its terminal state (registry spec 08 §13, deploy-pipeline spec 08b
// §6/§8/§10). S16 adds the remnant repair affordances on top: `teardownRetry`
// resumes one named remnant through `evener/host/teardown-retry`, and the
// escalated `teardownRecover` clears an unresolvable one through
// `evener/host/teardown-recover` with the audited operator attestation
// (registry spec 08 §6/§11).

import { create, useStore } from "zustand";
import { connectedClientPort } from "./connection";
import { createHostDeployRestartActions, resetDeployRestartSequences } from "./hostOpsDeployRestart";
import {
  createHostOperationActions,
  OPERATION_POLL_MS,
  OPERATION_READ_TIMEOUT_MS,
  operationReadPending,
  resetOperationTracking,
} from "./hostOpsOperations";
import { createHostProvisionActions, resetProvisionSequences } from "./hostOpsProvision";
import {
  deployRefusalAction,
  type HostOpRecovery,
  type HostOpRefusal,
  type HostOpRefusalKind,
  type HostOpRequestContext,
  hostOpRefusal,
  hostOpRefusalBlocksRetry,
  planNoTokenAction,
  planRefusalAction,
  restartRefusalAction,
  teardownRecoverRefusalAction,
  teardownRetryRefusalAction,
} from "./hostOpsRefusal";
import { createHostRepairActions, resetRepairSequences } from "./hostOpsRepairs";
import {
  clearedOutcomeLine,
  type HostOperationRef,
  type HostOperationView,
  type HostOpsStoreState,
  type HostPlanPhase,
  type HostProvisionPlanState,
  type HostRemnantRepair,
  type HostRestartAttempt,
  type HostTeardownClearView,
  type HostTeardownRetryView,
  hostOperationView,
  operationNeedsRead,
  operationShownOnHost,
  operationStateSettled,
  retryArmResolved,
  retryOutcomeLine,
  TEARDOWN_RECOVER_STATEMENT,
} from "./hostOpsTypes";

export {
  clearedOutcomeLine,
  deployRefusalAction,
  type HostOperationRef,
  type HostOperationView,
  type HostOpRecovery,
  type HostOpRefusal,
  type HostOpRefusalKind,
  type HostOpRequestContext,
  type HostPlanPhase,
  type HostProvisionPlanState,
  type HostRemnantRepair,
  type HostRestartAttempt,
  type HostTeardownClearView,
  type HostTeardownRetryView,
  hostOperationView,
  hostOpRefusal,
  hostOpRefusalBlocksRetry,
  OPERATION_POLL_MS,
  OPERATION_READ_TIMEOUT_MS,
  operationNeedsRead,
  operationReadPending,
  operationShownOnHost,
  operationStateSettled,
  planNoTokenAction,
  planRefusalAction,
  restartRefusalAction,
  retryArmResolved,
  retryOutcomeLine,
  TEARDOWN_RECOVER_STATEMENT,
  teardownRecoverRefusalAction,
  teardownRetryRefusalAction,
};

// requireClient resolves connectionStore's CURRENT client, labelled by this
// store - the shared port (stores/connection.ts), not a hand-rolled twin.
const { requireClient } = connectedClientPort("hostOps");

export const hostOpsStore = create<HostOpsStoreState>((set, get) => ({
  plans: {},
  restarts: {},
  operations: {},
  repairs: {},
  provisionPlans: {},
  pendingProvisionHost: null,

  ...createHostDeployRestartActions(set, get, requireClient),
  ...createHostProvisionActions(set, get, requireClient),
  ...createHostOperationActions(set, get, requireClient),
  ...createHostRepairActions(set, requireClient),

  resetForTests: () => {
    resetDeployRestartSequences();
    resetOperationTracking();
    resetRepairSequences();
    resetProvisionSequences();
    set({ plans: {}, restarts: {}, operations: {}, repairs: {}, provisionPlans: {}, pendingProvisionHost: null });
  },
}));

export function useHostOpsStore<T>(selector: (state: HostOpsStoreState) => T): T {
  return useStore(hostOpsStore, selector);
}
