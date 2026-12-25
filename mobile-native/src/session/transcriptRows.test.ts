import {
	makeTranscriptDisplayConfig,
	type ItemModel,
	type ThreadCapabilities,
	type ThreadModel,
	type TurnModel,
} from "@evener/appwire-client";
import type { PendingTurnEntry } from "@evener/appwire-client/state/mutation";
import { describe, expect, it } from "vitest";
import { type MobileTimelineItem, activityDetail, projectedRow } from "../projectedRows";
import { readerKey } from "../readerPosition";
import type { RunStep, TimelineRow } from "../timeline";
import { type GhostSource, ghosts } from "./ghosts";
import {
	answerTo,
	hideAnswerMessages,
	latestSettledTurn,
	liveRunId,
	newRowCount,
	runSummary,
	runSummaryText,
	sessionListGap,
	sessionListKey,
	sessionRows,
	timeMarkerText,
	withGhostRows,
} from "./transcriptRows";

type Activity = Extract<MobileTimelineItem, { kind: "activity" }>;
const step = (id: string, label: string, over: Partial<Activity> = {}): Activity => ({
	kind: "activity",
	id,
	label,
	family: "tool",
	state: "completed",
	detail: {},
	transcriptKey: `key-${id}`,
	turnId: "turn_1",
	...over,
});
const user = (id: string, turnId = "turn_1"): TimelineRow => ({ kind: "user", id, text: id, turnId });
const reply = (id: string, turnId = "turn_1"): TimelineRow => ({
	kind: "assistant",
	id,
	markdown: id,
	streaming: false,
	turnId,
});
const at = (hour: number, minute: number, day = 26) => new Date(Date.UTC(2026, 8, day, hour, minute)).toISOString();
// The conversation the rows were projected from, as the store hands it over:
// one turn holding the items. A Pick<ThreadModel, "turns"> needs each turn's
// id, status and items, so no cast is needed to build one.
const thread = (items: readonly ItemModel[]): Pick<ThreadModel, "turns"> => ({
	turns: [{ id: "turn_1", status: "completed", items: [...items] }],
});
const turn = (
	id: string,
	startedAt?: string,
	completedAt?: string,
): Pick<TurnModel, "id" | "startedAt" | "completedAt"> => ({
	id,
	startedAt,
	completedAt,
});

describe("runs of steps (spec 8.2)", () => {
	it("folds consecutive steps into one run, failures included", () => {
		const rows = sessionRows(
			[user("u"), step("a", "read_file"), step("b", "shell", { state: "failed" }), reply("r")],
			[turn("turn_1")],
		);
		expect(rows.map((row) => row.kind)).toEqual(["user", "run", "assistant"]);
		const run = rows[1];
		if (run?.kind !== "run") throw new Error("expected a run");
		expect(run.steps.map((s) => s.id)).toEqual(["a", "b"]);
		expect(run.transcriptKey).toBe("key-a");
		expect(run.id).toBe("run:a");
	});

	it("keeps subagents, questions and thoughts out of runs", () => {
		const rows = sessionRows(
			[
				step("a", "read_file"),
				step("d", "delegate"),
				step("b", "grep"),
				step("t", "Reasoning", { family: "reasoning" }),
				step("c", "shell"),
			],
			[turn("turn_1")],
		);
		expect(rows.map((row) => (row.kind === "run" ? `run:${row.steps.length}` : row.id))).toEqual([
			"run:1",
			"d",
			"run:1",
			"t",
			"run:1",
		]);
	});

	// Intent shows one line per action, never a folded run: the web draws each
	// tool's intent at that level, and the phone agrees. A failed action is a
	// line of its own too, so its failure never hides behind a run's count
	// (Jesse, 2026-10-18).
	it("leaves each action on its own intent line at Intent, failed ones included", () => {
		const actions = [
			step("a", "read_file", { summaryOnly: true, detail: { description: "Read the runner" } }),
			step("b", "shell", { summaryOnly: true, detail: { description: "Run the tests" } }),
			step("c", "shell", { state: "failed", detail: { error: "exit status 1" } }),
		];
		const intent = makeTranscriptDisplayConfig({ kind: "preset", level: "intent" });
		expect(sessionRows(actions, [turn("turn_1")], { config: intent }).map((row) => row.id)).toEqual(["a", "b", "c"]);
		// Where tool calls show, the same actions still fold into one run.
		const tools = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
		const folded = sessionRows(actions, [turn("turn_1")], { config: tools });
		expect(folded).toHaveLength(1);
		expect(folded[0]).toMatchObject({ kind: "run" });
	});

	it("leaves a question still waiting to the dock (spec 8.2)", () => {
		const live: TimelineRow = {
			kind: "question",
			id: "ask",
			questions: [
				{ key: "q1", callId: "ask", header: "Choice", question: "Keep them?", options: [], multiSelect: false },
			],
		};
		const rows = sessionRows([user("u"), live, reply("r")], [turn("turn_1")]);
		expect(rows.map((row) => row.id)).toEqual(["u", "r"]);
	});

	it("leaves the step in progress, and a live thought, to the tray (ruling 10)", () => {
		const rows = sessionRows(
			[
				step("a", "read_file"),
				step("live", "shell", { state: "running" }),
				step("think", "Reasoning", { family: "reasoning", state: "running" }),
			],
			[turn("turn_1")],
		);
		expect(rows).toHaveLength(1);
		expect(rows[0]?.kind === "run" && rows[0].steps.map((s) => s.id)).toEqual(["a"]);
		expect(sessionRows([step("live", "shell", { state: "running" })], [turn("turn_1")])).toEqual([]);
	});

	it("rides a step's images with the step", () => {
		const rows = sessionRows(
			[
				step("a", "screenshot"),
				{
					kind: "attachments",
					id: "a:attachments",
					items: [{ id: "a:out:0", src: "/doc/image?1" }],
					sourceTranscriptKey: "key-a",
					turnId: "turn_1",
				},
				step("b", "read_file"),
			],
			[turn("turn_1")],
		);
		expect(rows).toHaveLength(1);
		const run = rows[0];
		expect(run?.kind === "run" && run.steps[0]?.images).toEqual([{ id: "a:out:0", src: "/doc/image?1" }]);
	});
});

describe("time markers", () => {
	const turns = [
		turn("turn_1", at(12, 0), at(12, 5)),
		turn("turn_2", at(12, 10), at(12, 12)),
		turn("turn_3", at(12, 30), at(12, 31)),
		turn("turn_4", at(9, 0, 27), at(9, 1, 27)),
	];
	it("marks the first turn, a turn after ten quiet minutes, and a new day", () => {
		const rows = sessionRows(
			[user("u1", "turn_1"), user("u2", "turn_2"), user("u3", "turn_3"), user("u4", "turn_4")],
			turns,
			{ timeZone: "UTC" },
		);
		expect(rows.map((row) => (row.kind === "time" ? `time:${row.turnId}` : row.id))).toEqual([
			"time:turn_1",
			"u1",
			"u2",
			"time:turn_3",
			"u3",
			"time:turn_4",
			"u4",
		]);
	});

	it("splits a run at a marked turn boundary (the first turn of a whole history is marked)", () => {
		const rows = sessionRows(
			[step("a", "read_file", { turnId: "turn_2" }), step("b", "grep", { turnId: "turn_3" })],
			turns,
			{ timeZone: "UTC" },
		);
		expect(rows.map((row) => row.kind)).toEqual(["time", "run", "time", "run"]);
	});

	it("leaves the first loaded turn unmarked while older history is still to load", () => {
		const rows = sessionRows([user("u2", "turn_2"), user("u3", "turn_3")], turns, {
			timeZone: "UTC",
			olderToLoad: true,
		});
		expect(rows.map((row) => (row.kind === "time" ? `time:${row.turnId}` : row.id))).toEqual([
			"u2",
			"time:turn_3",
			"u3",
		]);
	});

	it("keeps the first row's key across an older page, with steps and a delegate_send among them", () => {
		// Before: the latest page, with more above. After: the page above
		// prepended. The first key before must still be in the list after, so
		// the list can find where its window moved to.
		const latest = [
			user("u2", "turn_2"),
			step("s2", "delegate_send", { turnId: "turn_2" }),
			step("s3", "shell", { turnId: "turn_2" }),
			user("u3", "turn_3"),
		];
		const before = sessionRows(latest, turns, { timeZone: "UTC", olderToLoad: true });
		const after = sessionRows([user("u1", "turn_1"), ...latest], turns, { timeZone: "UTC", olderToLoad: true });
		const first = before[0]?.id;
		expect(first).toBeDefined();
		expect(after.map((row) => row.id)).toContain(first);
		// Once nothing older is left, the first turn gets its marker back.
		const whole = sessionRows([user("u1", "turn_1"), ...latest], turns, { timeZone: "UTC" });
		expect(whole[0]).toMatchObject({ kind: "time", turnId: "turn_1" });
	});

	// The reducer can seat a notice in the display turn that holds its recorded
	// item, and the notice keeps its own turn id, so one turn's rows can have
	// another turn's row inside them. When the outer turn resumes, its start is
	// compared against the notice's turn, which carries no times — read as a
	// gap — so a second marker for the same turn would appear, and the
	// transcript's FlatList keys rows by id, so the two markers collide.
	it("marks a turn once when another turn's row sits inside it", () => {
		const notice: TimelineRow = {
			kind: "notice",
			id: "n",
			origin: "system",
			family: "lifecycle",
			tone: "info",
			text: "note",
			turnId: "turn_2",
		};
		const rows = sessionRows(
			[user("u", "turn_1"), notice, reply("r", "turn_1")],
			[turn("turn_1", at(12, 0), at(12, 5)), turn("turn_2")],
			{ timeZone: "UTC" },
		);
		expect(rows.map((row) => (row.kind === "time" ? `time:${row.turnId}` : row.id))).toEqual([
			"time:turn_1",
			"u",
			"n",
			"r",
		]);
	});

	// A goal continuation turn can start well inside the ten-minute window, so
	// no marker separates it from the turn before it. The run still has to end
	// at the turn change, or its steps mix two turns' worth of work under one
	// id and duration.
	it("ends a run at a turn change even without a marker (a goal continuation)", () => {
		const rows = sessionRows(
			[step("a", "read_file", { turnId: "turn_1" }), step("b", "grep", { turnId: "turn_2" })],
			[turn("turn_1", at(12, 0), at(12, 5)), turn("turn_2", at(12, 8))],
			{ timeZone: "UTC" },
		);
		expect(rows.map((row) => row.kind)).toEqual(["time", "run", "run"]);
		expect(rows[1]?.kind === "run" && rows[1].steps.map((s) => s.id)).toEqual(["a"]);
		expect(rows[2]?.kind === "run" && rows[2].steps.map((s) => s.id)).toEqual(["b"]);
	});

	it("reads Today, Yesterday, a weekday, or a date", () => {
		const now = Date.UTC(2026, 8, 26, 18, 0);
		// Today reads its time with its own word, apart from yesterday's.
		const today = timeMarkerText(Date.UTC(2026, 8, 26, 14, 14), now, "UTC");
		expect(today).toContain("2:14 PM");
		expect(today.replace("2:14 PM", "")).not.toBe(
			timeMarkerText(Date.UTC(2026, 8, 25, 14, 14), now, "UTC").replace("2:14 PM", ""),
		);
		expect(timeMarkerText(Date.UTC(2026, 8, 25, 9, 3), now, "UTC")).toBe("Yesterday 9:03 AM");
		expect(timeMarkerText(Date.UTC(2026, 8, 22, 9, 3), now, "UTC")).toBe("Tue 9:03 AM");
		expect(timeMarkerText(Date.UTC(2026, 8, 12, 9, 3), now, "UTC")).toBe("Sep 12, 9:03 AM");
	});

	// "Yesterday" has to be the zone's previous calendar date, not "24 hours
	// ago"; those disagree across a DST change.
	it("counts calendar days, so Yesterday survives a DST change", () => {
		// America/New_York's 2026 DST began 2026-03-08 at 2 AM local, so that
		// day has only 23 wall-clock hours: subtracting a flat 24h from "now"
		// (00:30 local on March 9) lands on March 7, not March 8.
		expect(timeMarkerText(Date.UTC(2026, 2, 8, 13, 3), Date.UTC(2026, 2, 9, 4, 30), "America/New_York")).toBe(
			"Yesterday 9:03 AM",
		);
	});

	it("keeps the weekday window to whole calendar days", () => {
		const now = Date.UTC(2026, 8, 26, 18, 0);
		expect(timeMarkerText(Date.UTC(2026, 8, 20, 17, 0), now, "UTC")).toBe("Sun 5:00 PM");
		expect(timeMarkerText(Date.UTC(2026, 8, 19, 20, 0), now, "UTC")).toBe("Sep 19, 8:00 PM");
	});
});

describe("the live run", () => {
	it("finds the last run of the active turn among runs of two turns", () => {
		const rows = sessionRows(
			[
				step("a", "read_file", { turnId: "turn_1" }),
				step("b", "grep", { turnId: "turn_2" }),
				reply("mid", "turn_2"),
				step("c", "shell", { turnId: "turn_2" }),
			],
			[turn("turn_1"), turn("turn_2")],
		);
		expect(liveRunId(rows, "turn_2")).toBe("run:c");
	});

	it("finds nothing with no active turn", () => {
		const rows = sessionRows([step("a", "read_file", { turnId: "turn_1" })], [turn("turn_1")]);
		expect(liveRunId(rows, undefined)).toBeUndefined();
	});

	it("finds nothing when the active turn has no run yet", () => {
		const rows = sessionRows([user("u", "turn_1")], [turn("turn_1")]);
		expect(liveRunId(rows, "turn_1")).toBeUndefined();
	});
});

describe("a run's one line", () => {
	// A shell step as projectedRows builds it: its arguments, and its words,
	// whose target is the command with the session's own cd left out.
	const shell = (id: string, command: string | undefined, over: Partial<Activity> = {}): RunStep => {
		const detail =
			command === undefined ? {} : { arguments: JSON.stringify({ command }), words: { verb: "Ran", target: command } };
		return step(id, "shell", { ...over, detail: { ...detail, ...over.detail } });
	};

	it("counts steps, says what they did, and how long the run took", () => {
		const steps: RunStep[] = [
			...Array.from({ length: 6 }, (_, n) =>
				step(`r${n}`, "read_file", { detail: { startedAtMs: 1_000 * n, endedAtMs: 1_000 * n + 500 } }),
			),
			shell("s1", "go test ./agent/...", {
				state: "failed",
				detail: { arguments: JSON.stringify({ command: "go test ./agent/..." }), startedAtMs: 6_000, endedAtMs: 6_500 },
			}),
			shell("s2", "go test ./agent/... -run X", {
				state: "failed",
				detail: {
					arguments: JSON.stringify({ command: "go test ./agent/... -run X" }),
					startedAtMs: 6_500,
					endedAtMs: 7_000,
				},
			}),
			shell("s3", "go test ./agent/", {
				detail: { arguments: JSON.stringify({ command: "go test ./agent/" }), startedAtMs: 10_000, endedAtMs: 480_000 },
			}),
			...Array.from({ length: 3 }, (_, n) =>
				step(`e${n}`, "edit_file", { detail: { startedAtMs: 20_000 + n * 1_000, endedAtMs: 20_500 + n * 1_000 } }),
			),
		];
		const summary = runSummary(steps);
		expect(summary).toEqual({
			steps: 12,
			durationMs: 480_000,
			parts: [
				{ key: "read", family: "read", text: "read 6 files", count: 6, failed: 0 },
				{ key: "shell", family: "shell", text: "ran go test", count: 3, name: "go test", failed: 2 },
				{ key: "edit", family: "edit", text: "edited 3 files", count: 3, failed: 0 },
			],
			failed: 2,
		});
		expect(runSummaryText(summary)).toBe("12 steps · 8m · read 6 files, ran go test (2 failed), edited 3 files");
	});

	it("says one step, and names commands only when it knows them all", () => {
		expect(runSummaryText(runSummary([step("a", "read_file")]))).toBe("1 step · read 1 file");
		expect(runSummary([shell("a", "go test"), shell("b", "npm run check")]).parts).toEqual([
			{ key: "shell", family: "shell", text: "ran 2 commands", count: 2, failed: 0 },
		]);
		expect(runSummary([shell("a", undefined), shell("b", "go test")]).parts).toEqual([
			{ key: "shell", family: "shell", text: "ran 2 commands", count: 2, failed: 0 },
		]);
		expect(runSummary([shell("a", "ls -la")]).parts).toEqual([
			{ key: "shell", family: "shell", text: "ran ls", count: 1, name: "ls", failed: 0 },
		]);
	});

	it("names the program a command ran, not the cd to the session's own directory", () => {
		const cd = shell("a", "go test ./...", {
			detail: { arguments: JSON.stringify({ command: "cd /repo && go test ./..." }) },
		});
		expect(runSummary([cd]).parts).toEqual([
			{ key: "shell", family: "shell", text: "ran go test", count: 1, name: "go test", failed: 0 },
		]);
	});

	// A step whose times the hub didn't send, or that don't parse, carries no
	// clock times, so a duration read from only some steps would understate
	// the run. It is said only when every step in the run carries both.
	it("says how long only when every step carries its clock times", () => {
		expect(
			runSummary([
				step("a", "grep", { detail: { startedAtMs: 1_000, endedAtMs: 2_000 } }),
				step("b", "glob", { detail: { startedAtMs: 4_000, endedAtMs: 6_000 } }),
			]),
		).toMatchObject({
			durationMs: 5_000,
			parts: [{ text: "searched 2 times", failed: 0 }],
		});
		expect(
			runSummary([
				step("a", "grep", { detail: { startedAtMs: 1_000, endedAtMs: 2_000 } }),
				step("b", "glob", { detail: { durationMs: 3_000 } }),
			]).durationMs,
		).toBeUndefined();
		expect(runSummary([step("a", "grep")]).durationMs).toBeUndefined();
		expect(runSummaryText(runSummary([step("a", "grep")]))).toBe("1 step · searched once");
	});

	// At Intent, the phone's default level, every settled step shows only its
	// summary. It still keeps its two clock times, so the run it folds into
	// says how long it took, as spec 8.2's run line does (Jesse, 2026-09-27).
	it("says how long a run of summary-only steps took, as at Intent", () => {
		const summarized = (id: string, startedAt: string, completedAt: string) =>
			projectedRow({
				kind: "intent",
				id: `intent:${id}`,
				turnId: "turn_1",
				sourceIndex: 0,
				sourceItemId: id,
				rationale: `Read ${id}`,
				failed: false,
				item: {
					id,
					turnId: "turn_1",
					type: "commandExecution",
					toolName: "read_file",
					text: "",
					startedAt,
					completedAt,
				},
			});
		const steps = [summarized("a", at(12, 0), at(12, 1)), summarized("b", at(12, 2), at(12, 8))];
		expect(steps.every((row) => row?.kind === "activity" && row.summaryOnly === true)).toBe(true);
		const [run] = sessionRows(
			steps.filter((row) => row !== null),
			[turn("turn_1")],
		);
		expect(run?.kind === "run" && runSummaryText(runSummary(run.steps))).toBe("2 steps · 8m · read 2 files");
	});

	it("groups the rest by kind, in the order they first appear", () => {
		expect(
			runSummary([
				step("a", "web_fetch"),
				step("b", "task_list"),
				step("c", "web_search"),
				step("d", "use_skill", { detail: { arguments: JSON.stringify({ skill_name: "brainstorming" }) } }),
			]).parts.map((part) => part.text),
		).toEqual(["fetched 1 page", "checked the task list", "searched the web once", "used skill brainstorming"]);
	});

	// Never "N other steps": MCP tools share one part, which names their
	// server when there is one, and each tool no summary covers gets a part
	// of its own in words.
	it("names the MCP tools and each tool no summary covers", () => {
		expect(
			runSummary([
				step("a", "github__create_issue"),
				step("b", "github__list_issues"),
				step("c", "linear_app__list_issues"),
				step("d", "reindex_workspace"),
				step("e", "reindex_workspace"),
				step("f", "use_skill", { detail: { arguments: JSON.stringify({ skill_name: "a" }) } }),
				step("g", "use_skill", { detail: { arguments: JSON.stringify({ skill_name: "b" }) } }),
			]).parts.map((part) => [part.key, part.text]),
		).toEqual([
			["mcp", "used 3 MCP tools"],
			["tool:reindex workspace", "used reindex workspace 2 times"],
			["skill", "used 2 skills"],
		]);
		expect(
			runSummary([step("a", "github__create_issue"), step("b", "github__list_issues")]).parts.map((part) => part.text),
		).toEqual(["used github 2 times"]);
	});

	// The session's housekeeping tools say what they did in a run's line, in
	// the same words as their own step lines (the package's housekeeping
	// words), each tool a part of its own.
	it("says what each housekeeping tool did", () => {
		expect(
			runSummary([
				step("a", "notes_agent_set", { detail: { arguments: JSON.stringify({ note: "Drain first." }) } }),
				step("b", "urls_add"),
				step("c", "urls_add"),
				step("d", "update_goal"),
				step("e", "communicate"),
			]).parts.map((part) => part.text),
		).toEqual([
			"updated its note once",
			"added a link 2 times",
			"updated the goal once",
			"reported to its parent once",
		]);
	});

	// A call that only clears a note says so in the run's line, as its own
	// step line does, apart from calls that set one. A call that failed cleared
	// nothing, so it groups with the sets however its arguments look. The
	// details come from the projection, as a real row's do.
	it("says a housekeeping call that only cleared a note apart", () => {
		const housekeeping = (id: string, toolName: string, args: Record<string, unknown>, output?: string) =>
			step(id, toolName, {
				detail: activityDetail({
					id,
					turnId: "t1",
					type: "commandExecution",
					text: "",
					toolName,
					argumentsJSON: JSON.stringify(args),
					...(output === undefined ? {} : { output }),
				}),
			});
		// A rejected argument: the call stored nothing, so it is no clear.
		const rejected = step("e", "notes_agent_set", {
			detail: activityDetail({
				id: "e",
				turnId: "t1",
				type: "commandExecution",
				text: "",
				toolName: "notes_agent_set",
				argumentsJSON: JSON.stringify({ note: "" }),
				error: "invalid arguments: additional properties not allowed",
			}),
		});
		expect(
			runSummary([
				housekeeping("a", "notes_agent_set", { note: "Drain first." }),
				housekeeping("b", "notes_agent_set", { note: "" }),
				housekeeping("c", "compact_context", { note_to_self: "" }, "Note cleared. No compaction requested."),
				housekeeping("d", "compact_context", { note_to_self: "Next: race." }),
				rejected,
			]).parts.map((part) => part.text),
		).toEqual([
			"updated its note 2 times",
			"cleared its note once",
			"cleared its compaction note once",
			"asked for a context compaction once",
		]);
	});

	// A row whose call's arguments were not retained still says what it did:
	// the stored note the result carried tells a clear from a set, as the
	// step's own line does.
	it("says a result-only note clear apart from a set", () => {
		const resultOnly = (id: string, agentNote: string) =>
			step(id, "notes_agent_set", {
				detail: activityDetail({
					id,
					turnId: "t1",
					type: "commandExecution",
					text: "",
					toolName: "notes_agent_set",
					output: "Agent note recorded.",
					raw: { agentNote },
				}),
			});
		expect(runSummary([resultOnly("a", ""), resultOnly("b", "Drain first.")]).parts.map((part) => part.text)).toEqual([
			"cleared its note once",
			"updated its note once",
		]);
	});

	// At Intent a settled step with a rationale keeps its words but not its
	// arguments or output (projectedRows' intentRow), so a run can't tell a
	// clear from a set: it says what the tool usually does, never a clear.
	it("says a summary-only housekeeping step's usual action", () => {
		const summarized = (id: string, label: string, verb: string) =>
			step(id, label, { summaryOnly: true, detail: { description: `Rationale ${id}`, words: { verb } } });
		expect(
			runSummary([
				summarized("a", "notes_agent_set", "Updated its note"),
				summarized("b", "compact_context", "Asked for a context compaction"),
			]).parts.map((part) => part.text),
		).toEqual(["updated its note once", "asked for a context compaction once"]);
	});

	it("says a run updated the task list, or only checked it", () => {
		const tasks = (id: string, args: Record<string, unknown>): RunStep =>
			step(id, "task_list", { detail: { arguments: JSON.stringify(args) } });
		const update = { update: [{ id: 1, status: "done" }] };
		expect(runSummary([tasks("a", update)]).parts.map((part) => part.text)).toEqual(["updated the task list"]);
		expect(runSummary([tasks("a", {}), tasks("b", {})]).parts.map((part) => part.text)).toEqual([
			"checked the task list 2 times",
		]);
		// One change among the reads makes the part an update.
		expect(runSummary([tasks("a", {}), tasks("b", update)]).parts.map((part) => part.text)).toEqual([
			"updated the task list 2 times",
		]);
	});

	it("says whether a run read or updated memory, with mutation taking precedence", () => {
		const memory = (id: string, label: string) => step(id, label);
		expect(runSummary([memory("a", "memory_read")]).parts.map((part) => part.text)).toEqual(["read memory"]);
		expect(
			runSummary([memory("a", "memory_read"), memory("b", "memory_search")]).parts.map((part) => part.text),
		).toEqual(["read memory 2 times"]);
		expect(runSummary([memory("a", "memory_write")]).parts.map((part) => part.text)).toEqual(["updated memory"]);
		expect(
			runSummary([memory("a", "memory_read"), memory("b", "memory_edit"), memory("c", "memory_delete")]).parts.map(
				(part) => part.text,
			),
		).toEqual(["updated memory twice"]);
	});
});

describe("a run's transcript reads and session searches", () => {
	const texts = (steps: RunStep[]) => runSummary(steps).parts.map((part) => part.text);

	it("counts the transcripts a run read", () => {
		expect(texts([step("a", "read_transcript")])).toEqual(["read a transcript"]);
		expect(texts([step("a", "read_transcript"), step("b", "read_session_transcript")])).toEqual(["read 2 transcripts"]);
	});

	it("says how often a run searched sessions", () => {
		expect(texts([step("a", "find_session_transcripts")])).toEqual(["searched sessions"]);
		expect(texts([step("a", "find_session_transcripts"), step("b", "find_session_transcripts")])).toEqual([
			"searched sessions 2 times",
		]);
	});
});

// An ask_user call takes a row of its own (QuestionHistory), so it only
// reaches a run's line when a caller hands one over directly.
describe("a run's questions", () => {
	it("says how many questions a run asked", () => {
		const texts = (steps: RunStep[]) => runSummary(steps).parts.map((part) => part.text);
		const asking = (id: string, headers: string[]) =>
			step(id, "ask_user", {
				detail: {
					arguments: JSON.stringify({
						questions: headers.map((header) => ({
							header,
							question: "?",
							options: [{ label: "Yes", description: "." }],
						})),
					}),
				},
			});
		expect(texts([asking("a", ["Deploy"])])).toEqual(["asked a question"]);
		// Questions, not calls: one call can ask several.
		expect(texts([asking("a", ["Deploy", "Notify"])])).toEqual(["asked 2 questions"]);
		expect(texts([asking("a", ["Deploy"]), asking("b", ["Notify", "Tag"])])).toEqual(["asked 3 questions"]);
		// A call whose questions don't parse, or that lists none, still asked
		// something: parseAskUserQuestions gives no list rather than an empty one.
		expect(texts([step("a", "ask_user")])).toEqual(["asked a question"]);
		expect(texts([asking("a", [])])).toEqual(["asked a question"]);
	});
});

describe("a run's messages to subagents", () => {
	// A send reads the same under the live name and the retired one.
	it("says how many messages a run sent to subagents", () => {
		const texts = (steps: RunStep[]) => runSummary(steps).parts.map((part) => part.text);
		expect(texts([step("a", "delegate_send")])).toEqual(["sent a message"]);
		expect(texts([step("a", "delegate_send"), step("b", "job_send_message")])).toEqual(["sent 2 messages"]);
	});
});

describe("a run's job steps", () => {
	it("says how often a run managed jobs", () => {
		const texts = (steps: RunStep[]) => runSummary(steps).parts.map((part) => part.text);
		expect(texts([step("a", "job_status")])).toEqual(["managed jobs once"]);
		expect(texts([step("a", "job_list"), step("b", "job_stop")])).toEqual(["managed jobs 2 times"]);
	});
});

describe("a run's worktree steps", () => {
	it("says how often a run managed worktrees", () => {
		const texts = (steps: RunStep[]) => runSummary(steps).parts.map((part) => part.text);
		expect(texts([step("a", "manage_worktree")])).toEqual(["managed worktrees once"]);
		expect(texts([step("a", "manage_worktree"), step("b", "manage_worktree")])).toEqual(["managed worktrees 2 times"]);
	});
});

describe("rows that arrived while you read above the end", () => {
	const rows: TimelineRow[] = [user("u1"), reply("a1"), user("u2"), reply("a2")];
	const seen = new Set(["u1", "a1"]);

	it("counts the rows after the last one you had", () => {
		expect(newRowCount(rows, seen)).toBe(2);
	});

	it("never counts older history that loaded above", () => {
		expect(newRowCount([user("u0"), reply("a0"), ...rows], seen)).toBe(2);
	});

	it("leaves time markers out of the count", () => {
		const marked: TimelineRow[] = [
			...rows.slice(0, 2),
			{ kind: "time", id: "time:turn_2", turnId: "turn_2", at: 0 },
			...rows.slice(2),
		];
		expect(newRowCount(marked, seen)).toBe(2);
	});

	it("is zero when nothing new arrived", () => {
		expect(newRowCount(rows, new Set(["u1", "a1", "u2", "a2"]))).toBe(0);
	});
});

describe("the turn you have seen at the end (ruling 31)", () => {
	it("is the latest turn that is not still in progress", () => {
		const turns = [
			{ id: "turn_1", status: "completed" },
			{ id: "turn_2", status: "failed" },
			{ id: "turn_3", status: "inProgress" },
		];
		expect(latestSettledTurn({ turns })).toBe("turn_2");
	});

	it("is nothing without a conversation or a settled turn", () => {
		expect(latestSettledTurn(null)).toBeUndefined();
		expect(latestSettledTurn({ turns: [{ id: "turn_1", status: "inProgress" }] })).toBeUndefined();
	});
});

describe("answers you gave a question", () => {
	const questionArgs = JSON.stringify({
		questions: [{ header: "Choice", question: "Keep or drop?", options: [{ label: "Drop them", description: "" }] }],
	});
	const question = step("q", "ask_user", { detail: { arguments: questionArgs } });
	const answer: TimelineRow = {
		kind: "user",
		id: "ans",
		text: '[answers]\n1. [Choice] → "Drop them"',
		turnId: "turn_1",
	};

	// The conversation the rows were projected from: the ask calls with the
	// arguments they asked with, and the user messages with the answer links
	// the server stamped (the rows themselves carry no link — the hide reads
	// the model, as the recap it mirrors does).
	const askItem = (id: string, over: Partial<ItemModel> = {}): ItemModel => ({
		id,
		turnId: "turn_1",
		type: "commandExecution",
		toolName: "ask_user",
		status: "completed",
		text: "",
		...over,
	});
	const askQuestionItem = (id: string, argumentsJSON: string, over: Partial<ItemModel> = {}): ItemModel => ({
		...askItem(id, over),
		argumentsJSON,
	});
	const message = (id: string, text: string, over: Partial<ItemModel> = {}): ItemModel => ({
		id,
		turnId: "turn_1",
		type: "userMessage",
		text,
		...over,
	});

	it("leave the transcript: the question row shows the answer", () => {
		const model = thread([askQuestionItem("q", questionArgs), message("ans", answer.text)]);
		expect(hideAnswerMessages([question, answer, reply("r")], model).rows.map((row) => row.id)).toEqual(["q", "r"]);
	});

	it("leave a recorded answer row whose transcript key is not its item id", () => {
		// A recorded reply's row and the model item are one wire item under two
		// spellings of its identity: history stamps a transcript key, and the row
		// keys by it (readerKey), while the item keeps the id the daemon minted
		// (apptranscript's item_user_N). Looking the row up by the item id alone
		// finds nothing, so every reloaded transcript keeps the duplicate row
		// #6328 removes.
		const transcriptKey = "apptranscript-item-v1:turn_1:3:1";
		const recorded: TimelineRow = { ...answer, transcriptKey };
		const model = thread([askQuestionItem("q", questionArgs), message("ans", answer.text, { transcriptKey })]);
		const hidden = hideAnswerMessages([question, recorded, reply("r")], model);
		expect(hidden.rows.map((row) => row.id)).toEqual(["q", "r"]);
		expect([...hidden.standIns]).toEqual([[transcriptKey, readerKey(question)]]);
	});

	it("stay when no question came before them", () => {
		const model = thread([message("u", "u"), message("ans", answer.text)]);
		expect(hideAnswerMessages([user("u"), answer], model).rows.map((row) => row.id)).toEqual(["u", "ans"]);
	});

	it("stay when the question row before them can't show its questions", () => {
		const unreadable = step("q", "ask_user", { detail: { arguments: "{not json" } });
		const model = thread([askQuestionItem("q", "{not json"), message("ans", answer.text)]);
		expect(hideAnswerMessages([unreadable, answer], model).rows.map((row) => row.id)).toEqual(["q", "ans"]);
	});

	it("stay when they only look like answers", () => {
		const typed: TimelineRow = { kind: "user", id: "typed", text: "[answers]\nsee above", turnId: "turn_1" };
		const model = thread([askQuestionItem("q", questionArgs), message("typed", typed.text)]);
		expect(hideAnswerMessages([question, typed], model).rows.map((row) => row.id)).toEqual(["q", "typed"]);
	});

	it("stay when their own question can't show itself, even after an earlier answer", () => {
		// The first question's recap claims the first answer, and the second
		// question's row can't recap anything (its questions don't parse), so
		// nothing recaps the second answer and it stays.
		const unreadable = step("q2", "ask_user", { detail: { arguments: "{not json" } });
		const second: TimelineRow = {
			kind: "user",
			id: "ans2",
			text: '[answers]\n1. [Choice] → "Drop them"',
			turnId: "turn_1",
		};
		const model = thread([
			askQuestionItem("q", questionArgs),
			message("ans", answer.text),
			askQuestionItem("q2", "{not json"),
			message("ans2", second.text),
		]);
		expect(hideAnswerMessages([question, answer, unreadable, second], model).rows.map((row) => row.id)).toEqual([
			"q",
			"q2",
			"ans2",
		]);
	});

	it("leave every other row alone", () => {
		const rows: TimelineRow[] = [
			question,
			user("u"),
			{ kind: "user", id: "plain", text: "[answers] are here", turnId: "turn_1" },
			reply("r"),
		];
		const model = thread([
			askQuestionItem("q", questionArgs),
			message("u", "u"),
			message("plain", "[answers] are here"),
		]);
		expect(hideAnswerMessages(rows, model).rows).toEqual(rows);
	});

	const proseAnswer: TimelineRow = {
		kind: "user",
		id: "prose",
		text: "sure, go with Yes",
		turnId: "turn_2",
	};
	const proseItem = message("prose", proseAnswer.text, { turnId: "turn_2", answerToTurnIds: ["turn_1"] });

	it("leave the transcript when the answer link names their question's turn", () => {
		// A free-prose reply the wire stamps with the round it answers shows
		// beneath its question too (#6328); the raw row must not show as well.
		const model = thread([askQuestionItem("q", questionArgs), proseItem]);
		expect(hideAnswerMessages([question, proseAnswer, reply("r")], model).rows.map((row) => row.id)).toEqual([
			"q",
			"r",
		]);
	});

	it("stay whole when the recap carries only their first line", () => {
		// The recap is one collapsed line, so a multi-line reply reaches it cut
		// to its first line and an ellipsis. Hiding the raw row would put the
		// rest of the answer out of reach on the phone, so it stays.
		const body = "sure, go with Yes\nthe second line\nand a third";
		const multiline: TimelineRow = { kind: "user", id: "multi", text: body, turnId: "turn_2" };
		const model = thread([
			askQuestionItem("q", questionArgs),
			message("multi", body, { turnId: "turn_2", answerToTurnIds: ["turn_1"] }),
		]);
		expect(hideAnswerMessages([question, multiline], model).rows.map((row) => row.id)).toEqual(["q", "multi"]);
	});

	it("leave a one-line prose answer, whose recap says all of it", () => {
		// The same reply on one line has nothing the raw row adds, so the hide
		// still covers it — the multi-line refusal above is about lost text,
		// not about prose.
		const model = thread([askQuestionItem("q", questionArgs), proseItem]);
		expect(hideAnswerMessages([question, proseAnswer], model).rows.map((row) => row.id)).toEqual(["q"]);
	});

	it("name a stand-in that the hide itself keeps, so a moved selection cannot land nowhere", () => {
		// Find moves a selection on a hidden answer to its question row. That
		// row must survive the hide, or the selection would just move the hole.
		// The only rows this filter drops are user rows, and a stand-in is
		// always the ask activity row.
		const model = thread([askQuestionItem("q", questionArgs), proseItem]);
		const rows = [question, proseAnswer];
		const hidden = hideAnswerMessages(rows, model);
		// The hidden row's own key maps to the question row, and the rows and
		// the stand-ins come back together so a caller cannot hold one without
		// the other.
		expect([...hidden.standIns]).toEqual([[readerKey(proseAnswer), readerKey(question)]]);
		expect(hidden.rows.map((row) => readerKey(row))).toEqual([readerKey(question)]);
	});

	it("stay when the turn their link names asked no readable question here", () => {
		const offWindow: TimelineRow = {
			kind: "user",
			id: "off",
			text: "an answer to a round whose question row is not in these rows",
			turnId: "turn_2",
		};
		const model = thread([
			askQuestionItem("q", questionArgs),
			message("off", offWindow.text, { turnId: "turn_2", answerToTurnIds: ["turn_9"] }),
		]);
		expect(hideAnswerMessages([question, offWindow], model).rows.map((row) => row.id)).toEqual(["q", "off"]);
	});

	it("stay when the question their link names cannot show its questions", () => {
		const unreadable = step("q3", "ask_user", { detail: { arguments: "{not json" }, turnId: "turn_3" });
		const linked: TimelineRow = { kind: "user", id: "linked", text: "free prose", turnId: "turn_4" };
		const model = thread([
			askQuestionItem("q3", "{not json", { turnId: "turn_3" }),
			message("linked", "free prose", { turnId: "turn_4", answerToTurnIds: ["turn_3"] }),
		]);
		expect(hideAnswerMessages([unreadable, linked], model).rows.map((row) => row.id)).toEqual(["q3", "linked"]);
	});

	it("stay when the question row's own arguments no longer read, even if the model's do", () => {
		// The rows carry a bounded copy of the arguments (MAX_ITEM_BYTES) while
		// the model keeps them whole, so a row can lose its questions to the
		// bound after the model answered fine. The row is what draws the recap;
		// with no questions it draws none, and the reply must stay visible.
		const truncated = step("q", "ask_user", { detail: { arguments: '{"questions":[{"header":"Choice"' } });
		const model = thread([askQuestionItem("q", questionArgs), message("ans", answer.text)]);
		expect(hideAnswerMessages([truncated, answer], model).rows.map((row) => row.id)).toEqual(["q", "ans"]);
	});

	it("stay when the question their link names errored, so nothing recaps them", () => {
		const denied = step("q", "ask_user", { detail: { arguments: questionArgs } });
		const linked: TimelineRow = { kind: "user", id: "linked", text: "free prose", turnId: "turn_2" };
		const model = thread([
			askQuestionItem("q", questionArgs, { error: "ask denied" }),
			message("linked", "free prose", { turnId: "turn_2", answerToTurnIds: ["turn_1"] }),
		]);
		expect(hideAnswerMessages([denied, linked], model).rows.map((row) => row.id)).toEqual(["q", "linked"]);
	});

	it("stay when the turn their link names holds sibling ask calls the recap cannot choose between", () => {
		// The link names the execution turn, not the call: with two acked asks
		// in one turn, free prose could answer either, so the recap refuses to
		// claim it for either — and the raw row is the only place the answer
		// shows. Hiding it would lose the answer entirely.
		const secondArgs = JSON.stringify({
			questions: [{ header: "Second", question: "Which one?", options: [{ label: "A", description: "" }] }],
		});
		const second = step("q2", "ask_user", { detail: { arguments: secondArgs } });
		const either: TimelineRow = { kind: "user", id: "either", text: "do the first thing", turnId: "turn_2" };
		const model = thread([
			askQuestionItem("q", questionArgs),
			askQuestionItem("q2", secondArgs),
			message("either", either.text, { turnId: "turn_2", answerToTurnIds: ["turn_1"] }),
		]);
		expect(hideAnswerMessages([question, second, either], model).rows.map((row) => row.id)).toEqual([
			"q",
			"q2",
			"either",
		]);
	});

	it("hide a composed reply that names, by a distinct header, which sibling ask it answers", () => {
		const alphaArgs = JSON.stringify({
			questions: [{ header: "Deploy?", question: "Ship now?", options: [{ label: "Yes", description: "" }] }],
		});
		const betaArgs = JSON.stringify({
			questions: [{ header: "Beta", question: "Which database?", options: [{ label: "Postgres", description: "" }] }],
		});
		const alpha = step("qa", "ask_user", { detail: { arguments: alphaArgs } });
		const beta = step("qb", "ask_user", { detail: { arguments: betaArgs } });
		const either: TimelineRow = { kind: "user", id: "ans", text: '[answers]\n1. [Deploy?] → "Yes"', turnId: "turn_2" };
		const model = thread([
			askQuestionItem("qa", alphaArgs),
			askQuestionItem("qb", betaArgs),
			message("ans", either.text, { turnId: "turn_2", answerToTurnIds: ["turn_1"] }),
		]);
		expect(hideAnswerMessages([alpha, beta, either], model).rows.map((row) => row.id)).toEqual(["qa", "qb"]);
	});

	it("stay when sibling ask calls share the header their composed reply answers", () => {
		// A shared header cannot say which sibling the reply answered, so no
		// question row recaps it — and the raw row is the only place it shows.
		const alphaArgs = JSON.stringify({
			questions: [{ header: "Deploy?", question: "Ship now?", options: [{ label: "Yes", description: "" }] }],
		});
		const betaArgs = JSON.stringify({
			questions: [{ header: "Deploy?", question: "Ship the other one?", options: [{ label: "No", description: "" }] }],
		});
		const alpha = step("qa", "ask_user", { detail: { arguments: alphaArgs } });
		const beta = step("qb", "ask_user", { detail: { arguments: betaArgs } });
		const either: TimelineRow = { kind: "user", id: "ans", text: '[answers]\n1. [Deploy?] → "Yes"', turnId: "turn_2" };
		const model = thread([
			askQuestionItem("qa", alphaArgs),
			askQuestionItem("qb", betaArgs),
			message("ans", either.text, { turnId: "turn_2", answerToTurnIds: ["turn_1"] }),
		]);
		expect(hideAnswerMessages([alpha, beta, either], model).rows.map((row) => row.id)).toEqual(["qa", "qb", "ans"]);
	});

	it("hide a linked prose answer and a later composed reply, each beneath its own question", () => {
		const secondArgs = JSON.stringify({
			questions: [{ header: "H", question: "?", options: [{ label: "A", description: "" }] }],
		});
		const secondQuestion = step("q2", "ask_user", { detail: { arguments: secondArgs }, turnId: "turn_2" });
		const composed: TimelineRow = {
			kind: "user",
			id: "ans2",
			text: '[answers]\n1. [H] → "A"',
			turnId: "turn_3",
		};
		const model = thread([
			askQuestionItem("q", questionArgs),
			proseItem,
			askQuestionItem("q2", secondArgs, { turnId: "turn_2" }),
			message("ans2", composed.text, { turnId: "turn_3" }),
		]);
		expect(
			hideAnswerMessages([question, proseAnswer, secondQuestion, composed], model).rows.map((row) => row.id),
		).toEqual(["q", "q2"]);
	});
});

describe("the answer you gave a question", () => {
	const asked = {
		id: "ask-1",
		turnId: "turn_1",
		type: "commandExecution",
		toolName: "ask_user",
		text: "",
		argumentsJSON: JSON.stringify({
			questions: [{ header: "Choice", question: "Keep or drop?", options: [{ label: "Drop them", description: "" }] }],
		}),
	};
	const answered = { id: "ans-1", turnId: "turn_2", type: "userMessage", text: '[answers]\n1. [Choice] → "Drop them"' };

	// The answer keeps the wire's own words, a chosen option quoted as the web
	// shows it: "You answered: "Drop them"".
	it("reads your answer, without the package's own framing", () => {
		expect(answerTo(thread([asked, answered]), "ask-1")).toBe('"Drop them"');
	});

	it("is nothing before you answer, or for a row it can't find", () => {
		expect(answerTo(thread([asked]), "ask-1")).toBeUndefined();
		expect(answerTo(thread([asked, answered]), "gone")).toBeUndefined();
		expect(answerTo(null, "ask-1")).toBeUndefined();
	});
});

// Everything waiting to reach the agent sits at the transcript's end, just
// above the composer, and scrolls with it (spec 8.5; Jesse, 2026-10-03).
describe("ghosts as the transcript's last rows", () => {
	const working = (texts: string[]): GhostSource => ({
		status: { type: "active" },
		capabilities: { queue: true, steer: true, send: true } as ThreadCapabilities,
		queue: { revision: 1, depth: texts.length, ids: texts.map((_, index) => `queue_${index + 1}`), texts },
		turns: [],
	});
	const mine = (id: string, over: Partial<PendingTurnEntry>): PendingTurnEntry => ({
		id,
		ref: "ref-1",
		method: "send",
		text: id,
		imageCount: 0,
		fileCount: 0,
		skillNames: [],
		state: "submitting",
		source: "outbox",
		fromThisClient: true,
		...over,
	});
	const refused = {
		clientMutationId: "refused",
		status: "rejected" as const,
		reason: "",
		text: "refused",
		actions: [],
	};
	const streaming: TimelineRow = {
		kind: "assistant",
		id: "r",
		markdown: "half a repl",
		streaming: true,
		turnId: "turn_1",
	};

	it("follows the last real row, a streaming reply included, in the order ghosts() lists them", () => {
		const all = ghosts(
			working(["queued"]),
			[mine("steer", { method: "steer", state: "accepted" }), mine("sending", {})],
			{ text: "unsure", sentText: "unsure" },
			[refused],
			true,
		);
		const rows = withGhostRows([user("u"), streaming], all);
		expect(rows.map((row) => (row.kind === "ghost" ? row.ghost.state : row.kind))).toEqual([
			"user",
			"assistant",
			"steering",
			"queued",
			"sending",
			"unconfirmed",
			"refused",
		]);
		expect(rows.slice(2).map((row) => (row.kind === "ghost" ? row.ghost : null))).toEqual(all);
	});

	it("shows three queued messages, then one quiet row that counts the rest (ruling 18)", () => {
		const all = ghosts(working(["1", "2", "3", "4", "5"]), [], { text: "unsure", sentText: "unsure" }, [], true);
		const rows = withGhostRows([user("u")], all);
		expect(rows.map((row) => (row.kind === "ghost" ? row.ghost.text : row.kind))).toEqual([
			"user",
			"1",
			"2",
			"3",
			"unsure",
			"moreQueued",
		]);
		expect(rows.at(-1)).toMatchObject({ kind: "moreQueued", count: 2 });
	});

	// With token counts or the estimated cost shown, those lines close the
	// conversation and the ghosts still come last.
	it("puts the usage lines after the conversation and before the ghosts", () => {
		const usage = { derived: null, cumulative: null, cost: "$0.12" };
		const rows = withGhostRows([user("u"), streaming], ghosts(working(["queued"]), [], null, [], true), usage);
		expect(rows.map((row) => row.kind)).toEqual(["user", "assistant", "usage", "ghost"]);
		expect(rows.map((row, index) => sessionListGap(row, rows[index + 1]))).toEqual([24, 0, 24, 0]);
		expect(new Set(rows.map(sessionListKey)).size).toBe(rows.length);
		expect(withGhostRows([user("u")], [], usage).map((row) => row.kind)).toEqual(["user", "usage"]);
	});

	it("leaves the rows as they are with nothing waiting", () => {
		const rows = [user("u"), reply("r")];
		expect(withGhostRows(rows, [])).toBe(rows);
	});

	it("keys each ghost row apart from every transcript row", () => {
		const rows = withGhostRows([user("queue:queue_1")], ghosts(working(["1", "2", "3", "4"]), [], null, [], true));
		const keys = rows.map(sessionListKey);
		expect(new Set(keys).size).toBe(rows.length);
		expect(keys[0]).toBe("queue:queue_1");
	});

	// A ghost stands where your message will land, so it keeps the gap that
	// message gets there, and landing doesn't move it.
	it("spaces the first ghost as your message would be, and the ghosts 8pt apart", () => {
		const all = ghosts(working(["1", "2"]), [], null, [], true);
		const afterReply = withGhostRows([reply("r")], all);
		expect(afterReply.map((row, index) => sessionListGap(row, afterReply[index + 1]))).toEqual([24, 8, 0]);
		const afterRun = withGhostRows(sessionRows([user("u"), step("a", "read_file")], [turn("turn_1")]), all);
		expect(afterRun.map((row, index) => sessionListGap(row, afterRun[index + 1]))).toEqual([8, 8, 8, 0]);
	});
});
