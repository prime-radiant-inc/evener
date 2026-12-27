/**
 * StubResizeObserver is a no-op ResizeObserver for tests. jsdom ships none,
 * and dockview-core constructs one on mount to drive its auto-resizing
 * (verified via a live probe), so any test that mounts DockHost installs this
 * with `globalThis.ResizeObserver = StubResizeObserver`. It never fires, which
 * suits tests that do not assert on pixel geometry; a test that needs to
 * drive size changes uses RecordingResizeObserver.
 */
export class StubResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}

/**
 * A callback-capturing ResizeObserver for tests. It records every observed
 * element (and its options) and exposes a trigger, so a test can say "the
 * port's geometry changed" explicitly rather than depending on layout jsdom
 * never performs. `instances` and `observeCalls` are shared logs; call reset()
 * before installing it when a test asserts on them.
 */
export class RecordingResizeObserver {
  static instances: RecordingResizeObserver[] = [];
  static observeCalls: Array<{ target: Element; options?: ResizeObserverOptions }> = [];
  observed: Element[] = [];
  disconnected = false;
  private readonly callback: ResizeObserverCallback;

  constructor(callback: ResizeObserverCallback) {
    this.callback = callback;
    RecordingResizeObserver.instances.push(this);
  }

  get targets(): Element[] {
    return this.observed;
  }

  observe(target: Element, options?: ResizeObserverOptions): void {
    this.observed.push(target);
    RecordingResizeObserver.observeCalls.push({ target, options });
  }

  unobserve(target: Element): void {
    this.observed = this.observed.filter((el) => el !== target);
  }

  disconnect(): void {
    this.disconnected = true;
  }

  /** Fires the callback as if every observed element changed size. */
  resize(): void {
    this.callback(
      this.observed.map((target) => ({ target }) as ResizeObserverEntry),
      this as unknown as ResizeObserver,
    );
  }

  static reset(): void {
    RecordingResizeObserver.instances.length = 0;
    RecordingResizeObserver.observeCalls.length = 0;
  }
}
