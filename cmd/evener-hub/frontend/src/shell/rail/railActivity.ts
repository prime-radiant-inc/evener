// The rail's read of the hub's activity pulse (evener/activity/read), and the
// one place a working row's status words are decided. The native Board settles
// a working row through the same data in the same order
// (liveAttention in @evener/appwire-client/state/navigation): running subagents first, then quiet
// or stuck, then the session's latest tool intent, then the job it is running,
// then the bare state word (#3637).
//
// Mounted working rows and their open cards share the visible client's samples.
import {
  type AppwireClientLike,
  compactDuration,
  decodeActivityRead,
  hostIdOf,
  isMethodNotFound,
  quietState,
  type SessionActivity,
} from "@evener/appwire-client";
import { waitingOnSubagents, workingJobLine } from "@evener/appwire-client/state/navigation";
import { useCallback, useSyncExternalStore } from "react";
import { type ConnectionStoreState, connectionStore } from "../../stores/connection";
import { usePaneVisible } from "../paneVisibility";
import type { RailSession } from "./railNodes";

export const RAIL_ACTIVITY_POLL_MS = 10_000;
// Two intervals, not one: a single missed tick gets room to self-heal before
// the row falls back.
export const RAIL_ACTIVITY_STALE_AFTER_MS = 2 * RAIL_ACTIVITY_POLL_MS;

export interface RailActivityRead {
  activity: SessionActivity;
  msSinceRead: number;
}

/** Whether a read taken msSinceRead milliseconds ago is still trustworthy. */
export function isFreshActivityRead(msSinceRead: number): boolean {
  return msSinceRead < RAIL_ACTIVITY_STALE_AFTER_MS;
}

interface Sample {
  ref: string;
  pending: boolean;
  read?: { activity: SessionActivity; at: number };
}

const demand = new Map<string, Set<() => void>>();
function notify(ref: string) {
  for (const listener of demand.get(ref) ?? []) listener();
}
const MAX_REFS = 500; // maxActivityReadRefs on the hub
const unsupported = new WeakSet<ConnectionStoreState>();

function startSampler(client: AppwireClientLike) {
  const samples = new Map<string, Sample>();
  let queued = false;
  let expiry: ReturnType<typeof setTimeout> | undefined;
  const expire = () => {
    let next = Infinity;
    const now = Date.now();
    for (const sample of samples.values()) {
      if (!sample.read) continue;
      const remaining = sample.read.at + RAIL_ACTIVITY_STALE_AFTER_MS - now;
      if (remaining > 0) next = Math.min(next, remaining);
      else {
        sample.read = undefined;
        notify(sample.ref);
      }
    }
    expiry = next === Infinity ? undefined : setTimeout(expire, next);
  };
  const read = async (batch: Sample[]) => {
    try {
      const response = await client.request("evener/activity/read", { refs: batch.map((s) => s.ref) });
      const answers = new Map(decodeActivityRead(response).map((s) => [s.ref, s]));
      for (const sample of batch) {
        if (samples.get(sample.ref) !== sample) continue;
        const activity = answers.get(sample.ref);
        sample.read = activity && { activity, at: Date.now() };
        if (activity && expiry === undefined) expiry = setTimeout(expire, RAIL_ACTIVITY_STALE_AFTER_MS);
        notify(sample.ref);
      }
    } catch (error) {
      if (isMethodNotFound(error) && batch.some((s) => samples.get(s.ref) === s)) {
        unsupported.add(connectionStore.getState());
        syncClient();
      }
    } finally {
      for (const sample of batch) sample.pending = false;
    }
  };
  const poll = (newOnly: boolean) => {
    if (newOnly) queued = false;
    if (sampler?.samples !== samples) return;
    const groups = new Map<string, Sample[]>();
    for (const ref of demand.keys()) {
      const held = samples.get(ref);
      if (held && (held.pending || newOnly)) continue;
      const sample = held ?? { ref, pending: false };
      sample.pending = true;
      if (!held) samples.set(ref, sample);
      const source = hostIdOf(ref);
      const group = groups.get(source);
      if (group) group.push(sample);
      else groups.set(source, [sample]);
    }
    for (const group of groups.values()) {
      if (group.length <= MAX_REFS) {
        void read(group);
        continue;
      }
      for (let i = 0; i < group.length; i += MAX_REFS) void read(group.slice(i, i + MAX_REFS));
    }
  };
  const timer = setInterval(() => poll(false), RAIL_ACTIVITY_POLL_MS);
  return {
    client,
    samples,
    sampleNew() {
      if (!queued) queueMicrotask(() => poll(true));
      queued = true;
    },
    stop() {
      clearInterval(timer);
      clearTimeout(expiry);
      samples.clear();
    },
  };
}

let sampler: ReturnType<typeof startSampler> | undefined;
let disconnect: (() => void) | undefined;
function syncClient() {
  const connection = connectionStore.getState();
  const next =
    demand.size &&
    connection.state === "ready" &&
    !unsupported.has(connection) &&
    document.visibilityState === "visible"
      ? connection.client
      : null;
  if ((sampler?.client ?? null) === next) return;
  sampler?.stop();
  sampler = next ? startSampler(next) : undefined;
  sampler?.sampleNew();
  for (const ref of demand.keys()) notify(ref);
}

function subscribe(ref: string, listener: () => void) {
  const listeners = demand.get(ref) ?? new Set<() => void>();
  listeners.add(listener);
  demand.set(ref, listeners);
  if (!disconnect) {
    disconnect = connectionStore.subscribe(syncClient);
    document.addEventListener("visibilitychange", syncClient);
    syncClient();
  } else if (!sampler?.samples.has(ref)) sampler?.sampleNew();
  return () => {
    listeners.delete(listener);
    if (listeners.size) return;
    demand.delete(ref);
    sampler?.samples.delete(ref);
    if (demand.size) return;
    syncClient();
    disconnect?.();
    disconnect = undefined;
    document.removeEventListener("visibilitychange", syncClient);
  };
}

export function useSessionActivityRead(ref: string, working: boolean): RailActivityRead | null {
  const active = usePaneVisible() && working;
  const watch = useCallback((listener: () => void) => (active ? subscribe(ref, listener) : () => {}), [ref, active]);
  const read = useSyncExternalStore(watch, () => active && sampler?.samples.get(ref)?.read);
  if (!read) return null;
  const msSinceRead = Math.max(0, Date.now() - read.at);
  if (!isFreshActivityRead(msSinceRead)) return null;
  return { activity: read.activity, msSinceRead };
}

export type RailStatusKind =
  | "not-started"
  | "failed"
  | "quota"
  | "state"
  | "intent"
  | "subagents"
  | "quiet"
  | "stuck"
  | "job";

export interface RailStatus {
  kind: RailStatusKind;
  text: string;
}

/** A working session's status words: the Board's precedence, with the row's
 * own facts standing in when the hub predates the activity read. Without a
 * read the card keeps the state word it has always shown (the rail's
 * pre-#3637 behavior) rather than inventing subagent or quiet counts from a
 * tally the row already prints elsewhere; a running job is the one fact the
 * row itself still names. */
export function workingStatus(session: RailSession, read: RailActivityRead | null): RailStatus {
  if (read) {
    const { activity, msSinceRead } = read;
    if (activity.runningSubagents > 0) {
      return { kind: "subagents", text: waitingOnSubagents(activity.runningSubagents) };
    }
    const quiet = quietState(activity, msSinceRead);
    if (quiet?.state === "stuck") {
      return { kind: "stuck", text: `May be stuck · no updates for ${compactDuration(quiet.forMs)}` };
    }
    if (quiet?.state === "quiet") return { kind: "quiet", text: `Quiet ${compactDuration(quiet.forMs)}` };
    if (activity.latestIntent) return { kind: "intent", text: activity.latestIntent };
  }
  return workingJobLine(session);
}
