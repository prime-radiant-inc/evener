// A question the agent asked earlier (spec 8.2, "Question (history)"): an
// amber left rule, each question in the reading serif, and your answer
// beneath. While a question is still open the dock is the question, so the
// transcript never shows the live one this way.
import type { AskUserQuestion } from "@evener/appwire-client";
import { useMemo } from "react";
import { Text, View } from "react-native";
import { MarkdownResponse } from "../MarkdownResponse";
import { cappedRoles } from "../markdownStyle";
import type { NativeFileOpenContext } from "../reader/markdownFileReferences";
import { allowFontScaling, useColors, useTextScale } from "../ui";
import { useReadingFace } from "../display/displayContext";

export function QuestionHistory({
	questions,
	answer,
	fileContext,
}: {
	questions: readonly AskUserQuestion[];
	answer: string | undefined;
	/** Where the session's files are, so a file link in a question opens. */
	fileContext?: NativeFileOpenContext;
}) {
	const { palette } = useColors();
	const scale = useTextScale();
	const face = useReadingFace();
	// The markdown view scales the glyph for Dynamic Type itself but draws the
	// role's line height as given, so the leading carries the text scale.
	const questionRoles = useMemo(
		() => cappedRoles({ ...face.regular, fontSize: 15, lineHeight: 21 * scale }),
		[face, scale],
	);
	return (
		<View style={{ borderLeftWidth: 2, borderLeftColor: palette.attention, paddingLeft: 12, gap: 6 }}>
			{questions.map((question) => (
				<MarkdownResponse
					key={`${question.header}\u0000${question.question}`}
					markdown={question.question}
					roles={questionRoles}
					selectable={false}
					fileContext={fileContext}
				/>
			))}
			{answer ? (
				<Text
					allowFontScaling={allowFontScaling}
					testID="question-answer"
					style={{ fontSize: 13 * scale, lineHeight: 18 * scale, color: palette.inkMid }}
				>
					{`You answered: ${answer}`}
				</Text>
			) : null}
		</View>
	);
}
