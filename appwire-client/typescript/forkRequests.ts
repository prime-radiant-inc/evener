import type { AppwireClientLike } from "./clientLike";
import { mutationErrorData, WireError } from "./errors";
import { comparePositions, type ThreadModel } from "./model";
import type { ThreadForkParams, ThreadForkResponse, ThreadItemPosition } from "./types.gen";

/** The part of a client a fork needs. */
export interface ForkRequestClient {
  readonly initializeResult?: AppwireClientLike["initializeResult"];
  request(method: "thread/fork", params: ThreadForkParams): Promise<ThreadForkResponse>;
}

/** Whether the hub answers a repeated fork request with the fork it already made. */
export function supportsForkIdempotency(client: Pick<ForkRequestClient, "initializeResult">): boolean {
  return client.initializeResult?.features?.threadForkIdempotency === true;
}

/**
 * Whether the hub's answer settles that no fork stands behind the request: it
 * refused it, or the fork it made is deleted. A lost answer settles nothing,
 * and neither does a full queue, which speaks for this attempt alone while an
 * earlier one may have made the fork.
 */
export function forkRefusedForGood(error: unknown): boolean {
  const outcome = mutationErrorData(error)?.mutationOutcome;
  if (outcome === "targetDeleted") return true;
  return outcome === "notAccepted" && error instanceof WireError && error.evenerErrorInfo !== "connectionBackpressure";
}

/** What a client holds of the session a fork is asked from. */
export type ForkParent = Partial<Pick<ThreadModel, "turns" | "history">>;

/** Where the parent stood in what the client held of its record: the newest
 * message sent to it, the oldest and newest items, and the newest one's turn. */
interface ParentTip {
  message?: ThreadItemPosition;
  oldest?: ThreadItemPosition;
  newest?: ThreadItemPosition;
  turnId?: string;
}

function parentTip(parent: ForkParent | null | undefined): ParentTip {
  const tip: ParentTip = {};
  for (const turn of parent?.history?.turns ?? parent?.turns ?? []) {
    for (const { position, type, source } of turn.items) {
      // Streams and previews are not recorded yet and have no position.
      if (!position) continue;
      if (!tip.oldest || comparePositions(position, tip.oldest) < 0) tip.oldest = position;
      if (!tip.newest || comparePositions(position, tip.newest) > 0) {
        tip.newest = position;
        tip.turnId = turn.id;
      }
      const isMessage = type === "userMessage" || (type === "steering" && source === "user");
      if (isMessage && (!tip.message || comparePositions(position, tip.message) > 0)) tip.message = position;
    }
  }
  return tip;
}

/**
 * Whether a message reached the parent after `then`. A client that reread it
 * holds only the latest items, and a long turn's message can lie before them:
 * nothing came as long as they reach back to `then` or belong to the same turn.
 */
function messageSince(then: ParentTip, now: ParentTip): boolean {
  if (now.message) {
    if (then.message) return comparePositions(now.message, then.message) !== 0;
    return !then.newest || comparePositions(now.message, then.newest) > 0;
  }
  if (now.oldest && then.newest && comparePositions(now.oldest, then.newest) <= 0) return false;
  return now.turnId !== undefined && now.turnId !== then.turnId;
}

/**
 * The fork requests whose answer never came. Asking for the same fork again
 * carries the same id, so the hub answers with the session it already made;
 * an answered, refused or edited request leaves the next one a new id. An
 * aside copies the parent as it stands, so a message sent to the parent since
 * makes it another request.
 */
export class UnansweredForks {
  private readonly requests = new Map<string, { content: string; id: string; tip: ParentTip }>();

  async send(
    client: ForkRequestClient,
    params: ThreadForkParams,
    parent: ForkParent | null | undefined,
    createId: () => string,
  ): Promise<ThreadForkResponse> {
    // One entry per place a fork is asked from; what else the request carries
    // is what an edit changes.
    const { ref, aside, sourceItemKey, ...rest } = params;
    const place = JSON.stringify([ref, aside === true, sourceItemKey ?? ""]);
    if (!supportsForkIdempotency(client)) {
      this.requests.delete(place);
      return client.request("thread/fork", params);
    }
    const content = JSON.stringify(Object.entries(rest).sort(([a], [b]) => (a < b ? -1 : 1)));
    const tip = aside ? parentTip(parent) : {};
    let request = this.requests.get(place);
    if (request?.content !== content || messageSince(request.tip, tip)) {
      request = { content, id: createId(), tip };
      this.requests.set(place, request);
    }
    const settle = () => {
      if (this.requests.get(place) === request) this.requests.delete(place);
    };
    try {
      const response = await client.request("thread/fork", { ...params, clientMutationId: request.id });
      settle();
      return response;
    } catch (error) {
      if (forkRefusedForGood(error)) settle();
      throw error;
    }
  }
}
