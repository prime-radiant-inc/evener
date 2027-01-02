import {
  type HostDiagnostic,
  type HostPlan,
  type HostPlanStaleFacts,
  type HostProvisionPlanResponse,
  type HostRow,
  type HostTeardownAttestation,
  lifecycleStateIsTerminal,
  type NormalizedHostDiagnostic,
  normalizeHostDiagnostic,
  type OperationProgressEntry,
  type OperationResult,
  operationShownInIncarnation,
  type ProvisionReport,
  type ProvisionSelection,
} from "@evener/appwire-client";
import type { HostOpRecovery, HostOpRefusal } from "./hostOpsRefusal";
import type { HostMutationPair } from "./hosts";

// --- the remnant repair state (S16) ------------------------------------------

/** TEARDOWN_RECOVER_STATEMENT is the only `statement` value
 * `evener/host/teardown-recover` accepts (registry spec 08 §11: the audited
 * operator recovery's attestation). */
export const TEARDOWN_RECOVER_STATEMENT = "teardown-verified-absent";

/** HostTeardownRetryView projects one `teardown-retry` result arm onto what
 * the surfaces render: the arm's own outcome discriminator, the remnant, and
 * the row shape it paired with (`hostKind: "live"` with HostRow, "removed"
 * with the tombstone RemovedRow). Never an aggregate success: `seam` stays
 * present exactly on the failure arm, which leaves the remnant open. */
export interface HostTeardownRetryView {
  outcome: string;
  remnantId: string;
  hostKind: string;
  hostName: string;
  hostRemoved: boolean;
  escalationAgeSec?: number;
  seam?: string;
}

/** HostTeardownClearView is the `teardown-recover` response's single
 * `recovered-cleared` arm: clearedName/clearedAt/hostKind, no live row. */
export interface HostTeardownClearView {
  remnantId: string;
  clearedName: string;
  clearedAt: string;
  hostKind: string;
}

/** HostRemnantRepair is the per-name repair state every remnant surface
 * renders: the in-flight submission, the concrete refusal, or the arm the hub
 * answered. */
export type HostRemnantRepair =
  | { phase: "retrying"; remnantId: string }
  | { phase: "recovering"; remnantId: string }
  | { phase: "refused"; remnantId: string; action: "retry" | "recover"; refusal: HostOpRefusal }
  | { phase: "retried"; remnantId: string; result: HostTeardownRetryView }
  | { phase: "cleared"; remnantId: string; result: HostTeardownClearView };

/** retryOutcomeLine renders one retry arm's own outcome: the resolved arms say
 * what resolved, the failure arm names the seam and the still-open remnant,
 * and an unrecognized arm shows its raw outcome rather than claiming
 * success. */
export function retryOutcomeLine(result: HostTeardownRetryView): string {
  switch (result.outcome) {
    case "teardown-complete":
      return `Teardown completed; remnant ${result.remnantId} is resolved.`;
    case "already-cleared":
      return `Remnant ${result.remnantId} was already cleared.`;
    case "committed-with-teardown-failure":
      return `Teardown failed again at ${result.seam ?? "the teardown"}; remnant ${result.remnantId} is still open.`;
    default:
      return `The hub answered ${result.outcome} for remnant ${result.remnantId}.`;
  }
}

/** clearedOutcomeLine renders the recover's `recovered-cleared` arm. */
export function clearedOutcomeLine(result: HostTeardownClearView): string {
  return `Recovered: cleared remnant ${result.remnantId} for ${result.clearedName} at ${result.clearedAt}.`;
}

/** retryArmResolved reports whether a retry arm resolved the remnant (the two
 * success outcomes), so a surface may offer the next step (re-plan); the
 * failure arm leaves it open. */
export function retryArmResolved(result: HostTeardownRetryView): boolean {
  return result.outcome === "teardown-complete" || result.outcome === "already-cleared";
}

// --- per-host state ----------------------------------------------------------

export type HostPlanPhase =
  | { phase: "planning" }
  | {
      phase: "planned";
      plan: HostPlan;
      /** The single-use confirmation token this confirmation submits. */
      token: string;
      /** The client operation ID this confirmation submits; a lost-response
       * retry of the same confirmation reuses it (08b §6). */
      operationId: string;
      /** Set when a deploy refusal re-planned the confirmation, so the
       * operator knows why the displayed plan changed. */
      notice: string | null;
      refusal: HostOpRefusal | null;
    }
  | {
      phase: "no-token";
      staleFacts: HostPlanStaleFacts;
      terminal: boolean;
      remnantId: string | null;
      diagnostic: HostDiagnostic | null;
    }
  | {
      phase: "error";
      refusal: HostOpRefusal;
      recovery: HostOpRecovery;
      /** Set when this refusal came from connectAndPlan: the host row's
       * attach diagnostic before Connect started, so DeployDialog resolves the
       * refreshed row's structured diagnostic with the same click-time baseline
       * rule direct Connect uses. */
      connectBaseline?: HostDiagnostic | null;
    }
  | { phase: "started" };

/** HostProvisionPlanState is the Provision dialog's per-host state. */
export type HostProvisionPlanState =
  | { phase: "connecting" }
  | { phase: "planning" }
  | {
      phase: "planned";
      plan: HostProvisionPlanResponse;
      submitting: boolean;
      pendingOperationId?: string;
      selections?: ProvisionSelection[];
      runRefusal: HostOpRefusal | null;
    }
  | { phase: "error"; refusal: HostOpRefusal };

export interface HostRestartAttempt {
  phase: "confirm" | "failed" | "started";
  /** The intended (generation, incarnation id) pair: the row the operator saw.
   * A lost-response retry repeats it and replays (08b §10). */
  pair: HostMutationPair;
  operationId: string;
  refusal: HostOpRefusal | null;
}

/** HostOperationRef is one started operation as the UI tracks it: the
 * deploy/restart response's seed ({id, clientOperationId, state}, 08b §10)
 * plus whatever the `operations` poll has read from the record. */
export interface HostOperationRef {
  /** The controller-assigned record id: the `id` detail filter the poll reads
   * by, and the key a replay re-answers under (08b §8, §10). */
  id: string;
  /** The client operation ID this operation was submitted under. A retry after
   * a lost response re-submits exactly this ID, and the hub's dedup answers the
   * existing record — never a fresh operation (08b §6, §10; registry spec 08
   * §13). */
  clientOperationId: string;
  /** The record's kind ("deploy"/"restart"): seeded by the call that started
   * the operation, refreshed from the record. */
  kind: string;
  state: string;
  /** The record's host and pinned (generation, incarnation id) pair: the seed
   * carries what the starting call knew (the plan's generation, the restart's
   * pair), and the first read replaces them with the record's own. They are
   * what lets a row refuse to display another incarnation's operation after a
   * same-name remove/re-add. */
  host?: string;
  generation?: number;
  incarnationId?: string;
  /** The record's progress entries, newest last (08b §10). Empty until the
   * first read answers. */
  progress: OperationProgressEntry[];
  /** The record's terminal result; absent until a read answers one. Its
   * `message` stays verbatim for the record, and its `diagnostic` is the
   * structured classification the surfaces render. */
  result?: OperationResult;
  provision?: ProvisionReport;
  /** S6's tombstone-replay marker. The generated base types do not name it yet
   * (app_host_ops.go's operationRecordWire leaves `compacted` absent until S6
   * registers it), so the poll reads it structurally: a replayed record renders
   * as that operation's past terminal outcome, never a fresh operation. */
  compacted?: true;
  /** True once a read answered this record's full body; the deploy/restart
   * response is only the seed. */
  fetched?: true;
  /** The newest read's refusal, when it rejected: progress updates stopped and
   * the last-known state/progress stay rendered underneath. Cleared by a good
   * read. */
  readRefusal?: HostOpRefusal;
  /** True when a read answered no record for this id (past the tombstone
   * retention horizon): the outcome cannot be shown, so the loop stops. */
  gone?: true;
}

/** The host-operation lifecycle owns terminality. An unverified orphan can
 * still transition, so polling continues until its outcome is known. */
export function operationStateSettled(state: string): boolean {
  return lifecycleStateIsTerminal("hostOperation", state);
}

/** operationNeedsRead reports whether this ref still owes a `operations` read:
 * a seed that has never been read (a replayed terminal seed still owes one read
 * for its retained outcome), or a non-settled state. A gone record owes
 * nothing — no read can bring its outcome back. */
export function operationNeedsRead(ref: HostOperationRef): boolean {
  if (ref.gone === true) return false;
  if (ref.fetched !== true) return true;
  return !operationStateSettled(ref.state);
}

/** operationShownOnHost reports whether a tracked operation still belongs to
 * the host incarnation the row displays. Generations are strictly monotonic
 * (registry spec 08 §1), so the comparison is directional:
 *
 * - A ref pinned to an OLDER generation than the row's belongs to a previous
 *   incarnation (a same-name remove/re-add) and is suppressed — the previous
 *   incarnation's record is not this host's work. Equal generations compare
 *   further: a differing incarnation id suppresses too.
 * - A ref pinned to a NEWER generation than the row's is current and the ROW is
 *   merely stale (the pane's list poll converges it): the operation stays.
 * - A ref that carries no pair was seeded by the call that just ran on this
 *   row, so it renders.
 *
 * Suppression is render-only: the poll still drives a suppressed ref to its
 * terminal state (pollOperation never consults this), so no ref stays
 * non-terminal forever and the store can still retain the record's outcome. */
export function operationShownOnHost(
  operation: HostOperationRef,
  row: { generation: number; incarnationId: string },
): boolean {
  return operationShownInIncarnation(operation, row);
}

/** HostOperationView is one operation ref as a host row renders it. */
export interface HostOperationView {
  tone: "neutral" | "attention" | "alive" | "danger";
  /** "Deploying…", "Restart complete", "Deploy failed", ... */
  label: string;
  /** The record's own prose in one line: the newest progress entry while the
   * operation runs, or the terminal result's message — verbatim, never
   * rewritten into a generic failure (§13). */
  line: string | null;
  /** The terminal result's normalized diagnostic: the clean summary every
   * surface leads with and the raw detail folded behind Technical details.
   * Null while the operation is in flight or has no result. */
  diagnostic: NormalizedHostDiagnostic | null;
  /** The compacted-tombstone note, separate from `line` so the retained result
   * stays verbatim. */
  replay: string | null;
  /** Why progress updates stopped (a failed or answerless read), or null. */
  unavailable: string | null;
}

function operationKindLabel(kind: string): string {
  switch (kind) {
    case "deploy":
      return "Deploy";
    case "restart":
      return "Restart";
    case "provision":
      return "Provision";
    default:
      return kind === "" ? "Operation" : kind;
  }
}

function operationInFlightLabel(kind: string): string {
  switch (kind) {
    case "deploy":
      return "Deploying…";
    case "restart":
      return "Restarting…";
    case "provision":
      return "Provisioning…";
    default:
      return `${operationKindLabel(kind)} in progress`;
  }
}

/** hostOperationView renders one operation ref for its host row: the state
 * chip, the record's own one-line prose (a failure's 04b message verbatim), the
 * compacted-replay note, and the visible stopped-progress reason. */
export function hostOperationView(ref: HostOperationRef): HostOperationView {
  const kind = operationKindLabel(ref.kind);
  if (ref.gone === true) {
    // The hub answers no record for this operation any more: its state is all
    // this store still knows, and its retained outcome is no longer the host's
    // current fact, so only the absence is stated.
    return {
      tone: "neutral",
      label: kind,
      line: null,
      diagnostic: null,
      replay: null,
      unavailable: "The hub no longer retains this operation's record, so its outcome cannot be shown.",
    };
  }
  const lastEntry = ref.progress[ref.progress.length - 1];
  // A blank progress message is no line, exactly like an empty result message:
  // never an empty detail span.
  const latest = lastEntry === undefined || lastEntry.message.trim() === "" ? null : lastEntry.message;
  // A record with no result (or an empty message) renders the state chip alone
  // rather than an invented sentence.
  const outcome = ref.result === undefined || ref.result.message === "" ? null : ref.result.message;
  const diagnostic =
    ref.result === undefined ? null : normalizeHostDiagnostic(ref.result.message, ref.result.diagnostic);
  let tone: HostOperationView["tone"] = "neutral";
  let label = `${kind} ${ref.state}`;
  // A state outside the wire's closed set still shows the record's own prose:
  // the newest progress entry, falling back to the result message.
  let line: string | null = latest ?? outcome;
  switch (ref.state) {
    case "pending":
    case "running":
      tone = "attention";
      label = operationInFlightLabel(ref.kind);
      line = latest;
      break;
    case "complete":
      tone = "alive";
      label = `${kind} complete`;
      line = outcome;
      break;
    case "failed":
      tone = "danger";
      label = `${kind} failed`;
      line = outcome;
      break;
    case "interrupted":
      tone = "danger";
      label = `${kind} interrupted`;
      line = outcome;
      break;
    case "orphan-unverified":
      tone = "attention";
      label = `${kind} orphan-unverified`;
      line = outcome;
      break;
  }
  return {
    tone,
    label,
    line,
    diagnostic,
    replay:
      ref.compacted === true
        ? "This record was replayed from a compacted operation; the result shown is its retained terminal outcome."
        : null,
    unavailable: ref.readRefusal !== undefined ? `Progress updates stopped: ${ref.readRefusal.message}` : null,
  };
}

export interface HostOpsStoreState {
  plans: Record<string, HostPlanPhase>;
  restarts: Record<string, HostRestartAttempt>;
  operations: Record<string, HostOperationRef>;
  /** The remnant repair state per host name (S16): the teardown-retry or
   * teardown-recover submission and the arm/refusal it answered. */
  repairs: Record<string, HostRemnantRepair>;
  provisionPlans: Record<string, HostProvisionPlanState>;
  pendingProvisionHost: string | null;
  /** Opens the confirmation: calls `evener/host/plan` and publishes the arm it
   * answers (§13). A `notice` is only ever set by an automatic re-plan;
   */
  plan: (name: string, opts?: { notice?: string }) => Promise<void>;
  /** Submits exactly the displayed plan's token plus the client operation ID.
   * Resolves with the state advanced (started, re-planned, or refused). */
  deploy: (name: string) => Promise<void>;
  /** The `unattached`/`host-detached` recovery: Connect, then re-plan. */
  connectAndPlan: (name: string) => Promise<void>;
  discardPlan: (name: string) => void;
  beginRestart: (name: string, pair: HostMutationPair) => void;
  restart: (name: string) => Promise<void>;
  /** The `host-detached` restart recovery: Connect, then re-seed the
   * confirmation against the registry's current pair, never the refused
   * attempt's pair. */
  connectAndRestart: (name: string) => Promise<void>;
  /** The resolved-remnant continuation: re-reads the registry and re-seeds the
   * restart confirmation against the pair it answers, under a fresh operation
   * ID — the refused attempt's pair is never resubmitted. */
  reSeedRestart: (name: string) => Promise<void>;
  discardRestart: (name: string) => void;
  planProvision: (name: string) => Promise<void>;
  connectAndPlanProvision: (name: string) => Promise<void>;
  runProvision: (name: string, selections: ProvisionSelection[]) => Promise<void>;
  discardProvisionPlan: (name: string) => void;
  requestProvisionHost: (name: string) => void;
  consumeProvisionHost: () => string | null;
  /** Reads the tracked operation's record once (08b §10's detail read) and
   * publishes what it answers: progress, the terminal outcome, or the visible
   * refusal. The caller owns the cadence; the section's mounted interval drives
   * this and stops when its target is settled. */
  pollOperation: (name: string) => Promise<void>;
  /** Reads the host's newest persisted operation when the workspace does not
   * already track a current-incarnation record (e.g., opening a host sheet on a
   * fresh reload or iPhone web session). Never overwrites a locally started or
   * tracked operation for the same incarnation. False means the read could
   * not establish the current state, not that the host is idle. */
  loadLatestOperation: (row: Pick<HostRow, "name" | "generation" | "incarnationId">) => Promise<boolean>;
  /** Submits `evener/host/teardown-retry` for exactly this remnant (registry
   * spec 08 §6/§11) and publishes the arm it answers. */
  teardownRetry: (name: string, remnantId: string) => Promise<void>;
  /** Submits `evener/host/teardown-recover` with the audited operator
   * attestation (08 §6/§11) and publishes the `recovered-cleared` result. */
  teardownRecover: (name: string, remnantId: string, attestation: HostTeardownAttestation) => Promise<void>;
  /** Drops the name's repair state (a dialog close): a later response for it
   * publishes nothing. */
  clearRepair: (name: string) => void;
  /** Drops a REFUSED repair entry, leaving any in-flight submission
   * untouched: the fence re-check never cancels the arm a live request is
   * about to publish. */
  clearRepairRefusal: (name: string) => void;
  /** Makes any in-flight read for this name publish nothing (the caller owns
   * the interval; the section calls this on unmount). It also releases the
   * name's pending-read entries, so a remount's first tick is not skipped. */
  stopOperationPoll: (name: string) => void;
  resetForTests: () => void;
}

// OperationSet/OperationGet are the slices of the store's accessors the
// operation publish helpers take; the store passes its own set/get in.
export type OperationSet = (updater: (previous: HostOpsStoreState) => Partial<HostOpsStoreState>) => void;
export type OperationGet = () => HostOpsStoreState;
