import type { AppwireClientLike } from "@evener/appwire-client";
import { connectionStore } from "./connection";
import { nextOperationRequestSeq, operationRef, publishStartedOperation } from "./hostOpsOperations";
import { deployRefusalAction, type HostOpRefusal, hostOpRefusal, planRefusalAction } from "./hostOpsRefusal";
import type { HostOpsStoreState, HostPlanPhase, OperationGet, OperationSet } from "./hostOpsTypes";
import { HOST_GATE_TIMEOUT_MS, type HostMutationPair, hostsStore } from "./hosts";
import { createSecureUUID } from "./secureUUID";

// Per-host request sequences: a response may only publish while it is still
// the newest request issued for that host, and a discarded dialog's response
// publishes nowhere (the guard stores/hosts.ts uses for its list reads).
const planSequences = new Map<string, number>();
const restartSequences = new Map<string, number>();

function planSequence(name: string): number {
  return planSequences.get(name) ?? 0;
}
function restartSequence(name: string): number {
  return restartSequences.get(name) ?? 0;
}

function planIsCurrent(name: string, sequence: number, client: AppwireClientLike | null): boolean {
  return planSequence(name) === sequence && connectionStore.getState().client === client;
}

/** planSequenceSuperseded answers whether a newer plan call (or a discard)
 * owns name's state, so the older request must publish nothing. */
function planSequenceSuperseded(name: string, sequence: number): boolean {
  return planSequence(name) !== sequence;
}

/** The terminal arm a plan publishes when its connection was replaced while
 * the request was out. The response describes the hub that was and no writer
 * for the old client remains, so leaving the planning state up would spin
 * forever; re-planning against the new connection is the way out. */
const PLAN_CONNECTION_CHANGED_MESSAGE = "The hub connection changed while this plan was being built; plan again.";

function planConnectionChangedArm(): HostPlanPhase {
  return { phase: "error", refusal: { kind: "unknown", message: PLAN_CONNECTION_CHANGED_MESSAGE }, recovery: "replan" };
}

/** The refusal a restart records when the registry answers no current pair for
 * the host - a failed forced read, or a name no longer listed: there is
 * nothing to confirm against until the registry answers. */
const RESTART_PAIR_UNKNOWN_REFUSAL: HostOpRefusal = {
  kind: "unknown",
  message: "The host registry answered no current pair for this host; re-read the host list and retry.",
};

function restartIsCurrent(name: string, sequence: number, client: AppwireClientLike | null): boolean {
  return restartSequence(name) === sequence && connectionStore.getState().client === client;
}

/** currentPairFor reads name's pair from the registry's current ready
 * snapshot, for the restart stale-entry retry - the pair comes from a row the
 * registry answered, never a fabricated one (stores/hosts.ts's rule). */
function currentPairFor(name: string): HostMutationPair | undefined {
  const load = hostsStore.getState().load;
  if (load.phase !== "ready") return undefined;
  const row = load.hosts.find((candidate) => candidate.name === name);
  if (row === undefined) return undefined;
  return { generation: row.generation, incarnationId: row.incarnationId };
}

export function resetDeployRestartSequences(): void {
  planSequences.clear();
  restartSequences.clear();
}

export function createHostDeployRestartActions(
  set: OperationSet,
  get: OperationGet,
  requireClient: () => AppwireClientLike,
): Pick<
  HostOpsStoreState,
  | "plan"
  | "deploy"
  | "connectAndPlan"
  | "discardPlan"
  | "beginRestart"
  | "restart"
  | "connectAndRestart"
  | "reSeedRestart"
  | "discardRestart"
> {
  return {
    plan: async (name, opts) => {
      let client: AppwireClientLike;
      try {
        client = requireClient();
      } catch (error) {
        // Attach the refusal to the CURRENT entry: a plan already in flight owns
        // the planning state and must not be clobbered by this pre-request
        // failure, while any settled state is the honest target.
        set((previous) => {
          const current = previous.plans[name];
          if (current?.phase === "planning") return previous;
          return {
            plans: {
              ...previous.plans,
              [name]: { phase: "error", refusal: hostOpRefusal(error, "plan"), recovery: "replan" },
            },
          };
        });
        return;
      }
      const sequence = planSequence(name) + 1;
      planSequences.set(name, sequence);
      set((previous) => ({ plans: { ...previous.plans, [name]: { phase: "planning" } } }));
      try {
        const result = await client.request("evener/host/plan", { name }, { timeoutMs: HOST_GATE_TIMEOUT_MS });
        if (planSequenceSuperseded(name, sequence)) return;
        if (connectionStore.getState().client !== client) {
          set((previous) => ({ plans: { ...previous.plans, [name]: planConnectionChangedArm() } }));
          return;
        }
        if (result.outcome === "planned") {
          set((previous) => ({
            plans: {
              ...previous.plans,
              [name]: {
                phase: "planned",
                plan: result.plan,
                token: result.token,
                operationId: createSecureUUID(),
                notice: opts?.notice ?? null,
                refusal: null,
              },
            },
          }));
        } else {
          set((previous) => ({
            plans: {
              ...previous.plans,
              [name]: {
                phase: "no-token",
                staleFacts: result.staleFacts,
                terminal: result.terminal,
                remnantId: result.remnantId ?? null,
                diagnostic: result.diagnostic ?? null,
              },
            },
          }));
        }
      } catch (error) {
        if (planSequenceSuperseded(name, sequence)) return;
        if (connectionStore.getState().client !== client) {
          set((previous) => ({ plans: { ...previous.plans, [name]: planConnectionChangedArm() } }));
          return;
        }
        const refusal = hostOpRefusal(error, "plan");
        set((previous) => ({
          plans: { ...previous.plans, [name]: { phase: "error", refusal, recovery: planRefusalAction(refusal.kind) } },
        }));
      }
    },

    deploy: async (name) => {
      const state = get().plans[name];
      if (state === undefined || state.phase !== "planned") return;
      let client: AppwireClientLike;
      try {
        client = requireClient();
      } catch (error) {
        // Read the entry inside the setter and attach the refusal only while the
        // confirmation this call intended is still the one displayed - a newer
        // plan/token/ID minted meanwhile is never overwritten by a stale
        // snapshot.
        set((previous) => {
          const current = previous.plans[name];
          if (current === undefined || current.phase !== "planned") return previous;
          return { plans: { ...previous.plans, [name]: { ...current, refusal: hostOpRefusal(error) } } };
        });
        return;
      }
      const sequence = planSequence(name);
      const token = state.token;
      // A conflicting-operation-id refusal means this client's operation ID is
      // already used up by another operation: the retry starts fresh under a new
      // ID, and that ID is persisted before the request so a following
      // lost-response retry reuses the same one (08b §6 step 1).
      let operationId = state.operationId;
      if (state.refusal?.kind === "conflicting-operation-id") {
        operationId = createSecureUUID();
        set((previous) => ({
          plans: { ...previous.plans, [name]: { ...state, operationId, refusal: null } },
        }));
      }
      // The request-currency token this response must still match at publish
      // time (see publishStartedOperation): captured when the request is issued.
      const requestSeq = nextOperationRequestSeq(name);
      // The identity this operation is submitted against, captured at ISSUE
      // time: a remove/re-add while the request is in flight must not tag the
      // operation with the new incarnation's pair. The row is authoritative for
      // identity; the plan's generation is the fallback when no row is loaded.
      // The first read replaces both with the record's own pair.
      const issuedPair = currentPairFor(name);
      try {
        const result = await client.request(
          "evener/host/deploy",
          { name, token, operationId },
          { timeoutMs: HOST_GATE_TIMEOUT_MS },
        );
        // The record is published even if the confirmation was superseded while
        // the request was out (the operation exists server-side and S15's polling
        // needs its id), but only while the connection that sent it is still
        // current: a record from a replaced connection describes the hub that
        // was and must not seed this name's polling.
        if (connectionStore.getState().client === client) {
          publishStartedOperation(
            set,
            name,
            operationRef(result, "deploy", {
              host: name,
              generation: issuedPair?.generation ?? state.plan.generation,
              ...(issuedPair === undefined ? {} : { incarnationId: issuedPair.incarnationId }),
            }),
            requestSeq,
          );
        }
        if (!planIsCurrent(name, sequence, client)) return;
        set((previous) => {
          const current = previous.plans[name];
          if (current === undefined || current.phase !== "planned" || current.operationId !== operationId)
            return previous;
          return { plans: { ...previous.plans, [name]: { phase: "started" } } };
        });
      } catch (error) {
        if (!planIsCurrent(name, sequence, client)) return;
        const refusal = hostOpRefusal(error);
        if (deployRefusalAction(refusal.kind) === "replan") {
          // §13: deploy rejected the token as stale, so the UI re-plans and
          // re-renders the confirmation from the new response BEFORE any retry.
          await get().plan(name, {
            notice: `${refusal.message} A fresh plan is shown below; review it and deploy again.`,
          });
          return;
        }
        set((previous) => {
          const current = previous.plans[name];
          if (current === undefined || current.phase !== "planned") return previous;
          return { plans: { ...previous.plans, [name]: { ...current, refusal } } };
        });
      }
    },

    connectAndPlan: async (name) => {
      const sequence = planSequence(name);
      const client = connectionStore.getState().client;
      const beforeLoad = hostsStore.getState().load;
      const beforeRow =
        beforeLoad.phase === "ready" ? beforeLoad.hosts.find((candidate) => candidate.name === name) : undefined;
      const connectBaseline = beforeRow?.lastAttachDiagnostic ?? null;
      try {
        await hostsStore.getState().connect(name);
      } catch (error) {
        // A close-and-reopen (a newer plan) or a replaced connection owns the
        // state now; a stale recovery never overwrites it.
        if (!planIsCurrent(name, sequence, client)) return;
        set((previous) => ({
          plans: {
            ...previous.plans,
            [name]: { phase: "error", refusal: hostOpRefusal(error, "connect"), recovery: "connect", connectBaseline },
          },
        }));
        return;
      } finally {
        // Connect can provision the host and record a newer operation without
        // changing the row's registration pair; refresh the latest operation so
        // an open HostSheet clears any superseded failure (loadLatestOperation
        // still preserves locally tracked in-flight operations).
        const load = hostsStore.getState().load;
        const latestRow = load.phase === "ready" ? load.hosts.find((candidate) => candidate.name === name) : undefined;
        if (latestRow !== undefined) {
          void get().loadLatestOperation({
            name: latestRow.name,
            generation: latestRow.generation,
            incarnationId: latestRow.incarnationId,
          });
        }
      }
      // Connect resolved, but a close-and-reopen may have superseded this
      // recovery while it was in flight: the newer state owns the sequence, and
      // the stale recovery must not mint a plan over it.
      if (!planIsCurrent(name, sequence, client)) return;
      await get().plan(name);
    },

    discardPlan: (name) => {
      planSequences.set(name, planSequence(name) + 1);
      set((previous) => {
        const plans = { ...previous.plans };
        delete plans[name];
        return { plans };
      });
    },

    beginRestart: (name, pair) => {
      restartSequences.set(name, restartSequence(name) + 1);
      set((previous) => ({
        restarts: {
          ...previous.restarts,
          [name]: { phase: "confirm", pair, operationId: createSecureUUID(), refusal: null },
        },
      }));
    },

    restart: async (name) => {
      const attempt = get().restarts[name];
      if (attempt === undefined || attempt.phase === "started") return;
      let client: AppwireClientLike;
      try {
        client = requireClient();
      } catch (error) {
        // Read the entry inside the setter: only the attempt still displayed is
        // failed, never a newer pair/ID a concurrent action minted.
        set((previous) => {
          const current = previous.restarts[name];
          if (current === undefined || current.phase === "started") return previous;
          return {
            restarts: { ...previous.restarts, [name]: { ...current, phase: "failed", refusal: hostOpRefusal(error) } },
          };
        });
        return;
      }
      const sequence = restartSequence(name);
      // A conflicting-operation-id retry starts under a fresh ID, persisted
      // before the retry so a following lost-response retry reuses it.
      let operationId = attempt.operationId;
      if (attempt.refusal?.kind === "conflicting-operation-id") {
        operationId = createSecureUUID();
        set((previous) => ({
          restarts: { ...previous.restarts, [name]: { ...attempt, operationId, refusal: null } },
        }));
      }
      const send = (pair: HostMutationPair, id: string) =>
        client.request(
          "evener/host/restart",
          { name, operationId: id, generation: pair.generation, incarnationId: pair.incarnationId },
          { timeoutMs: HOST_GATE_TIMEOUT_MS },
        );
      try {
        const requestSeq = nextOperationRequestSeq(name);
        const result = await send(attempt.pair, operationId);
        if (connectionStore.getState().client === client) {
          publishStartedOperation(
            set,
            name,
            operationRef(result, "restart", {
              host: name,
              generation: attempt.pair.generation,
              incarnationId: attempt.pair.incarnationId,
            }),
            requestSeq,
          );
        }
        if (!restartIsCurrent(name, sequence, client)) return;
        set((previous) => {
          const current = previous.restarts[name];
          if (current === undefined || current.phase === "started") return previous;
          return {
            restarts: {
              ...previous.restarts,
              [name]: { phase: "started", pair: attempt.pair, operationId, refusal: null },
            },
          };
        });
        return;
      } catch (error) {
        if (!restartIsCurrent(name, sequence, client)) return;
        const refusal = hostOpRefusal(error);
        if (refusal.kind !== "stale-entry") {
          set((previous) => {
            const current = previous.restarts[name];
            if (current === undefined || current.phase === "started") return previous;
            return { restarts: { ...previous.restarts, [name]: { ...current, phase: "failed", refusal } } };
          });
          return;
        }
        // The pair the operator saw moved: take a FORCED registry read and retry
        // ONCE with the pair it now answers, under a fresh operation ID - the
        // retry shape stores/hosts.ts's guardedMutation uses (its own quietReRead
        // reads past the coalescing refresh the same way; a poll already in
        // flight carries the pre-move snapshot and would consume the one retry
        // without moving). A second stale-entry surfaces instead of looping
        // (only a person can decide what is next).
        const published = await hostsStore.getState().reReadForced();
        if (!restartIsCurrent(name, sequence, client)) return;
        if (!published) {
          // The forced read failed (or a newer response owned the publish): the
          // snapshot on hand is the one this refusal proved stale, so there is
          // no pair to retry against - fail rather than replay the stale pair.
          set((previous) => {
            const held = previous.restarts[name];
            if (held === undefined || held.phase === "started") return previous;
            return {
              restarts: {
                ...previous.restarts,
                [name]: { ...held, phase: "failed", refusal: RESTART_PAIR_UNKNOWN_REFUSAL },
              },
            };
          });
          return;
        }
        const current = currentPairFor(name);
        if (current === undefined) {
          set((previous) => {
            const held = previous.restarts[name];
            if (held === undefined || held.phase === "started") return previous;
            return {
              restarts: {
                ...previous.restarts,
                [name]: { ...held, phase: "failed", refusal: RESTART_PAIR_UNKNOWN_REFUSAL },
              },
            };
          });
          return;
        }
        const retryId = createSecureUUID();
        // Persist the refreshed coordinates BEFORE the retry: if it fails, the
        // attempt must name the pair and operation ID it actually used, so the
        // operator's next attempt never resubmits the stale pair under the
        // retired key - the same discipline the conflicting-operation-id path
        // uses above.
        set((previous) => {
          const held = previous.restarts[name];
          if (held === undefined || held.phase === "started") return previous;
          return { restarts: { ...previous.restarts, [name]: { ...held, pair: current, operationId: retryId } } };
        });
        try {
          const requestSeq = nextOperationRequestSeq(name);
          const result = await send(current, retryId);
          if (connectionStore.getState().client === client) {
            publishStartedOperation(
              set,
              name,
              operationRef(result, "restart", {
                host: name,
                generation: current.generation,
                incarnationId: current.incarnationId,
              }),
              requestSeq,
            );
          }
          if (!restartIsCurrent(name, sequence, client)) return;
          set((previous) => {
            const held = previous.restarts[name];
            if (held === undefined || held.phase === "started") return previous;
            return {
              restarts: {
                ...previous.restarts,
                [name]: { phase: "started", pair: current, operationId: retryId, refusal: null },
              },
            };
          });
        } catch (retryError) {
          if (!restartIsCurrent(name, sequence, client)) return;
          const retryRefusal = hostOpRefusal(retryError);
          set((previous) => {
            const held = previous.restarts[name];
            if (held === undefined || held.phase === "started") return previous;
            return { restarts: { ...previous.restarts, [name]: { ...held, phase: "failed", refusal: retryRefusal } } };
          });
        }
      }
    },

    connectAndRestart: async (name) => {
      const sequence = restartSequence(name);
      const client = connectionStore.getState().client;
      try {
        await hostsStore.getState().connect(name);
      } catch (error) {
        // A close-and-reopen (or a replaced connection) owns the state now; a
        // stale recovery never overwrites it.
        if (!restartIsCurrent(name, sequence, client)) return;
        const refusal = hostOpRefusal(error, "connect");
        set((previous) => {
          const current = previous.restarts[name];
          if (current === undefined || current.phase === "started") return previous;
          return { restarts: { ...previous.restarts, [name]: { ...current, phase: "failed", refusal } } };
        });
        return;
      }
      // Connect succeeded: re-seed the confirmation against what the registry NOW
      // answers. The refused attempt's pair is exactly what must not be resubmitted
      // blindly, so the operator confirms against the current pair instead.
      const published = await hostsStore.getState().reReadForced();
      if (!restartIsCurrent(name, sequence, client)) return;
      const pair = published ? currentPairFor(name) : undefined;
      set((previous) => {
        const current = previous.restarts[name];
        if (current === undefined || current.phase === "started") return previous;
        if (pair === undefined) {
          return {
            restarts: {
              ...previous.restarts,
              [name]: { ...current, phase: "failed", refusal: RESTART_PAIR_UNKNOWN_REFUSAL },
            },
          };
        }
        return {
          restarts: {
            ...previous.restarts,
            [name]: { phase: "confirm", pair, operationId: createSecureUUID(), refusal: null },
          },
        };
      });
    },

    reSeedRestart: async (name) => {
      // The continuation a resolved remnant earns on the restart surface: the
      // pair the refusal was made against may have moved while the repair ran
      // (and the remnant may have belonged to a remove), so re-read first and
      // never replay the old pair. reReadForced issues a new read rather than
      // joining an in-flight poll that predates the resolution.
      //
      // Identity captured BEFORE the read: a newer attempt (a re-opened dialog)
      // or a replaced connection owns the state if either moved while it was
      // out, and this continuation then publishes nothing.
      const sequence = restartSequence(name);
      const client = connectionStore.getState().client;
      const published = await hostsStore.getState().reReadForced();
      if (!restartIsCurrent(name, sequence, client)) return;
      const pair = published ? currentPairFor(name) : undefined;
      set((previous) => {
        const current = previous.restarts[name];
        if (current === undefined || current.phase === "started") return previous;
        if (pair === undefined) {
          return {
            restarts: {
              ...previous.restarts,
              [name]: { ...current, phase: "failed", refusal: RESTART_PAIR_UNKNOWN_REFUSAL },
            },
          };
        }
        return {
          restarts: {
            ...previous.restarts,
            [name]: { phase: "confirm", pair, operationId: createSecureUUID(), refusal: null },
          },
        };
      });
    },

    discardRestart: (name) => {
      restartSequences.set(name, restartSequence(name) + 1);
      set((previous) => {
        const restarts = { ...previous.restarts };
        delete restarts[name];
        return { restarts };
      });
    },
  };
}
