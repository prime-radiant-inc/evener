// The browser's install offer for this page. Chrome and Edge fire
// `beforeinstallprompt` once the app is installable, and that event can be
// shown once on demand. It arrives early, usually before the reader opens
// Settings, and does not fire again for a page load, so main.tsx captures it
// at startup and the Clients section reads what was captured.
import { useSyncExternalStore } from "react";
import { isHomeScreenWindow } from "./useIsMobile";

/** The install event as Chromium defines it. Not in lib.dom, because it is
 * still an origin-trial-shaped API in TypeScript's copy of the DOM. */
export interface InstallPromptEvent extends Event {
  readonly platforms?: readonly string[];
  readonly userChoice: Promise<{ outcome: "accepted" | "dismissed"; platform: string }>;
  prompt(): Promise<void>;
}

export interface InstallOffer {
  /** The browser's single-use install event, or null when there is none. */
  readonly event: InstallPromptEvent | null;
  readonly installed: boolean;
  /** The window that received the event. Chromium shows its prompt only for a
   * prompt() call in that window, so a pane popped out into its own window has
   * to fall back to the platform steps rather than spend the offer on a
   * rejection. */
  readonly ownerWindow: Window | null;
}

const NO_OFFER: InstallOffer = { event: null, installed: false, ownerWindow: null };

let offer: InstallOffer = NO_OFFER;
const listeners = new Set<() => void>();

function publish(next: InstallOffer): void {
  offer = next;
  for (const listener of listeners) listener();
}

const NATIVE_APP_UA = /EvenerNative\//;

/** True when this page already runs as an installed app: an iOS Home Screen
 * window, a standalone display-mode window, or the native shell. The events
 * cover the install moment; this covers every later load, when Chromium offers
 * no prompt event and WebKit never fires one. */
function runsInstalled(nav: Navigator = navigator): boolean {
  return (
    isHomeScreenWindow() ||
    NATIVE_APP_UA.test(nav.userAgent) ||
    window.matchMedia?.("(display-mode: standalone)").matches === true
  );
}

/**
 * Start capturing the browser's install offer. Call once at app startup:
 * a listener mounted with the Clients section would miss an event that fired
 * during page load. Returns a remover for tests.
 */
export function captureInstallPrompt(target: Window): () => void {
  const onBeforeInstallPrompt = (event: Event) => {
    // Chrome only hands the event to prompt() when the page prevents its own
    // mini-infobar. Without this the button below can never show a prompt.
    event.preventDefault();
    publish({ event: event as InstallPromptEvent, installed: offer.installed, ownerWindow: target });
  };
  const onInstalled = () => {
    // The event is single-use: once the app is installed there is nothing
    // left for this page load's offer to do.
    target.removeEventListener("beforeinstallprompt", onBeforeInstallPrompt);
    publish({ event: null, installed: true, ownerWindow: null });
  };
  target.addEventListener("beforeinstallprompt", onBeforeInstallPrompt);
  target.addEventListener("appinstalled", onInstalled);
  if (runsInstalled()) publish({ event: offer.event, installed: true, ownerWindow: offer.ownerWindow });
  return () => {
    target.removeEventListener("beforeinstallprompt", onBeforeInstallPrompt);
    target.removeEventListener("appinstalled", onInstalled);
  };
}

export function currentInstallOffer(): InstallOffer {
  return offer;
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

/** The current offer, re-rendering the caller when the browser installs or
 * withdraws it. */
export function useInstallOffer(): InstallOffer {
  return useSyncExternalStore(subscribe, currentInstallOffer, currentInstallOffer);
}

export type InstallOutcome = "accepted" | "dismissed" | "unavailable";

/** How the current browser adds a page to the home screen or desktop. iOS and
 * iPadOS have no install prompt; Safari on the Mac uses Add to Dock; Chromium
 * (desktop and Android) has its own menu action. */
export type InstallPlatform = "ios" | "ipados" | "android" | "macos-safari" | "chromium" | "other";

export function detectInstallPlatform(nav: Navigator = navigator): InstallPlatform {
  const ua = nav.userAgent;
  if (/iPhone|iPad|iPod/.test(ua)) return "ios";
  // iPadOS reports a desktop Macintosh user agent; the touch-point count is
  // what separates it from a real Mac running Safari.
  if (/Macintosh/.test(ua) && nav.maxTouchPoints > 1) return "ipados";
  if (/Android/.test(ua)) return "android";
  if (/Edg\//.test(ua) || /Chrome\//.test(ua)) return "chromium";
  if (/Safari\//.test(ua)) return "macos-safari";
  return "other";
}

/**
 * Show the browser's install prompt. The event is single-use, so it is
 * cleared whatever the reader chooses; the section then shows the platform
 * instructions instead of offering a button that can no longer do anything.
 */
export async function showInstallPrompt(): Promise<InstallOutcome> {
  const prompt = offer.event;
  if (prompt === null) return "unavailable";
  try {
    await prompt.prompt();
    const choice = await prompt.userChoice;
    publish({ event: null, installed: choice.outcome === "accepted", ownerWindow: null });
    return choice.outcome;
  } catch {
    publish({ event: null, installed: offer.installed, ownerWindow: null });
    return "unavailable";
  }
}

/** Reset the captured offer between tests. */
export function resetInstallOfferForTests(): void {
  offer = NO_OFFER;
  listeners.clear();
}
