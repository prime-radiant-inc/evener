// Shared session-order vocabulary and comparator for the sidebar: the
// Projects/Hosts session toggle, the Live section order toggle, and
// Settings -> Appearance all read the same two choices. "createdAt" puts
// newest-created sessions first; "lastActivity" puts the most recently
// active sessions (updated_at, falling back to created_at) first.
import type { NavigationSessionSummary } from "@evener/appwire-client";
import { hubTime } from "@evener/appwire-client/state/navigation";
import type { ProjectSessionOrderPref } from "../stores/prefs";
import type { RadioGroupOption } from "../widgets";

export const SESSION_ORDER_OPTIONS: RadioGroupOption[] = [
  { value: "createdAt", label: "Newest created" },
  { value: "lastActivity", label: "Recent activity" },
];

type OrderableSession = NavigationSessionSummary & { row_id?: string };

function sessionOrderStamp(row: OrderableSession, mode: ProjectSessionOrderPref): number | undefined {
  // Recent activity measures a row by when it was last worked on, falling
  // back to its creation time when the hub sent no update time; newest-created
  // order is the mirror image. A hub that predates creation times keeps its
  // rows ordered by whatever stamp it does send.
  const stamp =
    mode === "lastActivity"
      ? (hubTime(row.updated_at) ?? hubTime(row.created_at))
      : (hubTime(row.created_at) ?? hubTime(row.updated_at));
  return stamp ?? undefined;
}

/** Newest first, with rows that carry no readable stamp last. */
function newestFirst(a: number | undefined, b: number | undefined): number {
  if (a === b) return 0;
  if (a === undefined) return 1;
  if (b === undefined) return -1;
  return b - a;
}

/** Orders sessions under the reader's chosen order. Projects match the hub's
 * project session comparator and break a final tie by row_id; Live passes
 * "ref" so the rendered band order and liveCycleRefs agree. A live Project
 * Manager leads its section ahead of the date and undated comparisons; past,
 * ended and global Managers keep the ordinary order. Rows that carry no
 * readable stamp form one class at the end; two of them keep their input
 * order, and treating a row with one timestamped neighbour as equal to both
 * would make the comparator non-transitive. */
export function compareSessionsByOrder(
  a: OrderableSession,
  b: OrderableSession,
  mode: ProjectSessionOrderPref = "createdAt",
  tieBreak: "row_id" | "ref" = "row_id",
): number {
  const aLead = isLiveProjectManager(a);
  const bLead = isLiveProjectManager(b);
  if (aLead !== bLead) return aLead ? -1 : 1;
  const at = sessionOrderStamp(a, mode);
  const bt = sessionOrderStamp(b, mode);
  if (at === undefined && bt === undefined) return 0;
  const stamp = newestFirst(at, bt);
  if (stamp !== 0) return stamp;
  const created = newestFirst(sessionOrderStamp(a, "createdAt"), sessionOrderStamp(b, "createdAt"));
  if (created !== 0) return created;
  const foldedTitle = a.title.localeCompare(b.title, undefined, { sensitivity: "base" });
  if (foldedTitle !== 0) return foldedTitle;
  if (a.title !== b.title) return a.title < b.title ? -1 : 1;
  const aKey = tieBreak === "ref" ? a.ref : (a.row_id ?? a.ref);
  const bKey = tieBreak === "ref" ? b.ref : (b.row_id ?? b.ref);
  return aKey.localeCompare(bKey);
}

/** Only a running Project Manager takes section priority: ended and past rows
 * are not live, and a global Manager is not a project_manager. */
function isLiveProjectManager(row: OrderableSession): boolean {
  return row.live === true && row.manager === true && row.project_manager === true;
}
