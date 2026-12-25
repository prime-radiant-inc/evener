// The connection a page keeps to its hub for as long as it is open. The client
// owns every attempt; this module tells it how the page is being used and
// builds no second retry.
import { AppwireClient, rpcURLFromLocation } from "@evener/appwire-client";
import { chromeStore } from "./chromeStore";

/** The page's own document and that of every window a pane was moved into. */
function pageDocuments(): Set<Document> {
  return new Set([document, ...chromeStore.getState().paneDocuments.values()]);
}

function pageInBackground(): boolean {
  return [...pageDocuments()].every((owner) => owner.visibilityState === "hidden");
}

export function createBrowserClient(): AppwireClient {
  return new AppwireClient({
    url: rpcURLFromLocation(window.location),
    retryFirstConnection: true,
    inBackground: pageInBackground,
  });
}

/**
 * Calls onReturn when a connection that failed before may succeed now, or when
 * somebody is looking again: the network is back, the page has the focus, or
 * one of its windows became visible. Returns the function that stops it.
 */
export function watchPageReturn(onReturn: () => void): () => void {
  const watched = new Set<Document>();
  const onVisibility = (event: Event): void => {
    if ((event.currentTarget as Document).visibilityState !== "hidden") onReturn();
  };
  const watchDocuments = (): void => {
    const current = pageDocuments();
    for (const owner of watched) {
      if (current.has(owner)) continue;
      owner.removeEventListener("visibilitychange", onVisibility);
      watched.delete(owner);
    }
    for (const owner of current) {
      owner.addEventListener("visibilitychange", onVisibility);
      watched.add(owner);
    }
  };
  watchDocuments();
  const unsubscribe = chromeStore.subscribe(watchDocuments);
  window.addEventListener("online", onReturn);
  window.addEventListener("focus", onReturn);
  return () => {
    unsubscribe();
    window.removeEventListener("online", onReturn);
    window.removeEventListener("focus", onReturn);
    for (const owner of watched) owner.removeEventListener("visibilitychange", onVisibility);
  };
}
