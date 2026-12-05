// The notifications engine: owns document.title's attention count, the
// favicon badge, OS notifications, the alert sound, and single-tab (Web
// Locks) leader election, all driven off navigationStore + prefsStore +
// workspaceStore + connectionStore. AppShell calls initNotifications() once
// at module evaluation; navigation connection binding is surface-independent.
//
// Every channel is read EXCLUSIVELY from the shipped prefs store (title ON,
// favicon/os/sound OFF by default — stores/prefs.ts's loadNotifications and
// docs/web-ui/decisions.md's 2026-08-14 entry) — this engine introduces NO
// default layer of its own. The legacy runtime's favicon-TRUE default stays
// deliberately unported. See title.ts / favicon.ts / channels.ts for each
// channel; attention.ts for the pure transition detection; leader.ts for the
// Web-Locks-only election.

import type { NavigationSessionSummary } from "@evener/appwire-client";
import { workspaceStore } from "../shell/workspace";
import { connectionStore } from "../stores/connection";
import { selectLiveRows, selectNeedsYouRows } from "../stores/navigation/selectors";
import { navigationStore, resetNavigationStoreForTests } from "../stores/navigation/store";
import { prefsStore } from "../stores/prefs";
import { type AttentionEntry, detectFires, snapshotFromNavigation } from "./attention";
import { fireOsNotification, playTone } from "./channels";
import { applyFavicon } from "./favicon";
import { electLeader, isLeader } from "./leader";
import { applyTitle } from "./title";

let initialized = false;
// Set on reconnect so the next attention snapshot re-baselines silently (the
// gap may have missed broadcasts; re-sync rather than replay them as fresh
// alerts).
let rebaselinePending = false;
// Whether we have already seen the connection reach "ready" once — so the
// initial connect is distinguished from a reconnect.
let sawReady = false;
let prevNavigationAttention: Map<string, AttentionEntry> | null = null;
// Refs whose awaitingAnswer wait is currently paused behind a background wake
// running as "working". Returning to the same reply wait (without a new
// failure, approval, or structured ask) suppresses a repeat alert, while any
// new approval, failure, or question during the wake alerts normally.
const heldAwaitingAnswer = new Set<string>();
const subscriptions: Array<() => void> = [];

function currentSummary() {
  return navigationStore.getState().attention.summary ?? null;
}

// Authoritative per-session attention for a reconnect rebaseline, built from
// settled section rows rather than the delta payload: the hub's watcher emits
// transitions only, so any transition missed during the disconnect is absent
// from both the old map and the next `changed` array. Section pages are
// demand-loaded (limit 50), so rows can be a prefix of the population — the
// caller still applies the delta on top, with the delta winning for sessions
// it mentions. Returns undefined when either section has no settled
// (non-stale, error-free, current-generation) data, in which case the caller
// falls back to the old map plus delta.
function snapshotBaseline(state: ReturnType<typeof navigationStore.getState>): Map<string, AttentionEntry> | undefined {
  const rows: NavigationSessionSummary[] = [];
  for (const section of ["live", "needs_you"] as const) {
    let settled = false;
    for (const resource of state.resources.values()) {
      if (resource.key.kind !== "section" || resource.key.section !== section) continue;
      if (resource.data === null || resource.stale || resource.loading || resource.error !== null) return undefined;
      if (resource.generationID !== state.clientGenerationID) return undefined;
      settled = true;
    }
    if (!settled) return undefined;
  }
  rows.push(...selectLiveRows(state), ...selectNeedsYouRows(state));
  return snapshotFromNavigation(rows);
}

function onNavigationAttention(): void {
  const state = navigationStore.getState();
  applyCounts();
  if (state.mode !== "v3") return;
  if (state.attention.changed.length === 0 && prevNavigationAttention === null) return;
  const next = rebaselinePending
    ? (snapshotBaseline(state) ?? new Map(prevNavigationAttention))
    : new Map(prevNavigationAttention);
  if (rebaselinePending) heldAwaitingAnswer.clear();
  const suppressedRefs = new Set<string>();
  for (const changed of state.attention.changed) {
    const level = changed.level === "error" || changed.level === "needs_you" ? changed.level : null;
    if (!level) {
      if (
        changed.awaitingAnswer === true &&
        (prevNavigationAttention?.get(changed.threadId)?.awaitingAnswer === true ||
          heldAwaitingAnswer.has(changed.threadId))
      ) {
        heldAwaitingAnswer.add(changed.threadId);
      } else {
        heldAwaitingAnswer.delete(changed.threadId);
      }
      next.delete(changed.threadId);
      continue;
    }
    const entry: AttentionEntry = {
      ref: changed.threadId,
      title: changed.title,
      level,
      askPending: changed.askPending === true,
      approvalPending: changed.approvalPending === true,
      needsResponse: changed.needsResponse === true,
      awaitingAnswer: changed.awaitingAnswer === true,
    };
    const returningToHeldWait =
      heldAwaitingAnswer.has(changed.threadId) &&
      level === "needs_you" &&
      entry.awaitingAnswer &&
      !entry.approvalPending &&
      !entry.askPending;
    heldAwaitingAnswer.delete(changed.threadId);
    if (returningToHeldWait) suppressedRefs.add(changed.threadId);
    next.set(changed.threadId, entry);
  }
  if (prevNavigationAttention === null) {
    prevNavigationAttention = next;
    // Establishing the baseline consumes a pending rebaseline: the flag's
    // job was to silence this installation, and leaving it set would
    // swallow the NEXT legitimate update as a second rebaseline.
    rebaselinePending = false;
    return;
  }
  if (rebaselinePending) {
    prevNavigationAttention = next;
    rebaselinePending = false;
    return;
  }
  const { notifications, notificationsLoudScope } = prefsStore.getState();
  const alerts = detectFires(prevNavigationAttention, next, notificationsLoudScope).filter(
    (entry) => !suppressedRefs.has(entry.ref),
  );
  prevNavigationAttention = next;
  if (alerts.length === 0 || document.hasFocus?.() || !isLeader()) return;
  for (const entry of alerts) {
    if (notifications.os) fireOsNotification(entry);
    if (notifications.sound) playTone();
  }
}

// Title base tracks the focused pane; both channels read their pref straight
// from the store (never defaulted on here).
function applyTitleNow(): void {
  applyTitle(prefsStore.getState().notifications.title, currentSummary());
}

function applyCounts(): void {
  const { notifications } = prefsStore.getState();
  applyTitle(notifications.title, currentSummary());
  applyFavicon(notifications.favicon, currentSummary());
}

export function initNotifications(): void {
  if (initialized) return;
  initialized = true;

  electLeader();

  subscriptions.push(
    navigationStore.subscribe((state, prev) => {
      if (state.attention !== prev.attention) onNavigationAttention();
      if (state.resources !== prev.resources) applyTitleNow();
      if (prev.mode === "v3" && state.mode !== "v3") {
        prevNavigationAttention = null;
        heldAwaitingAnswer.clear();
      }
    }),
  );

  // A notification-pref toggle re-applies title/favicon immediately (no edge
  // fire — this is not a tree transition).
  subscriptions.push(
    prefsStore.subscribe((state, prev) => {
      if (state.notifications !== prev.notifications) applyCounts();
    }),
  );

  // The base title tracks the focused pane.
  subscriptions.push(workspaceStore.subscribe(applyTitleNow));

  // Reconnect: on reaching "ready" AFTER a prior "ready", re-baseline the
  // attention snapshot so the next transition fires silently rather than
  // replaying missed broadcasts as fresh alerts.
  //
  // Only a TRANSITION into "ready" is a connection event. Any other change to
  // this store republishes the same "ready" to every subscriber, including
  // explicit metadata seeding. Reading that as a reconnect would trigger a
  // needless re-baseline.
  sawReady = connectionStore.getState().state === "ready";
  subscriptions.push(
    connectionStore.subscribe((state, prev) => {
      if (state.state !== "ready" || prev.state === "ready") return;
      if (!sawReady) {
        sawReady = true;
        return;
      }
      rebaselinePending = true;
    }),
  );

  applyCounts();
}

// resetNotificationsForTests unwinds every store subscription and resets the
// module-private baseline/leader/init state. No production code should call
// it (mirrors the resetXStoreForTests precedent across stores/*).
export function resetNotificationsForTests(): void {
  for (const unsub of subscriptions) unsub();
  subscriptions.length = 0;
  initialized = false;
  rebaselinePending = false;
  sawReady = false;
  prevNavigationAttention = null;
  heldAwaitingAnswer.clear();
  resetNavigationStoreForTests();
}
