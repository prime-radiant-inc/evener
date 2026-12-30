// settingsOverview.ts is the web's instance of the package's hub overview
// store (createHubOverviewStore): the fetch-once cache of evener/settings/
// overview behind the five overview-backed Settings sections - General, Hub,
// Storage, Agents, and MCP-discovered. Its shape is PINNED across all three
// streams (wave-7 plan): `{ data, loading, error, fetch() }`, plus an additive
// `refresh()` - do not change this surface without checking both sibling
// streams' tests, which are written against it directly.
//
// The port resolves the current client at request time. The package owns
// caching, in-flight deduplication and keeping data after refresh failures.

import { createHubOverviewStore, type HubOverviewState, type SpeechSettings } from "@evener/appwire-client";
import { useEffect } from "react";
import { useStore } from "zustand";
import {
  connectedClientPort,
  connectionStore,
  onConnectionNotification,
  onConnectionReplacedOrRecovered,
  readyConnectionTransition,
} from "./connection";

export type SettingsOverviewStoreState = HubOverviewState;

export const settingsOverviewStore = createHubOverviewStore({
  // Reads the client connection.ts wired via
  // connectionStore.getState().connect(client) through the shared port - the
  // same labelled current-client resolution every other store uses; this store
  // has no connect() of its own, same rationale as threads.ts's own
  // requireClient.
  request: connectedClientPort("settingsOverview").request,
});

// stale records that the cached overview may describe a hub this tab has left -
// a restart that quarantined the operation store answers the next read with a
// signal the cached overview cannot carry. It is module state, not a section's,
// because the reader is often on another Settings section when the reconnect
// lands, and a section-scoped listener would miss exactly that read. Nothing is
// requested here: a subscription that read on every reconnect would fire on
// connections no section has asked about. loadSettingsOverview is what spends
// it.
//
// "Have data" is not "are current", so stale is cleared only by a refresh whose
// request SUCCEEDED. A refresh that fails (an RPC timeout on a socket that
// stayed ready) leaves the last successful overview on screen - refresh() keeps
// it - and leaves the cache stale, so the next open or ready transition reads
// again instead of serving a pre-restart response forever.
let stale = false;

/** markSettingsOverviewStale records that the cached overview may describe a hub
 * this tab has left; the next loadSettingsOverview() re-reads it. */
export function markSettingsOverviewStale(): void {
  stale = true;
}

// A save or broadcast can arrive during an overview read. Publish it
// immediately and keep the newest revision until that older read settles.
let speechDuringRead: SpeechSettings | undefined;
onConnectionReplacedOrRecovered(() => {
  speechDuringRead = undefined;
  markSettingsOverviewStale();
});

export function applySpeechSettings(speech: SpeechSettings): void {
  const { data, loading } = settingsOverviewStore.getState();
  const hub = data?.hub;
  if (loading && (!speechDuringRead || speech.revision > speechDuringRead.revision)) speechDuringRead = speech;
  if (!hub?.speech || speech.revision <= hub.speech.revision) return;
  settingsOverviewStore.setState({ data: { ...data, hub: { ...hub, speech } } });
}

settingsOverviewStore.subscribe(({ loading }) => {
  if (loading || !speechDuringRead) return;
  const speech = speechDuringRead;
  speechDuringRead = undefined;
  applySpeechSettings(speech);
});

onConnectionNotification((n) => {
  if (n.method === "evener/settings/speech/changed") applySpeechSettings(n.params);
  if (n.method !== "evener/auth/updated") return;
  const { loading, data } = settingsOverviewStore.getState();
  if (!loading && !data?.hub?.speech?.provider) return;
  markSettingsOverviewStale();
  // During the first read the editor is not mounted yet. The overview
  // store coalesces refreshes into one read following the pending one.
  if (loading) loadSettingsOverview();
});

/** loadSettingsOverview reads the overview, or re-reads it when the cache is
 * stale. fetch() is fetch-once, so the re-read is the only thing that can
 * surface a change made while the tab was away. refresh() leaves the last
 * successful overview in place if the request fails. */
export function loadSettingsOverview(): void {
  if (!stale) {
    void settingsOverviewStore.getState().fetch();
    return;
  }
  void reloadSettingsOverview();
}

// reloadSettingsOverview re-reads a stale cache and clears the staleness only if
// the request answered: refresh() resolves whether or not its request succeeded,
// and a failed refresh must not pass for a current cache.
async function reloadSettingsOverview(): Promise<void> {
  await settingsOverviewStore.getState().refresh();
  if (settingsOverviewStore.getState().error === null) stale = false;
}

// Opening the roster consumes a stale overview, as does recovery while
// the section stays open. Do not spend a refresh on an unmounted section.
export function useRosterOverview(fetch: () => Promise<unknown>, live: boolean): void {
  useEffect(() => {
    function read() {
      if (live) loadSettingsOverview();
      else void fetch().catch(() => {});
    }
    if (connectionStore.getState().state === "ready") read();
    return connectionStore.subscribe((state, previous) => {
      if (readyConnectionTransition(state, previous)) read();
    });
  }, [fetch, live]);
}

export function useSettingsOverviewStore(): SettingsOverviewStoreState;
export function useSettingsOverviewStore<T>(selector: (state: SettingsOverviewStoreState) => T): T;
export function useSettingsOverviewStore<T>(
  selector?: (state: SettingsOverviewStoreState) => T,
): T | SettingsOverviewStoreState {
  // Not a real conditional hook call - see stores/connection.ts's own
  // useConnectionStore for the full explanation (zustand's useStore has a
  // `selector = identity` JS default param, so both arms run identically).
  // biome-ignore lint/correctness/useHookAtTopLevel: same hook both arms, JS default param not a real conditional - see stores/connection.ts
  return selector ? useStore(settingsOverviewStore, selector) : useStore(settingsOverviewStore);
}

// resetSettingsOverviewStoreForTests returns the store to its initial state -
// settingsOverview.ts is a singleton store shared by the whole app, so
// settingsOverview.test.ts (and any section test that touches it) must reset
// it between tests to keep them isolated. No production code should ever call
// this (mirrors threads.ts's resetThreadsStoreForTests / tree.ts's
// resetTreeStoreForTests precedent).
export function resetSettingsOverviewStoreForTests(): void {
  stale = false;
  settingsOverviewStore.reset();
}
