// Only the native wrapper owns the viewport. Keep Safari zoom available
// on regular web pages and installed web apps, even on touch screens.
const GESTURE_EVENT_NAMES = ["gesturestart", "gesturechange"] as const;

/** The window surface the gate consults; structural so tests can fake it. */
type PinchVetoWindow = {
  navigator: Pick<Navigator, "userAgent">;
  matchMedia(query: string): { matches: boolean };
  document: Document;
};

/**
 * Registers the Safari pinch veto on `doc` and returns its remover. The
 * listeners are explicitly non-passive: a passive listener cannot
 * preventDefault, and the pinch would silently still zoom.
 */
export function installPinchVeto(doc: Document): () => void {
  const veto = (event: Event): void => {
    event.preventDefault();
  };
  const options: AddEventListenerOptions = { passive: false };
  for (const type of GESTURE_EVENT_NAMES) {
    doc.addEventListener(type, veto, options);
  }
  return () => {
    for (const type of GESTURE_EVENT_NAMES) {
      doc.removeEventListener(type, veto);
    }
  };
}

export function installTouchPinchVeto(win: PinchVetoWindow): () => void {
  if (
    !win.navigator.userAgent.split(/\s+/).includes("EvenerNative/1") ||
    !win.matchMedia("(any-pointer: coarse)").matches
  ) {
    return () => {};
  }
  return installPinchVeto(win.document);
}
