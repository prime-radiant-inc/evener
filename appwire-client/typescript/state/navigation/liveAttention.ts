// Live's attention model as pure functions over the navigation rows the hub
// sends: which band a row sits in (Needs you, Working, Idle), each band's
// order, and the line that says why a row is where it is. The phone Board and
// the web rail both read it, so the two agree on who needs you. The activity
// read (evener/activity/read) is the caller's to fetch and hand in; this file
// has no client of its own. A subagent failure never puts a row in Needs you:
// the session's own activity surfaces count it.
import { DELEGATE_QUIET_AFTER_MS, type DelegateTiming } from "../../delegateDetails";
import { compactDuration, parseTimestampMs } from "../../displayFormat";
import { quietState } from "../../sessionActivity";
import { type AttentionClass, type AttentionFacts, approvalWaiting, attentionState } from "../../sessionAttention";
import { taskSettledCount } from "../../taskListData";
import type { NavigationSessionSummary, SessionActivity } from "../../types.gen";
import { passedQuotaResetText, quotaWaitState, subagentTallyToShow, waitingForQuotaText } from "./selectors";

export type BoardState = AttentionClass;

export type Band = "needsYou" | "working" | "idle";

/** Live's bands in the one attention order every screen reads them in. */
export const LIVE_BAND_ORDER: readonly Band[] = ["needsYou", "working", "idle"];

export interface ClassifiedRow<Row extends NavigationSessionSummary = NavigationSessionSummary> {
  row: Row;
  state: BoardState;
  /** Updates since you last opened it: the row's blue dot, wherever it
   * sits. Absent reads as seen. */
  unseen?: boolean;
}

export interface LiveBands<Row extends NavigationSessionSummary = NavigationSessionSummary> {
  needsYou: ClassifiedRow<Row>[];
  working: ClassifiedRow<Row>[];
  idle: ClassifiedRow<Row>[];
}

const WORDS: Record<BoardState, string> = {
  failed: "Failed",
  question: "Question",
  approval: "Approval",
  awaitingAnswer: "Waiting for you",
  warning: "Warning",
  restartNeeded: "Restart needed",
  working: "Working",
  waiting: "Waiting",
  idle: "Idle",
  shutDown: "Shut down",
};

export function stateWord(state: BoardState): string {
  return WORDS[state];
}

// The states that put a session in the hub's needs_you section on their own.
const EXPLAINED = new Set(["awaiting", "warning", "restartRequired", "errored"]);

/** The hub promotes a session with a pending sandbox escalation into its
 * needs_you section but leaves the row "active" (promotedAttentionLevel in
 * cmd/evener-hub/internal/hubcore/attention.go), so a row there whose state
 * explains nothing else is there for an approval. Since S2a (#2508), the row
 * also carries approval_pending itself, which boardState reads directly; this
 * inference stays because a hub without S2a never sets that flag, so its rows
 * still need the needs_you section's membership to say why they're there. */
export function approvalRefs(needsYouSection: readonly NavigationSessionSummary[]): Set<string> {
  const refs = new Set<string>();
  for (const row of needsYouSection) if (!EXPLAINED.has(row.state)) refs.add(row.ref);
  return refs;
}

export function boardState(row: NavigationSessionSummary, approval: boolean): BoardState {
  return attentionState(row.state, {
    askPending: row.ask_pending,
    approvalPending: approval || row.approval_pending === true,
    awaitingAnswer: row.awaiting_answer === true,
    ...wakeFacts(row),
    offline: row.offline,
  });
}

/** The wake facts a row's own fields carry: the hub's wake_pending flag, and
 * the job, watch and child counts an older hub already sends, so a new client
 * reads a resting row as waiting against either. Pure derivation of the row
 * into attentionState's facts; the precedence lives there. */
export function wakeFacts(row: NavigationSessionSummary): AttentionFacts {
  return {
    wakePending: row.wake_pending === true,
    runningJobs: (row.running_job_count ?? 0) > 0,
    armedWatches: (row.armed_watch_count ?? 0) > 0,
    runningChildren: row.kind === "session" && (subagentTallyToShow(row)?.running ?? 0) > 0,
  };
}

/** Classifies any of the Board's rows, Live's or a category's: the needs_you
 * section marks approvals (approvalRefs), and isSeen and movedSinceSeen
 * say whether anything is new since the person last looked. */
export function rowClassifier<Row extends NavigationSessionSummary = NavigationSessionSummary>(
  needsYouSection: readonly NavigationSessionSummary[],
  isSeen: (row: NavigationSessionSummary) => boolean,
  movedSinceSeen: (row: NavigationSessionSummary) => boolean,
): (row: Row) => ClassifiedRow<Row> {
  const approvals = approvalRefs(needsYouSection);
  return (row) => {
    const state = boardState(row, approvals.has(row.ref));
    return { row, state, unseen: rowUnseen(row, state, isSeen(row), movedSinceSeen(row)) };
  };
}

/** The blue dot (Jesse's ruling): only a live session that has run, and
 * whenever anything is new since you last opened it. A session mid-turn
 * (working, or reporting active) reads the hub alone: a turn end the hub
 * decides (with this phone's pending marks applied), or motion after its seen
 * mark, never this device's own markers. A resting one also counts a turn the
 * device's fallback hasn't seen. An archived session gets no dot at all
 * (#4164): a pin can keep one on the Board while it still runs, and the rail
 * files it as archived, so nothing new rides on it (#4199). */
function rowUnseen(row: NavigationSessionSummary, state: BoardState, seen: boolean, moved: boolean): boolean {
  // An offline row is shutDown (boardState).
  if (!row.live || row.dormant || state === "shutDown") return false;
  // A row the rail files as archived is new to no one (#4164, #4199).
  if (row.archived) return false;
  if (state === "working" || row.state === "active") return (hubTime(row.turn_ended_at) !== null && !seen) || moved;
  return !seen || moved;
}

const BANDS: Record<BoardState, Band | null> = {
  failed: "needsYou",
  question: "needsYou",
  approval: "needsYou",
  awaitingAnswer: "needsYou",
  warning: "needsYou",
  restartNeeded: "needsYou",
  working: "working",
  // A waiting rest is still in flight: something it owns will wake it.
  waiting: "working",
  idle: "idle",
  shutDown: null,
};

export function bandOf(state: BoardState): Band | null {
  return BANDS[state];
}

/** A hub timestamp in milliseconds, or null when the hub sent none or one
 * that doesn't parse. */
export function hubTime(value?: string | null): number | null {
  return parseTimestampMs(value ?? undefined) ?? null;
}

// A row without a readable updated_at sorts as the oldest.
function time(row: NavigationSessionSummary): number {
  return hubTime(row.updated_at) ?? 0;
}
function byRef(a: ClassifiedRow, b: ClassifiedRow): number {
  return a.row.ref < b.row.ref ? -1 : a.row.ref > b.row.ref ? 1 : 0;
}
function oldestFirst(a: ClassifiedRow, b: ClassifiedRow): number {
  return time(a.row) - time(b.row) || byRef(a, b);
}
// Idle and Working's waiting rests order by when the turn ended (S4): updated_at moves on
// renames and model rounds too, so it stands in only for a row without a
// readable turn_ended_at.
function endedTime(row: NavigationSessionSummary): number {
  return hubTime(row.turn_ended_at) ?? time(row);
}
function newestEndedFirst(a: ClassifiedRow, b: ClassifiedRow): number {
  return endedTime(b.row) - endedTime(a.row) || byRef(a, b);
}
// Spec 7.1's order: failed leads, then a question, an approval or an awaited
// answer, then a warning or restart-needed, regardless of age; age breaks
// ties within a band. The hub sorts its needs_you section
// into the same bands (hubapi.NeedsYouBand: failed first, then any row
// awaiting you or with a pending question or approval whatever its own
// state, then everything else). boardState's mark precedence returns
// "warning"/"restartNeeded" for a row before ever consulting
// ask_pending/approval_pending/awaiting_answer, so a warning that also carries
// one of those flags must still read it here directly: the mark stays
// "warning", but the row is blocked on you either way. A restart need outranks an approval
// (approvalWaiting), as in the hub. The approval mark is also checked
// directly, since a hub older than S2a carries no raw approval_pending and the
// mark's own fallback (approvalRefs, inferred from needs_you section
// membership) is the only signal such a row has.
function needsYouRank(item: ClassifiedRow): number {
  if (item.state === "failed") return 0;
  if (
    item.row.ask_pending ||
    item.row.awaiting_answer ||
    approvalWaiting(item.row.state, item.row.approval_pending === true) ||
    item.state === "approval"
  )
    return 1;
  return 2;
}
function needsYouOrder(a: ClassifiedRow, b: ClassifiedRow): number {
  return needsYouRank(a) - needsYouRank(b) || oldestFirst(a, b);
}
// Working holds two kinds of row: a session whose own turn runs and a waiting
// rest that something it owns will wake. The running turns lead: stuck first,
// else keep relative order - Array.prototype.sort is stable, so a comparator
// that only distinguishes stuck from not leaves the hub's own order (ruling
// 10) untouched within each group (spec 7.1, S5). The waiting rests follow,
// newest finished turn first; stuck never lifts one, since its turn is over.
function workingOrder(isStuck: (row: NavigationSessionSummary) => boolean) {
  return (a: ClassifiedRow, b: ClassifiedRow): number => {
    const waiting = Number(a.state === "waiting") - Number(b.state === "waiting");
    if (waiting !== 0) return waiting;
    if (a.state === "waiting") return newestEndedFirst(a, b);
    return Number(isStuck(b.row)) - Number(isStuck(a.row));
  };
}

/** Splits Live into the spec's three bands. Rows from the needs_you section
 * join when Live's loaded pages don't hold them yet, so a session that needs
 * you is never hidden behind "load more"; a row in both keeps its Live copy,
 * which carries the row's children (fork originals and cluster members).
 * Working keeps the hub's Live order (ruling 10) for the sessions whose own
 * turn runs, except a row isStuck marks (S5's quietState "stuck", from the
 * activity poll), which floats to the top of the band (spec 7.1); the waiting
 * rests follow them, newest finished turn first. */
export function liveBands<Row extends NavigationSessionSummary = NavigationSessionSummary>(
  live: readonly Row[],
  needsYouSection: readonly Row[],
  isSeen: (row: NavigationSessionSummary) => boolean,
  isStuck: (row: NavigationSessionSummary) => boolean = () => false,
  movedSinceSeen: (row: NavigationSessionSummary) => boolean = () => false,
): LiveBands<Row> {
  const classify = rowClassifier<Row>(needsYouSection, isSeen, movedSinceSeen);
  const rows = new Map<string, Row>();
  for (const row of live) rows.set(row.ref, row);
  for (const row of needsYouSection) if (!rows.has(row.ref)) rows.set(row.ref, row);
  const bands: LiveBands<Row> = { needsYou: [], working: [], idle: [] };
  for (const row of rows.values()) {
    const item = classify(row);
    const band = bandOf(item.state);
    if (band) bands[band].push(item);
  }
  bands.needsYou.sort(needsYouOrder);
  bands.idle.sort(newestEndedFirst);
  bands.working.sort(workingOrder(isStuck));
  return bands;
}

/** Live's rows, band by band in LIVE_BAND_ORDER. */
export function liveRows<Row extends NavigationSessionSummary = NavigationSessionSummary>(
  bands: LiveBands<Row>,
): ClassifiedRow<Row>[] {
  return LIVE_BAND_ORDER.flatMap((band) => bands[band]);
}

export interface LiveSummary {
  needsYou: number;
  working: number;
  idle: number;
}

/** The Live summary line's counts, or null when fewer than two bands have
 * sessions and the band headers already say it all (spec 7.1). */
export function liveSummary(bands: LiveBands): LiveSummary | null {
  const counts: LiveSummary = {
    needsYou: bands.needsYou.length,
    working: bands.working.length,
    idle: bands.idle.length,
  };
  return Object.values(counts).filter((count) => count > 0).length >= 2 ? counts : null;
}

/** "1 session", "3 sessions": `separator` joins the count to its noun, a
 * no-break space where the two must stay on one line. */
export const plural = (count: number, noun: string, separator = " ") =>
  `${count}${separator}${noun}${count === 1 ? "" : "s"}`;
/** A section's VoiceOver label, shared by its chip and its header. */
export const sectionLabel = (name: string, count: number, noun: string) => `${name}, ${plural(count, noun)}`;

export function summaryText(band: Band, count: number): string {
  if (band === "needsYou") return `${count} ${count === 1 ? "needs you" : "need you"}`;
  return `${count} ${band}`;
}

export type Hue = "danger" | "attention";

/** What a why line says, apart from its words: the state's reason, a wait
 * for a provider's usage limit to reset, the running subagents, a silence
 * (quiet, or long enough to be stuck), the session's latest intent, the job
 * it runs, the armed watches that will wake a rest, or only the state's own
 * word. */
export type WhyKind = "reason" | "quota" | "subagents" | "stuck" | "quiet" | "intent" | "job" | "watches" | "state";

export interface WhyLine {
  /** Absent on a line that stands in for a why line (a held change's). */
  kind?: WhyKind;
  word?: string;
  hue?: Hue;
  /** The line reads "May be stuck" (spec 7.1, 13.1): the whole text draws in
   * the attention ink, since there is no word to color apart from the rest,
   * and the row's meter echoes it. */
  stuck?: boolean;
  text: string;
}

// Until S1 carries the question, the approval's target and the error, the
// reason says what the person can do next.
const REASONS: Partial<Record<BoardState, { hue: Hue; text: string }>> = {
  failed: { hue: "danger", text: "open the session to see what went wrong" },
  question: { hue: "attention", text: "waiting for your answer" },
  approval: { hue: "attention", text: "waiting for your permission" },
  awaitingAnswer: { hue: "attention", text: "waiting for your reply" },
  warning: { hue: "attention", text: "open the session to see it" },
  restartNeeded: { hue: "attention", text: "restart this session to pick up the hub's update" },
};

/** The why line of a session or subagent waiting on its subagents: on the
 * Board, in the tray, in the Agents and Jobs lists and on a subagent's row (spec
 * 13.1). */
export function waitingOnSubagents(count: number): string {
  return `Waiting on ${plural(count, "subagent")}`;
}

/** The why line of a resting row that its own armed watches will wake (spec
 * 13.1's waiting rest): the count says what stands ready to wake it. */
export function waitingOnWatches(count: number): string {
  return `${plural(count, "watch")} armed`;
}

/** No update for this long reads "Quiet" in a session's tray, on a
 * subagent's row and in the Agents and Jobs lists, and dims a subagent row's dot:
 * the shared client's quiet threshold, so every surface flips at the same
 * instant. The tray also waits this long before showing a first model retry.
 * The Board's rows read the package's quietState instead. */
export const AGENT_QUIET_AFTER_MS = DELEGATE_QUIET_AFTER_MS;

/** The why line of a running agent with nothing more to say: Quiet once it
 * has gone AGENT_QUIET_AFTER_MS without an update, else Working. */
export function quietOrWorking(silentMs: number): string {
  return silentMs >= AGENT_QUIET_AFTER_MS ? `Quiet ${compactDuration(silentMs)}` : "Working";
}

/** A running subagent's quietOrWorking line from its timing, with the silence
 * that turns it Quiet (useNowPastQuiet) only while that silence grows with
 * the clock; a snapshot silence has nothing to time. */
export function subagentQuietLine(timing: DelegateTiming): { text: string; quietForMs?: number } {
  const quietFor = timing.quietForMs ?? 0;
  const text = quietOrWorking(quietFor);
  return timing.quietLive ? { text, quietForMs: quietFor } : { text };
}

/** whyLine's working-row text once an activity read exists (S5). The
 * read's running-subagent count (the same count as the row's tally)
 * answers the subagent question outright, even at zero; the row's tally is
 * never consulted. Quiet and stuck read from quietState, which itself
 * withholds both while a subagent runs. Absent either, the row says what
 * the session last set out to do, else the job it is running, else
 * "Working". */
function workingWhyLine(row: NavigationSessionSummary, activity: SessionActivity, msSinceReadMs: number): WhyLine {
  if (activity.runningSubagents > 0) return { kind: "subagents", text: waitingOnSubagents(activity.runningSubagents) };
  const quiet = quietState(activity, msSinceReadMs);
  if (quiet?.state === "stuck")
    return { kind: "stuck", text: `May be stuck · no updates for ${compactDuration(quiet.forMs)}`, stuck: true };
  if (quiet?.state === "quiet") return { kind: "quiet", text: `Quiet ${compactDuration(quiet.forMs)}` };
  return commandOrWorking(row, activity.latestIntent);
}

/** The row's why line. activity and msSinceReadMs are S5's live read (the
 * Board polls evener/activity/read); omitting them keeps every state exactly
 * as it read before S5, including a working row's pre-S5 fallback
 * (workingActivity). A row whose model call waits out a usage limit says
 * when it resumes while that time is still ahead, and past the instant says
 * the retry is pending while the row's summary still names the wait: the
 * daemon keeps serving the wait's summary until the wake, a turn boundary,
 * or the wait's end clears it, so a passed instant is still a live wait and
 * the row must not fall back to "Working" beside one. */
export function whyLine(
  item: ClassifiedRow,
  activity?: SessionActivity,
  msSinceReadMs = 0,
  nowMs = Date.now(),
): WhyLine | null {
  const quota = quotaWaitState(item.row.failure?.resumes_at, nowMs);
  if (quota !== null) {
    return {
      kind: "quota",
      text: quota.phase === "pending" ? passedQuotaResetText() : waitingForQuotaText(quota.remainingMs),
    };
  }
  if (item.state === "working")
    return activity ? workingWhyLine(item.row, activity, msSinceReadMs) : workingActivity(item.row);
  if (item.state === "waiting") return waitingWhyLine(item.row);
  const reason = REASONS[item.state];
  return reason ? { kind: "reason", word: WORDS[item.state], ...reason } : null;
}

/** The why line of a waiting rest: what will wake it, from the evidence the
 * row itself carries - the same sources the wake facts read. Running
 * subagents lead (a person can watch them finish), then the running job's
 * intent or command, then the armed watches; a wake fact the row cannot name
 * (the ordinary-subagent case the hub's flag covers but no row field counts)
 * says only that the row waits. */
function waitingWhyLine(row: NavigationSessionSummary): WhyLine {
  const running = row.subagents?.running ?? 0;
  if (running > 0) return { kind: "subagents", text: waitingOnSubagents(running) };
  if (row.running_job_intent || row.running_job_command) return workingJobLine(row);
  const armed = row.armed_watch_count ?? 0;
  if (armed > 0) return { kind: "watches", text: waitingOnWatches(armed) };
  return { kind: "state", text: stateWord("waiting") };
}

/** What the job a row is running says it is for (the row's running_job_intent),
 * else the command itself, else the bare state word. The intent leads the
 * command because it says what the job is for; the daemon cuts one to a line
 * and drops it when a turn begins (activity_meter.go). A job that stated no
 * intent keeps showing its command. The rail's own status text reads this too,
 * so one precedence serves both surfaces. */
export function workingJobLine(row: NavigationSessionSummary): { kind: "job" | "state"; text: string } {
  if (row.running_job_intent) return { kind: "job", text: row.running_job_intent };
  const command = row.running_job_command;
  return command ? { kind: "job", text: `Running ${command}` } : { kind: "state", text: stateWord("working") };
}

/** A working row's own words, where nothing louder applies: what the session
 * last set out to do (the read's latest tool intent), else the job it is
 * running. */
function commandOrWorking(row: NavigationSessionSummary, latestIntent?: string): WhyLine {
  if (latestIntent) return { kind: "intent", text: latestIntent };
  return workingJobLine(row);
}

/** What a working session is doing when there is no activity read at all (an
 * older hub, before the first poll, or while disconnected): the row's own
 * subagents tally stands in for S5's read (S3). The row no longer nests
 * subagents under its children -- those hold only fork originals and cluster
 * members -- so the tally is the only place a subagent count comes from. */
export function workingActivity(row: NavigationSessionSummary): WhyLine {
  const running = row.subagents?.running ?? 0;
  if (running > 0) return { kind: "subagents", text: waitingOnSubagents(running) };
  return commandOrWorking(row);
}

/** The native session-list chip names running subagents only. */
export function subagentChipText(tally: { running: number }): string {
  return tally.running > 0 ? `${tally.running} running` : "";
}

export interface Usual {
  project?: string;
  host?: string;
}

function mostCommon(values: readonly string[]): string | undefined {
  const counts = new Map<string, number>();
  for (const value of values) if (value) counts.set(value, (counts.get(value) ?? 0) + 1);
  let best: string | undefined;
  let bestCount = 0;
  for (const [value, count] of counts)
    if (count > bestCount || (count === bestCount && best !== undefined && value < best)) {
      best = value;
      bestCount = count;
    }
  return best;
}

/** The fleet's usual project and host: the most common among Live rows. A row
 * prints either only when it differs (spec 7.2). */
export function usualPlace(rows: readonly NavigationSessionSummary[]): Usual {
  return {
    project: mostCommon(rows.map((row) => row.project)),
    host: mostCommon(rows.map((row) => row.host_id)),
  };
}

/** The task in progress, by its own position in the list ("Task 4 of 7 · Fix
 * the settle/drain race", spec 7.2). Null while no task is in progress,
 * finished lists included: the hub omits `current` then (NavigationTaskProgress's
 * doc comment). current_id is the task's stable list position (a session's
 * tasks are only ever appended, never reordered or removed, so id order is
 * list order) and is the number to show: counting done-or-cancelled tasks
 * instead would overstate the position whenever a later task settles before
 * this one, which dependency-driven completion allows. That count is only a
 * fallback for a payload that, contrary to the contract, carries `current`
 * without `current_id`. */
export function taskLine(row: Pick<NavigationSessionSummary, "tasks">): string | null {
  const tasks = row.tasks;
  if (!tasks?.current) return null;
  const position = tasks.current_id ?? taskSettledCount(tasks) + 1;
  return `Task ${position} of ${tasks.total} · ${tasks.current}`;
}

export interface LastLine {
  task?: string;
  project?: string;
  host?: string;
  model?: string;
}

/** The row's last line (spec 7.2): the task in progress first, then the
 * project and host, each only when it differs from the fleet's usual one,
 * then the model's display name (S17) when "Show model on Board rows" is on.
 * Subagent failures never appear here; they show only in the session's
 * Agents chip and list. */
export function lastLine(
  row: NavigationSessionSummary,
  usual: Usual,
  hostLabel: (hostId: string) => string,
  showModel = false,
): LastLine | null {
  const line: LastLine = {};
  const task = taskLine(row);
  if (task) line.task = task;
  if (row.project && row.project !== usual.project) line.project = row.project;
  if (row.host_id !== usual.host) line.host = hostLabel(row.host_id);
  if (showModel && row.model_name) line.model = row.model_name;
  return Object.keys(line).length > 0 ? line : null;
}

/** Names a host by its manifest source's label. A host the manifest doesn't
 * name, or every host before the manifest loads, goes to the fallback. */
export function hostLabeler(
  sources: readonly { id: string; label: string }[] | undefined,
  fallback: (hostId: string) => string = (hostId) => hostId,
): (hostId: string) => string {
  const labels = new Map((sources ?? []).map((source) => [source.id, source.label]));
  return (hostId) => labels.get(hostId) ?? fallback(hostId);
}
