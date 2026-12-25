import type { AppwireClientLike } from "./clientLike";
import { mutationErrorData, WireError } from "./errors";
import type { ThreadForkParams, ThreadForkResponse } from "./types.gen";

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

/**
 * The fork requests whose answer never came. Asking for the same fork again
 * carries the same id, so the hub answers with the session it already made;
 * an answered, refused or edited request leaves the next one a new id.
 */
export class UnansweredForks {
  private readonly requests = new Map<string, { content: string; id: string }>();

  async send(client: ForkRequestClient, params: ThreadForkParams, createId: () => string): Promise<ThreadForkResponse> {
    // One entry per place a fork is asked from; what else the request carries
    // is what an edit changes.
    const { ref, aside, sourceItemKey, ...rest } = params;
    const place = JSON.stringify([ref, aside === true, sourceItemKey ?? ""]);
    if (!supportsForkIdempotency(client)) {
      this.requests.delete(place);
      return client.request("thread/fork", params);
    }
    const content = JSON.stringify(Object.entries(rest).sort(([a], [b]) => (a < b ? -1 : 1)));
    let request = this.requests.get(place);
    if (request?.content !== content) {
      request = { content, id: createId() };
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
