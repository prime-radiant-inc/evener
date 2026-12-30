// @vitest-environment jsdom

// job_watch tool descriptor tests (mockups 23-job-watch §A-D).
import type { ItemModel } from "@evener/appwire-client";
import { buildEntityView } from "@evener/appwire-client";
import { type ToolWireCall, toolWireStep } from "@evener/appwire-client/testing/toolWireFixtures";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, test } from "vitest";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { toolRendererFor } from "../toolRenderers";
import "../tools";
import "./jobWatch";
import { watchBody } from "./toolTestUtils";

type WatchArgs = Record<string, unknown> | "";

beforeEach(() => {
  resetWorkspaceStoreForTests();
});

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

function watchItem(args: WatchArgs, raw: unknown, output = ""): ItemModel {
  return item({
    toolName: "job_watch",
    argumentsJSON: typeof args === "string" ? args : JSON.stringify(args),
    raw,
    output,
  });
}

function rowControl(row: HTMLElement): HTMLElement {
  const summary = row.querySelector("summary");
  if (!(summary instanceof HTMLElement)) throw new Error("job-watch row has no disclosure summary");
  return summary;
}

// The hero timer note from the live session in the mockups.
const TIMER_NOTE =
  "Check CI34049074976 current published ec738c514a35b604338c5346f98b661d62910623 PR822 and fresh RoboRev. " +
  "Lastcomment1f935 boundaryfindingfixedec738. USER says job-shell fuzz failure belongs separate PR; no agent edits; " +
  "diagnosis retained. Task41 only CI/review monitoring remaining, no full local tests/races.";

const TIMER_RAW = {
  watch_id: "watch_034KEfjYFbfoUaPeHJcLXY",
  source: "self",
  watching: true,
  after_seconds: 300,
  note: TIMER_NOTE,
  replaced_existing: false,
  fired: false,
};

const CONDITION_RAW = {
  watch_id: "watch_09QmWzRtNvxK",
  source: "job_a1b2",
  watching: true,
  output_match: "ready|done",
  events: ["job.notification"],
  progress_interval_ms: 120000,
  replaced_existing: false,
  fired: false,
};

const LIST_RAW = {
  watches: [
    {
      watch_id: "watch_034KEfjYFbfoUaPeHJcLXY",
      source: "self",
      watching: true,
      condition: "after_seconds: 300",
    },
    {
      watch_id: "watch_09QmWzRtNvxK",
      source: "job_a1b2",
      watching: true,
      condition: "output_match: ready|done; progress_interval_ms: 120000",
    },
  ],
  recent_watches: [{ watch_id: "watch_51BdeNpV2sSr", watching: false, end_reason: "budget_exhausted" }],
  count: 2,
};

const INSPECT_RAW = {
  watch_id: "watch_09QmWzRtNvxK",
  source: "job_a1b2",
  watching: true,
  condition: "output_match: ready|done; progress_interval_ms: 120000",
  deliveries: 3,
  created_at: "2026-09-06T09:41:00-07:00",
};

interface SummaryCase {
  name: string;
  args: WatchArgs;
  raw: unknown;
  summary: string;
}

interface TextCase {
  name: string;
  args: WatchArgs;
  raw: unknown;
  contains?: string[];
  missing?: string[];
  notMatch?: RegExp[];
}

interface HasBodyCase {
  name: string;
  args: WatchArgs;
  raw: unknown;
  hasBody: boolean;
}

interface EmptyBodyCase {
  name: string;
  args: WatchArgs;
  raw: unknown;
}

interface FallbackCase {
  name: string;
  args: WatchArgs;
  raw: unknown;
  output: string;
}

const summaryCases: SummaryCase[] = [
  {
    name: "create timer summary humanizes after_seconds and heads the note",
    args: { operation: "create" },
    raw: TIMER_RAW,
    summary: "Remind me in 5m · Check CI34049074976 current published ec738c514a…",
  },
  {
    name: "list summary counts active and ended watches",
    args: { operation: "list" },
    raw: LIST_RAW,
    summary: "Listed watches (2 active · 1 ended)",
  },
  {
    name: "inspect summary names the id, watching state and deliveries used",
    args: { operation: "inspect", watch_id: "watch_09QmWzRtNvxK" },
    raw: INSPECT_RAW,
    summary: "Inspected watch_09QmWzRtNvxK · watching · 3 deliveries",
  },
  {
    // The id renders whole (no clip): the summary quotes the same id the entity
    // card keys off, so the row can attach the card to it.
    name: "clear summary names the cleared watch id",
    args: { operation: "clear", watch_id: "watch_034KEfjYFbfoUaPeHJcLXY" },
    raw: { watch_id: "watch_034KEfjYFbfoUaPeHJcLXY", source: "", watching: false },
    summary: "Cleared watch_034KEfjYFbfoUaPeHJcLXY",
  },
  {
    name: "progress-only create summary names the heartbeat",
    args: { operation: "create" },
    raw: {
      watch_id: "watch_hb",
      source: "job_a1b2",
      watching: true,
      progress_interval_ms: 120000,
      replaced_existing: false,
      fired: false,
    },
    summary: "Watch job_a1b2 · every 2m",
  },
  {
    // The producer's inspect grammar (agent/session_tools_jobs.go
    // formatJobWatchInspect) is three-way: watching; end_reason set (ended);
    // source set without end_reason (pending — a detached watch still holding
    // frames); neither (not found). "ended" for all three misreports pending
    // watches and invents an ending for missing ones.
    // Detached pending: source present, no end_reason — the terminal-flush rail
    // still holds its frames, so it is not ended.
    name: "inspect summary of a pending watch reads pending",
    args: { operation: "inspect", watch_id: "watch_p" },
    raw: { watch_id: "watch_p", source: "job_a1b2", watching: false },
    summary: "Inspected watch_p · pending",
  },
  {
    name: "inspect summary of an ended watch reads ended",
    args: { operation: "inspect", watch_id: "watch_e" },
    raw: { watch_id: "watch_e", source: "job_a1b2", watching: false, end_reason: "budget_exhausted" },
    summary: "Inspected watch_e · ended",
  },
  {
    name: "inspect summary of a missing watch reads not found",
    args: { operation: "inspect", watch_id: "watch_m" },
    raw: { watch_id: "watch_m", watching: false },
    summary: "Inspected watch_m · not found",
  },
  {
    name: "list summary counts a pending watch",
    args: { operation: "list" },
    raw: { watches: [{ watch_id: "watch_p", source: "job_a1b2", watching: false }], count: 1 },
    summary: "Listed watches (0 active · 1 pending)",
  },
  {
    name: "inspect summary with no id falls back to the operation verb",
    args: { operation: "inspect" },
    raw: { source: "job_a1b2", watching: true },
    summary: "job_watch: inspect",
  },
  {
    // A live row carrying an end_reason is ended, not pending — the summary
    // agrees with the row chip.
    name: "list summary counts a live row with an end_reason as ended",
    args: { operation: "list" },
    raw: { watches: [{ watch_id: "watch_e", source: "job_a1b2", watching: false, end_reason: "cleared" }], count: 1 },
    summary: "Listed watches (0 active · 1 ended)",
  },
  {
    // progress_interval_ms is milliseconds: 1500ms reads "every 1.5s", not
    // "every 2s", and rounding never produces a 60s carry ("every 1m60s").
    name: "a 1500ms heartbeat summary keeps sub-second precision",
    args: { operation: "create" },
    raw: {
      watch_id: "watch_ms",
      source: "job_a1b2",
      watching: true,
      progress_interval_ms: 1500,
      replaced_existing: false,
      fired: false,
    },
    summary: "Watch job_a1b2 · every 1.5s",
  },
  {
    name: "a 59500ms heartbeat rounds to one minute",
    args: { operation: "create" },
    raw: { watch_id: "w", source: "job_a1b2", watching: true, progress_interval_ms: 59500 },
    summary: "Watch job_a1b2 · every 1m",
  },
  {
    name: "a 119999ms heartbeat rounds to two minutes",
    args: { operation: "create" },
    raw: { watch_id: "w", source: "job_a1b2", watching: true, progress_interval_ms: 119999 },
    summary: "Watch job_a1b2 · every 2m",
  },
  {
    // Condition summaries name their source; timers never render one (their
    // summary is cadence + note head), so this row uses a condition shape.
    name: "self source condition summary reads as this session",
    args: { operation: "create" },
    raw: { watch_id: "w", source: "self", watching: true, output_match: "ready" },
    summary: "Watch this session for “ready”",
  },
  {
    name: "note-only create summary heads the note",
    args: { operation: "create" },
    raw: {
      watch_id: "watch_noteonly",
      source: "job_a1b2",
      watching: true,
      note: "keep an eye on the flaky shard",
      replaced_existing: false,
      fired: false,
    },
    summary: "Watch job_a1b2 · keep an eye on the flaky shard",
  },
  {
    name: "conditionless noteless create summary names only the source",
    args: { operation: "create" },
    raw: { watch_id: "watch_bare", source: "self", watching: true },
    summary: "Watch this session",
  },
  {
    name: "arg-less legacy inspect-miss summary reads not found",
    args: "",
    raw: { watch_id: "watch_m", watching: false },
    summary: "Inspected watch_m · not found",
  },
  {
    // A pending inspect carries watching:false + source with no end_reason (a
    // detached watch on the terminal-flush rail) — and no replaced_existing /
    // fired markers, which only create/clear results carry. Source alone must
    // never infer a clear.
    name: "arg-less pending inspect summary reads pending",
    args: "",
    raw: { watch_id: "watch_p", source: "job_a1b2", watching: false },
    summary: "Inspected watch_p · pending",
  },
];

test.each(summaryCases)("$name", ({ args, raw, summary }) => {
  expect(toolRendererFor("job_watch").summary(watchItem(args, raw))).toBe(summary);
});

const summaryTextCases: TextCase[] = [
  {
    name: "progress only watch on an already completed job never implies a scan",
    args: { operation: "create", progress_interval_ms: 60000 },
    raw: { watching: false, terminal_catchup: true, fired: false, status: "completed" },
    contains: ["Did not fire", "completed"],
    missing: ["No match"],
  },
  {
    name: "create condition summary names source, pattern and cadence without raw milliseconds",
    args: { operation: "create" },
    raw: CONDITION_RAW,
    contains: ["job_a1b2", "ready|done", "every 2m"],
    missing: ["120000"],
  },
  {
    name: "event-filter create summary names the watched source",
    args: { operation: "create" },
    raw: {
      watch_id: "watch_ev1",
      source: "dlg_7Hk2",
      watching: true,
      events: ["assistant.tool"],
      event_filter: { status: "error" },
      replaced_existing: false,
      fired: false,
    },
    contains: ["dlg_7Hk2"],
  },
  {
    name: "clear summary still reads Cleared for a short watch id",
    args: { operation: "clear", watch_id: "watch_short" },
    raw: { watch_id: "watch_short", source: "", watching: false },
    contains: ["Cleared"],
  },
  {
    name: "terminal catch-up leaves the source to its details",
    args: { operation: "create" },
    raw: { source: "job_a1b2", watching: false, terminal_catchup: true, fired: false, status: "completed" },
    missing: ["job_a1b2"],
  },
  {
    name: "a 60-second timer summary reads as one minute",
    args: { operation: "create" },
    raw: { ...TIMER_RAW, after_seconds: 60, note: "ping" },
    contains: ["in 1m"],
  },
  {
    name: "a 45-second timer summary stays in seconds",
    args: { operation: "create" },
    raw: { ...TIMER_RAW, after_seconds: 45, note: "ping" },
    contains: ["in 45s"],
  },
  {
    name: "a 90-second timer summary keeps leftover seconds",
    args: { operation: "create" },
    raw: { ...TIMER_RAW, after_seconds: 90, note: "ping" },
    contains: ["in 1m30s"],
  },
  {
    name: "a 90-second repeating timer summary keeps leftover seconds",
    args: { operation: "create" },
    raw: { ...TIMER_RAW, after_seconds: undefined, repeat_seconds: 90 },
    contains: ["every 1m30s"],
  },
  {
    name: "create filter with every throttle summarizes the throttle",
    args: { operation: "create", source: "dlg_7Hk2", events: ["communicate"], every: 3 },
    raw: {
      watch_id: "watch_ev3",
      source: "dlg_7Hk2",
      watching: true,
      events: ["communicate"],
      replaced_existing: false,
      fired: false,
    },
    contains: ["(every 3)"],
  },
  {
    name: "create filter with successful outcome names successful tool calls",
    args: { operation: "create", source: "dlg_7Hk2" },
    raw: {
      watch_id: "watch_ok",
      source: "dlg_7Hk2",
      watching: true,
      events: ["assistant.tool"],
      event_filter: { tool_name: "read_file", status: "ok" },
      replaced_existing: false,
      fired: false,
    },
    contains: ["successful tool calls"],
  },
  {
    // output_match + progress_interval_ms combine freely on a concrete job
    // (only timer fields are mutually exclusive with conditions). The summary
    // names both the pattern and the heartbeat.
    name: "combined pattern and heartbeat create summary names both",
    args: { operation: "create" },
    raw: {
      watch_id: "watch_combo",
      source: "job_a1b2",
      watching: true,
      output_match: "ready|done",
      progress_interval_ms: 120000,
      replaced_existing: false,
      fired: false,
    },
    contains: ["ready|done", "every 2m"],
  },
  {
    name: "wildcard events create summary reads as any event",
    args: { operation: "create", source: "dlg_7Hk2", events: ["*"] },
    raw: {
      watch_id: "watch_wc",
      source: "dlg_7Hk2",
      watching: true,
      events: ["*"],
      replaced_existing: false,
      fired: false,
    },
    contains: ["any event"],
    missing: ["for *"],
    notMatch: [/wakes on \*/],
  },
  {
    // A send-branch terminal catch-up raw carries watch_id + watching:false +
    // terminal_catchup:true. Without operation args it must read as a
    // catch-up (terminal outcome), never as "Cleared …".
    name: "arg-less send-branch catch-up summary reads as a catch-up, not a clear",
    args: "",
    raw: {
      watch_id: "watch_cu",
      source: "job_a1b2",
      watching: false,
      terminal_catchup: true,
      fired: true,
      status: "completed",
    },
    contains: ["completed"],
    missing: ["Cleared"],
  },
  {
    // The backend normalizes every==1 to unset; the renderer must too, or the
    // same watch describes itself as throttled in create but unthrottled
    // everywhere else.
    name: "every:1 create args summarize as unthrottled",
    args: { operation: "create", source: "dlg_7Hk2", events: ["communicate"], every: 1 },
    raw: {
      watch_id: "watch_ev1",
      source: "dlg_7Hk2",
      watching: true,
      events: ["communicate"],
      replaced_existing: false,
      fired: false,
    },
    missing: ["(every 1)"],
  },
  {
    name: "arg-less clear with create markers still summarizes as cleared",
    args: "",
    raw: { watch_id: "watch_c", source: "", watching: false, replaced_existing: false, fired: false },
    contains: ["Cleared"],
  },
];

test.each(summaryTextCases)("$name", ({ args, raw, contains = [], missing = [], notMatch = [] }) => {
  const summary = toolRendererFor("job_watch").summary(watchItem(args, raw));
  for (const text of contains) expect(summary).toContain(text);
  for (const text of missing) expect(summary).not.toContain(text);
  for (const pattern of notMatch) expect(summary).not.toMatch(pattern);
});

const createBodyCases: TextCase[] = [
  {
    name: "terminal catch-up retains the source in details",
    args: { operation: "create" },
    raw: { source: "job_a1b2", watching: false, terminal_catchup: true, fired: false, status: "completed" },
    contains: ["job_a1b2"],
  },
  {
    // A send-branch terminal catch-up raw carries watch_id + watching:false +
    // terminal_catchup:true. Without operation args it must read as a
    // catch-up (terminal outcome), never as "Cleared …".
    name: "arg-less send-branch catch-up retains the source in details",
    args: "",
    raw: {
      watch_id: "watch_cu",
      source: "job_a1b2",
      watching: false,
      terminal_catchup: true,
      fired: true,
      status: "completed",
    },
    contains: ["job_a1b2"],
  },
  {
    name: "single-watch create body never shows the watch id",
    args: { operation: "create" },
    raw: TIMER_RAW,
    missing: ["watch_034KEfjYFbfoUaPeHJcLXY"],
  },
  {
    name: "create condition body humanizes the sentence without raw field names",
    args: { operation: "create" },
    raw: CONDITION_RAW,
    contains: ["job_a1b2", "ready|done", "every 2m"],
    missing: ["progress_interval_ms", "output_match:"],
  },
  {
    name: "event-filter create body names the source and outcome",
    args: { operation: "create" },
    raw: {
      watch_id: "watch_ev1",
      source: "dlg_7Hk2",
      watching: true,
      events: ["assistant.tool"],
      event_filter: { status: "error" },
      replaced_existing: false,
      fired: false,
    },
    contains: ["dlg_7Hk2", "error"],
  },
  {
    name: "every throttle appears in the create sentence",
    args: { operation: "create", source: "dlg_7Hk2", events: ["communicate"], every: 3 },
    raw: {
      watch_id: "watch_ev3",
      source: "dlg_7Hk2",
      watching: true,
      events: ["communicate"],
      replaced_existing: false,
      fired: false,
    },
    contains: ["(every 3)"],
  },
  {
    name: "successful-calls filter body names the outcome and tool",
    args: { operation: "create", source: "dlg_7Hk2" },
    raw: {
      watch_id: "watch_ok",
      source: "dlg_7Hk2",
      watching: true,
      events: ["assistant.tool"],
      event_filter: { tool_name: "read_file", status: "ok" },
      replaced_existing: false,
      fired: false,
    },
    contains: ["ok", "read_file"],
  },
  {
    name: "filter condition every throttle renders in the create sentence",
    args: { operation: "create", source: "dlg_7Hk2", events: ["assistant.tool"], every: 3 },
    raw: {
      watch_id: "watch_f",
      source: "dlg_7Hk2",
      watching: true,
      events: ["assistant.tool"],
      event_filter: { tool_name: "read_file", status: "error" },
      replaced_existing: false,
      fired: false,
    },
    contains: ["(every 3)"],
  },
  {
    // A tool-only filter reads "makes a tool call matching on <tool>"; a bare
    // filter with neither tool nor status cannot reach this sentence, so one
    // matching path covers it.
    name: "tool-only filter create body reads matching with the tool named",
    args: { operation: "create", source: "dlg_7Hk2" },
    raw: {
      watch_id: "watch_toolonly",
      source: "dlg_7Hk2",
      watching: true,
      events: ["assistant.tool"],
      event_filter: { tool_name: "read_file" },
      replaced_existing: false,
      fired: false,
    },
    contains: ["matching", "read_file"],
  },
  {
    // output_match + progress_interval_ms combine freely on a concrete job
    // (only timer fields are mutually exclusive with conditions). The create
    // body names both the pattern and the heartbeat.
    name: "combined pattern and heartbeat create body names both",
    args: { operation: "create" },
    raw: {
      watch_id: "watch_combo",
      source: "job_a1b2",
      watching: true,
      output_match: "ready|done",
      progress_interval_ms: 120000,
      replaced_existing: false,
      fired: false,
    },
    contains: ["ready|done", "every 2m"],
  },
  {
    // Clause nodes carry no separators of their own — joining inserts them, so
    // a combined pattern and heartbeat sentence has no doubled comma.
    name: "combined pattern and heartbeat create sentence has no doubled comma",
    args: { operation: "create", source: "job_a1b2" },
    raw: {
      watch_id: "watch_combo",
      source: "job_a1b2",
      watching: true,
      output_match: "ready",
      progress_interval_ms: 120000,
      replaced_existing: false,
      fired: false,
    },
    contains: ["heartbeat every 2m"],
    missing: [", ,"],
  },
  {
    name: "filter sentence joins its clauses with spaces, not commas",
    args: { operation: "create", source: "dlg_7Hk2", events: ["assistant.tool"], every: 3 },
    raw: {
      watch_id: "watch_f",
      source: "dlg_7Hk2",
      watching: true,
      events: ["assistant.tool"],
      event_filter: { tool_name: "read_file", status: "error" },
      replaced_existing: false,
      fired: false,
    },
    contains: ["makes a tool call on read_file ending in error (assistant.tool) (every 3)"],
  },
  {
    // Any watch can carry a note (backend #995); the structured card renders
    // it beside the condition sentence, not dropping it.
    name: "condition create body renders the note beside the sentence",
    args: { operation: "create", source: "job_a1b2" },
    raw: {
      watch_id: "watch_n",
      source: "job_a1b2",
      watching: true,
      output_match: "ready",
      note: "check the build",
      replaced_existing: false,
      fired: false,
    },
    contains: ["ready", "check the build"],
  },
  {
    // The backend normalizes every==1 to unset; the renderer must too, or the
    // same watch describes itself as throttled in create but unthrottled
    // everywhere else.
    name: "every:1 create body renders unthrottled",
    args: { operation: "create", source: "dlg_7Hk2", events: ["communicate"], every: 1 },
    raw: {
      watch_id: "watch_ev1",
      source: "dlg_7Hk2",
      watching: true,
      events: ["communicate"],
      replaced_existing: false,
      fired: false,
    },
    missing: ["(every 1)"],
  },
  {
    name: "wildcard events create body reads as any event",
    args: { operation: "create", source: "dlg_7Hk2", events: ["*"] },
    raw: {
      watch_id: "watch_wc",
      source: "dlg_7Hk2",
      watching: true,
      events: ["*"],
      replaced_existing: false,
      fired: false,
    },
    contains: ["any event"],
    missing: ["wakes on *"],
  },
];

test.each(createBodyCases)("$name", ({ args, raw, contains = [], missing = [], notMatch = [] }) => {
  const body = watchBody(args, raw);
  for (const text of contains) expect(body).toContain(text);
  for (const text of missing) expect(body).not.toContain(text);
  for (const pattern of notMatch) expect(body).not.toMatch(pattern);
});

const inspectBodyCases: TextCase[] = [
  {
    name: "inspect body names the source, pattern and deliveries",
    args: { operation: "inspect", watch_id: "watch_09QmWzRtNvxK" },
    raw: INSPECT_RAW,
    contains: ["job_a1b2", "ready|done", "3 deliveries"],
  },
  {
    name: "inspect body humanizes the embedded heartbeat",
    args: { operation: "inspect", watch_id: "watch_09QmWzRtNvxK" },
    raw: INSPECT_RAW,
    contains: ["every 2m"],
    missing: ["120000"],
  },
  {
    name: "inspect body renders embedded events, throttle and filter in words",
    args: { operation: "inspect", watch_id: "watch_ev" },
    raw: {
      watch_id: "watch_ev",
      source: "dlg_7Hk2",
      watching: true,
      condition: "events: [assistant.tool] every 3 where tool_name=read_file, status=error",
    },
    contains: ["dlg_7Hk2", "assistant.tool"],
    missing: ["events: [assistant.tool]", "where tool_name="],
  },
  {
    name: "inspect body humanizes a repeating timer condition",
    args: { operation: "inspect", watch_id: "watch_rep" },
    raw: { watch_id: "watch_rep", source: "self", watching: true, condition: "repeat_seconds: 300" },
    contains: ["every 5m"],
    missing: ["repeat_seconds"],
  },
  {
    // output_match is caller-supplied and unbounded, so it may itself contain
    // "; " — only semicolons introducing a recognized field may split.
    name: "inspect body keeps a semicolon-bearing output pattern whole",
    args: { operation: "inspect", watch_id: "watch_semi" },
    raw: {
      watch_id: "watch_semi",
      source: "job_a1b2",
      watching: true,
      condition: "output_match: a;b; progress_interval_ms: 120000",
      deliveries: 0,
      created_at: "2026-09-06T09:41:00-07:00",
    },
    contains: ["a;b", "every 2m"],
  },
  {
    name: "inspect body renders a filter condition's every throttle",
    args: { operation: "inspect", watch_id: "watch_f" },
    raw: {
      watch_id: "watch_f",
      source: "dlg_7Hk2",
      watching: true,
      condition: "events: [assistant.tool] every 3 where tool_name=read_file, status=error",
    },
    contains: ["(every 3)"],
  },
  {
    name: "inspect body of a missing watch names no source",
    args: { operation: "inspect", watch_id: "watch_m" },
    raw: { watch_id: "watch_m", watching: false },
    contains: ["not found"],
    missing: ["this session"],
  },
  {
    name: "inspect body of a pending watch reads pending, never ended",
    args: { operation: "inspect", watch_id: "watch_p" },
    raw: { watch_id: "watch_p", source: "job_a1b2", watching: false },
    contains: ["pending"],
    missing: ["ended"],
  },
  {
    // output_match + progress_interval_ms combine freely on a concrete job
    // (only timer fields are mutually exclusive with conditions). The inspect
    // body names both the pattern and the heartbeat.
    name: "combined pattern and heartbeat inspect body names both",
    args: { operation: "inspect", watch_id: "watch_combo" },
    raw: {
      watch_id: "watch_combo",
      source: "job_a1b2",
      watching: true,
      condition: "output_match: ready|done; progress_interval_ms: 120000",
      deliveries: 1,
      created_at: "2026-09-06T09:41:00-07:00",
    },
    contains: ["ready|done", "every 2m"],
  },
  {
    // A watch combining output_match with events/filter/every names every
    // armed clause in the inspect body and the expanded row detail — not just
    // the pattern and heartbeat.
    name: "composite inspect body names events and filter beside the pattern",
    args: { operation: "inspect", watch_id: "watch_combo" },
    raw: {
      watch_id: "watch_combo",
      source: "job_a1b2",
      watching: true,
      condition: "output_match: ready; events: [assistant.tool] every 3 where tool_name=read_file, status=error",
      deliveries: 1,
      created_at: "2026-09-06T09:41:00-07:00",
    },
    contains: ["ready", "assistant.tool", "read_file", "(every 3)"],
  },
  {
    // Any watch can carry a note (backend #995); the structured card renders
    // it beside the condition sentence, not dropping it.
    name: "inspect body renders the embedded note",
    args: { operation: "inspect", watch_id: "watch_n" },
    raw: {
      watch_id: "watch_n",
      source: "job_a1b2",
      watching: true,
      condition: "output_match: ready; note: check the build",
    },
    contains: ["ready", "check the build"],
  },
  {
    name: "inspect body keeps a multiline output pattern whole",
    args: { operation: "inspect", watch_id: "watch_ml" },
    raw: {
      watch_id: "watch_ml",
      source: "job_a1b2",
      watching: true,
      condition: "output_match: line1\nline2; progress_interval_ms: 120000",
    },
    contains: ["line1", "line2", "every 2m"],
  },
  {
    // The raw carries the note in its own field beside the Condition string:
    // free prose that itself contains "; events: [...]" renders verbatim
    // instead of truncating at the delimiter. The trigger clauses still parse
    // from the Condition string beside it.
    name: "inspect body keeps a structured note with delimiter text whole",
    args: { operation: "inspect", watch_id: "watch_n" },
    raw: {
      watch_id: "watch_n",
      source: "job_a1b2",
      watching: true,
      condition:
        "output_match: p; note: check the build; events: [assistant.tool] every 3 where tool_name=read_file, status=error",
      note: "check; events: [other]",
    },
    contains: ["assistant.tool", "read_file", "(every 3)", "check; events: [other]"],
    missing: ["for other"],
  },
  {
    // Stored frames predate the structured note field and use the legacy
    // ordering "output_match: …; note: …; events: […]" — the parser must not
    // discard the trigger clauses after the note.
    name: "inspect body parses a legacy note-before-events condition into ready, assistant.tool and check",
    args: { operation: "inspect", watch_id: "watch_l" },
    raw: {
      watch_id: "watch_l",
      source: "job_a1b2",
      watching: true,
      condition: "output_match: ready; note: check; events: [assistant.tool]",
    },
    contains: ["ready", "assistant.tool", "check"],
  },
  {
    // humanizeSeconds returns "in …" phrases; the one-shot inspect and row
    // detail renderers read "Remind me …", not "Reminds in …", while repeating
    // timers keep "Reminds every …".
    name: "one-shot timer inspect body reads Remind me, not Reminds in",
    args: { operation: "inspect", watch_id: "watch_one" },
    raw: { watch_id: "watch_one", source: "self", watching: true, condition: "after_seconds: 300" },
    contains: ["Remind me in 5m"],
    missing: ["Reminds in"],
  },
  {
    name: "repeating timer inspect body keeps Reminds every",
    args: { operation: "inspect", watch_id: "watch_rep" },
    raw: { watch_id: "watch_rep", source: "self", watching: true, condition: "repeat_seconds: 300" },
    contains: ["Reminds every 5m"],
  },
  {
    // A pending inspect raw carries the same detail fields as any other
    // inspect (condition, note, deliveries, created_at). The body renders the
    // pending state together with them, not a bare "is pending.".
    name: "pending inspect body renders the trigger and details",
    args: { operation: "inspect", watch_id: "watch_p" },
    raw: {
      watch_id: "watch_p",
      source: "job_a1b2",
      watching: false,
      condition: "output_match: ready|done",
      deliveries: 3,
      created_at: "2026-09-06T09:41:00-07:00",
      note: "check the build",
    },
    contains: ["pending", "ready|done", "3 deliveries", "created Sep 6", "check the build"],
    missing: ["ended"],
  },
  {
    name: "ended timer inspect body renders its cadence beside the end reason",
    args: { operation: "inspect", watch_id: "watch_et" },
    raw: {
      watch_id: "watch_et",
      source: "self",
      watching: false,
      condition: "repeat_seconds: 300",
      end_reason: "fired",
    },
    contains: ["ended", "fired", "Reminds every 5m"],
  },
  {
    // A structured note is verbatim prose that may itself contain
    // delimiter-looking text ("; events: […]"). Parsing the flattened
    // condition without removing that exact note: clause invents triggers the
    // watch never armed.
    name: "structured note delimiter text invents no triggers in inspect",
    args: { operation: "inspect", watch_id: "watch_delim" },
    raw: {
      watch_id: "watch_delim",
      source: "job_a1b2",
      watching: true,
      condition: "output_match: ready; note: check; events: [communicate]",
      note: "check; events: [communicate]",
    },
    contains: ["ready", "check; events: [communicate]"],
    missing: ["wakes on communicate", "Watches job_a1b2: communicate"],
  },
  {
    // Stored frames predate the structured note field: with no structured
    // value the parser keeps its current behavior — the events clause beside
    // the note clause still renders.
    name: "inspect body renders a legacy string-only note as ready, communicate and check",
    args: { operation: "inspect", watch_id: "watch_legacy" },
    raw: {
      watch_id: "watch_legacy",
      source: "job_a1b2",
      watching: true,
      condition: "output_match: ready; note: check; events: [communicate]",
    },
    contains: ["ready", "communicate", "check"],
  },
  {
    name: "arg-less legacy inspect-miss body reads not found",
    args: "",
    raw: { watch_id: "watch_m", watching: false },
    contains: ["not found"],
  },
  {
    // Source alone must never infer a clear.
    name: "arg-less pending inspect body reads pending, not clear",
    args: "",
    raw: { watch_id: "watch_p", source: "job_a1b2", watching: false },
    contains: ["pending"],
    missing: ["Cleared"],
  },
];

test.each(inspectBodyCases)("$name", ({ args, raw, contains = [], missing = [], notMatch = [] }) => {
  const body = watchBody(args, raw);
  for (const text of contains) expect(body).toContain(text);
  for (const text of missing) expect(body).not.toContain(text);
  for (const pattern of notMatch) expect(body).not.toMatch(pattern);
});

const listBodyCases: TextCase[] = [
  {
    name: "pending list row chips pending",
    args: { operation: "list" },
    raw: { watches: [{ watch_id: "watch_p", source: "job_a1b2", watching: false }], count: 1 },
    contains: ["pending"],
  },
  {
    // A live row carrying an end_reason is ended, not pending — the summary
    // agrees with the row chip.
    name: "live row with an end_reason chips ended",
    args: { operation: "list" },
    raw: { watches: [{ watch_id: "watch_e", source: "job_a1b2", watching: false, end_reason: "cleared" }], count: 1 },
    contains: ["ended"],
  },
  {
    name: "list rows humanize repeating timers and event conditions",
    args: { operation: "list" },
    raw: {
      watches: [
        { watch_id: "watch_rep", source: "self", watching: true, condition: "repeat_seconds: 90" },
        {
          watch_id: "watch_ev",
          source: "dlg_7Hk2",
          watching: true,
          condition: "events: [assistant.tool] every 3 where tool_name=read_file, status=error",
        },
      ],
      count: 2,
    },
    contains: ["every 1m30s"],
    missing: ["repeat_seconds", "where tool_name="],
  },
  {
    // output_match is caller-supplied and unbounded, so it may itself contain
    // "; " — only semicolons introducing a recognized field may split.
    name: "list rows keep a semicolon-bearing pattern whole",
    args: { operation: "list" },
    raw: {
      watches: [
        {
          watch_id: "watch_semi",
          source: "job_a1b2",
          watching: true,
          condition: "output_match: a;b; progress_interval_ms: 120000",
        },
      ],
      count: 1,
    },
    contains: ["a;b", "every 2m"],
  },
  {
    name: "list rows render a filter condition's every throttle",
    args: { operation: "list" },
    raw: {
      watches: [
        {
          watch_id: "watch_f",
          source: "dlg_7Hk2",
          watching: true,
          condition: "events: [assistant.tool] every 3 where tool_name=read_file, status=error",
        },
      ],
      count: 1,
    },
    contains: ["(every 3)"],
  },
  {
    name: "list rows name the tool for both filter outcomes",
    args: { operation: "list" },
    raw: {
      watches: [
        {
          watch_id: "watch_ok",
          source: "dlg_7Hk2",
          watching: true,
          condition: "events: [assistant.tool] where tool_name=read_file, status=ok",
        },
        {
          watch_id: "watch_err",
          source: "dlg_7Hk2",
          watching: true,
          condition: "events: [assistant.tool] where tool_name=read_file, status=error",
        },
      ],
      count: 2,
    },
    contains: ["successful tool calls on read_file", "failed tool calls on read_file"],
  },
  {
    name: "self source list row reads as this session, never self",
    args: { operation: "list" },
    raw: { watches: [{ watch_id: "w", source: "self", watching: true, condition: "after_seconds: 300" }], count: 1 },
    notMatch: [/(^|\s)self(\s|$)/],
  },
  {
    // A structured note is verbatim prose that may itself contain
    // delimiter-looking text ("; events: […]"). Parsing the flattened
    // condition without removing that exact note: clause invents triggers the
    // watch never armed.
    name: "structured note delimiter text invents no triggers in list rows",
    args: { operation: "list" },
    raw: {
      watches: [
        {
          watch_id: "watch_delim",
          source: "job_a1b2",
          watching: true,
          condition: "output_match: ready; note: check; events: [communicate]",
          note: "check; events: [communicate]",
        },
      ],
      count: 1,
    },
    contains: ["ready"],
    missing: ["communicate"],
  },
];

test.each(listBodyCases)("$name", ({ args, raw, contains = [], missing = [], notMatch = [] }) => {
  const body = watchBody(args, raw);
  for (const text of contains) expect(body).toContain(text);
  for (const text of missing) expect(body).not.toContain(text);
  for (const pattern of notMatch) expect(body).not.toMatch(pattern);
});

const expandedRowCases: TextCase[] = [
  {
    // A watch combining output_match with events/filter/every names every
    // armed clause in the inspect body and the expanded row detail — not just
    // the pattern and heartbeat.
    name: "composite row detail names events and filter beside the pattern",
    args: { operation: "list" },
    raw: {
      watches: [
        {
          watch_id: "watch_combo",
          source: "job_a1b2",
          watching: true,
          condition: "output_match: ready; events: [assistant.tool] every 3 where tool_name=read_file, status=error",
        },
      ],
      count: 1,
    },
    contains: ["ready", "assistant.tool", "read_file", "(every 3)"],
  },
  {
    // Any watch can carry a note (backend #995); the structured card renders
    // it beside the condition sentence, not dropping it.
    name: "row detail names the embedded note",
    args: { operation: "list" },
    raw: {
      watches: [
        {
          watch_id: "watch_n",
          source: "job_a1b2",
          watching: true,
          condition: "output_match: ready; note: check the build",
        },
      ],
      count: 1,
    },
    contains: ["ready", "check the build"],
  },
  {
    name: "expanded one-shot timer row names the embedded note",
    args: { operation: "list" },
    raw: {
      watches: [
        {
          watch_id: "watch_t",
          source: "self",
          watching: true,
          condition: "after_seconds: 300; note: check the build",
        },
      ],
      count: 1,
    },
    contains: ["check the build"],
  },
  {
    name: "expanded repeating timer row names the embedded note",
    args: { operation: "list" },
    raw: {
      watches: [
        {
          watch_id: "watch_t",
          source: "self",
          watching: true,
          condition: "repeat_seconds: 300; note: check the build",
        },
      ],
      count: 1,
    },
    contains: ["check the build"],
  },
  {
    // humanizeSeconds returns "in …" phrases; the one-shot inspect and row
    // detail renderers read "Remind me …", not "Reminds in …", while repeating
    // timers keep "Reminds every …".
    name: "one-shot row detail reads Remind me, not Reminds in",
    args: { operation: "list" },
    raw: { watches: [{ watch_id: "watch_one", source: "self", watching: true, condition: "after_seconds: 300" }] },
    contains: ["Remind me in 5m"],
    missing: ["Reminds in"],
  },
];

test.each(expandedRowCases)("$name", async ({ args, raw, contains = [], missing = [] }) => {
  const user = userEvent.setup();
  const Body = toolRendererFor("job_watch").body!;
  render(<Body item={watchItem(args, raw)} live={false} />);
  await user.click(rowControl(screen.getByTestId("job-watch-row")));
  const detail = screen.getByTestId("job-watch-row-detail").textContent ?? "";
  for (const text of contains) expect(detail).toContain(text);
  for (const text of missing) expect(detail).not.toContain(text);
});

// Clear and unsourced terminal catch-up results render nothing in the body, so those
// rows offer no disclosure that opens to nothing.
const hasBodyCases: HasBodyCase[] = [
  {
    name: "clear results are not expandable",
    args: { operation: "clear", watch_id: "w" },
    raw: { watch_id: "w", source: "", watching: false },
    hasBody: false,
  },
  {
    name: "terminal catch-up details disclose the source when available",
    args: { operation: "create" },
    raw: { source: "job_a1b2", watching: false, terminal_catchup: true, fired: false, status: "completed" },
    hasBody: true,
  },
  {
    name: "unsourced terminal catch-up has no details",
    args: { operation: "create" },
    raw: { watching: false, terminal_catchup: true, fired: true, status: "command_exited_nonzero" },
    hasBody: false,
  },
  {
    name: "timer note create stays expandable",
    args: { operation: "create" },
    raw: TIMER_RAW,
    hasBody: true,
  },
  {
    name: "arg-less legacy inspect-miss has a body",
    args: "",
    raw: { watch_id: "watch_m", watching: false },
    hasBody: true,
  },
  {
    name: "arg-less clear with create markers has no body",
    args: "",
    raw: { watch_id: "watch_c", source: "", watching: false, replaced_existing: false, fired: false },
    hasBody: false,
  },
  {
    // Source alone must never infer a clear.
    name: "arg-less pending inspect has a body",
    args: "",
    raw: { watch_id: "watch_p", source: "job_a1b2", watching: false },
    hasBody: true,
  },
  {
    // A recognized create with only a source (no timer, no condition) has no
    // sentence to render — the summary ("Watch this session") IS the rendering,
    // so the body is null, not an empty bordered card.
    name: "conditionless noteless create has no body",
    args: { operation: "create" },
    raw: { watch_id: "watch_bare", source: "self", watching: true },
    hasBody: false,
  },
];

test.each(hasBodyCases)("$name", ({ args, raw, hasBody }) => {
  expect(toolRendererFor("job_watch").hasBody?.(watchItem(args, raw))).toBe(hasBody);
});

const emptyBodyCases: EmptyBodyCase[] = [
  {
    name: "clear body is empty",
    args: { operation: "clear", watch_id: "watch_034KEfjYFbfoUaPeHJcLXY" },
    raw: { watch_id: "watch_034KEfjYFbfoUaPeHJcLXY", source: "", watching: false },
  },
  {
    name: "unsourced terminal catch-up body is empty",
    args: { operation: "create" },
    raw: { watching: false, terminal_catchup: true, fired: false, status: "completed" },
  },
  {
    // A recognized create with only a source (no timer, no condition) has no
    // sentence to render — the summary ("Watch this session") IS the rendering,
    // so the body is null, not an empty bordered card.
    name: "sourceless-condition create renders no body card",
    args: { operation: "create" },
    raw: { watch_id: "watch_bare", source: "self", watching: true },
  },
];

test.each(emptyBodyCases)("$name", ({ args, raw }) => {
  const Body = toolRendererFor("job_watch").body!;
  const { container } = render(<Body item={watchItem(args, raw)} live={false} />);
  expect(container.textContent?.trim() ?? "").toBe("");
});

const fallbackCases: FallbackCase[] = [
  {
    // The summary still degrades to the operation verb, never a bare name.
    name: "absent structured state falls back to the raw footer",
    args: { operation: "create" },
    raw: undefined,
    output: "[watching self · watch_id watch_legacy · after 300s note: hello]",
  },
  {
    // An unrecognized object raw ({} or a legacy/future shape) falls back to
    // the raw footer text — never an empty card with a "Watch this session"
    // summary that invents state.
    name: "unrecognized object raw falls back to the raw footer",
    args: { operation: "create" },
    raw: {},
    output: "[watching self · something the future invented]",
  },
];

test.each(fallbackCases)("$name", ({ args, raw, output }) => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(<Body item={watchItem(args, raw, output)} live={false} />);
  expect(screen.getByText(output)).toBeTruthy();
  expect(screen.queryByTestId("job-watch-body")).toBeNull();
  expect(d.summary(watchItem(args, raw))).toBe("job_watch: create");
});

// Each recorded job_watch call (agent/testdata/toolwire), as its row's line.
test.each<[ToolWireCall, string]>([
  ["call_watch_timer", "Remind me in 5m · Check the deploy finished."],
  ["call_watch_repeat", "Reminds every 10m · Look over the open PRs."],
  ["call_watch_list", "Listed watches (2 active)"],
  ["call_watch_inspect", "Inspected watch_fixture_1 · watching"],
  ["call_watch_clear", "Cleared watch_fixture_1"],
])("says the recorded %s as %s", (call, summary) => {
  expect(toolRendererFor("job_watch").summary(toolWireStep(call))).toBe(summary);
});

test("create timer body renders the full note as prose with no disclosure at this length", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(<Body item={watchItem({ operation: "create" }, TIMER_RAW)} live={false} />);
  expect(screen.getByTestId("job-watch-note").textContent).toContain("Task41 only CI/review monitoring");
  expect(screen.queryByText("Show full note")).toBeNull();
});

// renderCreateNoteBody mounts the create-timer body with the given note - the
// one render setup the clamp tests share instead of a copy per test.
function renderCreateNoteBody(note: string) {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(<Body item={watchItem({ operation: "create" }, { ...TIMER_RAW, note, after_seconds: 60 })} live={false} />);
}

test("a note over 100 lines clamps behind an honest disclosure", () => {
  renderCreateNoteBody(Array.from({ length: 101 }, (_, i) => `note line ${i + 1}`).join("\n"));
  expect(screen.getByText("Show full note")).toBeTruthy();
  expect(screen.getByTestId("job-watch-note").textContent).toContain("note line 101");
});

test("the clamped note's toggle is a button that reports whether the full note is showing", async () => {
  const user = userEvent.setup();
  renderCreateNoteBody(Array.from({ length: 101 }, (_, i) => `note line ${i + 1}`).join("\n"));
  const show = screen.getByRole("button", { name: "Show full note" });
  expect(show.getAttribute("aria-expanded")).toBe("false");
  await user.click(show);
  const less = screen.getByRole("button", { name: "Show less" });
  expect(less.getAttribute("aria-expanded")).toBe("true");
  await user.click(less);
  expect(screen.getByRole("button", { name: "Show full note" }).getAttribute("aria-expanded")).toBe("false");
});

test("a note at exactly 100 lines renders in full with no disclosure", () => {
  renderCreateNoteBody(Array.from({ length: 100 }, (_, i) => `note line ${i + 1}`).join("\n"));
  expect(screen.queryByText("Show full note")).toBeNull();
  expect(screen.getByTestId("job-watch-note").textContent).toContain("note line 100");
});

test("list body renders one row per watch with a status chip and the watch id", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(<Body item={watchItem({ operation: "list" }, LIST_RAW)} live={false} />);
  const rows = screen.getAllByTestId("job-watch-row");
  expect(rows).toHaveLength(3);
  const text = screen.getByTestId("job-watch-body").textContent ?? "";
  // Ids no longer clip: the row prints the full id (a clipped id is not even
  // detectable as an entity, so the card could never attach). The id's hover
  // card carries it, so the row carries no native title alongside it - the
  // entity trigger is the one floating surface on it.
  expect(text).toContain("watch_034KEfjYFbfoUaPeHJcLXY");
  expect(text).not.toContain("…");
  expect(screen.getByTestId("job-watch-body").querySelector("[title]")).toBeNull();
  expect(text).toContain("watch_09QmWzRtNvxK");
  expect(text).toContain("watching");
  expect(text).toContain("ended");
});

test("an empty list renders the shared empty state", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(<Body item={watchItem({ operation: "list" }, { watches: [], recent_watches: [], count: 0 })} live={false} />);
  const empty = screen.getByTestId("job-watch-empty");
  expect(within(empty).getByTestId("empty-state").dataset.reason).toBe("empty");
});

test("list watch IDs are full-id entity triggers with no open control or navigation", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  const id = "watch_034KEfjYFbfoUaPeHJcLXY";
  const listed = watchItem(
    { operation: "list" },
    { recent_watches: [{ watch_id: id, watching: false, end_reason: "cleared" }], count: 0 },
  );
  listed.position = { entry: 1, item: 1 };
  const entities = buildEntityView({
    sessionRef: "local:s",
    turns: [{ id: "turn_1", status: "completed", items: [listed] }],
    stale: false,
    ended: false,
  });
  render(
    <TranscriptRenderProvider sessionRef="local:s" entities={entities}>
      <Body item={listed} live={false} />
    </TranscriptRenderProvider>,
  );

  const row = screen.getByTestId("job-watch-row");
  const trigger = within(row).getByTestId("entity-trigger");
  expect(trigger.textContent).toBe("watch_034KEfjYFbfoUaPeHJcLXY");
  expect(trigger.getAttribute("tabindex")).toBe("0");
  expect(within(row).queryByRole("button")).toBeNull();
  fireEvent.click(trigger);
  expect(workspaceStore.getState().panes).toEqual([]);
});

test("detail-bearing watch IDs are embedded triggers and the row remains the disclosure control", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  const id = "watch_034KEfjYFbfoUaPeHJcLXY";
  const listed = watchItem(
    { operation: "list" },
    {
      watches: [{ watch_id: id, source: "job_a1b2", watching: true, condition: "output_match: ready" }],
      count: 1,
    },
  );
  listed.position = { entry: 1, item: 1 };
  const entities = buildEntityView({
    sessionRef: "local:s",
    turns: [{ id: "turn_1", status: "completed", items: [listed] }],
    stale: false,
    ended: false,
  });
  render(
    <TranscriptRenderProvider sessionRef="local:s" entities={entities}>
      <Body item={listed} live={false} />
    </TranscriptRenderProvider>,
  );

  const row = screen.getByTestId("job-watch-row");
  const trigger = within(row).getByTestId("entity-trigger");
  expect(row.querySelector("summary")).not.toBeNull();
  expect(trigger.getAttribute("tabindex")).toBeNull();
  expect(screen.queryByRole("button", { name: /Open/ })).toBeNull();

  fireEvent.click(rowControl(row));
  expect(screen.getByTestId("job-watch-row-detail").textContent).toContain("ready");
  fireEvent.click(rowControl(row));
  expect(screen.queryByTestId("job-watch-row-detail")).toBeNull();

  fireEvent.click(trigger);
  expect(workspaceStore.getState().panes).toEqual([]);
  expect(screen.getByTestId("job-watch-row-detail").textContent).toContain("ready");
});

// A row that cannot expand must not be a focusable <button> with a no-op
// onClick: ended rows have no detail sentence.
test("list rows are disclosures only when they have a detail sentence", async () => {
  const user = userEvent.setup();
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(<Body item={watchItem({ operation: "list" }, LIST_RAW)} live={false} />);
  const rows = screen.getAllByTestId("job-watch-row");
  expect(rows).toHaveLength(3);
  // Only rows that can expand are disclosures: the ended row is plain text,
  // not a focusable no-op control.
  expect(rows[0]!.querySelector("summary")).not.toBeNull();
  expect(rows[1]!.querySelector("summary")).not.toBeNull();
  expect(rows[2]!.querySelector("summary")).toBeNull();
  // Detail hidden until tapped.
  expect(screen.queryByTestId("job-watch-row-detail")).toBeNull();
  await user.click(rowControl(rows[1]!));
  const detail = screen.getByTestId("job-watch-row-detail").textContent ?? "";
  expect(detail).toContain("job_a1b2");
  expect(detail).toContain("ready|done");
  await user.click(rowControl(rows[1]!));
  expect(screen.queryByTestId("job-watch-row-detail")).toBeNull();
  expect(rows[2]!.textContent ?? "").toContain("ended");
  // Clicking the ended row opens nothing.
  await user.click(rows[2]!);
  expect(screen.queryByTestId("job-watch-row-detail")).toBeNull();
});

test("every list row form expands a detail sentence and no expandable row is a no-op", async () => {
  const user = userEvent.setup();
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(
    <Body
      item={watchItem(
        { operation: "list" },
        {
          watches: [
            { watch_id: "watch_evonly", source: "self", watching: true, condition: "events: [communicate]" },
            {
              watch_id: "watch_okf",
              source: "dlg_7Hk2",
              watching: true,
              condition: "events: [assistant.tool] where tool_name=read_file, status=ok",
            },
            { watch_id: "watch_hb", source: "job_a1b2", watching: true, condition: "progress_interval_ms: 120000" },
          ],
          count: 3,
        },
      )}
      live={false}
    />,
  );
  const rows = screen.getAllByTestId("job-watch-row");
  expect(rows).toHaveLength(3);
  // Every expandable row opens its detail; static rows (none here — all
  // three watch with parseable conditions) are never disclosure controls.
  for (const row of rows) expect(row.querySelector("summary")).not.toBeNull();
  for (const [index, row] of rows.entries()) {
    await user.click(rowControl(row));
    const details = screen.getAllByTestId("job-watch-row-detail");
    expect(details).toHaveLength(index + 1);
  }
  const text = screen.getByTestId("job-watch-body").textContent ?? "";
  expect(text).toContain("communicate");
  expect(text).toContain("successful tool calls");
  expect(text).toContain("every 2m");
});

// A watching row whose condition parses to no trigger bits must never echo
// the raw Condition grammar ("note: just a note · this session"): it names
// the note prose (structured field verbatim, else the parsed note: clause),
// and falls back to the bare source when there is no note at all.
// A row that cannot expand must not be a focusable <button> with a no-op
// onClick: watching rows whose condition parses to nothing have no detail
// sentence.

test("a note-only watching row renders the note prose, not the raw Condition grammar", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(
    <Body
      item={watchItem(
        { operation: "list" },
        {
          watches: [{ watch_id: "watch_x", source: "self", watching: true, condition: "note: just a note" }],
          count: 1,
        },
      )}
      live={false}
    />,
  );
  const rowEl = screen.getByTestId("job-watch-row");
  const row = rowEl.textContent ?? "";
  expect(row).toContain("just a note");
  expect(row).not.toContain("note: just a note");
  expect(rowEl.querySelector("summary")).toBeNull();
});

test("a note-only watching row prefers the structured note field verbatim", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(
    <Body
      item={watchItem(
        { operation: "list" },
        {
          watches: [
            {
              watch_id: "watch_x",
              source: "self",
              watching: true,
              condition: "note: just a note",
              note: "the full note; events: [x] is prose, not a trigger",
            },
          ],
          count: 1,
        },
      )}
      live={false}
    />,
  );
  const row = screen.getByTestId("job-watch-row").textContent ?? "";
  expect(row).toContain("the full note; events: [x] is prose, not a trigger");
  expect(row).not.toContain("note: just a note");
});

test("a watching row with no triggers and no note names only the source", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(
    <Body
      item={watchItem(
        { operation: "list" },
        {
          watches: [{ watch_id: "watch_x", source: "self", watching: true, condition: "bogus grammar here" }],
          count: 1,
        },
      )}
      live={false}
    />,
  );
  const row = screen.getByTestId("job-watch-row").textContent ?? "";
  expect(row).toContain("this session");
  expect(row).not.toContain("bogus grammar here");
});

test("list rows are direct children of the list container", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(
    <Body
      item={watchItem(
        { operation: "list" },
        {
          watches: [
            { watch_id: "watch_a", source: "self", watching: true, condition: "after_seconds: 300" },
            { watch_id: "watch_b", source: "self", watching: true, condition: "after_seconds: 300" },
          ],
          count: 2,
        },
      )}
      live={false}
    />,
  );
  const rows = screen.getAllByTestId("job-watch-row");
  expect(rows).toHaveLength(2);
  // No per-row wrapper divs: every row is a direct child of one container,
  // so sibling separators apply to all but the first.
  const container = rows[0]!.parentElement!;
  expect(container.querySelectorAll(":scope > [data-testid='job-watch-row']")).toHaveLength(2);
});

// ConditionSentence owns the sentence's single terminal period: an inspect
// body with deliveries/created metadata must read "matches — 3 deliveries,
// created …." with exactly one period, never "matches. — 3 deliveries.".

test("an inspect body with deliveries owns one terminal period", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(
    <Body
      item={watchItem(
        { operation: "inspect", watch_id: "watch_09QmWzRtNvxK" },
        {
          watch_id: "watch_09QmWzRtNvxK",
          source: "job_a1b2",
          watching: true,
          condition: "output_match: ready|done",
          deliveries: 3,
          created_at: "2026-09-06T09:41:00-07:00",
        },
      )}
      live={false}
    />,
  );
  const body = screen.getByTestId("job-watch-body").textContent ?? "";
  expect(body).toContain("3 deliveries");
  expect(body.match(/\./g)?.length).toBe(1);
  expect(body.endsWith(".")).toBe(true);
});

// List rows and inspect bodies share one formatter over the backend's real
// end-reason ids (agent/session_tools_jobs.go recentWatchEntry comment,
// agent/jobs.go); unknown ids fall back to the raw id.

test("ended rows and inspect bodies name end reasons in words", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(
    <Body
      item={watchItem(
        { operation: "list" },
        {
          watches: [
            { watch_id: "watch_b", source: "job_a1b2", watching: false, end_reason: "budget_exhausted" },
            { watch_id: "watch_t", source: "job_a1b2", watching: false, end_reason: "auto_removed_terminal" },
            { watch_id: "watch_r", source: "job_a1b2", watching: false, end_reason: "replaced" },
            { watch_id: "watch_x", source: "job_a1b2", watching: false, end_reason: "mystery_future_id" },
          ],
        },
      )}
      live={false}
    />,
  );
  const rows = screen.getByTestId("job-watch-body").textContent ?? "";
  expect(rows).toContain("matched 50 times (budget exhausted)");
  expect(rows).toContain("watched job finished before it could fire");
  expect(rows).toContain("replaced by a newer watch");
  expect(rows).toContain("mystery_future_id");
  expect(rows).not.toContain("budget_exhausted");
  expect(rows).not.toContain("auto_removed_terminal");
  cleanup();
  render(
    <Body
      item={watchItem(
        { operation: "inspect", watch_id: "watch_b" },
        { watch_id: "watch_b", source: "job_a1b2", watching: false, end_reason: "budget_exhausted" },
      )}
      live={false}
    />,
  );
  const inspect = screen.getByTestId("job-watch-body").textContent ?? "";
  expect(inspect).toContain("matched 50 times (budget exhausted)");
  expect(inspect).not.toContain("budget_exhausted");
});

// An ended inspect body renders the end sentence first, then the trigger
// clauses and the note section, mirroring the pending and active branches.

test("an ended inspect body renders the condition and note beside the end reason", () => {
  const d = toolRendererFor("job_watch");
  const Body = d.body!;
  render(
    <Body
      item={watchItem(
        { operation: "inspect", watch_id: "watch_e" },
        {
          watch_id: "watch_e",
          source: "job_a1b2",
          watching: false,
          condition: "output_match: ready|done",
          note: "check the build",
          deliveries: 3,
          end_reason: "cleared",
        },
      )}
      live={false}
    />,
  );
  const body = screen.getByTestId("job-watch-body").textContent ?? "";
  expect(body).toContain("ended");
  expect(body).toContain("cleared");
  expect(body).toContain("ready|done");
  expect(body).toContain("check the build");
  expect(screen.getByTestId("job-watch-note").textContent).toContain("check the build");
});

// A valid watch with only a note and no trigger surfaces the note in its
// summary and body, mirroring the timer-note create conventions. A truly
// conditionless watch without a note stays summary-only.

test("a note-only create body renders the full note section", () => {
  const d = toolRendererFor("job_watch");
  const raw = {
    watch_id: "watch_noteonly",
    source: "job_a1b2",
    watching: true,
    note: "keep an eye on the flaky shard",
    replaced_existing: false,
    fired: false,
  };
  const Body = d.body!;
  render(<Body item={watchItem({ operation: "create" }, raw)} live={false} />);
  expect(screen.getByTestId("job-watch-note").textContent).toContain("keep an eye on the flaky shard");
  expect(d.hasBody?.(watchItem({ operation: "create" }, raw))).toBe(true);
});
