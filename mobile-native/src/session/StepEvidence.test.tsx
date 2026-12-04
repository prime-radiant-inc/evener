import { clip, TOOL_BODY_MAX_CHARS } from "@evener/appwire-client";
import { toolWireStep } from "@evener/appwire-client/testing/toolWireFixtures";
import type { ReactTestInstance } from "react-test-renderer";
import { act } from "react-test-renderer";
import { describe, expect, it, vi } from "vitest";
import { render, textOf } from "../renderNative.testkit";
import { activityDetail } from "../projectedRows";
import type { RunStep } from "../timeline";
import { stepEvidence } from "./evidence";
import { StepEvidence } from "./StepEvidence";

vi.mock("react-native", async () => ({
	...(await import("../renderNative.testkit")).nativeModuleMock(),
}));
vi.mock("react-native-safe-area-context", () => ({ SafeAreaView: "SafeAreaView" }));
vi.mock("../TranscriptImages", () => ({ TranscriptImages: "TranscriptImages" }));
vi.mock("react-native-enriched-markdown", () => ({ EnrichedMarkdownText: "EnrichedMarkdownText" }));
vi.mock("expo-clipboard", () => ({ setStringAsync: async () => true }));
vi.mock("./evidence", async (importOriginal) => {
	const original = await importOriginal<typeof import("./evidence")>();
	return { ...original, stepEvidence: vi.fn(original.stepEvidence) };
});

const ALIVE_INK = "#0F6E36";
const DANGER_INK = "#BD1B21";
const DIFF_ADD = "#DCEFE4";
const DIFF_DEL = "#F3DFE8";
const INK_LOW = "#5C626D";

function step(label: string, detail: RunStep["detail"], over: Partial<RunStep> = {}): RunStep {
	return { kind: "activity", id: `${label}-1`, label, family: "tool", state: "completed", detail, ...over };
}

function texts(root: ReactTestInstance) {
	return root.findAll((node) => String(node.type) === "Text");
}

function byText(root: ReactTestInstance, value: string) {
	return texts(root).find((node) => textOf(node) === value);
}

// A Menlo line draws a tab with no width, so list_dir's "tree.go\t32" read
// "tree.go32" (#3317). Tabs expand to the next multiple of 8, as a terminal
// sets them.
describe("tabs in output", () => {
	it("expands each tab to the next tab stop, from the recorded list_dir output", () => {
		const item = toolWireStep("call_list_dir");
		const listed = step("list_dir", { arguments: item.argumentsJSON, output: item.output });
		const tree = render(<StepEvidence step={listed} evidence={stepEvidence(listed)} hubId="hub-1" />);
		const lines = texts(tree.root)
			.map((node) => node.props.accessibilityLabel)
			.filter((label): label is string => typeof label === "string");
		expect(lines).toEqual(
			expect.arrayContaining(["drain_test.go   14", "tree.go 32", "tree_test.go    39", "3 entries"]),
		);
		expect(texts(tree.root).map(textOf).join("\n")).not.toContain("\t");
	});
});

// Go source is tab-indented, so a diff drawn with zero-width tabs loses its
// indentation. The +/- column counts as column 0, as a terminal's diff does.
describe("tabs in a diff", () => {
	it("expands the recorded edit's and patch's tabs to the next stop", () => {
		for (const call of ["call_edit_file", "call_apply_patch"] as const) {
			const item = toolWireStep(call);
			const edited = step(item.toolName ?? "", { arguments: item.argumentsJSON, output: item.output });
			const tree = render(<StepEvidence step={edited} evidence={stepEvidence(edited)} hubId="hub-1" />);
			const lines = texts(tree.root).map(textOf);
			expect(lines).toContain(call === "call_edit_file" ? "+       drain()" : "+       log()");
			expect(lines.join("\n")).not.toContain("\t");
		}
	});
});

describe("a command's output", () => {
	const output = Array.from({ length: 41 }, (_, n) => `line ${n + 1}`).join("\n");
	const shell = step("shell", { arguments: '{"command":"go test"}', description: "Run the tests", output });

	it("shows the first 40 lines, and the rest in a full log", () => {
		const tree = render(<StepEvidence step={shell} evidence={stepEvidence(shell)} hubId="hub-1" />);
		const shown = texts(tree.root).filter((node) => /^line \d+$/.test(node.props.accessibilityLabel ?? ""));
		expect(shown.map((node) => node.props.accessibilityLabel)).toEqual(
			Array.from({ length: 40 }, (_, n) => `line ${n + 1}`),
		);
		expect(tree.root.findAll((node) => String(node.type) === "Modal")).toEqual([]);
		const showAll = tree.root.findAll(
			(node) => String(node.type) === "Pressable" && node.props.accessibilityLabel === "Show all 41 lines",
		)[0];
		expect(textOf(showAll)).toBe("Show all 41 lines");
		act(() => showAll.props.onPress());
		const viewer = tree.root.findAll((node) => String(node.type) === "Modal")[0];
		expect(byText(viewer, "Run the tests")).toBeDefined();
		expect(viewer.findAll((node) => node.props.accessibilityLabel === "line 41").length).toBeGreaterThan(0);
	});

	// A whitespace-only description is not a stated intent (the shared
	// statedIntentOf rule), so the full log's head falls back to the step's words.
	it("heads the full log with the step's words when its description is whitespace only", () => {
		const blank = step("shell", {
			arguments: '{"command":"go test"}',
			description: "  ",
			summary: "Ran go test",
			output,
		});
		const tree = render(<StepEvidence step={blank} evidence={stepEvidence(blank)} hubId="hub-1" />);
		const showAll = tree.root.findAll(
			(node) => String(node.type) === "Pressable" && node.props.accessibilityLabel === "Show all 41 lines",
		)[0];
		act(() => showAll.props.onPress());
		const viewer = tree.root.findAll((node) => String(node.type) === "Modal")[0];
		expect(byText(viewer, "Ran go test")).toBeDefined();
	});

	it("offers no full log when every line already shows", () => {
		const short = step("shell", { output: "ok" });
		const tree = render(<StepEvidence step={short} evidence={stepEvidence(short)} hubId="hub-1" />);
		expect(tree.root.findAll((node) => /^Show all/.test(node.props.accessibilityLabel ?? ""))).toEqual([]);
	});
});

describe("an edit's diff", () => {
	const edit = step("edit_file", {
		arguments: JSON.stringify({ file_path: "a.go", old_string: "one\ntwo", new_string: "uno" }),
	});

	it("heads the diff with its counts, the minus a real minus sign", () => {
		const tree = render(<StepEvidence step={edit} evidence={stepEvidence(edit)} hubId="hub-1" />);
		const plus = byText(tree.root, "+1");
		const minus = byText(tree.root, "−2");
		expect(plus?.props.style).toMatchObject({ color: ALIVE_INK });
		expect(minus?.props.style).toMatchObject({ color: DANGER_INK });
	});

	it("washes added and removed lines, and leaves the file headers quiet", () => {
		const tree = render(<StepEvidence step={edit} evidence={stepEvidence(edit)} hubId="hub-1" />);
		const background = (value: string) => byText(tree.root, value)?.props.style.backgroundColor;
		expect(background("+uno")).toBe(DIFF_ADD);
		expect(background("-one")).toBe(DIFF_DEL);
		expect(background("-two")).toBe(DIFF_DEL);
		expect(byText(tree.root, "--- a.go")?.props.style).toMatchObject({ color: INK_LOW });
		expect(background("--- a.go")).toBeUndefined();
	});

	it("styles @@ edit N @@ headers muted and washes deleted --- / added +++ content lines in multi-edit diffs", () => {
		const multi = step("edit_file", {
			arguments: JSON.stringify({
				file_path: "doc.md",
				edits: [
					{ old_string: "--", new_string: "kept" },
					{ old_string: "old", new_string: "++" },
				],
			}),
		});
		const tree = render(<StepEvidence step={multi} evidence={stepEvidence(multi)} hubId="hub-1" />);
		const background = (value: string) => byText(tree.root, value)?.props.style.backgroundColor;
		expect(byText(tree.root, "+2")?.props.style).toMatchObject({ color: ALIVE_INK });
		expect(byText(tree.root, "−2")?.props.style).toMatchObject({ color: DANGER_INK });
		expect(byText(tree.root, "--- doc.md")?.props.style).toMatchObject({ color: INK_LOW });
		expect(background("--- doc.md")).toBeUndefined();
		expect(byText(tree.root, "+++ doc.md")?.props.style).toMatchObject({ color: INK_LOW });
		expect(background("+++ doc.md")).toBeUndefined();
		expect(byText(tree.root, "@@ edit 1 @@")?.props.style).toMatchObject({ color: INK_LOW });
		expect(background("@@ edit 1 @@")).toBeUndefined();
		expect(byText(tree.root, "@@ edit 2 @@")?.props.style).toMatchObject({ color: INK_LOW });
		expect(background("@@ edit 2 @@")).toBeUndefined();
		expect(background("---")).toBe(DIFF_DEL);
		expect(background("+++")).toBe(DIFF_ADD);
	});

	it("washes deleted --- / added +++ content lines in flat single-edit diffs", () => {
		const flat = step("edit_file", {
			arguments: JSON.stringify({ file_path: "doc.md", old_string: "--", new_string: "++" }),
		});
		const tree = render(<StepEvidence step={flat} evidence={stepEvidence(flat)} hubId="hub-1" />);
		const background = (value: string) => byText(tree.root, value)?.props.style.backgroundColor;
		expect(byText(tree.root, "--- doc.md")?.props.style).toMatchObject({ color: INK_LOW });
		expect(background("--- doc.md")).toBeUndefined();
		expect(byText(tree.root, "+++ doc.md")?.props.style).toMatchObject({ color: INK_LOW });
		expect(background("+++ doc.md")).toBeUndefined();
		expect(background("---")).toBe(DIFF_DEL);
		expect(background("+++")).toBe(DIFF_ADD);
	});

	it("renders a deleted --- line after --- a.md and +++ a.md with diffDel even when passed directly as diff evidence", () => {
		const flat = { kind: "diff" as const, text: "--- a.md\n+++ a.md\n---", added: 0, removed: 1 };
		const tree = render(<StepEvidence step={step("edit_file", {})} evidence={[flat]} hubId="hub-1" />);
		const allTexts = texts(tree.root);
		const headerLine = allTexts.find((node) => textOf(node) === "--- a.md");
		const deletedContentLine = allTexts.find((node) => textOf(node) === "---");
		expect(headerLine?.props.style).toMatchObject({ color: INK_LOW });
		expect(headerLine?.props.style.backgroundColor).toBeUndefined();
		expect(deletedContentLine?.props.style.backgroundColor).toBe(DIFF_DEL);
	});
});

describe("a write and an error", () => {
	it("says which file it wrote, the path in Menlo", () => {
		const write = step("write_file", { arguments: '{"file_path":"notes.md"}' });
		const tree = render(<StepEvidence step={write} evidence={stepEvidence(write)} hubId="hub-1" />);
		expect(byText(tree.root, "Wrote notes.md")).toBeDefined();
		expect(byText(tree.root, "notes.md")?.props.style).toMatchObject({ fontFamily: "Menlo" });
	});

	it("shows the error in danger ink, and its exit code", () => {
		const failed = step("shell", { error: "exit status 1", exitCode: 1 }, { state: "failed" });
		const tree = render(<StepEvidence step={failed} evidence={stepEvidence(failed)} hubId="hub-1" />);
		expect(byText(tree.root, "exit status 1")?.props.style).toMatchObject({
			color: DANGER_INK,
			fontSize: 15,
			lineHeight: 20,
		});
		expect(byText(tree.root, "Exit 1")?.props.style).toMatchObject({ color: INK_LOW });
	});
});

// The note a notes_agent_set call left is what its body paints, its line
// breaks kept, drawn from the row the projection builds (evidence.ts, then
// this renderer). A result-only row - the call's arguments not retained -
// still shows what the note now says, from the stored note its result carried.
describe("the agent's note", () => {
	it("paints the stored note's own line breaks, not its arguments or confirmation", () => {
		const note = "Mission: fix the importer.\nNow: checking the exporter.\nNext: report back.";
		const detail = activityDetail({
			id: "note-1",
			turnId: "turn_1",
			type: "commandExecution",
			text: "",
			toolName: "notes_agent_set",
			output: "Agent note recorded.",
			raw: { agentNote: note },
		});
		const noted = step("notes_agent_set", detail);
		const tree = render(<StepEvidence step={noted} evidence={stepEvidence(noted)} hubId="hub-1" />);
		const painted = texts(tree.root).map(textOf);
		expect(painted).toContain(note);
		expect(painted.join("\n")).not.toContain("Agent note recorded.");
		expect(painted.join("\n")).not.toContain('"note"');
	});

	it("paints a set note's own text and line breaks, not the raw arguments", () => {
		const note = "Mission: ship the note body.\nNow: drawing it.\nNext: hand it to the web.";
		const detail = activityDetail({
			id: "note-2",
			turnId: "turn_1",
			type: "commandExecution",
			text: "",
			toolName: "notes_agent_set",
			argumentsJSON: JSON.stringify({ note }),
			output: "Agent note recorded.",
		});
		const noted = step("notes_agent_set", detail);
		const tree = render(<StepEvidence step={noted} evidence={stepEvidence(noted)} hubId="hub-1" />);
		const painted = texts(tree.root).map(textOf);
		expect(painted).toContain(note);
		expect(painted.join("\n")).not.toContain("Agent note recorded.");
		expect(painted.join("\n")).not.toContain("{");
	});

	it("paints a differing intent and the arguments the note body does not consume", () => {
		const note = "Mission: fix the importer.\nNow: checking the exporter.";
		const intent = "Because the two row counts disagree.";
		const detail = activityDetail({
			id: "note-3",
			turnId: "turn_1",
			type: "commandExecution",
			text: "",
			toolName: "notes_agent_set",
			description: "Row words.",
			argumentsJSON: JSON.stringify({ note, intent, extra: "leftover-value" }),
			output: "Agent note recorded.",
		});
		const noted = step("notes_agent_set", detail);
		const tree = render(<StepEvidence step={noted} evidence={stepEvidence(noted)} hubId="hub-1" />);
		const painted = texts(tree.root).map(textOf);
		expect(painted).toContain(note);
		// The body paints, in the web body's order, a differing intent as
		// markdown, the note, and the arguments neither consumes. The intent
		// reaches the markdown view as it was written, because the row's line
		// says something else.
		expect(stepEvidence(noted).map((item) => item.kind)).toEqual(["markdown", "agentNote", "json"]);
		expect(tree.root.findAll((node) => node.props.markdown === intent)).not.toHaveLength(0);
		expect(painted.join("\n")).toContain("leftover-value");
		expect(painted.join("\n")).not.toContain("Agent note recorded.");
	});

	it("paints no intent or additional arguments for a result-only row", () => {
		const note = "Mission: the call's arguments are on an earlier page.";
		const detail = activityDetail({
			id: "note-4",
			turnId: "turn_1",
			type: "commandExecution",
			text: "",
			toolName: "notes_agent_set",
			description: "Row words.",
			output: "Agent note recorded.",
			raw: { agentNote: note },
		});
		const noted = step("notes_agent_set", detail);
		const tree = render(<StepEvidence step={noted} evidence={stepEvidence(noted)} hubId="hub-1" />);
		expect(texts(tree.root).map(textOf)).toContain(note);
		expect(stepEvidence(noted).map((item) => item.kind)).toEqual(["agentNote"]);
	});

	// A stored note is normalized to the server's 1,000-rune ceiling
	// (agent/session_notes.go's sessionNoteMaxRunes), but a settled result that
	// carried no state - a transcript from a daemon that predates it - falls back
	// to the call's own `note` argument (housekeepingSteps.ts's noteLeft), which
	// nothing bounds, and the web body clips that fallback too. The row must not
	// paint the argument's whole text on the phone.
	it("clips a note longer than the shared body budget, as the web body does", () => {
		const note = "x".repeat(TOOL_BODY_MAX_CHARS + 10);
		const detail = activityDetail({
			id: "note-5",
			turnId: "turn_1",
			type: "commandExecution",
			text: "",
			toolName: "notes_agent_set",
			argumentsJSON: JSON.stringify({ note }),
			output: "Agent note recorded.",
		});
		const noted = step("notes_agent_set", detail);
		const tree = render(<StepEvidence step={noted} evidence={stepEvidence(noted)} hubId="hub-1" />);
		const painted = texts(tree.root).map(textOf);
		expect(painted).not.toContain(note);
		expect(painted).toContain(clip(note, TOOL_BODY_MAX_CHARS));
	});

	// A call that failed after its arguments took the note: the note the call
	// left is unknown, its result says nothing, and its arguments carry a valid
	// note. Both bodies paint those arguments from the shared agentNoteBody
	// decision, so the phone shows exactly what the web body shows for it.
	it("paints a failed call's arguments, as the web body does, when the note is unknown", () => {
		const note = "Mission: fix the importer.";
		const argumentsJSON = JSON.stringify({ note });
		const detail = activityDetail({
			id: "note-7",
			turnId: "turn_1",
			type: "commandExecution",
			text: "",
			toolName: "notes_agent_set",
			argumentsJSON,
			error: "invalid arguments: additional properties not allowed",
		});
		// The shared decision reports the call's arguments, which is what the
		// web body's own hasBody reads.
		expect(detail.agentNote?.rawArguments).toBe(argumentsJSON);
		const failed = step("notes_agent_set", detail, { state: "failed" });
		const evidence = stepEvidence(failed);
		expect(evidence.map((item) => item.kind)).toEqual(["json", "error"]);
		const tree = render(<StepEvidence step={failed} evidence={evidence} hubId="hub-1" />);
		const painted = texts(tree.root).map(textOf).join("\n");
		expect(painted).toContain(note);
	});

	// The same row's differing intent is the web body's other clipped field
	// (notesTools.tsx clips its Intent markdown at the same budget), so a long
	// intent must not paint an unbounded block under the note.
	it("clips a differing intent longer than the shared body budget, as the web body does", () => {
		const intent = "y".repeat(TOOL_BODY_MAX_CHARS + 10);
		const detail = activityDetail({
			id: "note-6",
			turnId: "turn_1",
			type: "commandExecution",
			text: "",
			toolName: "notes_agent_set",
			description: "Row words.",
			argumentsJSON: JSON.stringify({ note: "Mission.", intent }),
			output: "Agent note recorded.",
		});
		const noted = step("notes_agent_set", detail);
		const tree = render(<StepEvidence step={noted} evidence={stepEvidence(noted)} hubId="hub-1" />);
		const markdown = tree.root.findAll((node) => typeof node.props.markdown === "string");
		expect(markdown.map((node) => node.props.markdown)).not.toContain(intent);
		expect(markdown.map((node) => node.props.markdown)).toContain(clip(intent, TOOL_BODY_MAX_CHARS));
	});
});

describe("a step's images", () => {
	it("show as thumbnails under its evidence", () => {
		const images = [{ id: "a:out:0", src: "/doc/image?1" }];
		const shot = { ...step("screenshot", {}), images };
		const tree = render(<StepEvidence step={shot} evidence={stepEvidence(shot)} hubId="hub-1" />);
		const thumbnails = tree.root.findAll((node) => String(node.type) === "TranscriptImages");
		expect(thumbnails.map((node) => [node.props.images, node.props.hubId])).toEqual([[images, "hub-1"]]);
	});
});

describe("the evidence it draws", () => {
	it("is the evidence its row worked out, never its own", () => {
		const shell = step("shell", { output: "ok" });
		const evidence = stepEvidence(shell);
		const calls = vi.mocked(stepEvidence).mock.calls.length;
		const tree = render(<StepEvidence step={shell} evidence={evidence} hubId="hub-1" />);
		act(() => tree.update(<StepEvidence step={{ ...shell }} evidence={evidence} hubId="hub-1" />));
		expect(vi.mocked(stepEvidence).mock.calls.length).toBe(calls);
		expect(texts(tree.root).some((node) => node.props.accessibilityLabel === "ok")).toBe(true);
	});
});

// Each tool's evidence drawn as its words (evidence.ts reads them from what the
// tools print; agent/testdata/toolwire).
describe("each tool's evidence, drawn", () => {
	const drawn = (evidence: Parameters<typeof StepEvidence>[0]["evidence"]) =>
		render(<StepEvidence step={step("tool", {})} evidence={evidence} hubId="hub-1" />);

	it("says what the shell tool's footer notes, quietly", () => {
		const tree = drawn([{ kind: "note", text: "Timed out" }]);
		expect(byText(tree.root, "Timed out")?.props.style).toMatchObject({ color: INK_LOW });
	});

	it("says a nonzero exit in danger ink", () => {
		const tree = drawn([{ kind: "exit", code: 1 }]);
		expect(byText(tree.root, "Exited 1")?.props.style).toMatchObject({ color: DANGER_INK });
	});

	it("shows a fetched page's answer under where it came from and its size", () => {
		const tree = drawn([{ kind: "page", text: "Three fixes.", url: "https://example.com/notes", bytes: 48213 }]);
		expect(byText(tree.root, "Three fixes.")).toBeTruthy();
		expect(byText(tree.root, "https://example.com/notes")?.props.style).toMatchObject({ fontFamily: "Menlo" });
		// The web's size, formatByteCount.
		expect(byText(tree.root, "48213 bytes")).toBeTruthy();
	});

	it("heads a skill's instructions with its name, the instructions as markdown", () => {
		const tree = drawn([{ kind: "markdown", title: "systematic-debugging", markdown: "# Debugging" }]);
		expect(byText(tree.root, "systematic-debugging")).toBeTruthy();
		expect(tree.root.findAll((node) => node.props.markdown === "# Debugging").length).toBeGreaterThan(0);
	});

	// A skill's images render as images, as an agent message's do (Jesse's
	// ruling, #3696): its markdown reaches the markdown view as written.
	it("hands a skill's images to the markdown view to draw", () => {
		const instructions = "See ![the flow](https://example.com/flow.png).";
		const loaded = `<skill-context>\n${JSON.stringify({ name: "diagrams", instructions })}\n</skill-context>`;
		const skill = step("use_skill", { output: loaded });
		const tree = render(<StepEvidence step={skill} evidence={stepEvidence(skill)} hubId="hub-1" />);
		const drawnMarkdown = tree.root
			.findAll((node) => String(node.type) === "EnrichedMarkdownText")
			.map((node) => node.props.markdown);
		expect(drawnMarkdown).toEqual([instructions]);
	});

	it("draws a task list as the Tasks sheet does, with the note the call added under its task", () => {
		const tree = drawn([
			{
				kind: "tasks",
				tasks: [
					{ id: 1, status: "done", description: "Reproduce the race", note: "Seen in 3 of 20 runs." },
					{ id: 2, status: "in_progress", description: "Fix the drain" },
					{ id: 3, status: "open", description: "Run it again" },
					{ id: 4, status: "cancelled", description: "Bisect" },
				],
			},
		]);
		expect(byText(tree.root, "Reproduce the race")?.props.accessibilityLabel).toBe("Done: Reproduce the race");
		expect(byText(tree.root, "Fix the drain")?.props.accessibilityLabel).toBe("In progress: Fix the drain");
		expect(byText(tree.root, "Run it again")?.props.accessibilityLabel).toBe("Open: Run it again");
		expect(byText(tree.root, "Bisect")?.props.accessibilityLabel).toBe("Cancelled: Bisect");
		// Each state's mark is the tinted SF Symbol taskStatus names for it.
		const marks = (status: string) =>
			tree.root
				.findAllByType("SymbolView" as never)
				.map((mark) => mark.props.name)
				.filter((name) => name === status);
		expect(marks("checkmark.circle.fill")).toHaveLength(1);
		expect(marks("circle.dotted")).toHaveLength(1);
		expect(marks("circle")).toHaveLength(1);
		expect(byText(tree.root, "Seen in 3 of 20 runs.")?.props.style).toMatchObject({ color: INK_LOW });
	});

	it("shows the first 40 tasks of a longer list, and the rest on request", () => {
		const tasks = Array.from({ length: 41 }, (_, n) => ({
			id: n + 1,
			status: "open" as const,
			description: `task ${n + 1}`,
		}));
		const tree = drawn([{ kind: "tasks", tasks }]);
		const shown = () => texts(tree.root).filter((node) => /^task \d+$/.test(textOf(node)));
		expect(shown().map(textOf)).toEqual(Array.from({ length: 40 }, (_, n) => `task ${n + 1}`));
		const showAll = tree.root.findAll(
			(node) => String(node.type) === "Pressable" && node.props.accessibilityLabel === "Show all 41 tasks",
		)[0];
		expect(textOf(showAll)).toBe("Show all 41 tasks");
		act(() => showAll.props.onPress());
		expect(shown()).toHaveLength(41);
	});

	it("draws an unrecognized status as written, with the neutral mark", () => {
		// An unknown status has no mark of its own: open's unfilled circle, and
		// its raw word visible as well as in the accessibility label (#2256).
		const tree = drawn([{ kind: "tasks", tasks: [{ id: 1, status: "blocked", description: "Wait on the review" }] }]);
		expect(byText(tree.root, "blocked")).toBeDefined();
		expect(byText(tree.root, "Wait on the review")?.props.accessibilityLabel).toBe("blocked: Wait on the review");
		const marks = tree.root.findAllByType("SymbolView" as never).map((mark) => mark.props.name);
		expect(marks).toContain("circle");
	});

	it("labels a tool's arguments and result, each in Menlo", () => {
		const tree = drawn([
			{ kind: "json", label: "Arguments", text: '{\n  "a": 1\n}' },
			{ kind: "json", label: "Result", text: '{\n  "b": 2\n}' },
		]);
		expect(byText(tree.root, "Arguments")).toBeTruthy();
		expect(byText(tree.root, "Result")).toBeTruthy();
		expect(byText(tree.root, '  "a": 1')?.props.style).toMatchObject({ fontFamily: "Menlo" });
	});
});
