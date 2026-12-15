// Live's bands on the rail: Needs you, Working, Waiting, Idle. Needs you,
// Working and Idle are the shared attention model's bands (liveBands in
// @evener/appwire-client), so the rail and the phone Board agree on who
// needs you; Waiting is the rail's own fourth band, split out of the shared
// model's Working band, holding the rests something will wake - the class
// itself stays the shared model's waiting class, and the rail keeps no
// promotion rule of its own. Everything that reads Live's order - the
// rendered tree, Alt-arrow cycling and the reveal path - reads it from here
// (RAIL_BAND_ORDER), so the keyboard walks the rows in the order they show.
//
// The rail also differs from the shared model so that no row the hub lists
// in Live goes missing: a row the shared model bands nowhere (its host is
// offline, it has ended, or it has not loaded) rests at the end of Idle
// rather than dropping out of Live.
//
// The needs-you section's rows join as the hub sends them, archived ones
// included: the hub's tier never decays with age, and Next needs you walks
// these rows. The header's chip is a second number: it is the hub's attention
// summary, which files a failed session under its own error count while the
// tier lists it in this band. A failed session therefore shows here without
// adding to the chip — it is a failure the reader can see in the band, not a
// session waiting on them.
import { LOCAL_HOST, type NavigationSessionSummary, type Source } from "@evener/appwire-client";
import {
  type Band,
  type BoardState,
  type ClassifiedRow,
  hostLabeler,
  liveBands,
  rowClassifier,
  usualPlace,
} from "@evener/appwire-client/state/navigation";
import type { ProjectSessionOrderPref } from "../../stores/prefs";
import { compareSessionsByOrder } from "../sessionOrder";
import {
  type BandRailNode,
  cachedBandNode,
  liveSessionNode,
  type OverflowRailNode,
  type RailBand,
  type RailNode,
  type RailSession,
  sectionOverflowNode,
} from "./railNodes";

export interface RailLiveRow<Row extends NavigationSessionSummary = RailSession> {
  session: Row;
  /** The attention class the row's band and why line are read from. */
  state: BoardState;
  /** Replies this browser has not read since it last opened the session. A
   * read signal, not a status: a row can need you with nothing new to read,
   * and can carry new replies that need nothing from you. */
  unseen?: boolean;
}

export type RailLiveBands<Row extends NavigationSessionSummary = RailSession> = Record<RailBand, RailLiveRow<Row>[]>;

/** Live's bands in the order the rail shows them: the shared model's three,
 * with its Working band split - the waiting rests become the Waiting band,
 * between work in flight and Idle. */
export const RAIL_BAND_ORDER: readonly RailBand[] = ["needsYou", "working", "waiting", "idle"];

/** Live's loaded rows, with the needs-you section's rows joined in, split
 * into the rail's bands. Every row of `live` lands in exactly one band. */
export function railLiveBands<Row extends NavigationSessionSummary>(
  live: readonly Row[],
  needsYou: readonly Row[],
  isSeen: (row: NavigationSessionSummary) => boolean = () => true,
  order: ProjectSessionOrderPref = "createdAt",
): RailLiveBands<Row> {
  // The two sections are read separately, so their copies of one session can
  // disagree. The needs-you section is the hub's attention read: while it
  // lists a session, its copy is the one shown, so the band, the header's
  // count and Next needs you always tell the same story, and an older Live
  // copy never hides a session that needs a person.
  const queued = new Map(needsYou.map((row) => [row.ref, row]));
  const current = live.map((row) => queued.get(row.ref) ?? row);
  const shared = liveBands<Row>(current, needsYou, isSeen);
  // The rail's one split of the shared model: Working keeps the work in
  // flight, and the waiting rests - the rests something will wake - park in
  // their own band after it. The class stays the shared model's; the rail
  // only parts the shared Working band by it.
  const toRailRow = ({ row, state, unseen }: ClassifiedRow<Row>): RailLiveRow<Row> => ({
    session: row,
    state,
    unseen,
  });
  const bands: RailLiveBands<Row> = {
    needsYou: shared.needsYou.map(toRailRow),
    working: shared.working.filter((row) => row.state !== "waiting").map(toRailRow),
    waiting: shared.working.filter((row) => row.state === "waiting").map(toRailRow),
    idle: shared.idle.map(toRailRow),
  };
  const placed = new Set(RAIL_BAND_ORDER.flatMap((band) => bands[band].map((row) => row.session.ref)));
  for (const row of current) if (!placed.has(row.ref)) bands.idle.push({ session: row, state: "shutDown" });
  for (const band of RAIL_BAND_ORDER) {
    bands[band].sort((a, b) => compareSessionsByOrder(a.session, b.session, order, "ref"));
  }
  return bands;
}

/** The one rule construction for row unread verdicts: the same classifier the
 * shared liveBands builds (its movedSinceSeen default is false), so a session
 * reads unread under a project or pin exactly as it does in a band. */
export function railUnreadClassifier(
  needsYou: readonly NavigationSessionSummary[],
  isSeen: (row: NavigationSessionSummary) => boolean,
): (row: NavigationSessionSummary) => ClassifiedRow<NavigationSessionSummary> {
  return rowClassifier(needsYou, isSeen, () => false);
}

/** The bands to show while the reader is mid-interaction with a row (a dialog
 * opened from it): every row `previous` showed keeps its band and place, with
 * its fresh facts, so the row - and the dialog and draft it owns - is not
 * torn down by moving to another band or by leaving the sections for a
 * moment. New rows join the band they belong to. */
export function holdLiveBands<Row extends NavigationSessionSummary>(
  previous: RailLiveBands<Row>,
  next: RailLiveBands<Row>,
): RailLiveBands<Row> {
  const fresh = new Map<string, RailLiveRow<Row>>();
  for (const band of RAIL_BAND_ORDER) for (const row of next[band]) fresh.set(row.session.ref, row);
  const shown = new Set<string>();
  const held: RailLiveBands<Row> = { needsYou: [], working: [], waiting: [], idle: [] };
  for (const band of RAIL_BAND_ORDER) {
    for (const row of previous[band]) {
      // A row the sections stopped supplying stays as it last was: the open
      // dialog may be its own, and it leaves when the hold releases.
      shown.add(row.session.ref);
      held[band].push(fresh.get(row.session.ref) ?? row);
    }
  }
  for (const band of RAIL_BAND_ORDER) {
    for (const row of next[band]) if (!shown.has(row.session.ref)) held[band].push(row);
  }
  return held;
}

/** Live's refs in the order the rail shows them, band by band. */
export function liveBandRefs(bands: RailLiveBands<NavigationSessionSummary>): string[] {
  return RAIL_BAND_ORDER.flatMap((band) => bands[band].map((row) => row.session.ref));
}

/** The refs the live-session chords walk: the order on screen, or nothing
 * while Live itself has yet to load, so a press demands Live's first page
 * instead of cycling the needs-you rows that happened to arrive first. */
export function liveCycleRefs(
  live: readonly NavigationSessionSummary[],
  needsYou: readonly NavigationSessionSummary[],
  liveUnloaded: boolean,
  order: ProjectSessionOrderPref = "createdAt",
): string[] {
  if (liveUnloaded && live.length === 0) return [];
  return liveBandRefs(railLiveBands(live, needsYou, () => true, order));
}

export function liveBandId(band: RailBand): string {
  return `liveband:${band}`;
}

/** The band fold that holds `ref`, or undefined when Live does not show it. */
export function liveBandFoldOf(bands: RailLiveBands<NavigationSessionSummary>, ref: string): string | undefined {
  const band = RAIL_BAND_ORDER.find((candidate) => bands[candidate].some((row) => row.session.ref === ref));
  return band === undefined ? undefined : liveBandId(band);
}

// The host a Live row is assumed to run on unless it says otherwise: this hub
// while any Live row runs here, else the host most of Live runs on. Undefined
// while Live sits on one host, where no row has anything to tell apart.
function assumedHost(sessions: readonly NavigationSessionSummary[]): string | undefined {
  const hosts = new Set(sessions.map((session) => session.host_id));
  if (hosts.size <= 1) return undefined;
  return hosts.has(LOCAL_HOST) ? LOCAL_HOST : usualPlace(sessions).host;
}

/** One tree branch per band that has rows. A row names its host only where
 * the reader could not guess it: Live spans hosts and the row is away from
 * the assumed one, or its host is offline.
 *
 * The Needs-you band is the one place Live claims to show a whole collection:
 * its rows join from the hub's tier, not from Live's pages (see the file
 * comment), so the sessions the tier's loaded pages leave behind ride inside
 * that band as its own "+N older" row. The fold that hides the rows it speaks
 * for puts it away with them. When no row of that tier's loaded pages draws
 * the band at all - every one of them is presenting as working - the row has
 * no fold to sit in, so it renders after the bands rather than disappearing
 * with a band that never existed. */
export function liveBandNodes(
  bands: RailLiveBands,
  sources: readonly Source[],
  isExpanded: (id: string, defaultExpanded: boolean) => boolean,
  needsYouOverflow?: { remaining: number; offset: number; limit: number },
): RailNode[] {
  // A settled last page leaves nothing behind it: no row to offer.
  const overflow = needsYouOverflow && needsYouOverflow.remaining > 0 ? needsYouOverflow : undefined;
  const all = RAIL_BAND_ORDER.flatMap((band) => bands[band]);
  const assumed = assumedHost(all.map((row) => row.session));
  const label = hostLabeler(sources);
  const offline = new Set(sources.filter((source) => !source.online).map((source) => source.id));
  const nodes: RailNode[] = RAIL_BAND_ORDER.flatMap((band) => {
    const rows = bands[band];
    if (rows.length === 0) return [];
    const id = liveBandId(band);
    const children: BandRailNode["children"] = rows.map(({ session, state, unseen }) => {
      const hostOffline = offline.has(session.host_id);
      const namesHost = hostOffline || (assumed !== undefined && session.host_id !== assumed);
      return liveSessionNode(
        session,
        state,
        unseen,
        namesHost ? { label: label(session.host_id), online: !hostOffline } : undefined,
      );
    });
    if (band === "needsYou" && overflow)
      children.push(...bandOverflowNodes(id, overflow.remaining, overflow.offset, overflow.limit));
    return [cachedBandNode(id, band, isExpanded(id, true), children)];
  });
  // The tier outgrew its loaded pages while none of them drew the band. This
  // row is the one that can end up beside Live's own page row with nothing
  // above it saying which list it pages, so it names the band it stands for.
  if (overflow && nodes.every((node) => node.kind !== "band" || node.band !== "needsYou"))
    nodes.push(
      ...bandOverflowNodes(liveBandId("needsYou"), overflow.remaining, overflow.offset, overflow.limit, "needsYou"),
    );
  return nodes;
}

// The one overflow row a band can hold, kept while the page state behind it
// holds, so an unchanged band keeps its node - and the row's memoized render.
// The slot is per band AND per scope: the same band renders this row twice,
// inside its fold and (when nothing draws the fold) after the bands, and the
// two rows must not trade a label. Not one slot per tuple: the numbers move as
// pages load, and a map keyed by them would keep every intermediate state.
const bandOverflowCache = new Map<string, OverflowRailNode[]>();
const bandOverflowKey = new Map<string, string>();
function bandOverflowNodes(
  bandID: string,
  remaining: number,
  offset: number,
  limit: number,
  scope?: Band,
): OverflowRailNode[] {
  const slot = `${bandID}|${scope ?? ""}`;
  const key = `${remaining}|${offset}|${limit}`;
  const cached = bandOverflowCache.get(slot);
  if (cached && bandOverflowKey.get(slot) === key) return cached;
  const nodes = sectionOverflowNode(bandID, "needs_you", remaining, offset, limit, scope);
  bandOverflowCache.set(slot, nodes);
  bandOverflowKey.set(slot, key);
  return nodes;
}
