import type { NavigationSessionSummary } from "@evener/appwire-client";

/** Where an archived session sits on the rail's local calendar. Fixed order,
 * oldest last; `unknown` only when the row carries no parseable timestamp. */
export type ArchiveDateBucket = "today" | "yesterday" | "thisWeek" | "thisMonth" | "lastMonth" | "older" | "unknown";

export const ARCHIVE_DATE_BUCKETS: readonly ArchiveDateBucket[] = [
  "today",
  "yesterday",
  "thisWeek",
  "thisMonth",
  "lastMonth",
  "older",
  "unknown",
];

/** The timestamp an archived row is bucketed by: last activity when known,
 * otherwise when it was created. */
export function archivedSessionAnchor(
  session: Pick<NavigationSessionSummary, "updated_at" | "created_at">,
): string | undefined {
  return session.updated_at ?? session.created_at;
}

function localDate(value: number | Date): Date {
  return value instanceof Date ? value : new Date(value);
}

let cachedLocaleWeekStart: number | undefined;

function localeWeekStartsOn(): number {
  if (cachedLocaleWeekStart !== undefined) return cachedLocaleWeekStart;
  let firstDay: number | undefined;
  try {
    type LocaleWithWeekInfo = Intl.Locale & {
      weekInfo?: { firstDay?: number };
      getWeekInfo?: () => { firstDay?: number };
    };
    const language = typeof navigator !== "undefined" && navigator.language ? navigator.language : "en-US";
    const locale = new Intl.Locale(language) as LocaleWithWeekInfo;
    firstDay = locale.getWeekInfo?.().firstDay ?? locale.weekInfo?.firstDay;
  } catch {
    firstDay = undefined;
  }
  // Intl's firstDay counts Monday=1 through Sunday=7; Date#getDay counts Sunday=0 through Saturday=6.
  cachedLocaleWeekStart = typeof firstDay === "number" ? firstDay % 7 : 0;
  return cachedLocaleWeekStart;
}

/** Buckets a timestamp against local calendar boundaries: today, yesterday,
 * the current week from the locale's first weekday, the current month, the
 * previous month, then older. Missing or unparseable timestamps land in
 * `unknown`. Local dates are built from year/month/day so DST shifts never
 * slide a boundary. */
export function archiveDateBucket(
  timestamp: string | undefined,
  now: number | Date = Date.now(),
  weekStartsOn = localeWeekStartsOn(),
): ArchiveDateBucket {
  if (timestamp === undefined || timestamp === "") return "unknown";
  const at = Date.parse(timestamp);
  if (Number.isNaN(at)) return "unknown";
  const current = localDate(now);
  const year = current.getFullYear();
  const month = current.getMonth();
  const day = current.getDate();
  const todayStart = new Date(year, month, day).getTime();
  const yesterdayStart = new Date(year, month, day - 1).getTime();
  const startDay = ((weekStartsOn % 7) + 7) % 7;
  const weekdayOffset = (current.getDay() - startDay + 7) % 7;
  const weekStart = new Date(year, month, day - weekdayOffset).getTime();
  const monthStart = new Date(year, month, 1).getTime();
  const previousMonthStart = new Date(year, month - 1, 1).getTime();
  if (at >= todayStart) return "today";
  if (at >= yesterdayStart) return "yesterday";
  if (at >= weekStart) return "thisWeek";
  if (at >= monthStart) return "thisMonth";
  if (at >= previousMonthStart) return "lastMonth";
  return "older";
}

/** A stable key for the local calendar day the folds are built against, so a
 * cached archived tree rebuilds when the day rolls over. */
export function archiveDateDayKey(now: number | Date = Date.now()): string {
  const current = localDate(now);
  return `${current.getFullYear()}-${current.getMonth() + 1}-${current.getDate()}`;
}

/** Local midnight of the calendar day containing `now`. Context providers use
 * this stable instant so consumers re-render when the day changes, not every
 * clock tick. */
export function archiveDateDayStart(now: number | Date = Date.now()): number {
  const current = localDate(now);
  return new Date(current.getFullYear(), current.getMonth(), current.getDate()).getTime();
}
