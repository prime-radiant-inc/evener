// The favicon channel: a single link[rel="icon"] carrying an inline
// data:image/svg+xml — a neutral base circle plus, when the favicon pref is
// on, one corner dot colored by the highest-priority active attention level.
//
// The icon sits in browser chrome. Its colors stay fixed when the app
// changes theme.
import type { AttentionSummary } from "@evener/appwire-client";

const DOT_ERROR = "#f7768e";
const DOT_NEEDS_YOU = "#e0af68";
const DOT_WORKING = "#7aa2f7";
// Neutral base circle (dark --ink-3): a blue base would read as "working" at
// rest. Dot stroke matches the dark chrome so the corner dot reads cleanly.
const BASE_CIRCLE = "#7e8593";
const DOT_STROKE = "#1a1b26";

// Highest-priority active level, checked error > needs_you > working; null
// (no dot) when none apply — idle never draws a dot.
export function dotColorFor(summary: AttentionSummary): string | null {
  if (summary.error > 0) return DOT_ERROR;
  if (summary.needsYou > 0) return DOT_NEEDS_YOU;
  if (summary.working > 0) return DOT_WORKING;
  return null;
}

// Escape each color's # so the browser reads the full SVG as data.
export function buildFaviconDataURI(dotColor: string | null): string {
  const dot = dotColor
    ? `<circle cx='78' cy='78' r='18' fill='${dotColor}' stroke='${DOT_STROKE}' stroke-width='4'/>`
    : "";
  const svg =
    `<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 100 100'>` +
    `<circle cx='50' cy='50' r='40' fill='${BASE_CIRCLE}'/>${dot}</svg>`;
  return `data:image/svg+xml;utf8,${svg.replace(/#/g, "%23")}`;
}

const PLAIN_FAVICON = buildFaviconDataURI(null);

// Targets (or creates, if missing) the single link[rel="icon"] element.
function setFavicon(href: string): void {
  let link = document.querySelector<HTMLLinkElement>("link[rel='icon']");
  if (!link) {
    link = document.createElement("link");
    link.rel = "icon";
    document.head.appendChild(link);
  }
  link.href = href;
}

// The tab indicator starts off. Without a summary, or with only waiting
// and idle sessions, even an enabled indicator shows the plain icon.
export function applyFavicon(faviconOn: boolean, summary: AttentionSummary | null): void {
  if (!faviconOn) {
    setFavicon(PLAIN_FAVICON);
    return;
  }
  const color = summary ? dotColorFor(summary) : null;
  setFavicon(buildFaviconDataURI(color));
}
