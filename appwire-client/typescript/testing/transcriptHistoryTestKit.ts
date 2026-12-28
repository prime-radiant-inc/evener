// Shared wire-response fixtures for the transcript history tests.

import type { ThreadHistoryTurnsListResponse, ThreadReadResponse, Turn } from "../types.gen";
import { positionedFragmentTurn, testThread } from "./reducerTestKit";

// A v6 read response for the standard test thread. `olderCursor` absent is a
// source read that named no older history; a value is the opaque continuation.
export function historyRead(olderCursor?: string): ThreadReadResponse {
  return {
    thread: testThread(),
    bootGeneration: "",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    ...(olderCursor === undefined ? {} : { olderCursor }),
  } as ThreadReadResponse;
}

export function normalHistoryPage(length: number, data: Turn[]): ThreadHistoryTurnsListResponse {
  return {
    data,
    bootGeneration: "",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length },
    servedFrom: "live-daemon",
    instanceId: "daemon",
    asOf: "2026-11-08T00:00:00Z",
    nextCursor: "older-page",
  };
}

// Item versions are entry ordinals; a response's snapshot length is transcript
// bytes. A bounded read therefore states its own omission boundary with the
// highest entry ordinal it returned, never with that byte count.
export function versionedFragmentTurn(entries: number[]): Turn {
  const turn = positionedFragmentTurn(
    "paged",
    entries.map((entry) => [`entry-${entry}`, entry] as const),
  );
  return { ...turn, items: (turn.items ?? []).map((item) => ({ ...item, version: item.position?.entry })) };
}
