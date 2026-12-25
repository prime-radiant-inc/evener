import { WireError } from "../errors";
import type {
  SnapshotIdentity,
  Thread,
  ThreadItemPosition,
  ThreadReadParams,
  ThreadReadResponse,
  ThreadTurnsListParams,
  ThreadTurnsListResponse,
  Turn,
} from "../types.gen";

/** One recorded turn holding one item, at the position its number names. */
export function numberedTurn(entry: number): Turn {
  const id = `turn-${entry}`;
  return {
    id,
    status: "completed",
    itemsView: "fragment",
    version: entry,
    items: [
      {
        id: `item-${entry}`,
        transcriptKey: `key-${entry}`,
        turnId: id,
        type: "agentMessage",
        text: `row ${entry}`,
        version: entry,
        position: { entry, item: 0 },
      },
    ],
  };
}

/** The hub's read and paging contract for one conversation of numbered rows:
 * cursors name the hub's run and are refused after a restart, and a before
 * position is answered only by a hub that pages from one. */
export class OlderPagesHub {
  /** Rows 1 to count are recorded. */
  count: number;
  readonly window: number;
  /** Answer from the saved index, as when the live read fails. */
  saved = false;
  /** Older pages asked for, in order. */
  readonly pages: ThreadTurnsListParams[] = [];
  /** Rows each older page carried, in the same order; null when refused. */
  readonly served: (number[] | null)[] = [];
  reads = 0;
  /** The snapshot each latest-window read named as held, in order. */
  readonly held: (SnapshotIdentity | undefined)[] = [];
  /** Restart right after every read, so no cursor is ever taken back. */
  restartsAfterRead = false;
  private run = 1;

  constructor(
    private readonly options: {
      count: number;
      window: number;
      pageBefore: boolean;
      thread: (turns: Turn[]) => Thread;
    },
  ) {
    this.count = options.count;
    this.window = options.window;
  }

  restart(): void {
    this.run += 1;
  }

  read = (params: Partial<ThreadReadParams> = {}): ThreadReadResponse => {
    this.reads += 1;
    this.held.push(params.heldSnapshot);
    const facts = this.facts();
    // An outline read that names what the client holds is answered with the
    // changes alone: no window, and no cursor.
    if (params.itemsView === "outline" && params.heldSnapshot) {
      const changed = this.before(this.count + 1, params.heldSnapshot.length / 10 + 1).turns;
      return {
        ...facts,
        thread: this.options.thread([]),
        requestGeneration: params.requestGeneration,
        deltaOnly: true,
        changes: { items: changed.flatMap((turn) => turn.items ?? []) },
      } as ThreadReadResponse;
    }
    const { turns, cursor } = this.before(this.count + 1);
    if (this.restartsAfterRead) this.restart();
    return {
      ...facts,
      thread: this.options.thread(turns),
      ...(params.requestGeneration === undefined ? {} : { requestGeneration: params.requestGeneration }),
      ...(cursor === undefined ? {} : { olderCursor: cursor }),
    } as ThreadReadResponse;
  };

  list = (params: ThreadTurnsListParams): ThreadTurnsListResponse => {
    this.pages.push(params);
    this.served.push(null);
    if (params.before !== undefined && !this.options.pageBefore) throw new WireError("invalid params", -32602, {});
    const [run, entry] = (params.cursor ?? "").split("@");
    // The saved index takes over a cursor of either projection; a live answer
    // needs one this run of the hub made.
    if (params.cursor !== undefined && !this.saved && run !== this.runName())
      throw new WireError("stale", -32020, { evenerErrorInfo: "transcriptItemCursorStale" });
    const boundary = (params.before as ThreadItemPosition | undefined)?.entry ?? Number(entry);
    const { turns, cursor } = this.before(boundary);
    this.served[this.served.length - 1] = turns.map((turn) => turn.items?.[0]?.position?.entry ?? 0);
    return {
      ...this.facts(),
      data: turns,
      ...(cursor === undefined ? {} : { nextCursor: cursor }),
    } as ThreadTurnsListResponse;
  };

  private runName(): string {
    return this.saved ? "saved" : `run-${this.run}`;
  }

  private before(boundary: number, first = Math.max(1, boundary - this.window)): { turns: Turn[]; cursor?: string } {
    const turns: Turn[] = [];
    for (let entry = first; entry < boundary; entry += 1) turns.push(numberedTurn(entry));
    return first > 1 ? { turns, cursor: `${this.runName()}@${first}` } : { turns };
  }

  private facts() {
    return {
      bootGeneration: "1",
      epoch: 0,
      snapshot: { incarnation: "transcript", length: this.count * 10 },
      asOf: "2026-11-08T20:00:00Z",
      ...(this.saved
        ? { servedFrom: "saved-index", fallbackReason: "live-read-failed" }
        : { servedFrom: "live-daemon", instanceId: "daemon" }),
    };
  }
}

/** The row numbers a model shows, in the order it shows them. */
export function shownRows(model: { turns: readonly { items: readonly { position?: ThreadItemPosition }[] }[] }) {
  return model.turns.flatMap((turn) => turn.items.map((item) => item.position?.entry));
}

export function rows(first: number, last: number): number[] {
  return Array.from({ length: last - first + 1 }, (_, index) => first + index);
}
