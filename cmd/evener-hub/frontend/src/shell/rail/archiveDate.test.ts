import { describe, expect, test } from "vitest";
import { ARCHIVE_DATE_BUCKETS, archiveDateBucket, archiveDateDayKey, archivedSessionAnchor } from "./archiveDate";

// Local calendar instants: constructing them with local components keeps the
// assertions true in every timezone the test runs in.
function localTime(year: number, monthIndex: number, day: number, hour = 12): string {
  return new Date(year, monthIndex, day, hour, 0, 0, 0).toISOString();
}

function localInstant(year: number, monthIndex: number, day: number, hour = 12): number {
  return new Date(year, monthIndex, day, hour, 0, 0, 0).getTime();
}

describe("archived session date buckets", () => {
  test("emits buckets in fixed order, unknown last", () => {
    expect(ARCHIVE_DATE_BUCKETS).toEqual([
      "today",
      "yesterday",
      "thisWeek",
      "thisMonth",
      "lastMonth",
      "older",
      "unknown",
    ]);
  });

  test("classifies every local calendar boundary around a mid-month Wednesday", () => {
    // Wednesday, 16 December 2026 (local time): week started Sunday the 13th,
    // month started the 1st, previous month November.
    const now = localInstant(2026, 11, 16);
    const at = (value: string) => archiveDateBucket(value, now, 0);
    const justBefore = (year: number, monthIndex: number, day: number) =>
      new Date(localInstant(year, monthIndex, day, 0) - 1).toISOString();

    expect(at(localTime(2026, 11, 16, 0))).toBe("today");
    expect(at(justBefore(2026, 11, 16))).toBe("yesterday");
    expect(at(localTime(2026, 11, 15, 0))).toBe("yesterday");
    expect(at(justBefore(2026, 11, 15))).toBe("thisWeek");
    expect(at(localTime(2026, 11, 13, 0))).toBe("thisWeek"); // Sunday
    expect(at(justBefore(2026, 11, 13))).toBe("thisMonth");
    expect(at(localTime(2026, 11, 1, 0))).toBe("thisMonth");
    expect(at(justBefore(2026, 11, 1))).toBe("lastMonth");
    expect(at(localTime(2026, 10, 1, 0))).toBe("lastMonth"); // 1 November
    expect(at(justBefore(2026, 10, 1))).toBe("older");
    expect(at(localTime(2025, 0, 1))).toBe("older");
  });

  test("keeps today out of a Sunday-started week that crosses a month boundary", () => {
    // Wednesday, 2 December 2026: week started Sunday 29 November, which is
    // before the current month began, so late November dates are thisWeek.
    const wednesday = localInstant(2026, 11, 2);
    expect(archiveDateBucket(localTime(2026, 11, 2, 0), wednesday, 0)).toBe("today");
    expect(archiveDateBucket(localTime(2026, 11, 1, 0), wednesday, 0)).toBe("yesterday");
    expect(archiveDateBucket(localTime(2026, 10, 29, 0), wednesday, 0)).toBe("thisWeek");
    expect(archiveDateBucket(localTime(2026, 10, 28, 0), wednesday, 0)).toBe("lastMonth");

    // Sunday, 13 December 2026: the new week starts today, so yesterday is
    // yesterday rather than thisWeek and the prior week falls to the month.
    const sunday = localInstant(2026, 11, 13);
    expect(archiveDateBucket(localTime(2026, 11, 13, 0), sunday, 0)).toBe("today");
    expect(archiveDateBucket(localTime(2026, 11, 12, 0), sunday, 0)).toBe("yesterday");
    expect(archiveDateBucket(localTime(2026, 11, 6, 0), sunday, 0)).toBe("thisMonth");
  });

  test("follows the supplied locale week start", () => {
    // Sunday, 20 December 2026. A Monday-first locale puts Tuesday the 15th
    // in the week starting Monday the 14th; a Sunday-first locale puts it in
    // the previous week, still within December.
    const sunday = localInstant(2026, 11, 20);
    expect(archiveDateBucket(localTime(2026, 11, 14, 0), sunday, 1)).toBe("thisWeek");
    expect(archiveDateBucket(localTime(2026, 11, 15, 0), sunday, 1)).toBe("thisWeek");
    expect(archiveDateBucket(localTime(2026, 11, 15, 0), sunday, 0)).toBe("thisMonth");
    expect(archiveDateBucket(localTime(2026, 11, 13, 0), sunday, 1)).toBe("thisMonth");
  });

  test("buckets missing and unparseable timestamps as unknown", () => {
    const now = localInstant(2026, 11, 16);
    expect(archiveDateBucket(undefined, now)).toBe("unknown");
    expect(archiveDateBucket("", now)).toBe("unknown");
    expect(archiveDateBucket("not-a-time", now)).toBe("unknown");
  });

  test("anchors on updated_at and falls back to created_at", () => {
    expect(archivedSessionAnchor({ updated_at: "2026-12-16T20:00:00Z", created_at: "2026-01-01T00:00:00Z" })).toBe(
      "2026-12-16T20:00:00Z",
    );
    expect(archivedSessionAnchor({ created_at: "2026-01-01T00:00:00Z" })).toBe("2026-01-01T00:00:00Z");
    expect(archivedSessionAnchor({})).toBeUndefined();
  });

  test("day key tracks the local calendar date", () => {
    expect(archiveDateDayKey(localInstant(2026, 11, 16, 0))).toBe("2026-12-16");
    expect(archiveDateDayKey(localInstant(2026, 11, 16, 23))).toBe("2026-12-16");
  });
});
