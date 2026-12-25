import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { ImageRetry } from "./imageRetry";

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.useRealTimers());

const src = "/s/local%3Aone/images/aaa";
const LONG = 60 * 60_000;

function shown(connected = true, source = src): ImageRetry {
  const retry = new ImageRetry(source, connected);
  retry.subscribe(() => {});
  return retry;
}

/** Fails every load asked for until the picture stops being asked for. */
function failThroughout(retry: ImageRetry): number {
  const before = retry.getState().attempt;
  for (let load = 0; load < 100; load++) {
    retry.failed();
    if (!vi.getTimerCount()) break;
    vi.runOnlyPendingTimers();
  }
  return retry.getState().attempt - before;
}

test("a picture that failed while the connection was down is asked for once it is back", () => {
  const retry = shown();
  retry.setConnected(false);
  retry.failed();
  vi.advanceTimersByTime(LONG);
  expect(retry.getState()).toEqual({ phase: "waiting", attempt: 0 });

  retry.setConnected(true);
  expect(retry.getState()).toEqual({ phase: "requested", attempt: 1 });
  vi.advanceTimersByTime(LONG);
  expect(retry.getState().attempt).toBe(1);
});

test("a failure noticed before the dropped connection is waits for the connection", () => {
  const retry = shown();
  retry.failed();
  retry.setConnected(false);
  vi.advanceTimersByTime(LONG);
  expect(retry.getState()).toEqual({ phase: "waiting", attempt: 0 });
  retry.setConnected(true);
  expect(retry.getState()).toEqual({ phase: "requested", attempt: 1 });
});

test("a picture that is gone is asked for a few times, further apart each time, and then is unavailable", () => {
  const retry = shown();
  const waits: number[] = [];
  for (;;) {
    retry.failed();
    if (retry.getState().phase !== "waiting") break;
    const from = Date.now();
    vi.advanceTimersToNextTimer();
    waits.push(Date.now() - from);
  }
  expect(retry.getState().phase).toBe("unavailable");
  expect(waits.length).toBeGreaterThan(1);
  expect(waits.length).toBeLessThan(6);
  expect(waits.every((wait, i) => i === 0 || wait > (waits[i - 1] ?? 0))).toBe(true);
  vi.advanceTimersByTime(LONG);
  expect(retry.getState().phase).toBe("unavailable");
});

test("each return of the connection gives an unavailable picture the same bounded chances again", () => {
  const retry = shown();
  const chances = failThroughout(retry);
  expect(retry.getState().phase).toBe("unavailable");

  retry.setConnected(false);
  retry.setConnected(true);
  expect(retry.getState().phase).toBe("requested");
  expect(failThroughout(retry)).toBe(chances);
  expect(retry.getState().phase).toBe("unavailable");
});

test("a picture that did not fail is not asked for again by a reconnect", () => {
  const retry = shown();
  retry.setConnected(false);
  retry.setConnected(true);
  expect(retry.getState()).toEqual({ phase: "requested", attempt: 0 });
});

test("a picture whose bytes came with the message is not asked for again", () => {
  const retry = shown(true, "data:image/png;base64,AAAA");
  retry.failed();
  expect(retry.getState()).toEqual({ phase: "unavailable", attempt: 0 });
  retry.setConnected(false);
  retry.setConnected(true);
  expect(retry.getState()).toEqual({ phase: "unavailable", attempt: 0 });
});

test("a picture nobody shows is not asked for until it is shown again", () => {
  const retry = new ImageRetry(src, true);
  const hide = retry.subscribe(() => {});
  retry.failed();
  hide();
  expect(vi.getTimerCount()).toBe(0);
  retry.subscribe(() => {});
  vi.runOnlyPendingTimers();
  expect(retry.getState()).toEqual({ phase: "requested", attempt: 1 });
});
