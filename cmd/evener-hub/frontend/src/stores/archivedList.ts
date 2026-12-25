// archivedList.ts is the web's instance of the package's archived list store
// (createArchivedListStore): each project's archived sessions, read a page at
// a time from evener/archived/list. The rail refetches a list it shows when
// a navigation invalidation marks it stale and when the navigation archived
// count moves to a total the list does not hold; an action that can change the
// project's archived rows (archive, unarchive, pin, unpin, delete) refetches
// every loaded list. Paging, overtaking, staleness and the failed-refresh-
// keeps-rows rule live in the package.
//
// The client port resolves connectionStore's CURRENT client at request time,
// and a replaced or recovered connection resets the store, so no list
// outlives the connection that served it.

import { type ArchivedList, archivedListKey, createArchivedListStore } from "@evener/appwire-client";
import { useStore } from "zustand";
import { connectedClientPort, onConnectionNotification, onConnectionReplacedOrRecovered } from "./connection";

export type { ArchivedList };
export { archivedListKey };

export const archivedListStore = createArchivedListStore({ request: connectedClientPort("archivedList").request });

// A new connection may serve another hub's rows, or rows that changed while
// this one was away.
onConnectionReplacedOrRecovered(() => archivedListStore.reset());

onConnectionNotification((notification) => {
  if (notification.method === "evener/navigation/invalidated")
    archivedListStore.invalidated(notification.params.targets);
});

export const refreshArchivedList = archivedListStore.refresh;
export const loadMoreArchivedList = archivedListStore.loadMore;
export const refreshLoadedArchivedLists = archivedListStore.refreshLoaded;

export function useArchivedLists(): Record<string, ArchivedList> {
  return useStore(archivedListStore, (state) => state.lists);
}

// Test-only.
export function resetArchivedListStoreForTests(): void {
  archivedListStore.reset();
}
