// Gives a picture whose load failed another chance. A view's load error names
// no cause, so a picture the hub no longer has looks like one the connection
// dropped. While the connection is up a failed picture is asked for again a few
// times, further apart each time, and then counts as unavailable. While it is
// down nothing is asked for; its return starts over, for an unavailable picture
// too, because the hub that answers now may have it.

const RETRY_DELAYS_MS = [1_000, 3_000, 9_000];

export interface ImageRetryState {
  /** "requested": the view draws the picture, loading or loaded. "waiting": it
   * failed and is asked for again without the reader. "unavailable": it failed
   * every time. */
  phase: "requested" | "waiting" | "unavailable";
  /** Counts the loads asked for. A view that keys its image element by it
   * starts a new load each time. */
  attempt: number;
}

export class ImageRetry {
  private state: ImageRetryState = { phase: "requested", attempt: 0 };
  private retries = 0;
  private timer: ReturnType<typeof setTimeout> | null = null;
  private readonly listeners = new Set<() => void>();

  constructor(
    private readonly src: string,
    private connected: boolean,
  ) {}

  readonly getState = (): ImageRetryState => this.state;

  /** Returns the unsubscribe function. A picture nobody shows is not asked for. */
  readonly subscribe = (listener: () => void): (() => void) => {
    this.listeners.add(listener);
    this.arm();
    return () => {
      this.listeners.delete(listener);
      if (this.listeners.size === 0) this.disarm();
    };
  };

  setConnected(connected: boolean): void {
    if (connected === this.connected) return;
    this.connected = connected;
    if (!connected) {
      this.disarm();
      return;
    }
    this.retries = 0;
    if (this.state.phase !== "requested" && !this.inline()) this.request();
  }

  failed(): void {
    if (this.state.phase !== "requested") return;
    const spent = this.connected && this.retries >= RETRY_DELAYS_MS.length;
    this.publish({ ...this.state, phase: spent || this.inline() ? "unavailable" : "waiting" });
    this.arm();
  }

  /** Bytes the page already holds fail the same way every time. */
  private inline(): boolean {
    return /^(data|blob):/i.test(this.src);
  }

  private request(): void {
    this.disarm();
    this.publish({ phase: "requested", attempt: this.state.attempt + 1 });
  }

  private arm(): void {
    if (this.timer !== null || this.state.phase !== "waiting" || !this.connected || this.listeners.size === 0) return;
    this.timer = setTimeout(() => {
      this.timer = null;
      this.retries += 1;
      this.request();
    }, RETRY_DELAYS_MS[this.retries]);
  }

  private disarm(): void {
    if (this.timer !== null) clearTimeout(this.timer);
    this.timer = null;
  }

  private publish(state: ImageRetryState): void {
    this.state = state;
    for (const listener of this.listeners) listener();
  }
}
