import { LANDSCAPE_PHONE_QUERY, MOBILE_QUERY } from "../../../shell/useIsMobile";

/** Makes `queries` the only media queries that match, on a screen that agrees
 * with them. Returns the function that restores the window. */
export function installMobileViewport(queries: string | string[] = MOBILE_QUERY): () => void {
  const list = Array.isArray(queries) ? queries : [queries];
  const original = window.matchMedia;
  window.matchMedia = ((media: string) => ({
    matches: list.includes(media),
    media,
    addEventListener() {},
    removeEventListener() {},
  })) as unknown as typeof window.matchMedia;
  const originalScreen = window.screen;
  if (list.includes(LANDSCAPE_PHONE_QUERY)) {
    Object.defineProperty(window, "screen", { configurable: true, value: { width: 844, height: 390 } });
  }

  return () => {
    Object.defineProperty(window, "screen", { configurable: true, value: originalScreen });
    if (original) window.matchMedia = original;
    else {
      // @ts-expect-error some tests start without matchMedia.
      delete window.matchMedia;
    }
  };
}
