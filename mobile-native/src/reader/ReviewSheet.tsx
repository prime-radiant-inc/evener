// The Review sheet (spec 10.2, rulings 16, 26 and 30): a verdict, an optional
// note and this document's comments, sent to the session the document was
// opened in through the composer's one Send. It sends while the agent is
// idle, queues while it works (never steering or interrupting it), and
// resumes a shut-down session. The session then shows the review as your
// message, or as a queued one with Steer now, so sending raises no toast.
import { basename } from "@evener/appwire-client";
import type { NativeStackScreenProps } from "@react-navigation/native-stack";
import { useEffect, useRef, useState, useSyncExternalStore } from "react";
import { Pressable, ScrollView, Text, TextInput, View } from "react-native";
import { useConnection } from "../ConnectionProvider";
import { radius } from "../design/tokens";
import { mutationFailure, MutationNotKeptError } from "../conversation/state/conversationMutation";
import { usePhoneStorageNotice } from "../usePhoneStorageNotice";
import { getNativeMutationRuntime, subscribeNativeIdentities } from "../nativeMutationRuntime";
import type { Routes } from "../screens";
import { owningSessionRef, returnToSession } from "../session/returnToSession";
import type { SendAction } from "../session/sendAction";
import { SendButton } from "../session/SendButton";
import { readSendAction, type SessionTarget, submitSessionMessage } from "../session/sessionMessage";
import { Sheet } from "../sheet/Sheet";
import { useSheet } from "../sheet/useSheet";
import { allowFontScaling, useColors, useTextScale } from "../ui";
import { QuoteBlock } from "./CommentSheet";
import { documentMemory } from "./nativeDocumentMemory";
import { reviewDocumentName, reviewMessage, type Verdict } from "./reviewMessage";

const VERDICTS: readonly { verdict: Verdict; label: string }[] = [
	{ verdict: "approve", label: "Approve" },
	{ verdict: "requestChanges", label: "Request changes" },
	{ verdict: "commentOnly", label: "Comment only" },
];

export function ReviewSheet({ route, navigation }: NativeStackScreenProps<Routes, "ReviewSheet">) {
	const { hubId, sessionRef, messageSessionRef, path, sessionTitle, root, readTarget } = route.params;
	const { client, state } = useConnection();
	const online = state === "ready" && client !== null;
	const memory = documentMemory(hubId);
	const key = { sessionRef, path, ...(root !== undefined ? { root } : {}) };
	useSyncExternalStore(memory.subscribe, memory.getRevision);
	const comments = memory.comments(key);
	const [verdict, setVerdict] = useState<Verdict | null>(null);
	const [note, setNote] = useState("");
	const [sending, setSending] = useState(false);
	const [failure, setFailure] = useState<Error | null>(null);
	usePhoneStorageNotice(failure, hubId, () => setFailure(null));
	const sheet = useSheet({ dirty: verdict !== null || note.trim() !== "", discardTitle: "Discard this review?" });
	const { palette } = useColors();
	const scale = useTextScale();
	// The session may resume to a different ref while this sheet is open. The
	// document and its comments stay keyed to the ref the reader opened;
	// eligibility, submission, and the return route follow the message target.
	const openedMessageRef = messageSessionRef ?? sessionRef;
	const messageRef = useRef(openedMessageRef);
	const [messageTarget, setMessageTarget] = useState(openedMessageRef);
	useEffect(() => {
		messageRef.current = openedMessageRef;
		setMessageTarget(openedMessageRef);
		return subscribeNativeIdentities((change) => {
			if (change.hubId === hubId && change.from === messageRef.current) {
				messageRef.current = change.to;
				setMessageTarget(change.to);
			}
		});
	}, [hubId, openedMessageRef]);

	// What Send does, read when the sheet opens and again each time the
	// connection returns, which forgets the last answer. Until a read
	// answers, Send waits.
	const [send, setSend] = useState<{ action: SendAction; target: SessionTarget } | null>(null);
	useEffect(() => {
		setSend(null);
		if (!online || !client) return;
		let current = true;
		readSendAction(getNativeMutationRuntime(), client, hubId, messageTarget)
			.then((next) => {
				if (current) setSend(next);
			})
			.catch(() => {
				// Quiet: Send stays disabled, and the next reconnect reads again.
			});
		return () => {
			current = false;
		};
	}, [online, client, hubId, messageTarget]);

	const canSend = online && send !== null && send.action !== "none";
	const submit = async () => {
		if (!verdict || !client || !canSend) return;
		setSending(true);
		setFailure(null);
		try {
			// The session may have started or stopped working since the sheet
			// read it, so Send asks again: queue while it works, never steer.
			const runtime = getNativeMutationRuntime();
			const now = await readSendAction(runtime, client, hubId, messageTarget);
			// A resume can retire this ref while the read is pending. Keep the
			// review intact so Send can use the new target after it is read.
			if (now.target.ref !== messageRef.current) {
				setSend((current) => (current?.target.ref === now.target.ref ? null : current));
				setSending(false);
				return;
			}
			setSend(now);
			if (now.action === "none") {
				setSending(false);
				return;
			}
			await submitSessionMessage(
				runtime,
				client,
				now.target,
				now.action === "queue" ? "queue" : "send",
				reviewMessage(reviewDocumentName({ path, root, readTarget }), verdict, comments, note),
				now.action === "resume",
			);
		} catch (error) {
			setFailure(mutationFailure(error));
			setSending(false);
			return;
		}
		memory.clearComments(key);
		// The owning route may still have the document's ref under this sheet;
		// a restored reader instead sits above the resolved message session.
		sheet.finish(() => {
			const ref = owningSessionRef(navigation.getState(), {
				hubId,
				documentRef: sessionRef,
				openedMessageRef,
				messageRef: messageRef.current,
			});
			returnToSession(navigation, { hubId, ref, title: sessionTitle });
		});
	};

	const why = !online
		? "Send when you're back online."
		: send?.action === "none"
			? "This session can't take a message right now."
			: null;
	const small = { fontSize: 13 * scale, lineHeight: 18 * scale };
	const to = (
		<Text
			allowFontScaling={allowFontScaling}
			numberOfLines={1}
			style={{ ...small, color: palette.inkMid, paddingHorizontal: 16, paddingBottom: 8, textAlign: "center" }}
		>
			{`To ${sessionTitle} · ${basename(path)}`}
		</Text>
	);
	return (
		<Sheet title="Review" onCancel={sheet.close} accessory={to}>
			<ScrollView
				automaticallyAdjustKeyboardInsets
				keyboardDismissMode="on-drag"
				contentContainerStyle={{ padding: 16, gap: 16 }}
			>
				<View style={{ gap: 8 }}>
					<View
						style={{ flexDirection: "row", borderRadius: radius.capsule, backgroundColor: palette.inset, padding: 2 }}
					>
						{VERDICTS.map((choice) => {
							const selected = choice.verdict === verdict;
							return (
								<Pressable
									key={choice.verdict}
									accessibilityRole="button"
									accessibilityLabel={choice.label}
									accessibilityState={{ selected }}
									onPress={() => setVerdict(choice.verdict)}
									style={{
										flex: 1,
										minHeight: 44,
										alignItems: "center",
										justifyContent: "center",
										borderRadius: radius.capsule,
										backgroundColor: selected ? palette.accentBg : undefined,
									}}
								>
									{/* The choice shows in its fill and colour alone: a bolder
									    "Request changes" outgrows its third of the row. */}
									<Text
										allowFontScaling={allowFontScaling}
										style={{
											color: selected ? palette.accentInk : palette.inkHi,
											fontSize: 15 * scale,
											lineHeight: 20 * scale,
											textAlign: "center",
										}}
									>
										{choice.label}
									</Text>
								</Pressable>
							);
						})}
					</View>
					{verdict === null ? (
						<Text
							testID="review-verdict-hint"
							allowFontScaling={allowFontScaling}
							style={{ ...small, color: palette.inkMid }}
						>
							Choose one to send your review.
						</Text>
					) : null}
				</View>
				<View style={{ flexDirection: "row", alignItems: "flex-end", gap: 8 }}>
					<TextInput
						accessibilityLabel="Overall note"
						multiline
						placeholder={
							verdict === "approve" ? "Optional: anything to keep in mind" : "Optional: the gist of what to change"
						}
						placeholderTextColor={palette.inkLow}
						value={note}
						onChangeText={setNote}
						allowFontScaling={allowFontScaling}
						style={{
							flex: 1,
							minHeight: 88,
							color: palette.inkHi,
							fontSize: 17 * scale,
							lineHeight: 22 * scale,
							textAlignVertical: "top",
						}}
					/>
					<SendButton
						label="Send review"
						disabled={verdict === null || !canSend || sending}
						onPress={() => void submit()}
					/>
				</View>
				{why ? (
					<Text
						// Held for the connection, or because the session takes no message.
						testID={`review-held:${online ? "unavailable" : "offline"}`}
						allowFontScaling={allowFontScaling}
						style={{ ...small, color: palette.inkMid }}
					>
						{why}
					</Text>
				) : null}
				{failure !== null ? (
					<Text
						testID="review-send-failed"
						allowFontScaling={allowFontScaling}
						style={{ ...small, color: palette.dangerInk }}
					>
						{failure instanceof MutationNotKeptError ? failure.message : `Couldn't send this: ${failure.message}`}
					</Text>
				) : null}
				{comments.length === 0 ? (
					<Text
						testID="review-no-comments"
						allowFontScaling={allowFontScaling}
						style={{ color: palette.inkMid, fontSize: 15 * scale, lineHeight: 20 * scale }}
					>
						No comments. Touch and hold a paragraph to add one.
					</Text>
				) : (
					comments.map((comment) => (
						<View key={comment.id} style={{ gap: 6 }}>
							<QuoteBlock words={comment.quote} limit={120} size={14} lineHeight={19} />
							<Text
								allowFontScaling={allowFontScaling}
								style={{ color: palette.inkHi, fontSize: 15 * scale, lineHeight: 20 * scale }}
							>
								{comment.text}
							</Text>
						</View>
					))
				)}
			</ScrollView>
		</Sheet>
	);
}
