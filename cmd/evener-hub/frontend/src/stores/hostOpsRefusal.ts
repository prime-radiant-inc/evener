// The deploy-pipeline §11 refusal vocabulary: every refusal rides the AppWire
// error envelope with its stable `evenerErrorInfo` discriminator (08b §11),
// never the shared numeric code.

import { friendlyErrorMessage, RequestTimeoutError, WireError } from "@evener/appwire-client";

export type HostOpRefusalKind =
  | "token-missing"
  | "token-mismatched"
  | "token-superseded"
  | "token-expired"
  | "stale-entry"
  | "conflicting-operation-id"
  | "host-detached"
  | "probe-failed"
  | "remnant-open"
  | "host-busy-operation"
  | "host-busy-transient"
  | "teardown-unknown-key"
  | "invalid-params"
  | "cursor-invalidated"
  | "cursor-too-large"
  | "unknown";

export interface HostOpRefusal {
  kind: HostOpRefusalKind;
  /** Concrete UI copy: the stable headline plus the hub's own prose, so no
   * vocabulary member ever renders as a generic failure. */
  message: string;
  /** Present exactly on `remnant-open` (08b §11: the blocking remnant's id). */
  remnantId?: string;
  /** Present exactly on `host-busy-operation` (08b §11: the running record id). */
  operationId?: string;
}

/** stringData reads one string-valued data field off a wire error, or
 * undefined for any other shape. */
function stringData(error: unknown, key: string): string | undefined {
  if (!(error instanceof WireError) || !error.data || typeof error.data !== "object") return undefined;
  const value = (error.data as Record<string, unknown>)[key];
  return typeof value === "string" && value !== "" ? value : undefined;
}

function withDetail(headline: string, detail: string): string {
  const trimmed = detail.trim();
  return trimmed === "" ? headline : `${headline} ${trimmed}`;
}

/** HostOpRequestContext names the call a refusal came from, for the copy that
 * differs per call: only deploy/restart carry an operation ID, the operations
 * read reports progress rather than starting work, and the teardown calls are
 * the remnant repair. */
export type HostOpRequestContext = "plan" | "operation" | "connect" | "progress" | "teardown";

function timeoutMessage(context: HostOpRequestContext): string {
  switch (context) {
    case "plan":
      return "The hub did not answer before the plan request timed out; retry planning.";
    case "connect":
      return "The hub did not answer before the Connect request timed out; retry.";
    case "operation":
      return "The hub did not answer before the request timed out; retry — a retry repeats the same operation ID.";
    case "progress":
      return "The hub did not answer before the operation-progress read timed out; progress will retry.";
    case "teardown":
      return "The hub did not answer before the teardown request timed out; retry the repair.";
  }
}

/** hostOpRefusal classifies a rejection into the vocabulary the surfaces
 * render. Known discriminators get a stable, concrete headline with the hub's
 * own message appended as the detail; anything else is `unknown` — a hub
 * message when the hub composed one, otherwise the client's own sentence for
 * the unreachable family, and a timeout keeps the one instruction the lost-
 * response contract promises for THAT call (only an operation retry repeats
 * the same operation ID; a plan has nothing to repeat but itself). */
export function hostOpRefusal(error: unknown, context: HostOpRequestContext = "operation"): HostOpRefusal {
  const info = error instanceof WireError ? error.evenerErrorInfo : undefined;
  const detail = friendlyErrorMessage(error);
  switch (info) {
    case "token-missing":
      return { kind: info, message: withDetail("This confirmation's plan token is no longer on the server.", detail) };
    case "token-mismatched":
      return { kind: info, message: withDetail("This confirmation does not match the server's plan token.", detail) };
    case "token-superseded":
      return { kind: info, message: withDetail("A newer plan has superseded this confirmation.", detail) };
    case "token-expired":
      return { kind: info, message: withDetail("This plan expired before the deploy was submitted.", detail) };
    case "stale-entry":
      // Action-agnostic: the same refusal surfaces in the deploy dialog and
      // the restart dialog, and only one of them has a plan.
      return { kind: info, message: withDetail("The host changed since this operation was prepared.", detail) };
    case "conflicting-operation-id":
      return {
        kind: info,
        message: withDetail("This client operation ID is already used by another operation.", detail),
      };
    case "host-detached":
      return { kind: info, message: withDetail("The host has no live attached channel.", detail) };
    case "probe-failed":
      return { kind: info, message: withDetail("Probing the host's running state failed.", detail) };
    case "remnant-open": {
      const remnantId = stringData(error, "remnantId");
      const headline =
        remnantId === undefined
          ? "An open teardown remnant is blocking this host."
          : `An open teardown remnant is blocking this host (${remnantId}).`;
      return { kind: info, message: withDetail(headline, detail), ...(remnantId === undefined ? {} : { remnantId }) };
    }
    case "host-busy-operation": {
      const operationId = stringData(error, "operationId");
      const headline =
        operationId === undefined
          ? "Another operation is running on this host."
          : `Another operation is running on this host (${operationId}).`;
      return {
        kind: info,
        message: withDetail(headline, detail),
        ...(operationId === undefined ? {} : { operationId }),
      };
    }
    case "host-busy-transient":
      return { kind: info, message: withDetail("The host is busy right now.", detail) };
    case "teardown-unknown-key": {
      const remnantId = stringData(error, "remnantId");
      const headline =
        remnantId === undefined
          ? "The hub does not know this teardown remnant."
          : `The hub does not know teardown remnant ${remnantId}.`;
      return { kind: info, message: withDetail(headline, detail), ...(remnantId === undefined ? {} : { remnantId }) };
    }
    case "invalidParams":
      // The recover attestation's validation refusals (shape, operator
      // mismatch) ride this discriminator; the hub's own sentence names the
      // blocking check, so render it concretely instead of generically.
      return { kind: "invalid-params", message: withDetail("The hub refused this request as invalid.", detail) };
    case "cursor-invalidated":
      // 08b §8: a compaction removed rows at or before the position this read
      // resumed from; the client restarts from the first page. The poll never
      // presents a cursor, so this arm is unreachable with its read shape — it
      // exists so any occurrence renders concretely instead of generically.
      return { kind: info, message: withDetail("The operation list was compacted under this read.", detail) };
    case "cursor-too-large":
      // 08b §8: the first page's boundary map would overrun the 8 KiB encoded
      // cap ({capBytes: 8192}), so no cursor was minted.
      return { kind: info, message: withDetail("The host operation list is too large to page through.", detail) };
    default:
      if (error instanceof RequestTimeoutError) {
        return { kind: "unknown", message: timeoutMessage(context) };
      }
      return { kind: "unknown", message: detail };
  }
}

/** HostOpRecovery is the affordance a refusal earns on the surface that
 * rendered it: mint a fresh plan, repeat the failed request, Connect first, or
 * nothing at all (the open/wait and teardown-retry affordances are S15/S16). */
export type HostOpRecovery = "replan" | "retry" | "connect" | "none";

/** deployRefusalAction maps an `evener/host/deploy` refusal onto its recovery
 * (08b §6, §11, registry spec 08 §13): a stale token re-plans; an operation-ID
 * collision, transient busy, or an unclassified/transport failure retries the
 * deploy; a gone channel Connects; and the fenced/busy arms never bare-retry. */
export function deployRefusalAction(kind: HostOpRefusalKind): HostOpRecovery {
  switch (kind) {
    case "token-missing":
    case "token-mismatched":
    case "token-superseded":
    case "token-expired":
    case "stale-entry":
    case "probe-failed":
      return "replan";
    case "conflicting-operation-id":
    case "host-busy-transient":
    case "unknown":
      return "retry";
    // Read-side refusals (the operations poll) the deploy path never emits; a
    // repeat is the safe recovery for the same reason it is for `unknown`.
    case "cursor-invalidated":
    case "cursor-too-large":
      return "retry";
    case "host-detached":
      return "connect";
    case "remnant-open":
    case "host-busy-operation":
      return "none";
    // The S16 repair refusals (and the recover attestation's validation
    // refusal) never arise from deploy; if one ever did, a bare repeat is not
    // obviously safe, so none is the honest answer.
    case "teardown-unknown-key":
    case "invalid-params":
      return "none";
  }
}

/** planRefusalAction maps an `evener/host/plan` envelope refusal onto its
 * recovery: planning again is safe for everything a plan can refuse with,
 * except the fenced/busy arms, which must not be bare-retried (08b §11). */
export function planRefusalAction(kind: HostOpRefusalKind): HostOpRecovery {
  switch (kind) {
    case "host-busy-operation":
    case "remnant-open":
      return "none";
    default:
      return "replan";
  }
}

/** planNoTokenAction maps the no-token arm's `reason` onto its affordance
 * (registry spec 08 §13): `unattached` directs the UI to Connect first;
 * `refresh-failed`, `probe-failed`, and `handler-absent` re-plan (never a
 * Connect loop); `remnant-open` offers nothing this slice — it never re-plans
 * and never Connects, because a re-plan mints nothing while the remnant is
 * open (its teardown-retry affordance is S16); the terminal arms disable the
 * confirmation with no retry. */
export function planNoTokenAction(reason: string, terminal: boolean, attached = true): HostOpRecovery {
  if (terminal) return "none";
  switch (reason) {
    case "unattached":
      return "connect";
    case "endpoint-migration":
      return attached ? "replan" : "connect";
    case "refresh-failed":
    case "probe-failed":
    case "handler-absent":
    case "target-path-mismatch":
    case "controller-restart-required":
      return "replan";
    case "remnant-open":
      // Explicitly affordance-free: it never re-plans and never Connects (a
      // re-plan mints nothing while the remnant is open; its teardown-retry
      // affordance is S16's).
      return "none";
    default:
      // An unrecognized non-terminal reason is never a dead end: re-planning
      // is the safe recovery, matching planRefusalAction's own default.
      return "replan";
  }
}

/** hostOpRefusalBlocksRetry reports whether a refusal's kind forbids a bare
 * retry: a held gate's operation (open/wait is S15's affordance) and an open
 * teardown remnant (teardown-retry is S16's) both refuse a plain repeat. */
export function hostOpRefusalBlocksRetry(kind: HostOpRefusalKind): boolean {
  return kind === "host-busy-operation" || kind === "remnant-open";
}

/** teardownRetryRefusalAction maps a `teardown-retry` refusal onto its recovery
 * (08b §6, registry spec 08 §11). A live attempt holding the gate refuses with
 * the typed transient busy — the gate holder owns the attempt, so the operator
 * retries later, never silently. An operation-held gate, an unknown/purged
 * remnant id, and a validation refusal all refuse a bare repeat: each names its
 * own next step instead (the unknown key names a re-read). */
export function teardownRetryRefusalAction(kind: HostOpRefusalKind): HostOpRecovery {
  switch (kind) {
    case "host-busy-transient":
      return "retry";
    case "host-busy-operation":
    case "teardown-unknown-key":
    case "invalid-params":
      return "none";
    default:
      return "retry";
  }
}

/** teardownRecoverRefusalAction maps a `teardown-recover` refusal onto its
 * recovery with the same arms as the retry's (the recover also try-acquires
 * the gate, so a live attempt is the typed transient busy). */
export function teardownRecoverRefusalAction(kind: HostOpRefusalKind): HostOpRecovery {
  return teardownRetryRefusalAction(kind);
}

/** restartRefusalAction maps an `evener/host/restart` refusal onto its
 * recovery: a gone channel Connects and re-seeds the confirmation against the
 * registry's current pair; the fenced/busy arms never bare-retry; everything
 * else may repeat the request (a stale-entry re-reads and re-peeks first, and
 * a conflicting-operation-id rotates the key). */
export function restartRefusalAction(kind: HostOpRefusalKind): HostOpRecovery {
  switch (kind) {
    case "host-detached":
      return "connect";
    case "remnant-open":
    case "host-busy-operation":
      return "none";
    default:
      return "retry";
  }
}
