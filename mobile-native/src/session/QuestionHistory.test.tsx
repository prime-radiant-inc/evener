// A question the agent asked earlier, as the transcript shows it: the
// question through the markdown pipeline, and your answer beneath.
import type { AskUserQuestion } from "@evener/appwire-client";
import { act } from "react-test-renderer";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { MarkdownResponse } from "../MarkdownResponse";
import { emittedURLs, markdownSources } from "../markdownTestUtils";
import { withTestID } from "../markerTestUtils";
import type { NativeFileOpenContext } from "../reader/markdownFileReferences";
import { render, textOf, unmountMountedTrees } from "../renderNative.testkit";
import { QuestionHistory } from "./QuestionHistory";

// The phone's Dynamic Type multiplier, as iOS reports it.
const viewport = vi.hoisted(() => ({ fontScale: 1 }));
vi.mock("react-native", async () => {
	const mock = (await import("../renderNative.testkit")).nativeModuleMock();
	return {
		...mock,
		useWindowDimensions: () => ({ fontScale: viewport.fontScale, scale: 2, width: 390, height: 844 }),
	};
});
vi.mock("expo-clipboard", () => ({ setStringAsync: vi.fn(async () => true) }));
vi.mock("react-native-enriched-markdown", async () =>
	(await import("../renderNative.testkit")).enrichedMarkdownModuleMock(),
);

beforeEach(() => {
	viewport.fontScale = 1;
});

afterEach(() => {
	unmountMountedTrees();
});

const MARKDOWN_QUESTION = "Run `pnpm test` and **keep** the list:\n\n- first item\n- second _item_";

function asked(question: string): AskUserQuestion {
	return { header: "Choice", question, options: [{ label: "Keep them", description: "" }] };
}

describe("a question you answered earlier", () => {
	it("draws the question through the pipeline the transcript uses", () => {
		const tree = render(<QuestionHistory questions={[asked(MARKDOWN_QUESTION)]} answer={undefined} />);
		const transcript = render(<MarkdownResponse markdown={MARKDOWN_QUESTION} />);
		expect(markdownSources(tree)).toEqual(markdownSources(transcript));
	});

	it("keeps the question's block markdown at or below its body size", () => {
		const tree = render(<QuestionHistory questions={[asked(MARKDOWN_QUESTION)]} answer={undefined} />);
		const style = tree.root.find((node) => String(node.type) === "EnrichedMarkdownText").props.markdownStyle;
		expect(style.paragraph.fontSize).toBe(15);
		for (const heading of ["h1", "h2", "h3"] as const) {
			expect(style[heading].fontSize).toBeLessThanOrEqual(style.paragraph.fontSize);
			expect(style[heading].lineHeight).toBeLessThanOrEqual(style.paragraph.lineHeight);
		}
	});

	it("grows the question's leading with Dynamic Type", () => {
		viewport.fontScale = 1.5;
		const tree = render(<QuestionHistory questions={[asked(MARKDOWN_QUESTION)]} answer={undefined} />);
		const style = tree.root.find((node) => String(node.type) === "EnrichedMarkdownText").props.markdownStyle;
		// The markdown view scales the glyph itself; the leading has to follow it.
		expect(style.paragraph.fontSize).toBe(15);
		expect(style.paragraph.lineHeight).toBe(31.5);
	});

	it("keeps your answer beneath the question", () => {
		const tree = render(<QuestionHistory questions={[asked(MARKDOWN_QUESTION)]} answer="Drop them" />);
		const [answer] = withTestID(tree, "question-answer");
		expect(answer && textOf(answer)).toContain("Drop them");
	});

	it("opens a file link through the session's files", () => {
		const openFile = vi.fn();
		const fileContext: NativeFileOpenContext = { cwd: "/work/a", openFile };
		const tree = render(
			<QuestionHistory
				questions={[asked("Read [the plan](docs/plan.md) first.")]}
				answer={undefined}
				fileContext={fileContext}
			/>,
		);
		const surface = tree.root.find((node) => String(node.type) === "EnrichedMarkdownText");
		const url = emittedURLs(surface.props.markdown as string)[0];
		act(() => surface.props.onLinkPress({ url }));
		expect(openFile).toHaveBeenCalledWith({
			path: "docs/plan.md",
			cwd: "/work/a",
			readTarget: "/work/a/docs/plan.md",
			provenance: "relative",
		});
	});
});
