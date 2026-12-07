// Find's marks on the mounted transcript. Find never renders into transcript
// rows: it locates the entry a hit names among the rows the virtual list has
// mounted, flags the current one with an attribute the stylesheet outlines,
// and paints the matching words through the CSS Custom Highlight API, which
// styles ranges without touching the DOM React owns. Where that API is missing
// the outline alone marks the hit.
import { AT_BOTTOM_THRESHOLD_PX } from "../transcript/flow/scrollMetrics";
import type { FindHit } from "./findHits";

export const FIND_CURRENT_ATTRIBUTE = "data-find-current";
/** Marks the element of a message row that holds the message's own text. */
export const FIND_BODY_ATTRIBUTE = "data-message-body";
const HIGHLIGHT_ALL = "evener-find";
const HIGHLIGHT_CURRENT = "evener-find-current";
// A bound on painted ranges, so a one-letter query over a long mounted window
// cannot stall a frame; the count in the bar is unaffected.
const MAX_RANGES = 1500;

/** The mounted transcript as Find reads it, gathered in one pass: each
 * entry's own anchor and the span of rows the virtual list has mounted. */
interface MountedTranscript {
  entries: Map<string, HTMLElement>;
  /** The call rows mounted by their own item id: a hit inside an open run
   * resolves to the row that holds its words, not the anchor around it. */
  rows: Map<string, HTMLElement>;
  /** The entries a folded anchor stands in for (a tool run), each mapped to
   * that anchor: a hit on a folded call resolves to the row that holds it
   * once the fold opens. */
  folds: Map<string, HTMLElement>;
  firstRow: number;
  lastRow: number;
}

function readMounted(port: HTMLElement): MountedTranscript {
  const mounted: MountedTranscript = {
    entries: new Map(),
    rows: new Map(),
    folds: new Map(),
    firstRow: Number.POSITIVE_INFINITY,
    lastRow: Number.NEGATIVE_INFINITY,
  };
  for (const anchor of port.querySelectorAll<HTMLElement>("[data-view-anchor-id]")) {
    const row = Number(anchor.getAttribute("data-view-anchor-index"));
    if (Number.isFinite(row)) {
      mounted.firstRow = Math.min(mounted.firstRow, row);
      mounted.lastRow = Math.max(mounted.lastRow, row);
    }
    const id = anchor.getAttribute("data-view-anchor-id") ?? "";
    mounted.entries.set(id, anchor);
    for (const member of (anchor.getAttribute("data-view-anchor-members") ?? "").split(",")) {
      if (member !== "") mounted.folds.set(member, anchor);
    }
  }
  for (const row of port.querySelectorAll<HTMLElement>("[data-item-id]")) {
    mounted.rows.set(row.getAttribute("data-item-id") ?? "", row);
  }
  return mounted;
}

type HighlightRegistry = { set(name: string, highlight: unknown): void; delete(name: string): void };
type HighlightView = Window & {
  CSS?: { highlights?: HighlightRegistry };
  Highlight?: new (...ranges: Range[]) => unknown;
};

// The window a transcript renders into: a popped-out session has its own
// document, and only that document's registry paints there.
function viewOf(port: HTMLElement | null): HighlightView | null {
  return (port?.ownerDocument.defaultView as HighlightView | null | undefined) ?? null;
}

function highlightRegistry(view: HighlightView | null): HighlightRegistry | null {
  return view?.Highlight === undefined ? null : (view.CSS?.highlights ?? null);
}

// An entry's text as Find matches it - lowercased, whitespace collapsed, what
// is hidden from readers left out - with, for each code unit, the DOM node
// and offset it came from. Lowercasing can change length ("İ" becomes two
// units) and a phrase can span elements (a colour run, a code block's line),
// so only this mapping says where a match sits on screen.
interface ReadText {
  text: string;
  nodes: Node[];
  nodeOf: number[];
  offsetOf: number[];
  endOffsetOf: number[];
}

// Whether text inside `element` runs on from the text beside it, as formatting
// within a sentence does. Anything else - a paragraph, a list item, a code
// block's line - starts and ends its own words.
function runsOn(element: Element, known: Map<Element, boolean>): boolean {
  let inline = known.get(element);
  if (inline === undefined) {
    const display = (element.ownerDocument.defaultView ?? window).getComputedStyle(element).display;
    inline = display.startsWith("inline") || display === "contents";
    known.set(element, inline);
  }
  return inline;
}

function readText(element: HTMLElement): ReadText {
  const read: ReadText = { text: "", nodes: [], nodeOf: [], offsetOf: [], endOffsetOf: [] };
  let original = "";
  const put = (unit: string, node: number, offset: number, length = 1) => {
    read.text += unit;
    read.nodeOf.push(node);
    read.offsetOf.push(offset);
    read.endOffsetOf.push(offset + length);
  };
  const known = new Map<Element, boolean>();
  // Set on entering a block or passing a line break since the last text.
  let broken = false;
  let mappedLabel: Element | null = null;
  const walker = element.ownerDocument.createTreeWalker(element, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT, {
    acceptNode: (node) =>
      node.parentNode === mappedLabel ||
      (node.nodeType === Node.ELEMENT_NODE && (node as Element).getAttribute("aria-hidden") === "true")
        ? NodeFilter.FILTER_REJECT
        : NodeFilter.FILTER_ACCEPT,
  });
  for (let node = walker.nextNode(); node !== null; node = walker.nextNode()) {
    let value = node.nodeValue ?? "";
    // By node type, not class: another window's elements are another realm's.
    if (node.nodeType === Node.ELEMENT_NODE) {
      const inner = node as Element;
      if (inner.tagName === "BR" || !runsOn(inner, known)) broken = true;
      const host = inner.getAttribute("data-entity-host");
      if (host === null) continue;
      // Named bare IDs and generated Markdown labels stand in for their source.
      const source = host || inner.getAttribute("data-find-source");
      if (source === null) continue;
      value = source;
      const words = inner.textContent;
      if (!words || words === value) continue;
      mappedLabel = inner;
      if (!value) continue;
    }
    const previous = read.nodes.at(-1);
    const index = read.nodes.push(node) - 1;
    // Leaving a block separates words too: the blocks the previous text sat
    // in that this text does not.
    for (
      let left = previous?.parentElement;
      !broken && left != null && left !== element && !left.contains(node);
      left = left.parentElement
    ) {
      if (!runsOn(left, known)) broken = true;
    }
    if (broken && previous !== undefined && !read.text.endsWith(" ")) {
      put(" ", index, 0);
      original += " ";
    }
    broken = false;
    // Every character of the original ID points to the whole displayed label.
    const labelEnd = node === mappedLabel ? node.childNodes.length : 0;
    let offset = 0;
    for (const char of value) {
      if (/\s/.test(char)) {
        if (!read.text.endsWith(" ")) {
          put(" ", index, offset);
          original += " ";
        }
      } else {
        original += char;
        const lowered = char.toLowerCase();
        for (let unit = 0; unit < lowered.length; unit += 1) {
          put(lowered.charAt(unit), index, labelEnd ? 0 : offset, labelEnd || char.length);
        }
      }
      offset += char.length;
    }
  }
  // The final sigma depends on the surrounding word, including text in other
  // nodes. Per-character lowercasing above supplies offsets, not search text.
  read.text = original.toLowerCase();
  return read;
}

function rangesIn(element: HTMLElement, needle: string, budget: number): Range[] {
  const ranges: Range[] = [];
  const read = readText(element);
  for (
    let at = read.text.indexOf(needle);
    at >= 0 && ranges.length < budget;
    at = read.text.indexOf(needle, at + needle.length)
  ) {
    const last = at + needle.length - 1;
    const start = read.nodes[read.nodeOf[at] ?? -1];
    const end = read.nodes[read.nodeOf[last] ?? -1];
    if (start === undefined || end === undefined) continue;
    // Repeated fragments of one ID can point to the same visible label.
    if (start === end && start.nodeType === Node.ELEMENT_NODE && ranges.at(-1)?.startContainer === start) continue;
    const range = element.ownerDocument.createRange();
    range.setStart(start, read.offsetOf[at] ?? 0);
    range.setEnd(end, read.endOffsetOf[last] ?? 0);
    ranges.push(range);
  }
  return ranges;
}

// Highlight names are document-wide, so each transcript's ranges are kept
// apart here and a document's registrations hold the union of its
// transcripts': marking or clearing one leaves another's words painted.
const painted = new Map<HTMLElement, { all: Range[]; current: Range[] }>();

function register(view: HighlightView, registry: HighlightRegistry): void {
  const Painted = view.Highlight;
  if (Painted === undefined) return;
  const all: Range[] = [];
  const current: Range[] = [];
  for (const [port, ranges] of painted) {
    // A transcript that left its document takes its ranges with it.
    if (!port.isConnected) painted.delete(port);
    else if (port.ownerDocument.defaultView === view) {
      all.push(...ranges.all);
      current.push(...ranges.current);
    }
  }
  if (all.length > 0) registry.set(HIGHLIGHT_ALL, new Painted(...all));
  else registry.delete(HIGHLIGHT_ALL);
  if (current.length > 0) registry.set(HIGHLIGHT_CURRENT, new Painted(...current));
  else registry.delete(HIGHLIGHT_CURRENT);
}

interface MarkedTranscript {
  /** The current hit's entry, when mounted. */
  current: HTMLElement | null;
  /** Where the current hit's first matched word sits, with or without painting. */
  focus: Range | null;
}

/** Marks the mounted hits and returns where the current one is. `needle` is
 * the shared find needle; an empty one clears every mark. */
export function markTranscript(
  port: HTMLElement | null,
  hits: readonly FindHit[],
  currentKey: string | null,
  needle: string,
): MarkedTranscript {
  const view = viewOf(port);
  const registry = highlightRegistry(view);
  // A conversation with no mounted transcript has nothing of its own to mark
  // or clean: falling back to the document would take another open
  // conversation's current mark away.
  const scope: ParentNode | null = port;
  let current: HTMLElement | null = null;
  const all: Range[] = [];
  const mine: Range[] = [];
  let focus: Range | null = null;
  if (port && needle !== "") {
    const mounted = readMounted(port);
    // A folded run's members share their leader's one anchor; read its text
    // once, not once per member that matches inside it.
    const markedKeys = new Set<string>();
    const markHit = (hit: FindHit): HTMLElement | null => {
      // Hits far outside the mounted window cost nothing.
      if (hit.rowIndex < mounted.firstRow || hit.rowIndex > mounted.lastRow) return null;
      // A call inside a folded run has no anchor of its own: the run's anchor
      // lists it as a member. Once Find opens the run the call's own row is
      // what holds the words, and it is preferred over the anchor around it.
      const entry =
        mounted.entries.get(hit.key) ??
        mounted.rows.get(hit.itemId) ??
        mounted.folds.get(hit.key) ??
        mounted.folds.get(hit.itemId);
      if (entry === undefined) return null;
      if (markedKeys.has(hit.key)) return entry;
      markedKeys.add(hit.key);
      const isCurrent = hit.key === currentKey;
      if (!registry && !isCurrent) return entry;
      // A row also carries chrome - a speaker and time, a thought's
      // "Thought · ~N tokens" heading; only what it says is searched, so only
      // those regions are painted and scrolled to. A redacted thought says
      // two things (its neutral label and its unfolded body), so every marked
      // region is read, in DOM order.
      const bodies = entry.querySelectorAll<HTMLElement>(`[${FIND_BODY_ATTRIBUTE}]`);
      const regions = bodies.length > 0 ? Array.from(bodies) : [entry];
      const found: Range[] = [];
      for (const region of regions) {
        const budget = registry ? MAX_RANGES - all.length - mine.length - found.length : 1;
        if (budget <= 0) break;
        found.push(...rangesIn(region, needle, budget));
        if (!registry && found.length > 0) break;
      }
      if (isCurrent) focus = found[0] ?? null;
      if (registry) (isCurrent ? mine : all).push(...found);
      return entry;
    };
    // Paint the current hit first: preceding hits must not spend its focus
    // range when the mounted transcript reaches the painting ceiling.
    const currentHit = hits.find((hit) => hit.key === currentKey);
    if (currentHit) current = markHit(currentHit);
    for (const hit of hits) {
      if (hit !== currentHit) markHit(hit);
    }
  }
  for (const marked of scope?.querySelectorAll(`[${FIND_CURRENT_ATTRIBUTE}]`) ?? []) {
    if (marked !== current) marked.removeAttribute(FIND_CURRENT_ATTRIBUTE);
  }
  current?.setAttribute(FIND_CURRENT_ATTRIBUTE, "");
  if (registry && port) {
    if (all.length > 0 || mine.length > 0) painted.set(port, { all, current: mine });
    else painted.delete(port);
    if (view) register(view, registry);
  }
  return { current, focus };
}

/** Where the scroll port should sit so the current hit reads comfortably: a
 * third of the way down, or untouched when it is already well in view. Null
 * means leave the port alone. */
function scrollTopRevealing(port: HTMLElement, target: DOMRect): number | null {
  const view = port.getBoundingClientRect();
  if (view.height <= 0) return null;
  const top = target.top - view.top;
  const bottom = target.bottom - view.top;
  if (top >= view.height * 0.1 && bottom <= view.height * 0.8) return null;
  return Math.max(0, port.scrollTop + top - view.height * 0.3);
}

/** Where the scroll port should sit for a landing on `target`, or null to
 * leave it alone: the match a third of the way down when it is not already
 * well in view, and in every case measurably off the live end. A reader
 * within the end threshold is still at the end to the virtual list, which
 * follows appended output there whatever the scroll owner has been told; one
 * who chose a place to read has to be off the end for later output to leave
 * them on it. */
export function landingScrollTop(port: HTMLElement, target: DOMRect): number | null {
  const end = port.scrollHeight - port.clientHeight;
  const reveal = scrollTopRevealing(port, target);
  const offEnd = end - 2 * AT_BOTTOM_THRESHOLD_PX;
  // With too little to scroll the whole conversation is on screen and there
  // is no end to step off; the scroll owner's own hold keeps the reader there.
  const atEnd = offEnd >= 0 && end - Math.min(reveal ?? port.scrollTop, end) <= AT_BOTTOM_THRESHOLD_PX;
  const top = atEnd ? offEnd : reveal;
  return top === port.scrollTop ? null : top;
}
