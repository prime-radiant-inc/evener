import { onTestFinished, vi } from "vitest";

/** Stops the clock behind the 50 ms a page waits for its cached conversation
 * before it asks the hub without it (`waitForOutlineBase`), until the test
 * finishes. For a test that expects the cached copy in that request however
 * busy the machine is. Call it before the page connects. */
export function holdCachedOpenDeadline(): void {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  onTestFinished(() => void vi.useRealTimers());
}
