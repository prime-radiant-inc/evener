// A step's evidence, open under its line in a run (spec 8.2): command output
// in a Menlo inset (the first 40 lines, then the full log), an edit as a diff
// with the web's add and delete washes, the file a write wrote, a task list,
// an error, and the images the step produced.
import {
	classifyDiffLineKinds,
	clip,
	type DiffLineKind,
	formatByteCount,
	isKnownTaskStatus,
	lineCount,
	splitDiffLines,
	TOOL_BODY_MAX_CHARS,
} from "@evener/appwire-client";
import { type ReactNode, useMemo, useState } from "react";
import { Pressable, ScrollView, Text, View } from "react-native";
import type { AnsiLine } from "@evener/appwire-client";
import { expandTabs, parseOutputLines } from "../ansiOutputStyles";
import { AnsiOutputLine } from "../AnsiOutputLine";
import { MarkdownResponse } from "../MarkdownResponse";
import { TaskStatusMark, taskStatusLabel } from "../taskStatus";
import { scaledType, typeRoles } from "../design/tokens";
import { TranscriptImages } from "../TranscriptImages";
import type { RunStep } from "../timeline";
import { allowFontScaling, useColors, useTextScale } from "../ui";
import { type ChecklistTask, EVIDENCE_PREVIEW_LINES, type Evidence } from "./evidence";
import { LogViewer } from "./LogViewer";
import { stepWords } from "./transcriptRows";

type Palette = ReturnType<typeof useColors>["palette"];

// Output and diff lines repeat ("ok", "+}"), so each is keyed by where it
// starts in the text, which is unique and never changes for a given text.
function keyedByOffset<T>(lines: readonly T[], length: (line: T) => number): { key: number; line: T }[] {
	let offset = 0;
	return lines.map((line) => {
		const key = offset;
		offset += length(line) + 1;
		return { key, line };
	});
}

const ansiLineLength = (line: AnsiLine) => line.reduce((sum, run) => sum + run.text.length, 0);

function Inset({ children }: { children: ReactNode }) {
	const { palette } = useColors();
	return (
		<View style={{ backgroundColor: palette.inset, borderRadius: 12, borderCurve: "continuous", overflow: "hidden" }}>
			<ScrollView horizontal showsHorizontalScrollIndicator={false} contentContainerStyle={{ padding: 12 }}>
				<View>{children}</View>
			</ScrollView>
		</View>
	);
}

function Output({ text, lines, title }: { text: string; lines: number; title: string }) {
	const { palette } = useColors();
	const scale = useTextScale();
	const [viewing, setViewing] = useState(false);
	// Only the preview's own lines are parsed: the output can run to 64 KiB.
	const preview = useMemo(
		() => keyedByOffset(parseOutputLines(text.split("\n", EVIDENCE_PREVIEW_LINES).join("\n")), ansiLineLength),
		[text],
	);
	const showAll = `Show all ${lines} lines`;
	return (
		<>
			<Inset>
				{preview.map(({ key, line }) => (
					<AnsiOutputLine key={key} line={line} />
				))}
			</Inset>
			{lines > EVIDENCE_PREVIEW_LINES ? (
				<Pressable accessibilityRole="button" accessibilityLabel={showAll} onPress={() => setViewing(true)}>
					<Text
						allowFontScaling={allowFontScaling}
						style={{ fontSize: 15 * scale, lineHeight: 20 * scale, color: palette.accentInk }}
					>
						{showAll}
					</Text>
				</Pressable>
			) : null}
			{viewing ? <LogViewer title={title} text={text} onClose={() => setViewing(false)} /> : null}
		</>
	);
}

// A task_list step's tasks as the Tasks sheet draws them, the note this call
// added under its task: the first 40, as output shows its first 40 lines, then
// the rest on request.
function Checklist({ tasks }: { tasks: readonly ChecklistTask[] }) {
	const { palette } = useColors();
	const scale = useTextScale();
	const [all, setAll] = useState(false);
	const shown = all ? tasks : tasks.slice(0, EVIDENCE_PREVIEW_LINES);
	const showAll = `Show all ${tasks.length} tasks`;
	return (
		<View style={{ gap: 6 }}>
			{shown.map((task) => (
				<View key={task.id} style={{ gap: 2 }}>
					<View style={{ flexDirection: "row", alignItems: "flex-start", gap: 6 }}>
						{/* The composed label below reads the state in words; an unrecognized
						    state has no word there, so its raw value also shows as a
						    visible caption. */}
						<TaskStatusMark status={task.status} size={15 * scale} style={{ marginTop: 2 * scale }} />
						<View style={{ flex: 1, minWidth: 0, gap: 2 }}>
							<Text
								allowFontScaling={allowFontScaling}
								accessibilityLabel={`${taskStatusLabel(task.status)}: ${task.description}`}
								style={{ fontSize: 15 * scale, lineHeight: 20 * scale, color: palette.inkHi }}
							>
								{task.description}
							</Text>
							{!isKnownTaskStatus(task.status) && (
								<Text
									allowFontScaling={allowFontScaling}
									style={{ fontSize: 13 * scale, lineHeight: 18 * scale, color: palette.inkLow }}
								>
									{task.status}
								</Text>
							)}
						</View>
					</View>
					{task.note ? (
						<Text
							allowFontScaling={allowFontScaling}
							style={{ fontSize: 13 * scale, lineHeight: 18 * scale, color: palette.inkLow }}
						>
							{task.note}
						</Text>
					) : null}
				</View>
			))}
			{shown.length < tasks.length ? (
				<Pressable accessibilityRole="button" accessibilityLabel={showAll} onPress={() => setAll(true)}>
					<Text
						allowFontScaling={allowFontScaling}
						style={{ fontSize: 15 * scale, lineHeight: 20 * scale, color: palette.accentInk }}
					>
						{showAll}
					</Text>
				</Pressable>
			) : null}
		</View>
	);
}

function diffLineStyle(kind: DiffLineKind, palette: Palette) {
	switch (kind) {
		case "header":
		case "meta":
			return { color: palette.inkLow };
		case "add":
			return { color: palette.inkHi, backgroundColor: palette.diffAdd };
		case "del":
			return { color: palette.inkHi, backgroundColor: palette.diffDel };
		case "context":
			return { color: palette.inkHi };
	}
}

function Diff({ text, added, removed }: { text: string; added: number; removed: number }) {
	const { palette } = useColors();
	const scale = useTextScale();
	// Go source is tab-indented: a tab expands to its stop, the +/- column
	// counting as column 0, as a terminal draws a diff.
	const lines = useMemo(() => {
		const rawLines = splitDiffLines(text);
		if (rawLines.length === 0) return [];
		const kinds = classifyDiffLineKinds(text);
		return keyedByOffset(
			rawLines.map((raw, i) => ({ text: expandTabs(raw), kind: kinds[i] ?? ("context" as const) })),
			(entry) => entry.text.length,
		);
	}, [text]);
	const count = { fontSize: 13 * scale, lineHeight: 18 * scale, fontVariant: ["tabular-nums" as const] };
	return (
		<>
			<View style={{ flexDirection: "row", gap: 8 }}>
				<Text allowFontScaling={allowFontScaling} style={{ ...count, color: palette.aliveInk }}>{`+${added}`}</Text>
				{/* A real minus sign (U+2212), as a count reads. */}
				<Text allowFontScaling={allowFontScaling} style={{ ...count, color: palette.dangerInk }}>{`−${removed}`}</Text>
			</View>
			<Inset>
				{lines.map(({ key, line }) => (
					<Text
						key={key}
						allowFontScaling={allowFontScaling}
						style={{ ...scaledType(typeRoles.machine, scale), ...diffLineStyle(line.kind, palette) }}
					>
						{line.text}
					</Text>
				))}
			</Inset>
		</>
	);
}

export function EvidenceView({ evidence, title }: { evidence: Evidence; title: string }) {
	const { palette } = useColors();
	const scale = useTextScale();
	switch (evidence.kind) {
		case "output":
			return <Output text={evidence.text} lines={evidence.lines} title={title} />;
		case "diff":
			return <Diff text={evidence.text} added={evidence.added} removed={evidence.removed} />;
		case "wrote":
			return (
				<Text
					allowFontScaling={allowFontScaling}
					style={{ fontSize: 15 * scale, lineHeight: 20 * scale, color: palette.inkHi }}
				>
					{"Wrote "}
					<Text style={{ ...scaledType(typeRoles.machine, scale), color: palette.inkMid }}>{evidence.path}</Text>
				</Text>
			);
		case "exit":
			return (
				<Text
					allowFontScaling={allowFontScaling}
					style={{ fontSize: 15 * scale, lineHeight: 20 * scale, color: palette.dangerInk }}
				>
					{`Exited ${evidence.code}`}
				</Text>
			);
		case "note":
			return (
				<Text
					allowFontScaling={allowFontScaling}
					style={{ fontSize: 13 * scale, lineHeight: 18 * scale, color: palette.inkLow }}
				>
					{evidence.text}
				</Text>
			);
		case "page":
			return (
				<View style={{ gap: 4 }}>
					{evidence.url || evidence.bytes !== undefined ? (
						<View style={{ flexDirection: "row", gap: 8, alignItems: "baseline" }}>
							{evidence.url ? (
								<Text
									allowFontScaling={allowFontScaling}
									numberOfLines={1}
									style={{ ...scaledType(typeRoles.machine, scale), color: palette.inkMid, flexShrink: 1 }}
								>
									{evidence.url}
								</Text>
							) : null}
							{evidence.bytes !== undefined ? (
								<Text
									allowFontScaling={allowFontScaling}
									style={{ fontSize: 13 * scale, lineHeight: 18 * scale, color: palette.inkLow }}
								>
									{formatByteCount(evidence.bytes)}
								</Text>
							) : null}
						</View>
					) : null}
					<Text
						allowFontScaling={allowFontScaling}
						selectable
						style={{ fontSize: 15 * scale, lineHeight: 20 * scale, color: palette.inkHi }}
					>
						{evidence.text}
					</Text>
				</View>
			);
		case "markdown":
			return (
				<View style={{ gap: 4 }}>
					<Text
						allowFontScaling={allowFontScaling}
						style={{ fontSize: 15 * scale, lineHeight: 20 * scale, fontWeight: "600", color: palette.inkHi }}
					>
						{evidence.title}
					</Text>
					<MarkdownResponse markdown={evidence.markdown} />
				</View>
			);
		case "tasks":
			return <Checklist tasks={evidence.tasks} />;
		case "agentNote":
			// The web's whiteboard body clips the same note at the shared
			// tool-body budget, so the phone paints the same head rather than an
			// unbounded tall row.
			return (
				<Text
					allowFontScaling={allowFontScaling}
					selectable
					style={{ fontSize: 15 * scale, lineHeight: 20 * scale, color: palette.inkHi }}
				>
					{clip(evidence.text, TOOL_BODY_MAX_CHARS)}
				</Text>
			);
		case "json":
			return (
				<View style={{ gap: 4 }}>
					<Text
						allowFontScaling={allowFontScaling}
						style={{ fontSize: 13 * scale, lineHeight: 18 * scale, color: palette.inkLow }}
					>
						{evidence.label}
					</Text>
					<Output text={evidence.text} lines={lineCount(evidence.text)} title={`${title}: ${evidence.label}`} />
				</View>
			);
		case "error":
			return (
				<View style={{ gap: 2 }}>
					<Text
						allowFontScaling={allowFontScaling}
						style={{ fontSize: 15 * scale, lineHeight: 20 * scale, color: palette.dangerInk }}
					>
						{evidence.text}
					</Text>
					{evidence.exitCode === undefined ? null : (
						<Text
							allowFontScaling={allowFontScaling}
							style={{ fontSize: 13 * scale, lineHeight: 18 * scale, color: palette.inkLow }}
						>
							{`Exit ${evidence.exitCode}`}
						</Text>
					)}
				</View>
			);
	}
}

/** Draws a step's evidence. Its row works the evidence out (useStepEvidence),
 * since the row also needs it to decide whether the step opens at all. */
export function StepEvidence({
	step,
	evidence,
	hubId,
}: {
	step: RunStep;
	evidence: readonly Evidence[];
	hubId: string;
}) {
	const title = step.detail.description || stepWords(step);
	return (
		<View style={{ gap: 8 }}>
			{evidence.map((item, index) => (
				// Two pieces can share a kind (a tool's arguments and result),
				// and a step's evidence is a fixed list, so its place is its key.
				// biome-ignore lint/suspicious/noArrayIndexKey: fixed list, see above
				<EvidenceView key={`${item.kind}:${index}`} evidence={item} title={title} />
			))}
			{step.images?.length ? <TranscriptImages images={step.images} hubId={hubId} /> : null}
		</View>
	);
}
