// Pure-builder tests for the watch row model and the watch-string vocabulary.
// These pin the exact facts/meta shapes the brief specifies, built only from
// real wire fields (never a fabricated instant, name, or count).

import type { EvenerWatchInfo, SessionWatch } from "@evener/appwire-client";
import {
  buildWatchRows,
  formatClockTime,
  watchFacts,
  watchIsScheduled,
  watchMeta,
  watchName,
  watchRowID,
} from "@evener/appwire-client";
import { describe, expect, test } from "vitest";
import { watchCadenceLabel, watchDurationLabel } from "./RailRow";

// Pinned clock: every duration assertion measures against this instant.
const NOW = Date.parse("2026-08-05T15:00:12.000Z");
const CREATED = "2026-08-05T12:48:00Z";

function watch(overrides: Partial<EvenerWatchInfo> = {}): SessionWatch {
  const info: EvenerWatchInfo = {
    id: "watch_1",
    source: "sess_root",
    deliveries: 0,
    createdAt: CREATED,
    active: true,
    ...overrides,
  };
  return {
    ownerRef: "ref_root",
    sourceRef: "ref_root",
    receiverRef: "ref_root",
    state: info.active ? "armed" : "ended",
    watch: info,
  };
}

// armedLabel projects CREATED->NOW through the same helper the panel uses, so
// these assertions never hardcode a timezone-dependent string.
function armedLabel(createdAt = CREATED): string {
  return `${watchDurationLabel((NOW - Date.parse(createdAt)) / 1000)}`;
}

function clock(iso: string): string {
  return formatClockTime(iso) ?? "";
}

describe("watchRowID", () => {
  test("namespaces the watch id so expansion keys never collide with tree rows", () => {
    expect(watchRowID("ref_root", "watch_ab12")).toBe(`watch:${JSON.stringify(["ref_root", "watch_ab12"])}`);
    expect(watchRowID("ref_root", "watch_ab12")).not.toBe("watch_ab12");
  });
});

describe("buildWatchRows", () => {
  test("produces one top-level, default-open row per watch, in wire order", () => {
    const rows = buildWatchRows([watch({ id: "watch_a", note: "First" }), watch({ id: "watch_b", note: "Second" })]);
    expect(rows.map((row) => row.kind)).toEqual(["watch", "watch"]);
    expect(rows.map((row) => row.id)).toEqual([watchRowID("ref_root", "watch_a"), watchRowID("ref_root", "watch_b")]);
    expect(rows.every((row) => row.level === 1)).toBe(true);
    expect(rows.every((row) => row.defaultDetailOpen)).toBe(true);
  });

  test("an absent list is exactly an empty list", () => {
    expect(buildWatchRows(undefined)).toEqual([]);
    expect(buildWatchRows([])).toEqual([]);
  });
});

describe("watchName", () => {
  test("prefers the trimmed note", () => {
    expect(watchName(watch({ note: "  Poll the queue depth  " }))).toBe("Poll the queue depth");
  });

  test("falls back to the id the same way the rail's watch row does when the note is absent or blank", () => {
    expect(watchName(watch({ note: undefined, id: "watch_abc" }))).toBe("watch_abc");
    expect(watchName(watch({ note: "   ", id: "watch_abc" }))).toBe("watch_abc");
  });
});

describe("watchMeta", () => {
  test("scheduled with deliveries carries the armed state, cadence, and delivery count", () => {
    const w = watch({ cadence: [{ kind: "every", seconds: 600 }], deliveries: 3 });
    expect(watchMeta(w)).toBe("armed · every 10m · 3 deliveries");
  });

  test("scheduled with no deliveries carries the armed state", () => {
    const w = watch({ cadence: [{ kind: "every", seconds: 600 }], deliveries: 0, active: true });
    expect(watchMeta(w)).toBe("armed · every 10m");
    expect(watchMeta({ ...w, state: "ended", watch: { ...w.watch, active: false } })).toBe("ended · every 10m");
  });

  test("a single delivery is singular", () => {
    const w = watch({ cadence: [{ kind: "every", seconds: 600 }], deliveries: 1 });
    expect(watchMeta(w)).toBe("armed · every 10m · 1 delivery");
  });

  test("a spent watch keeps its count and says it ended", () => {
    // A one-shot whose teardown is pending arrives as active:false with the
    // delivery it already made. The count alone would read exactly like a watch
    // still waiting, which is the one thing the collapsed line must not do.
    const w = watch({ cadence: [{ kind: "after", seconds: 600 }], deliveries: 1, active: false });
    expect(watchMeta(w)).toBe("ended · after 10m · 1 delivery");
  });

  test("an ended watch names its end reason beside its historical count", () => {
    const w = watch({
      cadence: [{ kind: "every", seconds: 600 }],
      deliveries: 3,
      active: false,
      endReason: "cleared",
    });
    const meta = watchMeta(w);
    // The collapsed meta slot truncates the right end; the state and its
    // reason must lead so they stay visible at any width.
    expect(meta.startsWith("ended: cleared")).toBe(true);
    expect(meta).toContain("ended");
    expect(meta).toContain("cleared");
    expect(meta).toContain("3 deliveries");
    expect(meta).not.toMatch(/\barmed\b/);
    const facts = watchFacts(w, NOW);
    expect(facts).toContain("ended");
    expect(facts).toContain("cleared");
    expect(facts).toContain("3 deliveries");
  });

  test("output watches read on output plus armed state", () => {
    const w = watch({ outputMatch: "/DONE/", cadence: [{ kind: "output" }], active: true });
    expect(watchMeta(w)).toBe("armed · on output");
    expect(watchMeta({ ...w, state: "ended", watch: { ...w.watch, active: false } })).toBe("ended · on output");
  });

  test("event watches read on events plus armed state", () => {
    const w = watch({ events: ["job.completed"], cadence: [{ kind: "events" }], active: true });
    expect(watchMeta(w)).toBe("armed · on events");
  });

  test("an event watch's throttle and filter ride along with the event condition", () => {
    const w = watch({
      events: ["job.completed"],
      cadence: [{ kind: "events", every: 3, filter: "status=error" }],
      active: true,
    });
    // Without the cadence detail this reads as if it fires on every match.
    expect(watchMeta(w)).toBe("armed · on events every 3 where status=error");
  });

  test("a watch with an output match and a clock cadence names both", () => {
    const w = watch({
      target: "job_ab12",
      outputMatch: "/DONE/",
      cadence: [{ kind: "output" }, { kind: "progress", seconds: 10 }],
      active: true,
    });
    // Collapsing to watchKind's first condition used to drop the cadence here,
    // reporting an output-only watch for one that also fires every 10s.
    expect(watchMeta(w)).toBe("armed · on output · every 10s");
  });

  test("a watch carrying both an output match and an event trigger names both conditions", () => {
    // watchKind classifies a multi-trigger watch as a single kind, so an
    // output+event watch used to report only "on output" while watchFacts and
    // the rail's watchGloss both named the event trigger too.
    const w = watch({
      target: "job_ab12",
      outputMatch: "/DONE/",
      events: ["job.completed"],
      cadence: [{ kind: "output" }, { kind: "events" }],
      active: true,
    });
    expect(watchMeta(w)).toBe("armed · on output · on events");
  });

  test("a clock cadence with a derived next fire renders it with a tilde", () => {
    const w = watch({
      cadence: [{ kind: "every", seconds: 600, derivedNextFireAt: "2026-08-05T15:04:12Z" }],
      deliveries: 0,
    });
    // 15:04:12 minus the pinned NOW (15:00:12) is four minutes, worded with "~".
    expect(watchMeta(w, NOW)).toBe("armed · every 10m · next ~4m");
  });

  test("an output or event watch renders no next fire even when the field is present", () => {
    const output = watch({
      outputMatch: "/x/",
      cadence: [{ kind: "output", derivedNextFireAt: "2026-08-05T15:04:12Z" }],
    });
    const event = watch({
      events: ["a"],
      cadence: [{ kind: "events", derivedNextFireAt: "2026-08-05T15:04:12Z" }],
    });
    for (const label of [watchMeta(output, NOW), watchMeta(event, NOW)]) {
      expect(label).not.toMatch(/\bnext\b/i);
      expect(label).not.toContain("~");
    }
  });

  test("a clock cadence with no derivable instant renders nothing misleading", () => {
    const w = watch({ cadence: [{ kind: "every", seconds: 600 }], deliveries: 0 });
    expect(watchMeta(w, NOW)).toBe("armed · every 10m");
  });

  test("a derived instant already in the past renders no next fire", () => {
    const w = watch({
      cadence: [{ kind: "every", seconds: 600, derivedNextFireAt: "2026-08-05T14:00:00Z" }],
      deliveries: 0,
    });
    expect(watchMeta(w, NOW)).toBe("armed · every 10m");
  });

  test("a cadence kind this build does not know still names its trigger", () => {
    const w = watch({
      cadence: [{ kind: "solar_flare", derivedNextFireAt: "2026-08-05T15:04:12Z" }],
      deliveries: 0,
    });
    // The kind is named through the label's own fallback, and it gets no
    // countdown even though the wire carried an instant: only the recognized
    // clock kinds derive a next fire.
    expect(watchMeta(w, NOW)).toBe("armed · solar_flare");
  });
});

describe("watchFacts", () => {
  test("scheduled with deliveries states cadence, armed age, count, and the newest instant", () => {
    const w = watch({
      cadence: [{ kind: "every", seconds: 600 }],
      deliveries: 3,
      deliveryTimes: ["2026-08-05T14:50:00Z", "2026-08-05T14:58:00Z"],
    });
    expect(watchFacts(w, NOW)).toBe(
      `Fires every 10m · armed ${armedLabel()} ago · 3 deliveries · last at ${clock("2026-08-05T14:58:00Z")}`,
    );
  });

  test("scheduled with no deliveries says so instead of inventing a last instant", () => {
    const w = watch({ cadence: [{ kind: "after", seconds: 300 }], deliveries: 0 });
    expect(watchFacts(w, NOW)).toBe(
      `Fires ${watchCadenceLabel({ kind: "after", seconds: 300 })} · armed ${armedLabel()} ago · no deliveries yet`,
    );
  });

  test("a single delivery is singular", () => {
    const w = watch({ cadence: [{ kind: "every", seconds: 600 }], deliveries: 1 });
    expect(watchFacts(w, NOW)).toBe(`Fires every 10m · armed ${armedLabel()} ago · 1 delivery`);
  });

  test("a cadence kind this build does not know still gets a fires segment", () => {
    const w = watch({ cadence: [{ kind: "solar_flare" }], deliveries: 0 });
    expect(watchFacts(w, NOW)).toBe(`Fires solar_flare · armed ${armedLabel()} ago · no deliveries yet`);
  });

  test("output watches name the target and the match", () => {
    const w = watch({
      target: "job_ab12cd",
      outputMatch: "/DONE/",
      cadence: [{ kind: "output" }],
      deliveries: 0,
    });
    expect(watchFacts(w, NOW)).toBe(
      `Waiting on job_ab12cd, matching /DONE/ · armed ${armedLabel()} ago · no deliveries yet`,
    );
  });

  test("output watches with deliveries report the count", () => {
    const w = watch({
      target: "job_ab12cd",
      outputMatch: "/DONE/",
      cadence: [{ kind: "output" }],
      deliveries: 4,
      deliveryTimes: ["2026-08-05T14:58:00Z"],
    });
    expect(watchFacts(w, NOW)).toBe(
      `Waiting on job_ab12cd, matching /DONE/ · armed ${armedLabel()} ago · 4 deliveries`,
    );
  });

  test("event watches join the watched event names", () => {
    const w = watch({
      events: ["job.completed", "job.failed"],
      cadence: [{ kind: "events" }],
      deliveries: 2,
    });
    expect(watchFacts(w, NOW)).toBe(`Waiting on job.completed, job.failed · armed ${armedLabel()} ago · 2 deliveries`);
  });

  test("an event watch's throttle and filter do not read as firing on every match", () => {
    const w = watch({
      events: ["job.completed"],
      cadence: [{ kind: "events", every: 3, filter: "status=error" }],
      deliveries: 0,
    });
    expect(watchFacts(w, NOW)).toBe(
      `Waiting on job.completed every 3 where status=error · armed ${armedLabel()} ago · no deliveries yet`,
    );
  });

  test("a wildcard event watch reads as session events", () => {
    const w = watch({ wildcardEvents: true, events: [], cadence: [{ kind: "events" }], deliveries: 0 });
    expect(watchFacts(w, NOW)).toBe(`Waiting on session events · armed ${armedLabel()} ago · no deliveries yet`);
  });

  test("a multi-trigger watch states every configured condition, not only its first", () => {
    const w = watch({
      target: "job_ab12",
      outputMatch: "/DONE/",
      cadence: [{ kind: "output" }, { kind: "progress", seconds: 10 }],
      deliveries: 0,
    });
    expect(watchFacts(w, NOW)).toBe(
      `Waiting on job_ab12, matching /DONE/ · Fires every 10s · armed ${armedLabel()} ago · no deliveries yet`,
    );
  });

  test("never overstates an inactive watch as armed", () => {
    const w = watch({ cadence: [{ kind: "every", seconds: 600 }], deliveries: 1, active: false });
    expect(watchFacts(w, NOW)).toBe("Fires every 10m · ended · 1 delivery");
  });

  test("an armed watch whose age cannot be computed still reads as armed", () => {
    // createdAt can arrive unparseable; the facts sentence must never drop the
    // one segment that reports the watch's armed state.
    const w = watch({ cadence: [{ kind: "every", seconds: 600 }], deliveries: 0, createdAt: "not-a-time" });
    expect(watchFacts(w, NOW)).toBe("Fires every 10m · armed · no deliveries yet");
    expect(watchFacts({ ...w, state: "ended", watch: { ...w.watch, active: false } }, NOW)).toBe(
      "Fires every 10m · ended · no deliveries yet",
    );
  });
});

describe("watchIsScheduled", () => {
  test("is true only for clock-driven watches", () => {
    expect(watchIsScheduled(watch({ cadence: [{ kind: "every", seconds: 600 }] }))).toBe(true);
    expect(watchIsScheduled(watch({ cadence: [{ kind: "after", seconds: 60 }] }))).toBe(true);
    expect(watchIsScheduled(watch({ cadence: [{ kind: "progress", seconds: 30 }] }))).toBe(true);
    expect(watchIsScheduled(watch({ outputMatch: "/x/", cadence: [{ kind: "output" }] }))).toBe(false);
    expect(watchIsScheduled(watch({ events: ["a"], cadence: [{ kind: "events" }] }))).toBe(false);
  });

  test("a watch that also has a clock cadence is scheduled even with an output condition", () => {
    // This is the case the no-schedule line is false for: it has a real period
    // and a real timeline, so it must not claim there is no schedule to draw.
    expect(
      watchIsScheduled(watch({ outputMatch: "/x/", cadence: [{ kind: "output" }, { kind: "every", seconds: 600 }] })),
    ).toBe(true);
    expect(
      watchIsScheduled(watch({ events: ["a"], cadence: [{ kind: "events" }, { kind: "after", seconds: 60 }] })),
    ).toBe(true);
  });

  test("a watch with no clock cadence has no schedule, even with no condition at all", () => {
    // An empty watch, and an event watch whose events list is empty with no
    // wildcard, both fell through to watchKind's "scheduled" default - a
    // schedule that does not exist. Before the fix watchIsScheduled returned
    // true for both, so the detail mounted an empty timeline and skipped the
    // no-schedule line.
    expect(watchIsScheduled(watch())).toBe(false);
    expect(watchIsScheduled(watch({ events: [], cadence: [{ kind: "events" }] }))).toBe(false);
  });

  test("a cadence kind this build does not know still counts as a schedule", () => {
    // The watch's own wire row says it fires on something this build cannot
    // name or count down. Calling that "no schedule to draw here - this one
    // fires when the job or event it watches says so" would be a claim the wire
    // contradicts, so an unrecognized cadence counts as scheduled; the rows
    // above still name the kind, and nothing tries to derive an instant from it.
    expect(watchIsScheduled(watch({ cadence: [{ kind: "solar_flare" }] }))).toBe(true);
  });
});

describe("forbidden vocabulary", () => {
  test("no rendered watch string hedges with 'about', claims a countdown, or mentions drops", () => {
    const strings = [
      watchMeta(watch({ cadence: [{ kind: "every", seconds: 600 }], deliveries: 3 })),
      watchMeta(watch({ cadence: [{ kind: "every", seconds: 600, derivedNextFireAt: "2026-08-05T15:04:12Z" }] }), NOW),
      watchFacts(watch({ cadence: [{ kind: "every", seconds: 600 }], deliveries: 3 }), NOW),
      watchFacts(watch({ outputMatch: "/x/", target: "j", cadence: [{ kind: "output" }], deliveries: 0 }), NOW),
      watchFacts(watch({ events: ["a"], cadence: [{ kind: "events" }], deliveries: 0 }), NOW),
    ].join("\n");
    expect(strings).not.toMatch(/dropped/i);
    expect(strings).not.toMatch(/all delivered/i);
    expect(strings).not.toMatch(/countdown/i);
    expect(strings).not.toMatch(/\babout\b/i);
  });
});
