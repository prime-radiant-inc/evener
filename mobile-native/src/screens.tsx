import { canWriteSharedNotes, sessionHosts, sessionTitle } from "@evener/appwire-client";
import { isValidTranscriptRef, qualifySessionRef } from "@evener/appwire-client";
import { reconcilePendingEntries } from "@evener/appwire-client/state/mutation";
import type { FileReference } from "@evener/appwire-client/docContent";
import { ownPendingTurnInput } from "@evener/appwire-client/state/mutation";
import { useHeaderHeight } from "@react-navigation/elements";
import { useNavigationState, type NavigatorScreenParams } from "@react-navigation/native";
import type { NativeStackScreenProps } from "@react-navigation/native-stack";
import * as Clipboard from "expo-clipboard";
import { randomUUID } from "expo-crypto";
import { Storage } from "expo-sqlite/kv-store";
import {
	type RefObject,
	useCallback,
	useEffect,
	useLayoutEffect,
	useMemo,
	useRef,
	useState,
	useSyncExternalStore,
} from "react";
import {
	AccessibilityInfo,
	ActionSheetIOS,
	Alert,
	AppState,
	FlatList,
	Keyboard,
	Platform,
	Pressable,
	ScrollView,
	type ScrollViewInstance,
	Text,
	type TextInputInstance,
	View,
} from "react-native";
import { KeyboardAvoidingView } from "react-native-keyboard-controller";
import { SafeAreaView } from "react-native-safe-area-context";
import { useDetailPaneWidth } from "./duo/paneWidth";
import {
	type AskBatch,
	type AskQuestionRef,
	buildComposerInput,
	delegateTiming,
	errorText,
	formatQuoteBlock,
	harnessFailedTitle,
	hasForeignHarness,
	latestTurnId,
	mergeDraftText,
	needsHarnessReconnect,
	type ModelListResponse,
	type NavigationSessionSummary,
	translateAttachmentMarkers,
} from "@evener/appwire-client";
import { type ConversationState, olderPageKey } from "./conversation/state/conversation";
import type { ConversationMutationContext } from "./conversation/state/conversationMutation";
import { useAlertedRecently, useNextUsed } from "./alerts/alertsContext";
import { ApprovalControls } from "./approvalControls";
import { useMarkSeenInFront } from "./board/sessionSeen";
import { openProviders } from "./board/BoardNotices";
import { stopToast } from "./board/boardStops";
import { useConnection } from "./ConnectionProvider";
import {
	CommandArgumentError,
	CommandNotSentError,
	composerCommand,
	composerCommandAvailable,
	isLocalComposerCommand,
	startAside,
	submitComposerCommand,
} from "./composerCommand";
import { canComposeFor, conversationControls, queueActionRefusal } from "./conversationControls";
import { submitGoalCommand } from "./goalCommand";
import type { HubRoutes } from "./hub/hubSheetContext";
import { ImageAttachments } from "./ImageAttachments";
import {
	projectNativeMutationRecovery,
	recoveredComposerText,
	RecoveryFailure,
	useRecoveryPanel,
} from "./MutationRecoveryPanel";
import { useNativePreferences } from "./NativePreferencesProvider";
import { useComposerDraft } from "./session/useComposerDraft";
import { mutationFailure, MutationNotKeptError, NOT_KEPT_ON_PHONE } from "./conversation/state/conversationMutation";
import { getNativeMutationRuntime, nativeMutationTargetKey, subscribeNativeIdentities } from "./nativeMutationRuntime";
import { readerPositions } from "./nativeReaderPosition";
import { MessageDocuments } from "./reader/DocumentChip";
import { scanSession } from "./reader/documentReferences";
import type { NativeFileOpenContext } from "./reader/markdownFileReferences";
import { documentMemory } from "./reader/nativeDocumentMemory";
import { documentFreshness, type SessionDocument, sessionDocuments } from "./reader/sessionDocuments";
import { locateSession, type SessionLocation } from "./navigationReveal";
import { queueHosts, type QueueHost } from "./QueueSheet";
import {
	editQueuedMessageIntoDraft,
	reconcileEditedResends,
	releaseAdmittedCapture,
	removeQueuedMessageWithDraftCapture,
} from "./queuedMessageControls";
import { composeQuestionAnswers, isComposedAnswer, pendingQuestions, questionsIdentity } from "./questionAnswers";
import { BarFrame } from "./design/BarFrame";
import { navBarGlassOptions, reservedUnderGlass, useSystemGlass } from "./design/systemGlass";
import { listContentMinHeight, underBar, useBarHeight } from "./design/underBar";
import { ACPPermissionDock } from "./session/ACPPermissionDock";
import { ApprovalDock } from "./session/ApprovalDock";
import { HarnessDiagnosticDetails } from "./session/HarnessDiagnosticDetails";
import { shrinkingScroller } from "./session/dockCard";
import { answerWithText } from "./session/askDockCopy";
import { bottomStack } from "./session/bottomStack";
import { QuestionDock } from "./session/QuestionDock";
import { useQuestionDraft } from "./session/useQuestionDraft";
import { QuestionBatches } from "./questionBatches";
import {
	captureReaderAnchor,
	furthestMeasuredRowBeforeTarget,
	isReaderAnchorLoaded,
	openingTarget,
	type ReaderAnchor,
	type ReaderMeasurement,
	ReaderRestoreAttempts,
	reachableReaderOffset,
	readerAnchorAt,
	readerAnchorRow,
	readerKey,
	resolveReaderAnchor,
	restoreReaderCommand,
	type AppliedRestore,
	exactRestoreDue,
} from "./readerPosition";
import { type SessionDestination, SessionMenu } from "./SessionMenu";
import { VoiceControls } from "./voice/VoiceControls";
import { useVoiceClient } from "./voice/voiceContext";
import { canonicalFailureAction, type ErrorAction, errorAction } from "./session/errorAction";
import { TURN_CONTINUATION_TEXT } from "@evener/appwire-client";
import {
	type Ghost,
	type GhostAction,
	ghostActionTarget,
	ghosts,
	isQueuedGhost,
	type QueueEntryRef,
	queuedMessageText,
	steeringWithQueue,
	whatCanActNow,
} from "./session/ghosts";
import { FloatingStack, transcriptEndRoomAt } from "./session/FloatingStack";
import { nativeDisclosureStore } from "./nativeDisclosure";
import { sessionDisclosureScope } from "./session/disclosureKeys";
import { atEnd, pagesOlder, useLiveEndFollow } from "./session/liveEndFollow";
import { NewContentPill } from "./session/NewContentPill";
import { BackButton } from "./session/BackButton";
import { liveOrder, neighbor, nextNavigation, nextQueue, othersNeedingYou } from "./session/fleetOrder";
import { NextCapsule } from "./session/NextCapsule";
import { useFleet } from "./session/useFleet";
import { GhostRowContext, type GhostRowHost, GhostRowView } from "./session/GhostRows";
import { TRANSCRIPT_GUTTER_PT } from "./session/transcriptLayout";
import { TranscriptSkeleton } from "./session/TranscriptSkeleton";
import type { ConversationMutationSubmitter } from "./conversation/state/conversationMutation";
import type { NativeConversationAttachment } from "./session/nativeConversationSessions";
import { useNativeConversationAttachment } from "./session/NativeConversationSessionsProvider";
import {
	answerTo,
	hideAnswerMessages,
	isGhostRow,
	latestSettledTurn,
	liveRunId,
	newRowCount,
	type SessionListRow,
	sessionListGap,
	sessionListKey,
	sessionRows,
	withGhostRows,
} from "./session/transcriptRows";
import { SessionControls, useControlsState } from "./sessionControls";
import { useConnectionStatusText } from "./board/connectionStatus";
import { Composer, ModelChip } from "./session/Composer";
import { composerRests, composerShowsStop } from "./session/composerSlot";
import { ComposerFocus } from "./session/composerFocus";
import { type ModelHost, modelHosts } from "./session/ModelSheet";
import { type CommandsHost, commandHosts, insertInvocation } from "./session/CommandsSheet";
import { FindBar } from "./session/FindBar";
import { useFindInSession } from "./session/useFindInSession";
import { findMatchHighlight } from "./session/findMatchHighlight";
import { historyForSession } from "./session/historyMemory";
import { useOlderHistory } from "./session/useOlderHistory";
import { type FindState, newFind, matchLabel, matchPosition } from "./session/findInSession";
import { currentLevel, displayForLevel, levelToast } from "./session/detailLevels";
import { detailLevels } from "./session/nativeDetailLevels";
import { type OfflineTarget, offlineRequest } from "./outbox/offlineSend";
import { composerPlaceholder, sendAction, sendLabel } from "./session/sendAction";
import { NotesBar } from "./session/NotesBar";
import { type NotesHost, notesHosts } from "./session/NotesSheet";
import { SessionHeader, useHeaderHiding } from "./session/SessionHeader";
import { type SessionMenuAction, sessionMenu } from "./session/sessionMenu";
import { type SessionInfoAction, type SessionInfoHost, sessionInfoHosts } from "./session/SessionInfoSheet";
import { confirmShutDown } from "./session/confirmShutDown";
import { createReaderCell } from "./session/ReaderCell";
import { SessionNotice } from "./session/SessionNotice";
import { useSessionRestart } from "./session/sessionRestart";
import { canDeleteSavedSession, canOpenModelSheet, latestForkPoint, modelChipLabel } from "./session/sessionFacts";
import { type ChipKind, contextChips, SHUT_DOWN } from "./session/sessionState";
import { NotesController, notesBarPreview, readOnlyNote, type SaveOutcome } from "./session/sessionNotes";
import { hasFinishedSubagentRow } from "./session/subagentLine";
import { LiveSessionTitle } from "./session/LiveSessionTitle";
import { useActivityPoll } from "./board/useActivityPoll";
import { sheetKey, useProvideSheetHost } from "./sheet/sheetHosts";
import { screenInFront, useScreenInFront } from "./sheet/useScreenInFront";
import { takeQuote } from "./session/pendingQuote";
import { type Coordinator, SubagentPanel } from "./subagents/SubagentPanel";
import type { ActivityKind } from "./subagents/activityList";
import { liveClientFor } from "./liveClient";
import { type SubagentRow, timeInState } from "./subagents/subagentModel";
import { useHeldSubagentTree } from "./subagents/useHeldSubagentTree";
import { transcriptTreeTarget, useTranscriptSubagentTree } from "./subagents/useTranscriptSubagentTree";
import { TimelineItem } from "./TimelineItem";
import { Toast, type ToastMessage, useToast } from "./Toast";
import { TranscriptUsage } from "./TranscriptUsage";
import { groupTimeline, type TimelineRow } from "./timeline";
import { hasUsageLines, projectNativeTranscript } from "./transcriptPresentation";
import { refreshLoadedArchivedLists } from "./archivedLists";
import { SymbolView } from "expo-symbols";
import { isSqliteStorageFailure } from "./sqliteSync";
import { Copy, ErrorMessage, styles, useColors, useTextScale } from "./ui";
import { usePhoneStorageNotice } from "./usePhoneStorageNotice";
import { useStorageRetry } from "./useStorageRetry";
import { useDisplayChoices } from "./display/displayContext";
import { haptic } from "./haptics";
import { Button } from "./sheet/Grouped";

const NO_QUESTIONS: AskQuestionRef[] = [];
/** What the dock's fold and the composer under it belong to. */
const dockBatchKey = (batch: AskBatch) => batch.id + questionsIdentity(batch.questions);
const STEER_FAILED = { text: "Couldn't steer with this message now.", kind: "steer:failed" };
/** The most of its room the Session's bottom bar may take (spec 8.1). */
const BAR_MAX_SHARE = 0.8;
// How long an opening session's transcript stays hidden while it travels to
// where it opens, at most.
const OPENING_REVEAL_CAP_MS = 1000;
const STEER_ALL_FAILED = { text: "Couldn't steer with these messages now.", kind: "steer:all-failed" };
const STOP_NOT_TRIED = "Couldn't stop the turn just now. Try again.";
const STEERING_WITH_QUEUE =
	"This phone is already steering with the queue. Try again once that steer is sent or cancelled.";

export type Routes = {
	SessionDeletion: { hubId: string; ref: string; title: string };
	Fork: {
		hubId: string;
		ref: string;
		title: string;
		instanceId: string;
		entryIndex: number;
		preview: string;
	};
	PinSections: { hubId: string };
	PinnedSection: { hubId: string; sectionId: string; title: string };
	PinSectionEditor: { hubId: string; sectionId: string; title: string };
	PinAssignment: { hubId: string; ref: string; title: string };
	SessionLocation: { hubId: string; location: SessionLocation };
	Projects: { hubId: string; archived?: boolean };
	Project: {
		hubId: string;
		projectKey: string;
		title: string;
		archived?: boolean;
		tier?: "current" | "recent" | "archived";
	};
	Hubs: undefined;
	Workspace: { hubId: string; path: string } | undefined;
	Sessions: undefined;
	/** The Hub sheet (spec 12), a modal holding its own stack of pages. */
	Hub: NavigatorScreenParams<HubRoutes>;
	/** New session (spec 11), a modal holding its own stack of pages. */
	NewSession: {
		hubId: string;
		hubName: string;
	};
	/** openedBy says Next opened this session (ruling 2), so Next from it
	 * replaces it. slideFrom says the title's swipe opened it as the
	 * previous ("left") or next ("right") session in Live order, the side it
	 * slides in from (spec 6). location.ts persists neither. */
	Conversation: {
		hubId: string;
		ref: string;
		title: string;
		/** The identity held under a covering route, until this conversation returns to the top. */
		pendingIdentity?: string;
		openedBy?: "next";
		slideFrom?: "left" | "right";
		/** A subagent's run start, carried from the row that opened it, so its
		 * screen times the run as that row does before the coordinator's tree
		 * reports the delegate (#2988). */
		runStartedAt?: string;
	};
	TasksSheet: { hubId: string; ref: string; threadId: string; hasTasks: boolean };
	NotesSheet: { hubId: string; ref: string; messageSessionRef?: string; focusEditor?: boolean };
	QueueSheet: { hubId: string; ref: string };
	SessionInfoSheet: { hubId: string; ref: string };
	ModelSheet: { hubId: string; ref: string; setting: "model" | "vision" };
	CommandsSheet: { hubId: string; ref: string };
	RowMenuSheet: { hubId: string; ref: string; archived: boolean };
	Reader: {
		hubId: string;
		reference: FileReference;
		/** The document's session, whose folder holds the file and its comments. */
		sessionRef: string;
		/** The resumed session's message target, when it changed before opening. */
		messageSessionRef?: string;
		path: string;
		/** That session's title, for Open session, Quote in reply and the review. */
		sessionTitle: string;
		/** When the file was last written, as its opener reported it. */
		updatedAt?: string;
	};
	OutlineSheet: { hubId: string; sessionRef: string; path: string };
	CommentSheet: {
		hubId: string;
		sessionRef: string;
		path: string;
		/** Set for a document the session filed in a retained root
		 * (artifacts, scratch). */
		root?: "artifacts" | "scratch" | "attached";
		blockIndex: number;
		blockHash: string;
		/** The words the comment is on: a selection, or its block's words. */
		quote: string;
	};
	CommentsSheet: ReviewSheetParams;
	ReviewSheet: ReviewSheetParams;
	/** A coordinator's subagents or shell jobs (spec 9). */
	Activity: { hubId: string; ref: string; threadId: string; title: string; kind: ActivityKind };
	/** Ask a subagent's coordinator to stop it (spec 9, ruling 10). */
	StopSubagentSheet: { hubId: string; coordinator: Coordinator; ref: string };
	/** A subagent's own session, over its coordinator's (ruling 30). */
	Subagent: { hubId: string; ref: string; title: string; coordinator: Coordinator; runStartedAt?: string };
	/** A shell job's detail, over its coordinator's Jobs list. */
	ShellJob: { hubId: string; jobId: string; ownerRef: string; title: string; coordinator: Coordinator };
	/** The session's documents as they were when the sheet opened (ruling 26). */
	FilesSheet: { hubId: string; ref: string; title: string; cwd: string; documents: SessionDocument[] };
};

/** A document's comments and its review: the document, and its session's title,
 * which the review goes to (ruling 16). `root` and `readTarget` identify a
 * document the session filed in its retained artifacts, where the path inside
 * the folder alone would name a different file of the same name. */
type ReviewSheetParams = {
	hubId: string;
	sessionRef: string;
	/** The ref a resumed session moved to; absent means sessionRef. */
	messageSessionRef?: string;
	path: string;
	sessionTitle: string;
	root?: "artifacts" | "scratch" | "attached";
	readTarget?: string;
};

// Refocuses the composer after a modal closes, on AppState's "focus" event.
// That event is Android-only (react-native's AppState "focus"/"blur" pair
// never fires on iOS, and subscribing there raises a dev-mode red box), so
// the subscription itself is Android-only. Extracted so this is testable
// without mounting the whole screen.
//
// It asks for real focus, not whether the screen is in front
// (useScreenInFront): the keyboard belongs to the screen the person is looking
// at, so a session under one of its own sheets never pulls focus into its
// composer.
export function useFocusAfterModal(
	navigation: { isFocused: () => boolean },
	focusAfterModal: RefObject<boolean>,
	composerInput: RefObject<TextInputInstance | null>,
): void {
	useEffect(() => {
		if (Platform.OS !== "android") return;
		const subscription = AppState.addEventListener("focus", () => {
			if (focusAfterModal.current && navigation.isFocused()) {
				focusAfterModal.current = false;
				composerInput.current?.focus();
			}
		});
		return () => subscription.remove();
	}, [navigation, focusAfterModal, composerInput]);
}

/** The sheet or screen each context chip and ⋯ menu item opens. */
const SESSION_DESTINATIONS = {
	subagents: "agents",
	agents: "agents",
	jobs: "jobs",
	tasks: "tasks",
	notes: "notes",
	goal: "session",
	info: "session",
	pin: "pin",
	delete: "delete",
} as const satisfies Record<string, SessionDestination>;

export function ConversationScreen(
	props: NativeStackScreenProps<Routes, "Conversation"> & { subagentOf?: Coordinator },
) {
	const { hubId, ref } = props.route.params;
	// The session binding is borrowed from the one app-owned registry entry per
	// (hub, ref): the store, service and durable host are shared
	// by every mounted view of this session. A view that never commits creates
	// none of them.
	const attachment = useNativeConversationAttachment(hubId, ref);
	// Disclosure memory is session-scoped, so it is dropped only when the last
	// view of the entry goes away, not when one sibling closes.
	useLayoutEffect(() => {
		if (attachment === null) return;
		const scope = sessionDisclosureScope(hubId, ref);
		return () => {
			if (attachment.entry.retired) nativeDisclosureStore.clearScope(scope);
		};
	}, [attachment, hubId, ref]);
	if (attachment === null) return null;
	return <ConversationScreenView {...props} attachment={attachment} />;
}

function ConversationScreenView({
	route,
	navigation,
	subagentOf,
	attachment,
}: NativeStackScreenProps<Routes, "Conversation"> & {
	/** This session is a subagent's, opened from its coordinator (the
	 * "Subagent" route): the coordinator whose tree it sits in. */
	subagentOf?: Coordinator;
	/** The shared session binding this view borrows. */
	attachment: NativeConversationAttachment;
}) {
	const { activeProfile, profiles, client, state: connectionState } = useConnection();
	const voiceClient = useVoiceClient();
	const focused = useScreenInFront(route.key);
	const topmost = useNavigationState((state) => {
		const position = state.routes.findIndex((entry) => entry.key === route.key);
		return position !== -1 && position === state.index;
	});
	const colors = useColors();
	const textScale = useTextScale();
	const detailPaneWidth = useDetailPaneWidth();
	const displayChoices = useDisplayChoices();
	const [sessionMenuOpen, setSessionMenuOpen] = useState(false);
	// Find in session (ruling 29), open while non-null. The current match is
	// remembered by its row's reader key, since older pages prepend rows.
	const [find, setFind] = useState<FindState | null>(
		() => historyForSession(route.params.hubId, route.params.ref)?.find ?? null,
	);
	const headerHeight = useHeaderHeight();
	// Where the device has Liquid Glass, the nav bar is the system's glass
	// over the transcript (spec 16.3): the screen starts under it, and the
	// header's own glass spans the bar and the rows under it.
	const navGlass = useSystemGlass();
	const underNavBar = navGlass ? headerHeight : 0;
	// Before paint, so a session never opens with an opaque bar that turns to
	// glass; Reduce Transparency's last known value (accessibilitySettings)
	// is there on the first render of every screen after the first.
	useLayoutEffect(() => {
		navigation.setOptions(navBarGlassOptions(navGlass, colors.background));
	}, [navigation, navGlass, colors.background]);
	// The transcript display config the conversation projects at (the hub's
	// evener/settings/transcriptDisplay settings; the shipped mobile default
	// — intent — when the hub stores none). The shared entry subscribes to the
	// same level and feeds it to the store and service; this view resolves it
	// only to project its own rows at that shared level.
	const preferences = useNativePreferences();
	const hubDisplayConfig = preferences.hubId === route.params.hubId ? preferences.config : null;
	// The detail level chosen for this session on this device replaces the
	// hub config's content (spec 8.7); nothing chosen leaves the hub's.
	const levels = detailLevels(route.params.hubId);
	useSyncExternalStore(levels.subscribe, levels.getRevision);
	const chosenLevel = levels.get(route.params.ref);
	const display = useMemo(() => displayForLevel(chosenLevel, hubDisplayConfig), [chosenLevel, hubDisplayConfig]);
	const displayConfig = display.config;
	// The shared binding: one store, service and durable host for
	// every mounted view of this hub/ref. This view borrows them and never
	// closes, suspends or resets them.
	const { entry } = attachment;
	const store = entry.store;
	const service = entry.service;
	const mutationSubmitter: ConversationMutationSubmitter = entry.mutationSubmitter;
	const currentDestination = useRef({ store, client });
	currentDestination.current = { store, client };
	const snapshot = store();
	// The next older page, or null: past the cursor, or above rows the cap
	// trimmed (the store names the oldest row kept).
	const olderPage = olderPageKey(snapshot);
	const timeline = useRef<FlatList>(null);
	const readerMeasurements = useRef(new Map<string, ReaderMeasurement>());
	const readerContentHeight = useRef(0);
	const readerViewportHeight = useRef(0);
	const [layoutRevision, setLayoutRevision] = useState(0);
	const readerAnchor = useRef<ReaderAnchor | null>(null);
	const appliedReaderRestore = useRef<AppliedRestore | null>(null);
	const readerRestoreAttempts = useRef(new ReaderRestoreAttempts());
	// The latest settled turn while the list sat at its end (ruling 31). Every
	// anchor carries it, so opening the session later can tell a newer reply
	// finished since.
	const turnsSeen = useRef<string | undefined>(undefined);
	// Where the session opened is decided once per route (spec 7.3).
	const openedFor = useRef<string | null>(null);
	// Opening lands once: the list stays hidden while it travels to where the
	// session opens (the live end, or a reading position), and shows once it
	// is there. Scrolls the list takes while hidden are never seen, so no one
	// watches it land, move and land again as rows measure.
	const [openingLanded, setOpeningLanded] = useState(false);
	const openingLandedNow = useRef(false);
	// This render's rows, for the cap's timer, and the key of the list's last
	// row, a ghost when one waits, for the list's cells.
	const rowsNow = useRef<readonly TimelineRow[]>([]);
	const listEndKey = useRef<string | null>(null);
	// A fresh cap, once the opening turns to the live end at the first.
	const [openingCapRound, setOpeningCapRound] = useState(0);
	function landOpening() {
		if (openingLandedNow.current) return;
		openingLandedNow.current = true;
		setOpeningLanded(true);
	}
	// Following the live end, what moves the list, and the rows it held when
	// you left the end, which "↓ 3 new" counts against (session/liveEndFollow).
	// The store trims the 500-row cap only while the reader follows the end.
	// It hears a reader leave the end at once, and a return (the "↓ new" pill,
	// a drag or a coast to the end) only once the list is there: trimming the
	// top while the list still travels would move what it passes.
	const returningToEnd = useRef(false);
	const follow = useLiveEndFollow((following) => {
		returningToEnd.current = following;
		// Leaving the end is known at once; returning to it is only true once
		// the list is there (settleAtEnd), so the cap never trims under a list
		// still travelling.
		if (!following) attachment.setFollowingLiveEnd(false);
	});
	function settleAtEnd(end: boolean) {
		if (!end || !returningToEnd.current) return;
		returningToEnd.current = false;
		attachment.setFollowingLiveEnd(true);
	}
	const captureSuppressed = useRef(false);
	const restoreFrame = useRef<number | null>(null);
	const composerInput = useRef<TextInputInstance>(null);
	// The composer field's focus, for what steps aside while you type in it
	// (useComposerTyping); the find bar's or a sheet's field raising the
	// keyboard isn't typing in it.
	const [composerFocus] = useState(() => new ComposerFocus());
	// Puts the caret at `caret` in the composer and focuses it, on the next
	// frame so the field has the text the caret is placed in.
	const focusComposerAt = useCallback((caret: number) => {
		requestAnimationFrame(() => {
			composerInput.current?.setNativeProps({
				selection: { start: caret, end: caret },
			});
			composerInput.current?.focus();
		});
	}, []);
	const focusAfterModal = useRef(false);
	useFocusAfterModal(navigation, focusAfterModal, composerInput);
	// biome-ignore lint/correctness/useExhaustiveDependencies: Question ownership follows the destination store.
	const questionBatches = useMemo(() => new QuestionBatches(), [store]);
	const batches = useSyncExternalStore(questionBatches.subscribe, questionBatches.getSnapshot);
	useEffect(() => {
		const reconcile = () => questionBatches.reconcile(pendingQuestions(store.getState().conversation));
		reconcile();
		return store.subscribe(reconcile);
	}, [store, questionBatches]);
	// What the last composer action couldn't do, and why: a command refused
	// before it left the phone, one whose outcome the screen couldn't confirm,
	// or a message the draft couldn't take back.
	const [actionError, setActionError] = useState<{
		reason: "not-sent" | "refused" | "unconfirmed" | "not-restored";
		message: string;
		cause?: unknown;
	} | null>(null);
	const actionNotKept = actionError?.cause instanceof MutationNotKeptError ? actionError.cause : null;
	usePhoneStorageNotice(snapshot.failedSubmission?.notKept ?? actionNotKept, store, () => {
		store.getState().dismissNotKept();
		setActionError((current) => (current?.cause instanceof MutationNotKeptError ? null : current));
	});
	const [commandPending, setCommandPending] = useState(false);
	const commandBusy = useRef(false);
	const projectLookup = useRef<AbortController | null>(null);
	const { document, draft, imageSelection, imageState } = useComposerDraft({
		hubId: route.params.hubId,
		sessionRef: route.params.ref,
		focused,
		abortOnLeave: projectLookup,
	});
	const unconfirmedSend = draft.submitting ? null : draft.record.unconfirmed;
	// A draft operation in flight, or one still uncertain, keeps Retry visible
	// but disabled: the document itself refuses a second submitText.
	const documentBusy = draft.submitting || !draft.loaded || draft.error !== null || draft.record.unconfirmed !== null;
	const connected = connectionState === "ready" && activeProfile?.id === route.params.hubId;
	const connectionText = useConnectionStatusText();
	// The same debounced signal the connection bar itself waits on (spec 14:
	// "a blip shorter than this reconnects without a word"), so the chips
	// never flicker through a hide-and-show the bar stays silent for, and a
	// visible chip's tap (below, in openSessionDestination) never silently
	// does nothing during that same window (Calm).
	const chipsConnected = activeProfile?.id === route.params.hubId && connectionText === null;
	// Who else needs you (spec 13.2), for Back's count and Next.
	const fleet = useFleet(route.params.hubId, connected ? client : null, focused);
	const live = useMemo(() => liveOrder(fleet.bands), [fleet.bands]);
	// This session's own row, which the fleet re-reads when a turn ends.
	const fleetRow = useMemo(() => live.find((row) => row.ref === route.params.ref), [live, route.params.ref]);
	// This session's activity while it is in front: the live status line's pulse
	// and quiet time, and the last-moved time the in-front mark follows. The
	// hub reports activity only for top-level sessions.
	const { activityOf } = useActivityPoll(subagentOf ? null : client, connected, focused, route.params.ref);
	const sessionActivity = activityOf(route.params.ref);
	useMarkSeenInFront(
		route.params,
		focused,
		connected ? client : null,
		snapshot.status === "open" ? snapshot.conversation : null,
		fleetRow,
		fleet.seen,
		sessionActivity?.lastMovedAt,
	);
	const othersWaiting = useMemo(() => othersNeedingYou(fleet.bands, route.params.ref), [fleet.bands, route.params.ref]);
	const othersWaitingCount = othersWaiting.length;
	// Next serves whichever session alerted you most recently first (spec 8.3).
	const alertedRecently = useAlertedRecently();
	const queue = useMemo(
		() => nextQueue(fleet.bands, route.params.ref, alertedRecently),
		[fleet.bands, route.params.ref, alertedRecently],
	);
	const nextUsed = useNextUsed();
	useEffect(() => {
		// iPhone only: Android keeps its own back arrow.
		if (Platform.OS !== "ios") return;
		navigation.setOptions({
			headerLeft: () => <BackButton count={othersWaitingCount} onPress={() => navigation.goBack()} />,
		});
	}, [navigation, othersWaitingCount]);
	// Leaving for another session marks it seen, the way the Board marks a
	// row it opens (spec 8.3).
	// Next and a title-bar swipe both move to another session (spec 16.6's
	// lateral move).
	function leaveFor(target: NavigationSessionSummary) {
		haptic("selection");
		Keyboard.dismiss();
		fleet.seen.markRead(connected ? client : null, [target]);
	}
	function openNext(target: NavigationSessionSummary) {
		leaveFor(target);
		nextUsed();
		const params = {
			hubId: route.params.hubId,
			ref: target.ref,
			title: target.title,
			openedBy: "next" as const,
		};
		if (nextNavigation(route.params.openedBy) === "replace") navigation.replace("Conversation", params);
		else navigation.push("Conversation", params);
	}
	// A pan on the title replaces this session with its neighbor in Live
	// order (spec 6), keeping Next's mark so Next from there still replaces.
	const previous = neighbor(live, route.params.ref, -1);
	const next = neighbor(live, route.params.ref, 1);
	const hasPrevious = previous !== null;
	const hasNext = next !== null;
	function swipeToSession(direction: 1 | -1) {
		const target = direction === -1 ? previous : next;
		if (!target) return;
		leaveFor(target);
		navigation.replace("Conversation", {
			hubId: route.params.hubId,
			ref: target.ref,
			title: target.title,
			openedBy: route.params.openedBy,
			slideFrom: direction === -1 ? "left" : "right",
		});
	}
	// Touch and hold on Next lists who needs you, first eight (spec 8.3).
	function chooseNext() {
		if (Platform.OS !== "ios") return;
		const choices = queue.slice(0, 8);
		ActionSheetIOS.showActionSheetWithOptions(
			{
				options: [...choices.map((row) => row.title), "Cancel"],
				cancelButtonIndex: choices.length,
			},
			(index) => {
				const chosen = choices[index];
				if (chosen) openNext(chosen);
			},
		);
	}
	// The recovery surface: this exact hub/conversation target's durable
	// recovery rows, shown as ghosts at the transcript's end. useRecoveryPanel
	// acquires the local runtime in an effect even while offline; the render fence
	// (useNativeMutationRecovery.render.test.tsx) keeps construction and reads out
	// of render while allowing durable recovery after recreation.
	const recovery = useRecoveryPanel({
		hubId: route.params.hubId,
		targetRef: route.params.ref,
	});
	const recoveryAvailable = recovery.snapshot !== null;
	useEffect(() => {
		if (!recoveryAvailable) return;
		return getNativeMutationRuntime().subscribeTakenBack((record) => {
			if (record.draftCaptureToken !== undefined) questionBatches.takeBack(record.draftCaptureToken);
		});
	}, [recoveryAvailable, questionBatches]);
	const identityKey = `queued-message-identity:v1:${recovery.targetKey}`;
	const [identityAttempt, retryIdentity] = useState(0);
	const [savedIdentity, setSavedIdentity] = useState<{
		key: string;
		identity: { threadId: string; instanceId: string } | null;
		error: unknown;
	} | null>(null);
	const observedTarget = mutationTarget(snapshot);
	const observedThread = observedTarget?.threadId;
	const observedInstance = observedTarget?.instanceId;
	const authoritativeIdentity = connected && snapshot.status === "open";
	useEffect(() => {
		try {
			let identity: { threadId: string; instanceId: string } | null = null;
			if (authoritativeIdentity && observedThread && observedInstance) {
				identity = { threadId: observedThread, instanceId: observedInstance };
				try {
					Storage.setItemSync(identityKey, JSON.stringify(identity));
				} catch (error) {
					// Never keep an older identity as fallback after observing a replacement.
					Storage.removeItemSync(identityKey);
					throw error;
				}
			} else {
				const raw = Storage.getItemSync(identityKey);
				if (raw !== null) {
					const value: unknown = JSON.parse(raw);
					if (
						typeof value !== "object" ||
						value === null ||
						!("threadId" in value) ||
						typeof value.threadId !== "string" ||
						!value.threadId ||
						!("instanceId" in value) ||
						typeof value.instanceId !== "string" ||
						!value.instanceId
					)
						throw new Error(
							"Your saved messages are still available. Retry to check this session identity; Evener will check it again when this session opens.",
						);
					identity = { threadId: value.threadId, instanceId: value.instanceId };
				}
			}
			setSavedIdentity({ key: identityKey, identity, error: null });
		} catch (error) {
			setSavedIdentity({ key: identityKey, identity: null, error });
		}
	}, [identityKey, identityAttempt, authoritativeIdentity, observedThread, observedInstance]);
	const localIdentity = observedTarget ?? (savedIdentity?.key === identityKey ? savedIdentity.identity : null);
	const localThread = localIdentity?.threadId;
	const localInstance = localIdentity?.instanceId;
	const identityFailure = savedIdentity?.key === identityKey ? savedIdentity.error : null;
	// Storage that failed can work later; a record that makes no sense stays so.
	useStorageRetry(isSqliteStorageFailure(identityFailure) ? "refused" : "working", identityKey, () =>
		retryIdentity((value) => value + 1),
	);
	useEffect(() => {
		if (!recoveryAvailable || !localThread || !localInstance) return;
		return getNativeMutationRuntime().registerTarget(route.params.hubId, route.params.ref, null, {
			threadId: localThread,
			instanceId: localInstance,
		});
	}, [recoveryAvailable, route.params.hubId, route.params.ref, localThread, localInstance, connected]);
	// A resume can hand the work a different ref. Follow the runtime's
	// publication here, in the mounted conversation itself, so a flush-driven
	// resume moves the pane too. A sheet or screen above holds the move until it
	// closes. The draft does not follow: it belongs to the session that owns it.
	const pendingIdentity = useRef<string | null>(route.params.pendingIdentity ?? null);
	const currentIdentity = useRef(route.params.ref);
	useEffect(() => {
		currentIdentity.current = route.params.ref;
	}, [route.params.ref]);
	const isTopmostNow = useCallback(() => {
		const state = navigation.getState();
		const position = state.routes.findIndex((entry) => entry.key === route.key);
		return position !== -1 && position === state.index;
	}, [navigation, route.key]);
	const replaceForIdentity = useCallback(
		(to: string) => {
			// Keep the route this screen was opened on: a Subagent route carries
			// its coordinator here, and a Conversation route its title. The
			// navigation state has the full params the session view reconstructed.
			const current = navigation.getState().routes.find((entry) => entry.key === route.key);
			const replace = navigation.replace as unknown as (name: string, params: object) => void;
			replace(current?.name ?? "Conversation", {
				...(current?.params ?? route.params),
				ref: to,
				pendingIdentity: undefined,
			});
		},
		[navigation, route.key, route.params],
	);
	useEffect(() => {
		return subscribeNativeIdentities((change) => {
			if (
				nativeMutationTargetKey(change.hubId, change.from) !==
				nativeMutationTargetKey(route.params.hubId, currentIdentity.current)
			)
				return;
			currentIdentity.current = change.to;
			// A sheet above owns a host with unsaved edits (SessionInfo's rename,
			// for one). Replacing the conversation under it would release that host
			// and dismiss the sheet without its discard guard. Hold the move until
			// the conversation is topmost again; later changes replace the pending one.
			if (isTopmostNow()) replaceForIdentity(change.to);
			else {
				pendingIdentity.current = change.to;
				navigation.setParams({ pendingIdentity: change.to });
			}
		});
	}, [recoveryAvailable, replaceForIdentity, route.params.hubId, navigation, isTopmostNow]);
	useEffect(() => {
		if (!topmost || !isTopmostNow() || pendingIdentity.current === null) return;
		const to = pendingIdentity.current;
		pendingIdentity.current = null;
		replaceForIdentity(to);
	}, [topmost, isTopmostNow, replaceForIdentity]);
	// Focus is permission for this view's actions, not ownership of the
	// canonical data. A mounted view that comes back in front observes the
	// shared store and asks for a read only when canonical authority is
	// unavailable or invalidated; the entry owns the read lifetime.
	useEffect(() => {
		if (!focused || !service || !connected) return;
		const current = store.getState();
		// "unknown" is a suspended or never-read binding; an in-flight read
		// ("reading") must not be duplicated, and an error belongs to the
		// entry's read actor.
		if (current.ref !== route.params.ref || current.latestReadState === "unknown") void current.ensureLatest();
		// A pending projection whose read failed is disabled for Retry until a
		// fresh read certifies it; focus is an explicit recovery event for that
		// storage read (which never blocks dispatch), not a second canonical read.
		else if (!current.pendingMutationsReady) void current.refreshPendingMutations();
	}, [focused, service, connected, store, route.params.ref]);
	// One entry-owned read actor: the transcript's quiet retry line follows its
	// failure count. Views only subscribe; they never start a timer.
	const readFailures: number = useSyncExternalStore(entry.readActor.subscribe, entry.readActor.getFailures);
	const connectionReady = useRef(connected);
	connectionReady.current = connected;
	const bindingGeneration = snapshot.conversationGeneration;
	const bindingInstance = snapshot.conversation?.instanceId;
	// Stable across renders, so the row it is handed to does not rebuild when
	// the screen re-renders for a reason no fork can see (the reader keying,
	// the composer, a sheet opening).
	const forkMessage = useCallback(
		(entryIndex: number, preview: string) => {
			const current = store.getState();
			if (
				!connectionReady.current ||
				!screenInFront(navigation, route.key) ||
				current.status !== "open" ||
				!current.conversation?.capabilities?.forkFromTurn ||
				!bindingInstance ||
				current.conversation.instanceId !== bindingInstance ||
				current.conversationGeneration !== bindingGeneration ||
				!Number.isSafeInteger(entryIndex) ||
				entryIndex <= 0
			)
				return;
			Keyboard.dismiss();
			navigation.navigate("Fork", {
				...route.params,
				instanceId: bindingInstance,
				entryIndex,
				preview,
			});
		},
		[store, navigation, route.key, route.params, bindingInstance, bindingGeneration],
	);
	// The model catalog the screen last knew, handed to each new controls so
	// the model keeps its name across a screen pushed over this one and a
	// rebinding, while the catalog reads again (audit N6).
	const knownCatalog = useRef<ModelListResponse | null>(null);
	// The values a pick was written for and never read back, per setting. They
	// belong to the session, so the entry owns them: a cold pick can replace the
	// runtime before its own answer lands, and another view of the same session
	// reads the same projection, so a record per view would let one dismiss a
	// correction the other knew was outstanding. Every binding therefore reads
	// the entry's record rather than a copy of it.
	const session = entry.sessionFacts;
	// The last catalog whose read succeeded, kept for naming only: a later
	// failed read clears the picker's catalog so it offers no stale choices,
	// but the chip and the Session sheet must keep the model's name rather
	// than fall back to its raw id (#2988).
	const namedCatalog = useRef<ModelListResponse | null>(null);
	const controls = useMemo(() => {
		// A covering push still rebuilds the controls, as it always has, and the
		// replacement reads the catalog again. What this binding keeps across a
		// transport recycle is the session's own record and service: the fence
		// below answers the destination's question, not this instance's, so a
		// step the hub already acknowledged can settle on the screen that is
		// still looking at it (issue #6696).
		if (!service || !connected || !focused) return null;
		const refreshSession = async () => {
			// The acknowledgement can outlive the service this controller was
			// built with: a restart replaces the session's service while its
			// reply is still out. Reading through the captured one would install
			// a retired service as the store's own binding, and the screen's
			// replacement would then be ignored by Send and by older-history
			// reads. The entry is the live binding, so the read resolves it here.
			const live = entry.service;
			if (live === null) throw new Error("Could not read the session.");
			if (store.getState().status === "open") await store.getState().rehydrate(live);
			else await store.getState().resumeProjected(live, route.params.ref);
			const current = store.getState();
			if (current.status !== "open" || current.error) throw new Error("Could not read the session.");
		};
		return new SessionControls(
			{
				...service,
				resume: () => {
					const thread = store.getState().conversation;
					if (thread && needsHarnessReconnect(thread)) getNativeMutationRuntime().cancelUnattempted(recovery.targetKey);
					return service.resume();
				},
			},
			refreshSession,
			// A shut-down session stays open on its history (ruling 19); a
			// failed read surfaces through the store's own error.
			() => {
				void refreshSession().catch(() => undefined);
			},
			(scope) => {
				const current = store.getState();
				// Whether the reader is still on this session is a question of route
				// and session identity alone. A transport that is away is not a reader
				// who left: it reconnects and reads the same session again, and an
				// action that outlived its binding is still owed to the screen that
				// is looking at it. The client is that transport, and going inactive
				// replaces it with none, so it cannot answer this question — the
				// session's own store can, because it outlives every client.
				//
				// A stack that still contains this conversation and a reader still
				// looking at it are two questions. The Duo split keeps the detail
				// stack's routes while an alert opens another conversation on the
				// root stack over it, so the nested state alone would answer the
				// first. screenInFront asks the stacks the screen is nested in too,
				// which is what the announcement needs.
				if (scope === "route") {
					return (
						currentDestination.current.store === store &&
						screenInFront(navigation, route.key) &&
						current.ref === route.params.ref
					);
				}
				// The same session, whether or not its screen is the one in front:
				// an outer screen can cover this conversation without moving the
				// binding to another one. A cold pick's acknowledgement asks this, so
				// a covered picker is not left with an action in flight forever.
				if (scope === "session") {
					return currentDestination.current.store === store && current.ref === route.params.ref;
				}
				// The destination answers "can this binding still read the session
				// it dispatched to", so a ready transport and the same store decide
				// it. A pane another screen covers keeps reading back: the picker
				// has to show the new choice when the reader returns.
				if (scope === "destination") {
					return (
						currentDestination.current.store === store &&
						currentDestination.current.client === client &&
						connectionReady.current &&
						current.ref === route.params.ref
					);
				}
				// An owed resume is work the reader already asked for, not a new
				// request, so coverage does not refuse it: a root-stack push over a
				// Duo conversation must not leave the daemon stopped with nothing
				// left to retry it. It still needs a binding that can actually
				// send. A ready transport is not enough - a reconnect restores the
				// client before the replacement service has opened its thread, and
				// a resume written into that gap throws without reaching the hub,
				// which the restart reads as a failure and gives up on. The store
				// says which it is: it is open only once a read of this binding
				// published this instance, so an opening binding refuses here
				// instead and the retry survives until it is ready.
				//
				// The store's status is not enough on its own: it stays open through
				// a read that finds the session replaced or gone, and the service
				// withholds its thread ref then. A resume admitted there throws
				// before the hub exactly as one in a reconnect's gap does. The
				// service is the one that knows whether it can address the thread
				// right now.
				if (scope === "send") {
					return (
						currentDestination.current.store === store &&
						currentDestination.current.client === client &&
						connectionReady.current &&
						current.ref === route.params.ref &&
						current.status === "open" &&
						current.conversationGeneration === bindingGeneration &&
						current.conversation?.instanceId === bindingInstance &&
						service.canAddressThread()
					);
				}
				// Starting an action is a reader's question, so it keeps the route
				// fence: a covered pane offers nothing to press.
				if (
					currentDestination.current.store !== store ||
					currentDestination.current.client !== client ||
					!connectionReady.current ||
					!screenInFront(navigation, route.key)
				)
					return false;
				return (
					current.status === "open" &&
					current.conversationGeneration === bindingGeneration &&
					current.conversation?.instanceId === bindingInstance
				);
			},
			() => store.getState().conversation,
			() => !commandBusy.current && !document.getSnapshot().submitting && store.getState().pendingSubmission === null,
			knownCatalog.current,
			// A read the store discarded still returns normally, so "the refresh
			// resolved" is not the same fact as "the projection these controls
			// read from is the one that read published". The store says which it
			// is; a discarded read leaves its last accepted projection in place and
			// never marks a fresh one ready.
			session,
		);
	}, [
		entry,
		service,
		store,
		client,
		route.params.ref,
		navigation,
		connected,
		focused,
		bindingGeneration,
		bindingInstance,
		document,
		recovery.targetKey,
	]);
	useEffect(() => () => controls?.dispose(), [controls]);
	const approvalControls = useMemo(
		() =>
			client && service && connected && focused
				? new ApprovalControls(
						client,
						route.params.ref,
						() => store.getState().conversation?.pendingEscalations ?? [],
						() =>
							connectionReady.current &&
							screenInFront(navigation, route.key) &&
							store.getState().status === "open" &&
							store.getState().conversationGeneration === bindingGeneration &&
							store.getState().conversation?.instanceId === bindingInstance,
						async () => {
							await store.getState().rehydrate(service);
							if (store.getState().error) throw new Error("Could not read the session.");
						},
					)
				: null,
		[client, service, connected, focused, route.params.ref, store, navigation, bindingGeneration, bindingInstance],
	);
	useEffect(() => () => approvalControls?.dispose(), [approvalControls]);

	const hasConversation = snapshot.conversation !== null;
	const deletionAvailable = snapshot.conversation !== null && canDeleteSavedSession(snapshot.conversation);
	const openSessionDestination = useCallback(
		(destination: SessionDestination) => {
			setSessionMenuOpen(false);
			Keyboard.dismiss();
			const current = store.getState().conversation;
			if (!current) return;
			if (destination === "find") {
				// The one place a find opens, whatever menu asked for it.
				chooseSessionActionRef.current({ kind: "find" });
				return;
			}
			if (destination === "delete") {
				if (!canDeleteSavedSession(current)) return;
				navigation.navigate("SessionDeletion", {
					hubId: route.params.hubId,
					ref: route.params.ref,
					title: route.params.title,
				});
				return;
			}
			if (destination === "pin") {
				navigation.navigate("PinAssignment", {
					hubId: route.params.hubId,
					ref: route.params.ref,
					title: route.params.title,
				});
				return;
			}
			if (destination === "session") {
				navigation.navigate("SessionInfoSheet", {
					hubId: route.params.hubId,
					ref: route.params.ref,
				});
				return;
			}
			// Shared notes read without a connection.
			if (destination === "notes") {
				navigation.navigate("NotesSheet", {
					hubId: route.params.hubId,
					ref: route.params.ref,
				});
				return;
			}
			// The same debounced signal the chips (and the connection bar) use:
			// a blip shorter than the bar's own grace period must not make an
			// already-visible chip's tap silently do nothing (Calm).
			if (!client || !chipsConnected) return;
			if (destination === "tasks") {
				navigation.navigate("TasksSheet", {
					hubId: route.params.hubId,
					ref: route.params.ref,
					threadId: current.threadId,
					hasTasks: current.tasks != null,
				});
				return;
			}
			// The Agents and Jobs lists (spec 9), in place of the Activity
			// sheet. A subagent's screen opens its coordinator's, which lists
			// every depth.
			navigation.navigate(
				"Activity",
				subagentOf
					? { hubId: route.params.hubId, ...subagentOf, kind: destination }
					: {
							hubId: route.params.hubId,
							ref: route.params.ref,
							threadId: current.threadId,
							title: route.params.title,
							kind: destination,
						},
			);
		},
		[store, client, chipsConnected, route.params.hubId, route.params.ref, navigation, route.params.title],
	);
	const conversation = snapshot.conversation;
	// A subagent's screen times its run as its Subagents row does, from the
	// row its panel reads (one number per subagent everywhere). An ended row
	// times how long ago it ended, which is no Working time, so a session still
	// winding down times its turn instead.
	const [subagentRow, setSubagentRow] = useState<SubagentRow | null>(null);
	const [coordinatorThread, setCoordinatorThread] = useState<string | null>(null);
	// The run start the row that opened this screen carried, so its time agrees
	// with that row until the panel reads the coordinator's tree (#2988).
	const routeRunStartedAt = subagentOf === undefined ? undefined : route.params.runStartedAt;
	const runMs = useCallback(
		(now: number) => {
			const live = subagentRow?.state === "running" ? timeInState(subagentRow, now) : null;
			if (live !== null) return live;
			// The tree's running row could not time itself (an older wire), or
			// has not reported yet; keep the opener's fact rather than the
			// turn's. A row that has ended times no Working.
			if (subagentRow !== null && subagentRow.state !== "running") return null;
			if (routeRunStartedAt === undefined) return null;
			return delegateTiming({ runStartedAt: routeRunStartedAt, terminal: false }, now).durationMs ?? null;
		},
		[subagentRow, routeRunStartedAt],
	);
	// The room the transcript keeps at its end for what floats over it: the
	// fixed floor, or the room the tallest stack this screen has stood occludes
	// if that is more. It only grows while the screen is mounted, so controls
	// coming and going never move the list back (#2988).
	const [floatingRoom, setFloatingRoom] = useState(0);
	const noteFloatingRoom = useCallback((room: number) => {
		setFloatingRoom((current) => Math.max(current, room));
	}, []);
	const transcriptEnd = Math.max(transcriptEndRoomAt(useTextScale()), floatingRoom);
	// How tall the bottom bar stands over the transcript's end, null until it
	// lays out: the transcript runs under its glass (design/underBar).
	const bottomBar = useBarHeight();
	// The room the bottom bar sits over (useBarHeight measures any view's
	// height). The bar is capped at BAR_MAX_SHARE of it in points, so the cap
	// follows every re-layout of the room: a percentage cap could keep a height
	// from before a push's header inset landed (#3248).
	const bottomBarRoom = useBarHeight();
	const barHeight = bottomBar.height ?? 0;
	const listUnderBar = underBar(barHeight);
	const listLaidOut = bottomBar.height !== null && readerViewportHeight.current > 0;
	// The bar growing or shrinking (a dock, the tray, the keyboard) keeps a
	// follower at the end in the same frame; a reader anywhere else stays put,
	// since on iOS the bar is an inset the content size of a transcript taller
	// than its viewport doesn't depend on (a short one rests above the bar).
	// biome-ignore lint/correctness/useExhaustiveDependencies: only a new bar height re-pins.
	useLayoutEffect(() => {
		if (follow.state.current.following)
			(timeline.current?.getScrollResponder() as ScrollViewInstance | null)?.scrollToEnd({ animated: false });
	}, [barHeight]);
	const documentCwd = conversation?.cwd ?? "";
	const artifactsDir = conversation?.artifactsDir;
	const scratchDir = conversation?.scratchDir;
	const turns = conversation?.turns;
	// One scan finds the session's writes and every document its transcript
	// names or writes; Files and the message chips share the result.
	const sessionScan = useMemo(
		() => scanSession(turns ?? [], documentCwd, { artifactsDir, scratchDir }),
		[turns, documentCwd, artifactsDir, scratchDir],
	);
	// Files (spec 10.1): what the session wrote or linked, and
	// whether any of it is new or changed since you last opened it.
	const documents = useMemo(
		() =>
			sessionDocuments(sessionScan.references, conversation?.sessionUrls ?? [], documentCwd, {
				artifactsDir,
				scratchDir,
			}),
		[sessionScan, conversation?.sessionUrls, documentCwd, artifactsDir, scratchDir],
	);
	const memory = documentMemory(route.params.hubId);
	useSyncExternalStore(memory.subscribe, memory.getRevision);
	const freshDocuments = documents.some(
		({ path, reference, updatedAt }) =>
			documentFreshness(
				memory.lastRead({
					sessionRef: route.params.ref,
					path,
					...(reference?.root !== undefined ? { root: reference.root } : {}),
				}),
				updatedAt,
			) !== "read",
	);
	const badgeActivity = useHeldSubagentTree(
		route.params.hubId,
		conversation ? { ref: route.params.ref, threadId: conversation.threadId } : null,
		chipsConnected ? client : null,
		{ collections: false },
	);
	const chips = conversation
		? contextChips(
				conversation,
				chipsConnected,
				{ count: documents.length, fresh: freshDocuments },
				badgeActivity?.snapshot.summary?.delegates ?? null,
			)
		: [];
	const headerHiding = useHeaderHiding();
	// The header block floats over the list; the list reserves its height.
	// The block's measured height, and whether it was measured on the glass,
	// where it includes the nav bar's room.
	const [sessionHeader, setSessionHeader] = useState({ height: 0, onGlass: false });
	// What the list's top keeps clear: the bar where the screen runs under it,
	// and the rows.
	const reservedTop = reservedUnderGlass(headerHeight, sessionHeader, navGlass);
	// The block's rows (the connection line, the chips, the note).
	const headerRows = reservedTop - underNavBar;
	const listOffset = useRef(0);
	const reservedRows = useRef(0);
	// When the rows grow or shrink (the connection line comes or goes), the
	// list's top padding moves by the same amount; scrolling the list by it
	// too keeps every row where it was on screen. At the top the list stays
	// at the top, and the rows make room. The bar turning glass or opaque
	// asks for no scroll: it moves the list's frame by the bar's height as
	// the padding moves by the same, so the rows stay where they are.
	useLayoutEffect(() => {
		const change = headerRows - reservedRows.current;
		reservedRows.current = headerRows;
		if (change === 0 || listOffset.current <= 0) return;
		const target = Math.max(0, listOffset.current + change);
		// Set optimistically: the list's own onScroll is throttled
		// (scrollEventThrottle), so a second height change in the same window
		// must compose with where this scroll is already taking the list, not
		// with the last offset the list actually reported.
		listOffset.current = target;
		timeline.current?.scrollToOffset({ offset: target, animated: false });
	}, [headerRows]);
	function openChip(kind: ChipKind) {
		if (kind === "queue") openQueue();
		else if (kind === "files") openFiles();
		else openSessionDestination(SESSION_DESTINATIONS[kind]);
	}
	function openFiles() {
		if (!conversation?.cwd) return;
		Keyboard.dismiss();
		navigation.navigate("FilesSheet", {
			hubId: route.params.hubId,
			ref: route.params.ref,
			title: route.params.title,
			documents,
			cwd: conversation.cwd,
		});
	}
	function openQueue() {
		Keyboard.dismiss();
		navigation.navigate("QueueSheet", {
			hubId: route.params.hubId,
			ref: route.params.ref,
		});
	}
	const menuLevel = currentLevel(chosenLevel, hubDisplayConfig);
	const canAside = connected && service !== null && !!conversation?.capabilities.forkFromTurn;
	const canShutDown =
		controls !== null && !!conversation?.capabilities.shutdown && !SHUT_DOWN.has(conversation.status.type);
	// Whether the running turn can be stopped, derived here so the header menu
	// can depend on the boolean rather than on the conversation object, which
	// changes on every streamed frame.
	const canStop = connected && conversation !== null && conversationControls(conversation).stop;
	// The facts both ⋯ surfaces read (the iOS header menu and the Android
	// sheet): one object, so a new capability lands in both or neither.
	const menuFacts = {
		current: menuLevel,
		hasDocuments: documents.length > 0,
		connected,
		sharedNotes: !!conversation?.capabilities.sharedNotes,
		canAside,
		canShutDown,
		canStop,
		choose: (action: SessionMenuAction) => chooseSessionActionRef.current(action),
	};
	function openAside(ref: string, title: string) {
		Keyboard.dismiss();
		navigation.push("Conversation", {
			hubId: route.params.hubId,
			ref,
			title,
		});
	}
	async function archive(archived: boolean) {
		if (!client) throw new Error("Not connected");
		const response = await client.request("evener/archive/set", {
			kind: "session",
			id: route.params.ref,
			archived,
		});
		// The session moves in or out of its project's archived tier, and an
		// archived list no view is following hears no invalidation.
		if (response.ok) refreshLoadedArchivedLists(client);
		return response;
	}
	// What each session action does, for the ⋯ menu and the Session sheet. It
	// returns its toast rather than showing it: the menu shows it on the
	// session, and the sheet shows it where the person is (ruling 37).
	async function runSessionAction(action: SessionInfoAction): Promise<ToastMessage | null> {
		switch (action) {
			case "aside":
				if (!service) return null;
				try {
					const aside = await startAside(service, store.getState().conversation);
					if (screenInFront(navigation, route.key)) openAside(aside.ref, aside.title);
					return null;
				} catch {
					return { text: "Couldn't start an aside.", kind: "aside:failed" };
				}
			case "fork": {
				const point = latestForkPoint(store.getState().conversation?.items ?? []);
				if (point) forkMessage(point.entryIndex, point.preview);
				return null;
			}
			case "compact":
				// The hub can go away while the sheet asks; say so rather than
				// do nothing.
				if (!controls)
					return { text: "Couldn't compact the context: the hub isn't connected.", kind: "compact:offline" };
				// A refusal shows as the controls' error line in the sheet.
				return (await controls.compact()) ? { text: "Compacting context", kind: "compact:started" } : null;
			case "pin":
			case "delete":
				openSessionDestination(action);
				return null;
			case "archive":
				try {
					await archive(true);
				} catch {
					return { text: "Couldn't archive this session.", kind: "archive:failed" };
				}
				return {
					text: "Session archived",
					kind: "archive:archived",
					action: {
						label: "Undo",
						run: () =>
							void archive(false).catch(() =>
								toaster.show({ text: "Couldn't undo the archive.", kind: "archive:undo-failed" }),
							),
					},
				};
			case "shutDown": {
				if (!controls)
					return {
						text: "Couldn't shut down this session: the hub isn't connected.",
						kind: "shut-down:offline",
					};
				const stopped = await controls.shutdown();
				return {
					text: stopped ? "Session shut down" : "Couldn't shut down this session.",
					kind: stopped ? "shut-down:stopped" : "shut-down:failed",
				};
			}
		}
	}
	const showSessionToast = (message: ToastMessage | null) => {
		if (message) toaster.show(message);
	};
	function chooseSessionAction(action: SessionMenuAction) {
		switch (action.kind) {
			case "level":
				haptic("selection");
				levels.set(route.params.ref, action.level);
				toaster.show({ text: levelToast(action.level), kind: `level:${action.level}` });
				return;
			case "find":
				setFind(newFind(""));
				return;
			case "stop":
				// stop() shows its own outcome toast.
				void stop();
				return;
			case "files":
				openFiles();
				return;
			case "agents":
			case "jobs":
			case "tasks":
			case "notes":
			case "info":
			case "pin":
				openSessionDestination(SESSION_DESTINATIONS[action.kind]);
				return;
			case "aside":
			case "archive":
				void runSessionAction(action.kind).then(showSessionToast);
				return;
			case "shutDown":
				if (!controls) return;
				confirmShutDown(() => void runSessionAction("shutDown").then(showSessionToast));
				return;
		}
	}
	// The header items outlive this render; they reach the latest choices
	// through the ref, so the header is not reset on every render. The ref is
	// written after commit, in its own effect with no deps, not during
	// render, which React's own rules reserve for effects.
	const chooseSessionActionRef = useRef(chooseSessionAction);
	const runSessionActionRef = useRef(runSessionAction);
	const swipeToSessionRef = useRef(swipeToSession);
	// The header title's jump-to-live reaches the latest jumpToLive through a
	// ref, so a re-render never hands it a stale closure (as the swipe does).
	const jumpToLiveRef = useRef(jumpToLive);
	useEffect(() => {
		chooseSessionActionRef.current = chooseSessionAction;
		runSessionActionRef.current = runSessionAction;
		swipeToSessionRef.current = swipeToSession;
		jumpToLiveRef.current = jumpToLive;
	});
	useEffect(() => {
		navigation.setOptions({
			// iPhone only: the pressable title with the session's state (spec
			// 8.1). Android keeps the plain title. The title builds the state
			// line itself, on its own clock, so the live line's seconds tick
			// without re-rendering the transcript under it.
			headerTitle:
				Platform.OS === "ios" && hasConversation
					? ({ children }) => (
							<LiveSessionTitle
								title={children}
								runMs={runMs}
								activity={sessionActivity}
								row={fleetRow}
								store={store}
								connected={connected}
								backCount={othersWaitingCount}
								onPress={() => openSessionDestination("session")}
								onSwipe={(direction) => swipeToSessionRef.current(direction)}
								neighbors={{ previous: hasPrevious, next: hasNext }}
								onJumpToLive={() => jumpToLiveRef.current()}
							/>
						)
					: undefined,
			// iOS draws these as a native menu and ignores headerRight; Android
			// ignores them and keeps headerRight's SessionMenu.
			unstable_headerRightItems: () => (hasConversation ? sessionMenu(menuFacts) : []),
			headerRight: () => (
				<Pressable
					accessibilityRole="button"
					accessibilityLabel="Session actions"
					accessibilityState={{ disabled: !hasConversation }}
					disabled={!hasConversation}
					onPress={() => {
						Keyboard.dismiss();
						setSessionMenuOpen(true);
					}}
					style={({ pressed }) => ({
						minWidth: 48,
						minHeight: 48,
						alignItems: "center",
						justifyContent: "center",
						opacity: !hasConversation ? 0.4 : pressed ? 0.6 : 1,
					})}
				>
					<SymbolView name="ellipsis" tintColor={colors.text} size={20 * textScale} />
				</Pressable>
			),
		});
	}, [
		navigation,
		hasConversation,
		deletionAvailable,
		connected,
		openSessionDestination,
		colors.text,
		// The title reads the conversation itself, so the header options key
		// off whether there is one, not the per-frame conversation object.
		hasConversation,
		sessionActivity,
		fleetRow,
		runMs,
		hasPrevious,
		hasNext,
		othersWaitingCount,
		menuLevel,
		documents.length,
		conversation?.capabilities.sharedNotes,
		canAside,
		canShutDown,
		canStop,
	]);
	// The route's title belongs to the conversation that had the ref when the
	// title was set. A Clear gives the ref to another one, and the title ends.
	const titledThread = conversation?.threadId;
	const [titled, setTitled] = useState({ title: route.params.title, threadId: titledThread });
	if (titled.title !== route.params.title || (!titled.threadId && titledThread))
		setTitled({ title: route.params.title, threadId: titledThread });
	const titleEnded = titled.threadId && titledThread && titled.threadId !== titledThread;
	const currentTitle = sessionTitle(conversation?.name, fleetRow?.title, titleEnded ? undefined : route.params.title);
	useEffect(() => {
		if (currentTitle && currentTitle !== route.params.title) navigation.setParams({ title: currentTitle });
	}, [navigation, currentTitle, route.params.title]);
	// The conversation's rows are already level-correct: the store projected
	// them at displayConfig (D24-6's seam routing), so the presentation layer
	// only reshapes (member unrolling, attachment adjacency) and computes the
	// usage lines' accounting — no second, screen-level projection.
	const presentation = useMemo(
		() => projectNativeTranscript(conversation, displayConfig, { justTheConversation: display.justTheConversation }),
		[conversation, displayConfig, display.justTheConversation],
	);
	// Your answers to a question show beneath the question itself. The hide
	// reads the turns alone, so a publish that changed no row (the store keeps
	// `turns` there) skips it as it skips sessionRows.
	const answerHide = useMemo(
		() =>
			hideAnswerMessages(
				sessionRows(groupTimeline(presentation.items), conversation?.turns ?? [], {
					olderToLoad: olderPage !== null,
					config: displayConfig,
				}),
				conversation,
			),
		[presentation.items, conversation?.turns, olderPage, displayConfig],
	);
	const timelineRows = answerHide.rows;
	// The answers the question rows above render beneath their questions.
	// Find searches the rows, and the raw answer row is hidden once its recap
	// stands for it, so the rendered answer has to reach Find this way or the
	// words stop being searchable while they are still on screen (#6328).
	const answersByRow = useMemo(() => {
		const answers = new Map<string, string>();
		for (const row of timelineRows) {
			if (row.kind !== "activity" || row.label !== "ask_user") continue;
			const answer = answerTo(conversation, row.id);
			if (answer !== undefined) answers.set(row.id, answer);
		}
		return answers;
	}, [timelineRows, conversation?.turns]);
	// The hide's stand-ins, so a Find selection on a row it dropped moves to
	// the question row showing the same words instead of vanishing.
	const answerStandIns = answerHide.standIns;
	const liveRun = liveRunId(timelineRows, conversation?.activeTurnId);
	// A subagent row's coordinator: this session, or on a subagent's screen,
	// the same coordinator. A row shows only in a loaded transcript, which
	// names its thread.
	const threadId = conversation?.threadId;
	const coordinator = useMemo(
		() => subagentOf ?? (threadId ? { ref: route.params.ref, threadId, title: route.params.title } : null),
		[subagentOf, threadId, route.params.ref, route.params.title],
	);
	// A finished subagent's row reads its outcome from the coordinator's tree,
	// which the screen holds while the transcript shows one.
	const showsFinishedSubagent = hasFinishedSubagentRow(timelineRows, conversation?.delegates);
	const subagentTreeTarget = useMemo(
		() =>
			transcriptTreeTarget({
				showsFinished: showsFinishedSubagent,
				coordinator,
				onSubagentScreen: !!subagentOf,
				panelThread: coordinatorThread,
			}),
		[showsFinishedSubagent, coordinator, subagentOf, coordinatorThread],
	);
	const subagentTree = useTranscriptSubagentTree(
		route.params.hubId,
		subagentTreeTarget,
		liveClientFor({ client, state: connectionState, activeProfile }, route.params.hubId),
		{ inFront: focused, receivesUpdates: !subagentOf },
	);
	// A subagent row opens the subagent's own session, under its coordinator,
	// on the coordinator's thread as this screen's panel last read it.
	const openSubagent = useCallback(
		(ref: string, title: string, runStartedAt?: string) => {
			if (!coordinator) return;
			const current = subagentOf && coordinatorThread ? { ...coordinator, threadId: coordinatorThread } : coordinator;
			navigation.push("Subagent", {
				hubId: route.params.hubId,
				ref,
				title,
				coordinator: current,
				...(runStartedAt === undefined ? {} : { runStartedAt }),
			});
		},
		[navigation, route.params.hubId, coordinator, subagentOf, coordinatorThread],
	);
	const openSession = useCallback(
		(ref: string, title: string) =>
			navigation.push("Conversation", {
				hubId: route.params.hubId,
				ref: qualifySessionRef(ref, route.params.ref),
				title,
			}),
		[navigation, route.params.hubId, route.params.ref],
	);
	const answerFor = useCallback((itemId: string) => answerTo(conversation, itemId), [conversation]);
	// Stable across renders, so a settled agent message keeps its memoized
	// markdown view (TimelineItem's AgentMessage) while the list re-renders.
	const quote = useCallback(
		(text: string) => {
			const quoted = formatQuoteBlock(text);
			if (quoted === "") return;
			const merged = mergeDraftText(document.getSnapshot().record.draft, quoted);
			document.edit(merged);
			focusComposerAt(merged.length);
		},
		[document, focusComposerAt],
	);
	// The documents the agent names become chips under its messages (spec
	// 8.2), aged by the session's own writes. Every publish hands the screen
	// new turns, even while the agent only streams text, so the writes and
	// written targets are scanned once and keyed by their content: a publish
	// that changed no write keeps the same Map and Set, and each message's
	// chips skip re-reading its markdown.
	const writeStateKey = useMemo(
		() => JSON.stringify({ writes: [...sessionScan.writes], written: [...sessionScan.written] }),
		[sessionScan],
	);
	const writeState = useMemo(
		() => JSON.parse(writeStateKey) as { writes: [string, string][]; written: string[] },
		[writeStateKey],
	);
	const writes = useMemo(() => new Map<string, string>(writeState.writes), [writeState]);
	// The files the session wrote, with or without a time, so a bare file name
	// it wrote becomes a chip even when the write carried no time.
	const written = useMemo(() => new Set<string>(writeState.written), [writeState]);
	const openFile = useCallback(
		(reference: FileReference, updatedAt?: string) => {
			navigation.navigate("Reader", {
				hubId: route.params.hubId,
				sessionRef: route.params.ref,
				path: reference.path,
				reference,
				sessionTitle: route.params.title,
				...(updatedAt === undefined ? {} : { updatedAt }),
			});
		},
		[navigation, route.params.hubId, route.params.ref, route.params.title],
	);
	const fileContext = useMemo<NativeFileOpenContext | undefined>(
		() =>
			documentCwd && route.params.hubId && isValidTranscriptRef(route.params.ref)
				? { cwd: documentCwd, artifactsDir, scratchDir, openFile }
				: undefined,
		[documentCwd, route.params.hubId, route.params.ref, artifactsDir, scratchDir, openFile],
	);
	// A message still streaming shows its chips once it settles.
	const documentChips = useCallback(
		(message: { id: string; markdown: string; streaming: boolean }) =>
			message.streaming ? null : (
				<MessageDocuments
					hubId={route.params.hubId}
					sessionRef={route.params.ref}
					markdown={message.markdown}
					cwd={documentCwd}
					artifactsDir={artifactsDir}
					scratchDir={scratchDir}
					writes={writes}
					written={written}
					open={openFile}
				/>
			),
		[route.params.hubId, route.params.ref, documentCwd, artifactsDir, scratchDir, writes, written, openFile],
	);
	// Quote in reply from a screen above this session (the Reader) holds the
	// words until this session is in front again.
	useEffect(() => {
		if (!focused) return;
		const words = takeQuote(route.params.hubId, route.params.ref);
		if (words !== null) quote(words);
	}, [focused, route.params.hubId, route.params.ref, quote]);
	useEffect(() => {
		appliedReaderRestore.current = null;
		readerRestoreAttempts.current.reset();
		if (restoreFrame.current !== null) cancelAnimationFrame(restoreFrame.current);
		restoreFrame.current = null;
		captureSuppressed.current = false;
		readerMeasurements.current.clear();
		readerAnchor.current = readerPositions.read(route.params.hubId, route.params.ref);
		const openingFollows = readerAnchor.current === null;
		follow.dispatch({ type: "reset", following: openingFollows });
		// A new reader starts conservatively as not following, so its opening
		// position is what re-establishes the live-end demand.
		attachment.setFollowingLiveEnd(openingFollows);
		turnsSeen.current = readerAnchor.current?.turnsSeen;
		openedFor.current = null;
		openingLandedNow.current = false;
		setOpeningLanded(false);
		// Each session's opening gets its own caps: a round a previous session
		// consumed must not shorten the next one's.
		setOpeningCapRound(0);
	}, [route.params.hubId, route.params.ref, follow.dispatch, attachment]);
	// A layout effect, so a cell's layout or the cap can never read the rows of
	// the render before (a passive effect leaves a window after the commit),
	// and it runs before the opening effect below.
	useLayoutEffect(() => {
		rowsNow.current = timelineRows;
		const last = listRows.at(-1);
		listEndKey.current = last === undefined ? null : sessionListKey(last);
	});
	function lastRowMeasured() {
		const key = listEndKey.current;
		return key !== null && readerMeasurements.current.has(key);
	}
	// Follows the live end while opening: pins the list there, and lands the
	// opening once the last row has measured (until then the cell's own layout
	// lands it).
	function pinOpeningToEnd() {
		(timeline.current?.getScrollResponder() as ScrollViewInstance | null)?.scrollToEnd({ animated: false });
		if (lastRowMeasured()) landOpening();
	}
	// Where the session opens (spec 7.3, ruling 31; Jesse, 2026-10-18: always
	// the latest), decided once per route on the first layout with rows: the
	// live end while a question or approval waits, or the start of a reply
	// that finished since you last reached the end when the open-at-unread-
	// replies setting is on. It only sets the reading position; the restore
	// effect below moves the list there.
	useEffect(() => {
		const routeKey = `${route.params.hubId}\u0000${route.params.ref}`;
		if (
			openedFor.current === routeKey ||
			!conversation ||
			snapshot.status !== "open" ||
			timelineRows.length === 0 ||
			!focused
		)
			return;
		openedFor.current = routeKey;
		const target = openingTarget(
			readerAnchor.current,
			timelineRows,
			conversation.turns.map((turn) => turn.id),
			pendingQuestions(conversation).length > 0 || conversation.pendingEscalations.length > 0,
			displayChoices.openAtUnreadReplies,
		);
		if (target.kind === "row") {
			readerAnchor.current = readerAnchorAt(
				route.params.hubId,
				route.params.ref,
				timelineRows[target.index],
				0,
				Date.now(),
				bindingInstance,
				turnsSeen.current,
			);
			follow.dispatch({ type: "unfollow" });
			appliedReaderRestore.current = null;
			readerRestoreAttempts.current.reset();
		} else {
			// The latest is the resting answer.
			readerAnchor.current = null;
			follow.dispatch({ type: "follow" });
			pinOpeningToEnd();
		}
	}, [
		conversation,
		snapshot.status,
		timelineRows,
		focused,
		bindingInstance,
		route.params.hubId,
		route.params.ref,
		displayChoices.openAtUnreadReplies,
	]);
	// A session with no rows has nowhere to travel. One with rows shows after
	// OPENING_REVEAL_CAP_MS however far it got, so an opening that can't land
	// (its reading position never measures) never leaves the transcript hidden.
	const openingHidden = !openingLanded && timelineRows.length > 0;
	// A reading position that hasn't loaded by the cap (its older page is slow,
	// or offline) gives way to the live end, and the position is dropped
	// (Jesse, 2026-09-29): showing the top and then jumping, or a blank wait,
	// is worse. The end's last row lands it, with a fresh cap behind that.
	// A position whose row is loaded but not yet measured gets one more cap
	// first: the list sits at its approximate offset, far above the row, and
	// showing it there is the visible "way up" jump; the row measuring lands
	// the exact restore, and the second cap reveals the list if it never does.
	function capOpening() {
		const anchor = readerAnchor.current;
		if (anchor && resolveReaderAnchor(anchor, rowsNow.current) === null) {
			readerAnchor.current = null;
			appliedReaderRestore.current = null;
			follow.dispatch({ type: "follow" });
			pinOpeningToEnd();
			setOpeningCapRound((round) => round + 1);
			return;
		}
		if (anchor && openingCapRound === 0) {
			const index = resolveReaderAnchor(anchor, rowsNow.current);
			if (index !== null && !readerMeasurements.current.has(readerKey(rowsNow.current[index]))) {
				setOpeningCapRound((round) => round + 1);
				return;
			}
		}
		landOpening();
	}
	// biome-ignore lint/correctness/useExhaustiveDependencies: the cap starts once per hidden, laid-out opening, and again when it turns to the live end.
	useEffect(() => {
		if (!listLaidOut || !openingHidden) return;
		const cap = setTimeout(capOpening, OPENING_REVEAL_CAP_MS);
		return () => clearTimeout(cap);
	}, [listLaidOut, openingHidden, openingCapRound]);
	const {
		state: olderHistory,
		isCurrentReader,
		loadOlder: loadOlderPage,
		findOlder,
		cancelFind,
		cancelReader,
	} = useOlderHistory({
		store,
		service,
		active: Boolean(service) && connected && focused && snapshot.status === "open",
		hubId: route.params.hubId,
		ref: route.params.ref,
		find,
		setFind,
		binding: bindingInstance,
	});
	const {
		findHits,
		findKey,
		findRowKey,
		findCurrent,
		stepFind,
		findJumping,
		findAttempts,
		findRetryFrame,
		retryFindMatch,
		noteEntryOffset,
		findLandingUnseen,
	} = useFindInSession({
		hubId: route.params.hubId,
		sessionRef: route.params.ref,
		find,
		setFind,
		timelineRows,
		answersByRow,
		answerStandIns,
		conversation,
		focused,
		status: snapshot.status,
		loadingOlder: snapshot.loadingOlder,
		olderPage,
		service,
		connected,
		olderHistory,
		isCurrentReader,
		findOlder,
		follow,
		timeline,
		readerMeasurements,
		listOffset,
		readerContentHeight,
		readerViewportHeight,
		listUnderBar,
		captureSuppressed,
	});
	// Moves the list to the reading position once what it needs has laid out.
	// It runs when what it reads changes: the effect below for the screen's
	// state, and after the cells' layouts and the list's content size, which it
	// reads from refs, so a layout never re-renders the screen.
	function restoreReadingPosition() {
		const anchor = readerAnchor.current;
		if (
			!anchor ||
			timelineRows.length === 0 ||
			!focused ||
			follow.state.current.following ||
			follow.state.current.touch !== "none" ||
			// Where the list can reach depends on the bar: restore once it has
			// laid out, so a first restore is never clamped short of it.
			bottomBar.height === null
		)
			return;
		if (anchor.conversationInstance && snapshot.status !== "open") return;
		if (anchor.conversationInstance && bindingInstance && anchor.conversationInstance !== bindingInstance) {
			readerAnchor.current = null;
			appliedReaderRestore.current = null;
			follow.dispatch({ type: "follow" });
			pinOpeningToEnd();
			return;
		}
		if (resolveReaderAnchor(anchor, timelineRows) === null) {
			if (isReaderAnchorLoaded(anchor, conversation?.items ?? [])) return;
			loadOlderPage();
			return;
		}
		// A landed entry jump owns the place until the list reports its scroll;
		// a restore to the reader's old anchor would pull off the match.
		if (findLandingUnseen.current) return;
		const command = restoreReaderCommand(
			anchor,
			timelineRows,
			[...readerMeasurements.current.values()],
			96,
			follow.state.current.touch === "none",
		);
		const targetIndex = resolveReaderAnchor(anchor, timelineRows);
		const measurementProgress =
			targetIndex === null
				? -1
				: furthestMeasuredRowBeforeTarget(timelineRows, targetIndex, [...readerMeasurements.current.values()]);
		if (!command || !readerRestoreAttempts.current.begin(command, measurementProgress)) return;
		if (command.kind === "approximate") {
			captureSuppressed.current = true;
			timeline.current?.scrollToIndex({
				index: resolveReaderAnchor(anchor, timelineRows) ?? 0,
				viewOffset: -anchor.withinItemOffset,
				animated: false,
			});
		} else {
			if (restoreFrame.current !== null) cancelAnimationFrame(restoreFrame.current);
			restoreFrame.current = null;
			const currentKey = readerKey(timelineRows[command.index]);
			const measurement = readerMeasurements.current.get(currentKey);
			// Until the list reports its content size, how far it can scroll
			// isn't known, and a restore would clamp short of the row.
			if (!measurement || readerContentHeight.current === 0) return;
			const desired = measurement.y - command.viewOffset;
			// On iOS the bar's inset extends how far the list can scroll.
			const scrollOffset = reachableReaderOffset(
				desired,
				readerContentHeight.current,
				listContentMinHeight(readerViewportHeight.current, listUnderBar),
			);
			// Already there: the opening has landed, if the list reaches the row.
			if (!exactRestoreDue(appliedReaderRestore.current, measurement, scrollOffset)) {
				landRestore(appliedReaderRestore.current?.clamped ?? false);
				return;
			}
			const clamped = scrollOffset !== desired;
			appliedReaderRestore.current = {
				key: currentKey,
				height: measurement.height,
				offset: scrollOffset,
				clamped,
			};
			captureSuppressed.current = true;
			timeline.current?.scrollToOffset({
				offset: scrollOffset,
				animated: false,
			});
			landRestore(clamped);
		}
	}
	// A restore the list can't reach yet (clamped) lands the opening only once
	// the last row has measured: before that the rows below the reading position
	// are estimates, the content grows as they render, and the list would show
	// short of the row and then move. After it, as far as the list reaches is
	// where it rests. The opening's cap still shows it if that never happens.
	function landRestore(clamped: boolean) {
		if (!clamped || lastRowMeasured()) landOpening();
	}
	// The latest restore, with this render's rows, for the layout timer below.
	const restoreReadingPositionNow = useRef(restoreReadingPosition);
	useLayoutEffect(() => {
		restoreReadingPositionNow.current = restoreReadingPosition;
	});
	// A frame's layout events arrive together (the cells, then the content size
	// they add up to), so the restore runs once after them: a row measured
	// before the content size is known would otherwise restore short of it.
	const restoreAfterLayoutTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
	function restoreAfterLayout() {
		if (restoreAfterLayoutTimer.current !== null) return;
		restoreAfterLayoutTimer.current = setTimeout(() => {
			restoreAfterLayoutTimer.current = null;
			restoreReadingPositionNow.current();
		}, 0);
	}
	// biome-ignore lint/correctness/useExhaustiveDependencies: restoreReadingPosition reads these through its closure; the list names what reruns it, a layout revision (the viewport, a drag settling, focus) included.
	useEffect(() => {
		restoreReadingPosition();
	}, [
		bindingInstance,
		layoutRevision,
		snapshot.status,
		olderPage,
		snapshot.loadingOlder,
		conversation?.items,
		timelineRows,
		service,
		store,
		connected,
		focused,
		bottomBar.height,
	]);
	useEffect(
		() => () => {
			if (readerAnchor.current) readerPositions.save(readerAnchor.current);
			if (restoreFrame.current !== null) cancelAnimationFrame(restoreFrame.current);
			restoreFrame.current = null;
			if (restoreAfterLayoutTimer.current !== null) clearTimeout(restoreAfterLayoutTimer.current);
		},
		[],
	);
	// Follows the screen in front rather than focus, so opening one of the
	// screen's own sheets neither saves nor re-applies the reading position.
	useEffect(() => {
		if (!focused) return;
		appliedReaderRestore.current = null;
		readerRestoreAttempts.current.reset();
		setLayoutRevision((revision) => revision + 1);
		return () => {
			readerPositions.save(readerAnchor.current);
			if (restoreFrame.current !== null) cancelAnimationFrame(restoreFrame.current);
			restoreFrame.current = null;
		};
	}, [focused]);
	useEffect(() => {
		const subscription = AppState.addEventListener("change", (state) => {
			if (state !== "active") readerPositions.save(readerAnchor.current);
		});
		return () => subscription.remove();
	}, []);
	const controlsState = useControlsState(controls);
	const settingsPending = controlsState?.pending != null || commandPending;
	const pending = snapshot.pendingSubmission !== null;
	const ready = connected && focused && snapshot.status === "open" && !pending && !settingsPending;
	const questions = batches.flatMap((batch) => batch.questions);
	// The ask dock shows the first batch only; the rest wait behind it.
	const questionBatch = batches[0] ?? null;
	const questionDraft = useQuestionDraft(
		{ hubId: route.params.hubId, sessionRef: route.params.ref },
		questionBatch?.questions ?? NO_QUESTIONS,
	);
	// Saved answers that couldn't be read get another try on their own when
	// the hub comes back and when the session comes back to front: there is
	// no Retry to press (Calm).
	// biome-ignore lint/correctness/useExhaustiveDependencies: reload is a new function each render; it runs on these transitions only.
	useEffect(() => {
		if (connected && focused) questionDraft.reload();
	}, [connected, focused]);
	// Whether the dock is folded, and whether "Other answer…" brought the
	// composer back: both start over for each new batch of questions.
	const [questionFolded, setQuestionFolded] = useState(false);
	const [composerBack, setComposerBack] = useState(false);
	// Why the answers didn't go: the dock's own line, open or folded. Every
	// other failure keeps the screen's error area.
	const [answerError, setAnswerError] = useState<string | null>(null);
	const dockBatch = questionBatch ? dockBatchKey(questionBatch) : null;
	const [dockFor, setDockFor] = useState(dockBatch);
	if (dockFor !== dockBatch) {
		setDockFor(dockBatch);
		setQuestionFolded(false);
		setComposerBack(false);
		setAnswerError(null);
	}
	// What this conversation may be asked to do now (conversationControls.ts):
	// every affordance and submission below reads it, never a raw capability.
	const permitted = conversation ? conversationControls(conversation) : null;
	const foreignHarness = conversation !== null && hasForeignHarness(conversation);
	const acceptsAttachments = conversation !== null && !foreignHarness;
	const reconnectHarness = conversation != null && needsHarnessReconnect(conversation);
	// A failed harness generation serves a read-only transcript and names the
	// reason in the envelope's failure title; the bar explains it in the
	// composer's place because no input can reach that generation. A native
	// session's failed turn is explained by its transcript instead.
	const harnessFailure = conversation ? harnessFailedTitle(conversation) : undefined;
	// Each diagnostic source keys its own details, so a report that replaces
	// another in the reconnect bar mounts fresh with its disclosure closed.
	const savedHarnessFailure = conversation?.harnessFailure ? (
		<HarnessDiagnosticDetails
			key="saved-failure"
			diagnostic={conversation.harnessFailure.diagnostic}
			text={conversation.harnessFailure.text}
			testID="thread-harness-diagnostic"
		/>
	) : null;
	const canCompose =
		!reconnectHarness &&
		(!conversation || conversation.status.type !== "restartRequired") &&
		(!conversation || canComposeFor(conversation) || conversation.resumeRequired === true);
	const command = foreignHarness
		? null
		: composerCommand(draft.record.draft, draft.record.images?.length, draft.record.composer);
	const goalCommand = command?.command.id === "goal" ? command.argsText.trim() : null;
	// The draft's whole shape, said once: how many images it holds. The composer
	// can't see the attachments, so the screen answers both "may it rest" and
	// "does Stop take the slot" from this.
	const imageCount = draft.record.images?.length ?? 0;
	const unsupportedImages = conversation !== null && !acceptsAttachments && imageCount > 0;
	const hasSelections = !!(draft.record.composer?.skillNames?.length || draft.record.composer?.commandNames?.length);
	const draftMayRest =
		!hasSelections && composerRests({ text: draft.record.draft, images: imageCount, editable: draft.loaded });
	async function applyCommand(clear = false) {
		const action = clear ? "goal" : command?.command.id;
		if (
			!service ||
			!ready ||
			!action ||
			commandBusy.current ||
			(clear
				? !conversation?.capabilities.goal
				: !command || !conversation || !composerCommandAvailable(command.command, conversation)) ||
			draft.submitting ||
			unconfirmedSend !== null ||
			imageState.busy ||
			questions.length
		)
			return;
		setActionError(null);
		const currentBinding = () =>
			connectionReady.current &&
			screenInFront(navigation, route.key) &&
			store.getState().conversationGeneration === bindingGeneration &&
			store.getState().conversation?.instanceId === bindingInstance;
		commandBusy.current = true;
		setCommandPending(true);
		try {
			const completed = clear
				? (await submitGoalCommand(document, service, true))
					? "goal"
					: null
				: await submitComposerCommand(document, service, {
						isCurrent: currentBinding,
						reasoning: () => store.getState().conversation,
						turn: () => store.getState().conversation,
						submit: async (kind, input, context) => {
							const target = mutationTarget(store.getState());
							if (!target) throw new CommandNotSentError("Open the session again and try once more.");
							try {
								await mutationSubmitter.submit({
									kind,
									hubId: target.hubId,
									targetRef: target.ref,
									threadId: target.threadId,
									instanceId: target.instanceId,
									input,
									...context,
								});
							} catch (error) {
								// Admission only writes on the phone: nothing left it, so this
								// is safe to try again, not a send to confirm.
								throw new CommandNotSentError(NOT_KEPT_ON_PHONE, { cause: error });
							}
						},
						stop: async () => {
							const outcome = await stop();
							if (outcome === "notKept")
								throw new CommandNotSentError(NOT_KEPT_ON_PHONE, {
									cause: store.getState().failedSubmission?.notKept,
								});
							if (outcome === "notStopped") throw new CommandNotSentError(STOP_NOT_TRIED);
						},
						// As Steer all now waits (canSteerAll): it would take that message too.
						drainRefusal: () => {
							const state = store.getState();
							return steeringWithQueue(state.conversation, state.pendingMutations) ? STEERING_WITH_QUEUE : null;
						},
						drainQueue: async () => {
							// Asked again as it runs, so the drain and its check read one state.
							const state = store.getState();
							if (steeringWithQueue(state.conversation, state.pendingMutations))
								throw new CommandNotSentError(STEERING_WITH_QUEUE);
							if (!(await drainLiveQueue())) throw new CommandNotSentError(STEER_ALL_FAILED.text);
						},
						cleared: (response) => {
							const replacement = service.adoptClear(response);
							void store.getState().openProjected(service, route.params.ref, replacement);
							// Display copies only: what a failed write leaves goes with a later read.
							void Promise.resolve()
								.then(() =>
									getNativeMutationRuntime().retireReplacedSession(
										recovery.targetKey,
										response.receipt.instanceId ?? response.thread.id,
									),
								)
								.catch(() => undefined);
						},
						openAside,
						local: async (id) => {
							if (!currentBinding())
								throw new CommandArgumentError("The session changed. Try again from the current session.");
							if (id === "project") {
								if (!client) throw new CommandArgumentError("Connect to the hub to locate this session.");
								const lookup = new AbortController();
								projectLookup.current = lookup;
								let location: SessionLocation;
								try {
									location = await locateSession(client, route.params.ref, lookup.signal);
								} catch (error) {
									throw new CommandArgumentError(
										error instanceof Error ? error.message : "Could not locate this session.",
									);
								}
								if (!currentBinding() || lookup.signal.aborted)
									throw new CommandArgumentError("The session changed before its location was loaded.");
								Keyboard.dismiss();
								navigation.push("SessionLocation", {
									hubId: route.params.hubId,
									location,
								});
								return;
							}
							if (id === "copy-id") {
								try {
									const copied = await Clipboard.setStringAsync(route.params.ref);
									if (!copied) throw new Error("Clipboard unavailable");
									AccessibilityInfo.announceForAccessibility("Session reference copied");
								} catch {
									throw new CommandArgumentError("Could not copy the session reference. Try again.");
								}
								return;
							}
							Keyboard.dismiss();
							if (id === "status")
								navigation.navigate("SessionInfoSheet", {
									hubId: route.params.hubId,
									ref: route.params.ref,
								});
							else {
								const current = store.getState().conversation;
								if (!current || !client) throw new CommandArgumentError("Session tasks are unavailable.");
								navigation.navigate("TasksSheet", {
									hubId: route.params.hubId,
									ref: route.params.ref,
									threadId: current.threadId,
									hasTasks: current.tasks != null,
								});
							}
						},
					});
			if (!completed || !currentBinding()) return;
			if (isLocalComposerCommand(completed) || completed === "aside") return;
			// A shut-down session stays open on its history, like the ⋯ menu's
			// own Shut down (ruling 19): the store's error surfaces a failed read.
			await store.getState().rehydrate(service);
		} catch (error) {
			if (!currentBinding()) return;
			setActionError(
				error instanceof CommandArgumentError
					? {
							reason: error instanceof CommandNotSentError ? "not-sent" : "refused",
							message: error.message,
							cause: error.cause,
						}
					: {
							reason: "unconfirmed",
							message: "Could not confirm the command. Check the session before trying again.",
						},
			);
		} finally {
			commandBusy.current = false;
			setCommandPending(false);
		}
	}
	function editGoal() {
		const replace = () => {
			if (
				!connectionReady.current ||
				!screenInFront(navigation, route.key) ||
				store.getState().conversationGeneration !== bindingGeneration ||
				document.getSnapshot().submitting ||
				document.getSnapshot().record.unconfirmed !== null
			)
				return;
			imageSelection.cancel();
			document.replaceDraft(`/goal ${store.getState().conversation?.goal?.objective ?? ""}`);
			// Android's dialog must release window focus before opening the keyboard.
			focusAfterModal.current = Platform.OS === "android";
			if (Platform.OS === "ios") requestAnimationFrame(() => composerInput.current?.focus());
		};
		if (draft.record.draft || draft.record.images?.length)
			Alert.alert(
				"Replace this draft?",
				"The current message and attachments will be replaced with an editable goal command.",
				[
					{ text: "Cancel", style: "cancel" },
					{ text: "Replace draft", onPress: replace },
				],
			);
		else replace();
	}
	// Sends `text`, the whole reply to a batch, as one message, and says
	// whether the hub took it.
	async function sendAnswers(batch: AskBatch, text: string | null): Promise<boolean> {
		const current = store.getState();
		questionBatches.reconcile(pendingQuestions(current.conversation));
		// Offline, the answers wait in the phone's outbox as a message would
		// (spec 8.5), fenced to the instance this phone last read.
		const offline = !connectionReady.current;
		const online = service;
		const target = offline ? mutationTarget(current) : null;
		const offlineAction = offline ? offlineSendAction(current) : "none";
		if (
			(offline
				? target === null || offlineAction === "none"
				: !service ||
					!ready ||
					current.status !== "open" ||
					current.conversationGeneration !== bindingGeneration ||
					current.conversation?.instanceId !== bindingInstance) ||
			!screenInFront(navigation, route.key) ||
			controls?.getSnapshot().pending != null ||
			current.pendingSubmission !== null ||
			!(current.conversation && conversationControls(current.conversation).send) ||
			text === null ||
			!questionBatches.getSnapshot().includes(batch)
		)
			return false;
		setAnswerError(null);
		let acceptedAnswers = false;
		try {
			await document.submitText(text, async (input, _images, context) => {
				if (!questionBatches.begin(batch)) return false;
				if (target !== null && offlineAction !== "none") {
					await getNativeMutationRuntime().submit(
						offlineRequest(target, offlineAction, [{ type: "text", text: input }], context),
					);
				} else if (online) {
					const previous = store.getState().lastAcceptedMutation;
					await store.getState().send(online, [{ type: "text", text: input }], context);
					const accepted = store.getState().lastAcceptedMutation;
					if (!accepted || accepted === previous || accepted.kind !== "send") return false;
				} else return false;
				// The outbox row carries this submission's token with the answers.
				questionBatches.finish(batch.id, true, context.draftCaptureToken);
				acceptedAnswers = true;
				return true;
			});
			// Kept offline isn't sent yet: its ghost says it waits, and the
			// haptic is Send's.
			if (acceptedAnswers && offline) haptic("light");
			else if (acceptedAnswers) {
				haptic("success");
				toaster.show({
					text: batch.questions.length > 1 ? "Answers sent" : "Answer sent",
					kind: "answer:sent",
				});
			}
			if (
				acceptedAnswers &&
				online &&
				!offline &&
				connectionReady.current &&
				screenInFront(navigation, route.key) &&
				store.getState().conversationGeneration === bindingGeneration &&
				store.getState().conversation?.instanceId === bindingInstance
			)
				await store.getState().rehydrate(online);
		} catch {
			setAnswerError("Could not confirm delivery. Your answers are retained; check delivery before trying again.");
		} finally {
			questionBatches.finish(batch.id, false);
		}
		return acceptedAnswers;
	}
	const toaster = useToast();
	const showToast = toaster.show;
	const showSubagentToast = useCallback((text: string) => showToast({ text }), [showToast]);
	// The session's shared notes (spec 8.8). The controller lives here, not in
	// the sheet, so a save the sheet starts as it closes outlives it. store
	// itself is already rebuilt exactly when route.params.hubId/ref change
	// (its own useMemo above), so this would rebuild on a session switch
	// through [store] alone - hubId/ref are listed too anyway, so the
	// rebuild condition doesn't rest on that indirection (RoboRev #2769
	// round 3).
	// biome-ignore lint/correctness/useExhaustiveDependencies: One controller per conversation binding.
	const notes = useMemo(
		() =>
			new NotesController({
				client: {
					request: (method, params) => {
						const live = connectionReady.current ? currentDestination.current.client : null;
						return live ? live.request(method, params) : Promise.reject(new Error("Not connected"));
					},
				},
				hubId: route.params.hubId,
				ref: route.params.ref,
				instanceId: () => store.getState().conversation?.instanceId,
				savedNote: () => store.getState().conversation?.humanNote ?? "",
				writable: () => {
					const live = store.getState().conversation;
					return live ? canWriteSharedNotes(live) : false;
				},
				working: () => store.getState().conversation?.status.type === "active",
				storage: Storage,
				uuid: randomUUID,
			}),
		[store, route.params.hubId, route.params.ref],
	);
	useEffect(() => () => notes.dispose(), [notes]);
	// Follow the hub's note (evener/notes/updated) as it changes: sync() itself
	// is a no-op unless the text actually differs.
	useEffect(() => {
		notes.sync();
	}, [conversation?.humanNote, notes]);
	const writable = conversation ? canWriteSharedNotes(conversation) : false;
	// The notes bar and the Session sheet's row name what the Notes sheet would
	// show: words still unsaved count as your note while the session can't take
	// them. The snapshot is a string, so typing in the editor renders nothing here.
	const savedNote = conversation?.humanNote ?? "";
	const shownNote = useSyncExternalStore(notes.subscribe, () =>
		writable ? savedNote : readOnlyNote(notes.getSnapshot(), savedNote).text,
	);
	const notedConversation = useMemo(
		() =>
			conversation && conversation.humanNote !== shownNote ? { ...conversation, humanNote: shownNote } : conversation,
		[conversation, shownNote],
	);
	// A note kept on this phone because its save failed sends once the
	// session is open, connected, in front and still takes notes; otherwise
	// it stays on this phone. The controller is watched, not
	// only the deps, so a save that fails while already connected is tried
	// again without waiting for a reconnect. One retry per failure: the
	// retry's own "failed" publish must not start another.
	useEffect(() => {
		let retrying = false;
		let timer: ReturnType<typeof setTimeout> | null = null;
		function retryIfNeeded() {
			if (retrying || !connected || !focused || !bindingInstance || !writable) return;
			if (notes.getSnapshot().phase !== "failed") return;
			retrying = true;
			// Next tick: the "failed" publish can come from inside a flush whose
			// shared saving promise hasn't cleared, and a flush in the same tick
			// would join that failing promise instead of trying again.
			timer = setTimeout(() => {
				timer = null;
				void notes.flush().finally(() => {
					retrying = false;
				});
			}, 0);
		}
		retryIfNeeded();
		const unsubscribe = notes.subscribe(retryIfNeeded);
		return () => {
			unsubscribe();
			if (timer !== null) clearTimeout(timer);
		};
	}, [connected, focused, bindingInstance, notes, writable]);
	const notesSaved = useCallback(
		(outcome: SaveOutcome) => {
			if (outcome.saved)
				toaster.show({
					text: outcome.woke ? "Note saved. The agent is reading it." : "Note saved",
					kind: outcome.woke ? "note:saved-reading" : "note:saved",
				});
		},
		[toaster.show],
	);
	const notesHost = useMemo<NotesHost | undefined>(
		() =>
			conversation
				? {
						session: {
							humanNote: conversation.humanNote,
							agentNote: conversation.agentNote,
							sessionUrls: conversation.sessionUrls,
							status: conversation.status,
							resumeRequired: conversation.resumeRequired,
							capabilities: conversation.capabilities,
						},
						notes,
						saved: notesSaved,
						cwd: conversation.cwd,
						...(conversation.artifactsDir === undefined ? {} : { artifactsDir: conversation.artifactsDir }),
						...(conversation.scratchDir === undefined ? {} : { scratchDir: conversation.scratchDir }),
						title: route.params.title,
					}
				: undefined,
		[
			conversation?.cwd,
			conversation?.artifactsDir,
			conversation?.scratchDir,
			route.params.title,
			conversation?.humanNote,
			conversation?.agentNote,
			conversation?.sessionUrls,
			conversation?.status,
			conversation?.resumeRequired,
			conversation?.capabilities,
			notes,
			notesSaved,
		],
	);
	useProvideSheetHost(notesHosts, sheetKey(route.params.hubId, route.params.ref), notesHost);
	// The Session sheet's host (ruling 37). Its callbacks reach the latest
	// render through refs, so the host changes only when what it shows does.
	const goalActionsRef = useRef({ editGoal, clearGoal: () => void applyCommand(true) });
	useEffect(() => {
		goalActionsRef.current = { editGoal, clearGoal: () => void applyCommand(true) };
	});
	// The hub's own machine goes by the hub's name, as Hub > Hosts names it;
	// any other host by the manifest's label, or its id until the manifest
	// has loaded (sessionHosts). The hub list names this hub even while
	// another hub is the active one.
	const hubName = profiles.find((profile) => profile.id === route.params.hubId)?.name ?? null;
	const host = useMemo(() => sessionHosts(fleet.sources, hubName, connected), [fleet.sources, hubName, connected]);
	// The Board row names the model too (S17), for while the catalog is away.
	const modelLabel = conversation
		? modelChipLabel(conversation, (controlsState?.catalog ?? namedCatalog.current)?.data, fleetRow?.model_name)
		: "";
	const sessionInfoHost = useMemo<SessionInfoHost | undefined>(
		() =>
			// Provided while the screen lives, with or without controls, so a
			// connection blip never closes an open sheet or loses its input.
			notedConversation
				? {
						session: notedConversation,
						messageRef: () => currentIdentity.current,
						controls,
						host,
						modelLabel,
						runMs,
						ready,
						editGoal: () => goalActionsRef.current.editGoal(),
						clearGoal: () => goalActionsRef.current.clearGoal(),
						act: (action) => runSessionActionRef.current(action),
						toast: toaster.show,
					}
				: undefined,
		[notedConversation, controls, host, modelLabel, runMs, ready, toaster.show],
	);
	useProvideSheetHost(sessionInfoHosts, sheetKey(route.params.hubId, route.params.ref), sessionInfoHost);
	// The model sheet's host (ruling 37).
	const modelHost = useMemo<ModelHost | undefined>(
		() => (conversation ? { session: conversation, controls, ready, toast: toaster.show } : undefined),
		[conversation, controls, ready, toaster.show],
	);
	useProvideSheetHost(modelHosts, sheetKey(route.params.hubId, route.params.ref), modelHost);
	// The Commands and skills sheet's host (ruling 37). A choice lands at the
	// start of the draft, with the caret after it for the command's argument.
	const commandsHost = useMemo<CommandsHost | undefined>(
		() =>
			conversation
				? {
						session: conversation,
						choose: (invocation) => {
							const inserted = insertInvocation(document.getSnapshot().record.draft, invocation);
							document.edit(inserted.text);
							focusComposerAt(inserted.caret);
						},
					}
				: undefined,
		[conversation, document, focusComposerAt],
	);
	useProvideSheetHost(commandHosts, sheetKey(route.params.hubId, route.params.ref), commandsHost);
	// The chip names the model the way the catalog does, so the screen loads
	// the catalog once for each binding it opens connected. Controls made
	// while the session was still reopening can't read yet, so the read waits
	// for the session to be open.
	const sessionOpen = snapshot.status === "open";
	useEffect(() => {
		if (controls && hasConversation && sessionOpen) void controls.loadModels();
	}, [controls, hasConversation, sessionOpen]);
	// The hub announces a refreshed model list on evener/auth/updated (it
	// serves a stale list at once and refreshes it behind the request), so a
	// loaded catalog is read again in place (#3539).
	useEffect(
		() =>
			controls
				? client?.onNotification((notification) => {
						if (notification.method === "evener/auth/updated") void controls.refreshModels();
					})
				: undefined,
		[client, controls],
	);
	// The screen keeps what the current controls know of the catalog, so the
	// controls made after a pushed screen closes start from it: a catalog they
	// read, or none after a failed read cleared it.
	const catalog = controlsState?.catalog ?? null;
	useEffect(() => {
		if (controls) knownCatalog.current = catalog;
		if (catalog) namedCatalog.current = catalog;
	}, [controls, catalog]);
	// What an owed resume waits to change before it tries again. The store's
	// status alone misses a read settling under it: it stays open while the
	// service withholds the address of a replaced session, so the refused step
	// would wait on a value that never moves. The read's own state and
	// attempt identity do move when it starts and settles, so the restart retries
	// then.
	const restartSettled = `${snapshot.status}\u0000${snapshot.latestReadState}\u0000${snapshot.latestReadAttempt}`;
	const restart = useSessionRestart(controls, restartSettled);
	// A resync can close the binding a catalog read was out on, and its reply is
	// then dropped. Ask once more when a read has settled and the service can
	// address the thread again; asking before that would only be refused.
	const catalogOwed = controlsState?.catalogOwed === true && controlsState.pending === null;
	// biome-ignore lint/correctness/useExhaustiveDependencies: restartSettled is the signal that canAddressThread may answer differently
	useEffect(() => {
		if (controls && catalogOwed && service?.canAddressThread()) void controls.loadModels();
	}, [controls, catalogOwed, service, restartSettled]);
	const notesPreview = notedConversation ? notesBarPreview(notedConversation) : null;
	const [stopping, setStopping] = useState(false);
	const stopBusy = useRef(false);
	// What became of the stop, for a typed /interrupt: "stopping" when one is
	// already on its way, "notKept" when the phone couldn't keep it to send (the
	// store reports why), "notStopped" when nothing was tried.
	async function stop(): Promise<"stopped" | "stopping" | "notKept" | "notStopped"> {
		const voiceTarget = voiceClient?.getTarget();
		if (voiceTarget?.hub.id === route.params.hubId && voiceTarget.ref === route.params.ref) voiceClient?.stopSpeaking();
		if (stopBusy.current) return "stopping";
		if (!service || !connectionReady.current || store.getState().pendingSubmission !== null) return "notStopped";
		stopBusy.current = true;
		setStopping(true);
		try {
			const previous = store.getState().lastAcceptedMutation;
			await store.getState().interrupt(service);
			const accepted = store.getState().lastAcceptedMutation;
			if (!accepted || accepted === previous || accepted.kind !== "interrupt") return "notKept";
			toaster.show(stopToast("stopped", route.params.title ?? ""));
			return "stopped";
		} catch {
			// Stop only acts while a turn runs; a turn that ended first has
			// nothing left to stop, so a refusal says nothing.
			return "notStopped";
		} finally {
			stopBusy.current = false;
			setStopping(false);
		}
	}
	/** Loads the page above when the list at `y` is near its top and you have
	 * moved it yourself (session/liveEndFollow pagesOlder). */
	function pageOlderNear(y: number | undefined) {
		if (y !== undefined && pagesOlder(follow.state.current, y)) loadOlderPage();
	}
	function jumpToLive() {
		cancelReader();
		readerAnchor.current = null;
		follow.dispatch({ type: "follow" });
		captureSuppressed.current = false;
		(timeline.current?.getScrollResponder() as ScrollViewInstance | null)?.scrollToEnd({ animated: true });
	}
	// The render-time action drives the placeholder, the label and whether
	// Send is enabled; a press routes on the live state instead.
	const action = conversation ? sendAction(conversation, snapshot.pendingMutations, connected) : "none";
	// What Send does once the connection is there, which the placeholder
	// describes offline too: it describes the session, not the outbox.
	const onlineAction = connected
		? action
		: conversation
			? sendAction(conversation, snapshot.pendingMutations, true)
			: "none";
	// Offline, Send keeps the message in the phone's outbox, for a session
	// this phone has read since launch (ruling 12).
	const offlineAdmits =
		!connected && focused && mutationTarget(snapshot) !== null && offlineSendAction(snapshot) !== "none";
	const composerReady =
		(ready || offlineAdmits) &&
		draft.loaded &&
		!draft.error &&
		!draft.submitting &&
		unconfirmedSend === null &&
		!unsupportedImages &&
		!imageState.busy;
	// While a question waits, Send answers it with your text (ruling 14).
	const answering = questionBatch !== null;
	const questionsLive = pendingQuestions(conversation ?? null).length > 0;
	const sendEnabled = answering
		? composerReady &&
			!!draft.record.draft.trim() &&
			!!permitted?.send &&
			!questionBatch.sending &&
			// Your text answers against the saved answers, so it waits for them.
			questionDraft.loaded
		: command !== null
			? // A command asks the hub, so it waits for the connection.
				ready &&
				composerReady &&
				!(command.command.id === "goal" && !goalCommand && !conversation?.goal) &&
				!!conversation &&
				composerCommandAvailable(command.command, conversation)
			: composerReady &&
				(!!draft.record.draft.trim() || !!draft.record.images?.length || hasSelections) &&
				action !== "none" &&
				// An answer on its way still shows its question, and nothing else
				// goes to a connected session until it lands (liveSendKind).
				!(connected && questionsLive);
	const composerSendLabel =
		answering || command === null
			? sendLabel(action, answering, connected)
			: command.command.id === "compact"
				? "Compact transcript"
				: command.command.id === "goal"
					? goalCommand || !conversation?.goal
						? "Set goal"
						: "Clear goal"
					: command.command.label;
	async function send() {
		const live = store.getState().conversation;
		if (document.getSnapshot().record.images?.length && (!live || hasForeignHarness(live))) return;
		if (questionBatch) {
			await answerWithComposer(questionBatch);
			return;
		}
		if (command !== null) {
			void applyCommand();
			return;
		}
		if (imageSelection.getSnapshot().busy) return;
		if (!connectionReady.current) {
			await sendOffline();
			return;
		}
		const kind = liveSendKind();
		if (!service || kind === null) return;
		setActionError(null);
		try {
			await document.submit(async (text, images, context) => {
				store.getState().setDraft(text);
				return deliver(service, kind, text, images, context);
			});
		} catch {
			// A refused Send adds no text of its own: the draft stays, and the
			// unconfirmed ghost document.submit leaves says what happened and
			// what to do.
		}
	}
	function choosePhoto(source: "library" | "camera") {
		Keyboard.dismiss();
		void imageSelection.choose(source);
	}
	// The session a durable request is fenced to: the instance this phone last
	// read (ruling 12), for a message sent offline as for a typed /steer or
	// /queue. A session not read since launch has none, so Send waits.
	function mutationTarget(state: ConversationState): OfflineTarget | null {
		const read = state.conversation;
		if (!read || state.ref !== route.params.ref) return null;
		return {
			hubId: route.params.hubId,
			ref: route.params.ref,
			threadId: read.threadId,
			instanceId: read.instanceId ?? read.threadId,
		};
	}
	function offlineSendAction(state: ConversationState) {
		return state.conversation ? sendAction(state.conversation, state.pendingMutations, false) : "none";
	}
	// Send while offline (spec 8.5): the message goes straight into the
	// phone's outbox, which sends it once the connection returns and this
	// session reads again.
	async function sendOffline() {
		const live = store.getState();
		const target = mutationTarget(live);
		const kind = offlineSendAction(live);
		if (target === null || kind === "none") return;
		setActionError(null);
		try {
			await document.submit(async (text, images, context) => {
				await getNativeMutationRuntime().submit(
					offlineRequest(
						target,
						kind,
						buildComposerInput(
							text,
							images,
							context.composer?.skillNames,
							context.composer?.commandNames,
							context.composer?.mentions,
						),
						context,
					),
				);
				haptic("light");
				return true;
			});
		} catch {
			// As Send's: the draft stays, and its ghost says what happened.
		}
	}
	// Whether the composer holds an answer you took back. Its text is the whole
	// reply, however you changed it: its own first line says so, or the message
	// it came from does.
	function holdsTakenBackAnswer(text: string) {
		const sources = document.getSnapshot().record.composer?.recoveryIds ?? [];
		return (
			isComposedAnswer(text) ||
			!!recovery.snapshot?.recovery.some(
				(row) => sources.includes(row.clientMutationId) && isComposedAnswer(recoveredComposerText(row)),
			)
		);
	}
	// Your text as the free answer to the question the dock is on. When that
	// completes the ask, every answer goes out as one message; otherwise the
	// dock returns at the next unanswered question and the composer steps
	// aside again (ruling 14).
	async function answerWithComposer(batch: AskBatch) {
		if (!questionDraft.loaded) return;
		const text = document.getSnapshot().record.draft;
		let reply = text;
		if (!holdsTakenBackAnswer(text)) {
			const result = answerWithText(batch.questions, questionDraft.selections, questionDraft.activeIndex, text);
			if (result.message === null) {
				questionDraft.setSelections(() => result.selections);
				if (result.nextIndex !== undefined) questionDraft.setActiveIndex(result.nextIndex);
				document.clearAnswered();
				setComposerBack(false);
				return;
			}
			reply = result.message;
		}
		if (await sendAnswers(batch, reply)) {
			// Only the text you typed is cleared: an edit made while the answer
			// was on its way stays.
			if (document.getSnapshot().record.draft === text) document.clearAnswered();
		}
	}
	// Whether a message can go out right now, and whether it sends, queues or
	// resumes: routed on what is true at the press, the way the web composer
	// re-derives at submit, since a turn may have started or ended since render.
	// Send and an error row's Retry both ask.
	const liveSendKind = useCallback((): "send" | "queue" | "resume" | null => {
		const live = store.getState();
		if (
			!service ||
			!ready ||
			controls?.getSnapshot().pending != null ||
			unconfirmedSend !== null ||
			live.pendingSubmission !== null ||
			!live.conversation ||
			// A waiting question takes Send's text as its answer instead.
			pendingQuestions(live.conversation).length > 0
		)
			return null;
		const liveAction = sendAction(live.conversation, live.pendingMutations, connectionReady.current);
		if (liveAction === "none") return null;
		return liveAction;
	}, [service, ready, controls, unconfirmedSend, store]);
	// Sends or queues one message the way Send does, and says whether the hub
	// took it.
	// The one recovery step both delivery paths take once a message is durably
	// admitted: resume the fenced session through the runtime's settle, follow
	// an identity change, and clear a fence the settle's own read proves gone.
	// Shared rather than inlined per branch - the queue path originally copied
	// only the settle call and so skipped the follow-through, leaving a stale
	// fence that sent the next message down the resume path while a turn ran.
	const recoverFenced = useCallback(
		async (through: NonNullable<typeof service>, hubId: string, ref: string): Promise<boolean> => {
			if (client === null) return false;
			const answered = await getNativeMutationRuntime()
				.settleTarget(hubId, ref, client, {
					mayResumeFenced: async () => true,
				})
				.catch(() => undefined);
			if (answered === "reconciled" || answered === "open") {
				// The store's conversation can still read resumeRequired: a
				// reconnect's hydration may have landed before the resume's
				// acknowledgement, and status notifications never clear that field.
				// A stale fence would send every later message down this path
				// instead of queueing behind the turn this one starts.
				await store
					.getState()
					.rehydrate(through)
					.catch(() => undefined);
				return true;
			}
			return false;
		},
		[store, client, navigation, route.params],
	);
	const deliver = useCallback(
		async (
			through: NonNullable<typeof service>,
			kind: "send" | "queue" | "resume",
			text: string,
			images: Parameters<typeof buildComposerInput>[1],
			context?: ConversationMutationContext,
			precondition?: () => boolean,
		) => {
			// A fenced session takes the message durably first, with the same
			// request an offline send writes, and only then resumes: the resume's
			// read is what opens the dispatch gate, and the parked row follows it.
			// The store's own send() refuses here - the fence clears its send
			// capability - so this path must not go through it.
			if (kind === "resume") {
				const live = store.getState();
				const target = mutationTarget(live);
				if (target === null || client === null) return false;
				await getNativeMutationRuntime().submit({
					...offlineRequest(
						target,
						"resume",
						buildComposerInput(
							text,
							images,
							context?.composer?.skillNames,
							context?.composer?.commandNames,
							context?.composer?.mentions,
						),
						context,
					),
					...(precondition === undefined ? {} : { precondition }),
				});
				haptic("light");
				// The message is durably admitted, so it is sent: the resume is the
				// recovery it needs, not part of the send's success. Reporting a
				// failed resume as a failed send would leave a ghost of a message
				// that is already parked, and re-sending that ghost would duplicate
				// it.
				//
				// The resume runs through the runtime's settle rather than
				// controls.resume(): that is the path that also retargets the parked
				// row when the resume returns a different identity, and its read is
				// what releases the message. A refusal or failure is reported here,
				// so a parked message is never left unexplained.
				const settled = await recoverFenced(through, target.hubId, target.ref);
				if (settled) return true;
				showToast({ text: "Your message is saved and will send once the session resumes." });
				return true;
			}
			const previous = store.getState().lastAcceptedMutation;
			await store
				.getState()
				[kind](
					through,
					buildComposerInput(
						text,
						images,
						context?.composer?.skillNames,
						context?.composer?.commandNames,
						context?.composer?.mentions,
					),
					context,
					precondition,
				);
			const accepted = store.getState().lastAcceptedMutation;
			const admitted = accepted != null && accepted !== previous && accepted.kind === kind;
			// Spec 16.6: a light impact on send, Send's and an error row's Retry's.
			if (admitted) haptic("light");
			// A fenced session whose resume already failed leaves its message
			// parked, so this Send queues behind it instead of resuming. The
			// queue route must still drive recovery: the parked message can only
			// go out once the session resumes, so waiting on the fence alone
			// would strand this message behind one that can never move.
			const live = store.getState();
			if (live.conversation?.resumeRequired) {
				const target = mutationTarget(live);
				if (target !== null) await recoverFenced(through, target.hubId, target.ref);
			}
			return admitted;
		},
		// `controls` belongs here: the resume it drives must be the live instance,
		// not one a re-render already disposed. showToast reports a resume it
		// could not finish.
		[store, controls, showToast, recoverFenced],
	);
	// Whether Retry may offer itself at all: Send's routing prerequisites,
	// without the transient local mutation state that makes a press a no-op
	// instead of hiding the row (that is the descriptor's `disabled`).
	const retryCanSend = useCallback((): boolean => {
		const live = store.getState();
		if (!connected || !focused || live.status !== "open") return false;
		if (controls?.getSnapshot().pending != null || commandPending) return false;
		if (!live.conversation || pendingQuestions(live.conversation).length > 0) return false;
		return sendAction(live.conversation, live.pendingMutations, connectionReady.current) !== "none";
	}, [connected, focused, store, controls, commandPending]);
	// The failure-recovery consumer's read demand. A target storage transition
	// only fail-closes canonical authority and schedules no authoritative read of
	// its own: on native that read takes the runtime's read lease and blocks the
	// target's ordinary dispatch. A mounted failure that could offer Retry is the
	// one consumer that may afford that block, and only once no own submission is
	// unresolved (otherwise the read would race the very dispatch it is waiting
	// on). Keyed on the readiness state and the displayed model, so it re-runs
	// when the storage notification drops authority or when the failure arrives
	// while authority is already unavailable.
	const retryAuthorityDemand = useRef<{ generation: number; failureTurnId: string } | null>(null);
	// Reset the demand on the store's ready PUBLICATION, not when a passive
	// effect happens to observe it: a storage notification can invalidate a
	// freshly published ready in the same batch, before effects flush, and a
	// missed transition would leave the consumed token refusing the next read.
	// The subscription runs synchronously inside the store's set.
	useEffect(
		() =>
			store.subscribe((state) => {
				if (state.latestReadState === "ready") retryAuthorityDemand.current = null;
			}),
		[store],
	);
	useEffect(() => {
		if (!focused || !connected || !service) return;
		const current = store.getState();
		if (current.ref !== route.params.ref || current.status !== "open") return;
		// An uncertified projection or an unresolved own row already disables
		// Retry; a read now could only block the dispatcher's target.
		if (!current.pendingMutationsReady || ownPendingTurnInput(current.pendingMutations)) return;
		const displayedTurnId = latestTurnId(current.conversation ?? undefined);
		if (displayedTurnId === undefined) {
			retryAuthorityDemand.current = null;
			return;
		}
		// The same owner predicate the row uses, with authority removed: true only
		// for a turn's own failure row on the displayed latest turn, so a warning,
		// another item's error, a historical failure or a sign-in failure asks for
		// nothing.
		const offersRetry = (current.conversation?.items ?? []).some((row) => {
			if (row.kind !== "failure") return false;
			return (
				errorAction(
					row,
					{
						canonical: null,
						displayedLatestTurnId: displayedTurnId,
						pendingMutations: current.pendingMutations,
						pendingMutationsReady: current.pendingMutationsReady,
					},
					retryCanSend(),
				)?.kind === "retry"
			);
		});
		if (!offersRetry) {
			retryAuthorityDemand.current = null;
			return;
		}
		// One demand per binding generation and displayed failure. A demanded
		// read that is discarded returns to "unknown" with this token consumed:
		// recovery waits for a ready publication or the next explicit event
		// (focus, reopen, reconnect), never an immediate read-after-read loop.
		if (current.latestReadState !== "unknown") return;
		const demanded = retryAuthorityDemand.current;
		if (
			demanded !== null &&
			demanded.generation === current.conversationGeneration &&
			demanded.failureTurnId === displayedTurnId
		)
			return;
		retryAuthorityDemand.current = {
			generation: current.conversationGeneration,
			failureTurnId: displayedTurnId,
		};
		void current.ensureLatest();
	}, [
		snapshot.latestReadState,
		snapshot.pendingMutationsReady,
		snapshot.pendingMutations,
		snapshot.conversation,
		snapshot.ref,
		snapshot.status,
		focused,
		connected,
		service,
		store,
		route.params.ref,
		retryCanSend,
	]);
	// Continuation uses Send's routing without consuming the current draft. The
	// clicked turn and the shared store are re-read here, not trusted from the
	// render that offered the action: a stale callback submits nothing.
	const retryFailedTurn = useCallback(
		async (failedTurnId: string) => {
			const live = store.getState();
			const canonical = live.canonicalSession();
			const now = document.getSnapshot();
			// The action may have been captured before a reconnect replaced the
			// entry's service. Resolve the live one here and submit through it;
			// requiring equality with the render-captured service turned an enabled
			// Retry into a silent no-op after the same failure remained current.
			const currentService = entry.service;
			if (
				!attachment.live ||
				currentService === null ||
				live.ref !== route.params.ref ||
				live.status !== "open" ||
				!live.conversation ||
				!focused ||
				!screenInFront(navigation, route.key) ||
				!retryCanSend() ||
				now.submitting ||
				!now.loaded ||
				now.error !== null ||
				now.record.unconfirmed !== null
			)
				return;
			const kind = liveSendKind();
			if (kind === null) return;
			const action = canonicalFailureAction(
				canonical,
				failedTurnId,
				live.pendingMutations,
				live.pendingMutationsReady,
				true,
			);
			if (action === null || action.kind !== "retry" || action.disabled) return;
			// The runtime runs this once immediately before the durable enqueue and
			// again before a direct fallback. It reads the shared owners at that
			// moment, not this render: a retired view, a moved binding, a newer
			// canonical outcome or an unresolved own row refuses with not-sent.
			// It excludes only this operation's own in-flight document marker.
			const activationGeneration = live.conversationGeneration;
			const activationInstance = live.conversation.instanceId ?? live.conversation.threadId;
			const precondition = () => {
				if (!attachment.live || !focused || !screenInFront(navigation, route.key) || !connectionReady.current)
					return false;
				const bound = entry.service;
				if (bound === null || bound !== currentService) return false;
				const current = store.getState();
				if (current.ref !== route.params.ref || current.status !== "open") return false;
				if (!current.conversation || current.conversationGeneration !== activationGeneration) return false;
				if ((current.conversation.instanceId ?? current.conversation.threadId) !== activationInstance) return false;
				const currentAction = canonicalFailureAction(
					current.canonicalSession(),
					failedTurnId,
					current.pendingMutations,
					current.pendingMutationsReady,
					true,
				);
				return currentAction !== null && currentAction.kind === "retry" && !currentAction.disabled;
			};
			setActionError(null);
			try {
				await document.submitText(TURN_CONTINUATION_TEXT, async (text, images, context) =>
					deliver(currentService, kind, text, images, context, precondition),
				);
			} catch {
				// As with Send, a refusal leaves the unconfirmed ghost to say so.
			}
		},
		[
			attachment,
			focused,
			navigation,
			route.key,
			route.params.ref,
			retryCanSend,
			store,
			document,
			liveSendKind,
			deliver,
			entry,
		],
	);

	const runErrorAction = useCallback(
		(errorAction: ErrorAction) => {
			if (errorAction.kind === "signIn")
				// The error doesn't name the provider, so the Hub opens at Providers.
				openProviders(navigation, route.params.hubId);
			else void retryFailedTurn(errorAction.failedTurnId);
		},
		[navigation, route.params.hubId, retryFailedTurn],
	);
	function openCommands() {
		Keyboard.dismiss();
		navigation.navigate("CommandsSheet", {
			hubId: route.params.hubId,
			ref: route.params.ref,
		});
	}
	function openModelSheet(setting: "model" | "vision") {
		Keyboard.dismiss();
		navigation.navigate("ModelSheet", {
			hubId: route.params.hubId,
			ref: route.params.ref,
			setting,
		});
	}
	// The chip opens the model sheet when there is something there to change:
	// the model, or its effort.
	const composerSettings =
		conversation && canCompose ? (
			<ModelChip
				label={modelLabel}
				onPress={controls && canOpenModelSheet(conversation) ? () => openModelSheet("model") : undefined}
			/>
		) : null;
	// Everything waiting to reach the agent, as ghosts at the transcript's end
	// (spec 8.5 and 14). A refused row keeps Edit whenever its record can come
	// back; whether the composer can take it right now is the bubble's
	// canEdit, so an occupied composer shows Edit disabled with the reason.
	// Saved ownership remains authoritative when a later edit save fails: the
	// existing durable draft still references these sources, so Discard must not
	// expose them. An initial append failure leaves the prior record unchanged
	// and therefore keeps its unrepresented source visible for recovery.
	const parkedRecoveryIds = (draft.record.parkedCompositions ?? []).flatMap(
		(parked) => parked.composer?.recoveryIds ?? [],
	);
	const representedRecoveryIds = [
		...(draft.record.composer?.recoveryIds ?? []),
		...(draft.record.unconfirmedComposer?.recoveryIds ?? []),
		...parkedRecoveryIds,
		...(draft.record.completedCommandRecoveryIds ?? []),
	];
	const recoveryRows = projectNativeMutationRecovery(recovery.targetKey, recovery.snapshot).filter(
		(row) => row.status !== "editing" || !representedRecoveryIds.includes(row.clientMutationId),
	);
	// Primitive draft dependencies leave ordinary typing alone. Storage changes,
	// readiness and explicit Retry re-enter the serialized coordinator, which
	// uses fresh exact-source proof, never absence from an outbox projection.
	const [editedRecoveryFailure, setEditedRecoveryFailure] = useState<unknown>(null);
	const [editedRecoveryAttempt, retryEditedRecovery] = useState(0);
	// It sends nothing: it only finishes moving saved work into the draft.
	useStorageRetry(isSqliteStorageFailure(editedRecoveryFailure) ? "refused" : "working", document, () =>
		retryEditedRecovery((value) => value + 1),
	);
	const recoveryWork = JSON.stringify({
		sources: recovery.snapshot?.recovery
			.filter((row) => row.recoveryKind === "editing")
			.map((row) => row.clientMutationId),
		captured: draft.record.unconfirmedComposer?.recoveryIds,
		owned: draft.record.composer?.recoveryIds,
		parked: parkedRecoveryIds,
		released: draft.record.releasedRecoveryIds,
		completed: draft.record.completedCommandRecoveryIds,
		acks: draft.record.recoveryResendAcks,
	});
	useEffect(() => {
		if (!recoveryAvailable || !draft.loaded || draft.submitting || draft.error || imageState.busy) return;
		let current = true;
		const targetKey = recovery.targetKey;
		void (async () => {
			const runtime = getNativeMutationRuntime();
			await releaseAdmittedCapture(runtime, targetKey, document);
			await reconcileEditedResends(runtime, targetKey, document);
			const retained = await runtime.read(targetKey);
			const deliberatelyReleased = new Set(draft.record.releasedRecoveryIds ?? []);
			for (const row of retained.recovery) {
				if (!current || imageSelection.getSnapshot().busy) return;
				if (row.recoveryKind === "editing" && !deliberatelyReleased.has(row.clientMutationId))
					await editQueuedMessageIntoDraft(runtime, targetKey, row.clientMutationId, document);
			}
			if (current) setEditedRecoveryFailure(null);
		})().catch((error) => {
			if (current) setEditedRecoveryFailure(error);
		});
		return () => {
			current = false;
		};
	}, [
		document,
		recovery.targetKey,
		recovery.snapshot,
		recoveryAvailable,
		recoveryWork,
		editedRecoveryAttempt,
		imageCount,
		draft.loaded,
		draft.submitting,
		draft.error,
		imageState.busy,
		imageSelection,
		localThread,
		localInstance,
	]);
	// A recreated offline screen has no live conversation store binding. Its
	// scoped durable records still use the shared native client-owned projection.
	const localPending =
		!observedTarget && recovery.snapshot
			? reconcilePendingEntries(
					recovery.targetKey,
					[...recovery.snapshot.outbox, ...recovery.snapshot.optimistic],
					undefined,
					new Map(),
					() => true,
				)
			: snapshot.pendingMutations;
	const allGhosts = whatCanActNow(
		ghosts(
			conversation,
			localPending,
			unconfirmedSend === null
				? null
				: {
						text: unconfirmedSend,
						sentText: translateAttachmentMarkers(unconfirmedSend, draft.record.unconfirmedImages),
					},
			recoveryRows,
			connected,
			localIdentity
				? {
						targetRef: recovery.targetKey,
						threadId: localIdentity.threadId,
						instanceId: localIdentity.instanceId,
						records: recovery.snapshot?.outbox ?? [],
						readiness: { document: draft, encodingAttachments: imageState.busy },
					}
				: undefined,
			draft.record.parkedCompositions?.map((parked) => ({
				id: parked.id,
				text: parked.text,
				sentText: translateAttachmentMarkers(parked.text, parked.images),
			})) ?? [],
		),
		{ connected, composerLoaded: draft.loaded },
	);
	const canEditGhost = document.canRestoreRecoveredDraft();
	const ghostEditHint = document.recoveredRestoreHint();
	const canEditParked = canEditGhost && !imageState.busy;
	const parkedEditHint = imageState.busy ? "Wait for the image to finish preparing." : ghostEditHint;
	// The transcript list's rows: the conversation's, its usage lines when they
	// have anything to show, then the ghosts.
	const ghostsKey = JSON.stringify(allGhosts);
	const usage = presentation.usage && hasUsageLines(presentation.usage) ? presentation.usage : null;
	// biome-ignore lint/correctness/useExhaustiveDependencies: ghostsKey stands in for allGhosts, a new array each render
	const listRows = useMemo(() => withGhostRows(timelineRows, allGhosts, usage), [timelineRows, ghostsKey, usage]);
	const [ghostBusy, setGhostBusy] = useState(false);
	const ghostBusyRef = useRef(false);
	// One ghost action at a time, each reading the live session at the press.
	// It returns its toast rather than showing it, so the caller shows it
	// where you are: the session's toast, or the Queue sheet's own.
	async function oneGhostAction(run: () => Promise<ToastMessage | null>): Promise<ToastMessage | null> {
		if (ghostBusyRef.current) return null;
		ghostBusyRef.current = true;
		setGhostBusy(true);
		try {
			return await run();
		} finally {
			ghostBusyRef.current = false;
			setGhostBusy(false);
		}
	}
	function runGhostAction(ghost: Ghost, action: GhostAction) {
		return oneGhostAction(() => ghostAction(ghost, action));
	}
	async function ghostAction(ghost: Ghost, action: GhostAction): Promise<ToastMessage | null> {
		const origin = ghost.origin;
		if (origin.kind === "queue") return queuedGhostAction(origin.entry, action);
		if (action === "check") {
			await checkDelivery();
			return null;
		}
		if (origin.kind === "pending") {
			if (ghost.localQueued && (action === "edit" || action === "cancel")) {
				try {
					const runtime = getNativeMutationRuntime();
					const targetKey = nativeMutationTargetKey(route.params.hubId, route.params.ref);
					const stored = await runtime.read(targetKey);
					const live = store.getState();
					const target = mutationTarget(live) ?? localIdentity;
					const pending = mutationTarget(live)
						? live.pendingMutations
						: reconcilePendingEntries(
								targetKey,
								[...stored.outbox, ...stored.optimistic],
								undefined,
								new Map(),
								() => true,
							);
					const projected = target
						? ghosts(live.conversation, pending, null, [], connectionReady.current, {
								targetRef: targetKey,
								threadId: target.threadId,
								instanceId: target.instanceId,
								records: stored.outbox,
								readiness: { document: document.getSnapshot(), encodingAttachments: imageSelection.getSnapshot().busy },
							}).find((row) => row.origin.kind === "pending" && row.origin.clientMutationId === origin.clientMutationId)
						: undefined;
					if (!projected?.localQueued || !projected.menu.includes(action)) {
						recovery.retry();
						return {
							text: "This message changed. Check its current state before trying again.",
							kind: "queue:changed",
						};
					}
					if (action === "cancel") {
						const removed = await removeQueuedMessageWithDraftCapture(
							runtime,
							targetKey,
							origin.clientMutationId,
							document,
						);
						return removed ? null : { text: "This message changed before it could be removed.", kind: "queue:changed" };
					}
					const batchesBefore = questionBatches.getSnapshot();
					const result = await editQueuedMessageIntoDraft(runtime, targetKey, origin.clientMutationId, document);
					if (result === "restored" || result === "already-restored") {
						// Taking an answer back offers its question again, and the text
						// under edit stays in the composer below it.
						const [offered] = questionBatches.getSnapshot();
						if (offered && questionBatches.getSnapshot() !== batchesBefore) {
							setDockFor(dockBatchKey(offered));
							setQuestionFolded(false);
							setAnswerError(null);
							setComposerBack(true);
						}
						focusComposerAt(document.getSnapshot().record.draft.length);
						if (
							stored.outbox.find((row) => row.clientMutationId === origin.clientMutationId)?.composerText === undefined
						)
							return {
								text: "This older message keeps its saved text and images. Check its image references before sending.",
								kind: "queue:legacy-images",
							};
						return null;
					}
					return {
						text: "The message could not be moved into your draft. Its current owner is retained.",
						kind: "queue:not-restored",
					};
				} catch (error) {
					return { text: errorText(mutationFailure(error)), kind: "queue:storage-failed" };
				}
			}
			// The phone's own message: Discard or Cancel drops it from the
			// outbox, Send now releases one a Stop held. A press that finds the
			// row already changed does nothing; the ghosts re-render from storage.
			const runtime = getNativeMutationRuntime();
			const targetKey = nativeMutationTargetKey(route.params.hubId, route.params.ref);
			if (action === "discard" || action === "cancel")
				await runtime.discardUndelivered(origin.clientMutationId, targetKey);
			else if (action === "sendNow") await runtime.releaseCanceled(origin.clientMutationId, targetKey);
			return null;
		}
		if (origin.kind === "draft") {
			if (action === "discard") {
				document.dismiss();
				// The ghost stands in for a lost send the outbox still holds (the
				// draft's `sameSend` match): Discard clears that row too, or it
				// returns as its own "Couldn't confirm this was sent" ghost.
				if (origin.clientMutationId !== undefined)
					await getNativeMutationRuntime().discardUndelivered(
						origin.clientMutationId,
						nativeMutationTargetKey(route.params.hubId, route.params.ref),
					);
			} else if (action === "edit") document.restore();
			return null;
		}
		if (origin.kind === "parked") {
			if (action === "discard") document.dismissParked(origin.parkId);
			else if (action === "edit" && !imageSelection.getSnapshot().busy) document.restoreParked(origin.parkId);
			return null;
		}
		if (origin.kind === "recovery") {
			const row = recoveryRows.find((candidate) => candidate.clientMutationId === origin.row.clientMutationId);
			if (!row) return null;
			if (action === "discard") recovery.discard(row);
			else if (action === "edit") {
				setActionError(null);
				if (!document.restoreRecoveredDraft(row.text))
					setActionError({ reason: "not-restored", message: "This message could not be restored to the draft." });
			}
		}
		return null;
	}
	// Reads the session again after a ghost action; a failed read leaves the
	// session as it was, which the action's own outcome already reports.
	function rehydrateQuietly(live: NonNullable<typeof service>) {
		return store
			.getState()
			.rehydrate(live)
			.catch(() => undefined);
	}
	// A change to the hub's queue: whether the hub took it. The session is
	// read again either way, so the ghosts show the queue as it now is.
	async function queueChange(live: NonNullable<typeof service>, change: () => Promise<unknown>): Promise<boolean> {
		try {
			await change();
			return true;
		} catch {
			return false;
		} finally {
			await rehydrateQuietly(live);
		}
	}
	// A promote or drain goes through the outbox like any steer: it shows on
	// its way from the press, as steering once the hub takes it (spec 8.5),
	// and an answer the connection lost is asked for again. It returns whether
	// the phone kept the steer to send.
	async function steerWithQueued(
		threadId: string,
		instanceId: string,
		texts: readonly string[],
		request:
			| { kind: "promote"; queueEntry: QueueEntryRef; sourceMutationId?: string }
			| { kind: "steer"; expectedQueueRevision: number },
	): Promise<boolean> {
		try {
			await mutationSubmitter.submit({
				...request,
				hubId: route.params.hubId,
				targetRef: route.params.ref,
				threadId,
				instanceId,
				input: [],
				display: texts.filter((text) => text !== "").map((text) => ({ type: "text", text })),
			});
			return true;
		} catch {
			return false;
		}
	}
	// Check: read the session again, then show its live end, where the
	// message is if it arrived.
	async function checkDelivery() {
		if (service && connectionReady.current) await rehydrateQuietly(service);
		jumpToLive();
	}
	async function queuedGhostAction(entry: QueueEntryRef, action: GhostAction): Promise<ToastMessage | null> {
		const live = store.getState().conversation;
		const instanceId = live?.instanceId;
		if (!service || !connectionReady.current || !live || !instanceId) return null;
		// The message you saw, wherever it sits now; nothing once it has left
		// the queue (Review Focus 2).
		const target = ghostActionTarget(live.queue, entry);
		if (!target) return null;
		const cancel = () => queueChange(service, () => service.cancelQueued(target.index, target.id, instanceId));
		if (action === "steerNow" || action === "sendNow") {
			if (queueActionRefusal(live, "promote") !== null) return STEER_FAILED;
			const promoted = await steerWithQueued(live.threadId, instanceId, [queuedMessageText(live.queue, target.index)], {
				kind: "promote",
				queueEntry: target,
				// The queue leaves it empty for a message whose submission it
				// does not know.
				sourceMutationId: live.queue?.clientMutationIds?.[target.index] || undefined,
			});
			return promoted ? null : STEER_FAILED;
		}
		if (action === "cancel")
			return (await cancel())
				? null
				: { text: "Couldn't take this message out of the queue.", kind: "queue:cancel-failed" };
		if (action === "edit") {
			const text = live.queue?.texts?.[target.index];
			const carriesAttachments =
				(live.queue?.imageCounts?.[target.index] ?? 0) > 0 || (live.queue?.fileCounts?.[target.index] ?? 0) > 0;
			if (!text?.trim() || carriesAttachments || !document.getSnapshot().loaded) return null;
			// The text goes into the composer before the message leaves the
			// queue, so a failed cancel never loses it (web QueueStrip).
			const merged = mergeDraftText(document.getSnapshot().record.draft, text);
			document.edit(merged);
			const cancelled = await cancel();
			focusComposerAt(merged.length);
			return cancelled ? null : { text: "Moved to your message, but it's still queued.", kind: "queue:still-queued" };
		}
		return null;
	}
	// Steer all now, and /drain-as-steer: the whole live queue, whatever it
	// holds at the press. It returns whether the phone kept the steer to send.
	async function drainLiveQueue(): Promise<boolean> {
		const live = store.getState().conversation;
		const queue = live?.queue;
		if (!live?.instanceId || !queue) return false;
		const queued = Array.from({ length: queue.depth ?? 0 }, (_, index) => queuedMessageText(queue, index));
		return steerWithQueued(live.threadId, live.instanceId, queued, {
			kind: "steer",
			expectedQueueRevision: queue.revision,
		});
	}
	async function steerWithQueue(): Promise<ToastMessage | null> {
		const live = store.getState().conversation;
		if (!service || !connectionReady.current || !live?.queue || !live.instanceId) return null;
		if (queueActionRefusal(live, "drainAll") !== null) return STEER_ALL_FAILED;
		return (await drainLiveQueue()) ? null : STEER_ALL_FAILED;
	}
	// The Queue sheet's host is memoized on what it shows, so its actions
	// reach this render's functions through a ref.
	const liveGhostActions = {
		act: runGhostAction,
		steerAll: () => oneGhostAction(steerWithQueue),
	};
	const ghostActions = useRef(liveGhostActions);
	ghostActions.current = liveGhostActions;
	const queuedGhosts = allGhosts.filter(isQueuedGhost);
	const queuedKey = JSON.stringify(queuedGhosts);
	// Like the per-message actions, it goes to the hub, so it isn't offered
	// while the hub is away, nor while this phone is already steering with
	// some of the queue: it would take those too.
	const queueDepth = conversation?.queue?.depth ?? 0;
	const canSteerAll =
		connected &&
		!!conversation &&
		queueDepth > 1 &&
		!steeringWithQueue(conversation, snapshot.pendingMutations) &&
		conversationControls(conversation).drainQueue;
	// biome-ignore lint/correctness/useExhaustiveDependencies: queuedKey stands in for queuedGhosts, a new array each render
	const queueHost = useMemo<QueueHost>(
		() => ({
			ghosts: queuedGhosts,
			disabled: ghostBusy,
			act: (ghost, action) => ghostActions.current.act(ghost, action),
			showOnSession: toaster.show,
			...(canSteerAll ? { steerAll: () => ghostActions.current.steerAll() } : {}),
		}),
		[queuedKey, ghostBusy, canSteerAll, toaster.show],
	);
	useProvideSheetHost(queueHosts, sheetKey(route.params.hubId, route.params.ref), queueHost);
	// The docks, the tray and the composer, by one rule (bottomStack.ts).
	const approval = conversation?.pendingEscalations[0] ?? null;
	const acpPermission = conversation?.pendingAcpPermissions?.[0];
	const bottom = bottomStack({
		approvalPending: approval !== null || !!acpPermission,
		questionPending: questionBatch !== null,
		folded: questionFolded,
		composerBack,
	});
	// A subagent the hub takes no message for (a running one, ruling 30) holds
	// its bar where the composer would be.
	const subagentBar =
		subagentOf !== undefined &&
		conversation !== null &&
		conversation !== undefined &&
		!conversation.capabilities.send &&
		!conversation.capabilities.queue;
	const showStop = composerShowsStop({
		connected,
		canStop,
		text: draft.record.draft,
		images: imageCount,
		hasSelections,
	});
	// A working ACP owner can offer Stop without accepting another message.
	const acpStop = foreignHarness && !reconnectHarness && showStop;
	const composerShown = (canCompose || acpStop) && bottom.composer && !subagentBar;
	// "↓ 3 new": rows that arrived below while you read above the end.
	const newCount = follow.away ? newRowCount(timelineRows, follow.away) : 0;
	// Next shows while someone else needs you, unless this session asks you
	// something, or you are finding in it (spec 8.3); FloatingStack steps it
	// aside while you type.
	const nextTarget =
		approval === null && !acpPermission && questionBatch === null && find === null ? (queue[0] ?? null) : null;
	// What sits above the composer: failures only you can act on. While the
	// composer is hidden (the dock is open) it sits in the composer's place.
	const composerErrors = (
		<>
			<ErrorMessage
				message={actionError?.message ?? null}
				testID={actionError ? `action-error:${actionError.reason}` : undefined}
			/>
			{draft.error ? (
				<View style={{ alignItems: "flex-start" }}>
					<ErrorMessage message={draft.error} />
					<Button text label={draft.loaded ? "Retry saving" : "Retry loading draft"} onPress={document.retry} />
				</View>
			) : null}
			{recovery.failed ? <RecoveryFailure error={recovery.error} onRetry={recovery.retry} /> : null}
			{editedRecoveryFailure ? (
				<RecoveryFailure error={editedRecoveryFailure} onRetry={() => retryEditedRecovery((value) => value + 1)} />
			) : null}
			{identityFailure ? (
				<RecoveryFailure error={identityFailure} onRetry={() => retryIdentity((value) => value + 1)} />
			) : null}
		</>
	);
	const ghostRowHost: GhostRowHost = {
		disabled: ghostBusy,
		canEdit: canEditGhost,
		editHint: ghostEditHint,
		canEditParked,
		parkedEditHint,
		draftAttachments: <ImageAttachments document={document} selection={imageSelection} uncertain />,
		parkedAttachments: (parkId) => (
			<ImageAttachments
				document={document}
				selection={imageSelection}
				uncertain
				images={draft.record.parkedCompositions?.find((parked) => parked.id === parkId)?.images ?? []}
			/>
		),
		onAction: (ghost, action) => {
			void runGhostAction(ghost, action).then((message) => {
				if (message) toaster.show(message);
			});
		},
		onMore: openQueue,
	};
	// The cell renderer keeps one identity for the list's lifetime, so it reads
	// the row Find is on and the jump through refs.
	const findEntryGroupNow = useRef<string | null>(null);
	const retryFindMatchNow = useRef(retryFindMatch);
	useLayoutEffect(() => {
		// Only a match inside a group needs the cell's layout to finish its
		// jump; an ordinary row's selection already scrolled, and re-scrolling
		// on its re-layout would drag the list back from the reader.
		findEntryGroupNow.current = findKey !== null && findRowKey !== null && findKey !== findRowKey ? findRowKey : null;
		retryFindMatchNow.current = retryFindMatch;
	});
	const readerCellRenderer = useMemo(
		() =>
			createReaderCell({
				measurements: readerMeasurements,
				onLaidOut: (key) => {
					// Opening at the live end lands once its last row has
					// measured: pin the end, then show the list.
					if (!openingLandedNow.current && key === listEndKey.current && follow.state.current.following) {
						pinOpeningToEnd();
					}
					restoreAfterLayout();
					// A group cell's layout can arrive after its entries': the
					// jump then landed on the group, and now it reaches the entry.
					if (key === findEntryGroupNow.current) retryFindMatchNow.current();
				},
			}),
		[],
	);

	// One render function for the list's lifetime: FlatList sees the same
	// reference across a re-render that changes nothing a row reads (the
	// reader keying, a sheet opening), so it does not rebuild every visible
	// transcript cell for them.
	const renderItem = useCallback(
		({ item, index }: { item: SessionListRow; index: number }) => {
			const gap = sessionListGap(item, listRows[index + 1]);
			if (item.kind === "usage")
				return (
					<View style={{ paddingBottom: gap }}>
						<TranscriptUsage {...item.usage} />
					</View>
				);
			if (isGhostRow(item))
				return (
					<View style={{ paddingBottom: gap }}>
						<GhostRowView row={item} />
					</View>
				);
			return (
				<View style={{ paddingBottom: gap }}>
					<View
						style={
							findKey !== null && readerKey(item) === findKey
								? // The current match (ruling 29): blue means selected.
									findMatchHighlight(colors.palette.accentBg)
								: undefined
						}
					>
						<TimelineItem
							item={item}
							findEntryKey={findKey}
							onEntryOffset={noteEntryOffset}
							hubId={route.params.hubId}
							sessionRef={route.params.ref}
							sourceTurns={conversation?.turns}
							activityPresentation={presentation.activityPresentation.get(item.id)}
							expandByDefault={presentation.expandByDefault}
							thinkingOpenByDefault={presentation.thinkingOpenByDefault}
							showDuration={presentation.showDuration}
							fork={snapshot.conversation?.capabilities?.forkFromTurn ? forkMessage : undefined}
							forkDisabled={!connected || !focused || snapshot.status !== "open"}
							quote={quote}
							live={item.id === liveRun}
							liveRunsOpen={presentation.liveRunsOpen}
							delegates={conversation?.delegates}
							subagentTree={subagentTree}
							openSubagent={openSubagent}
							openSession={openSession}
							answerFor={answerFor}
							errorActionFor={(row) => {
								if (!conversation) return null;
								// Retry's two facts come from the shared store: the canonical
								// latest own failure, and no unresolved own submission. A local
								// draft operation in flight disables the row without hiding it.
								const live = store.getState();
								const action = errorAction(
									row,
									{
										canonical: live.canonicalSession(),
										displayedLatestTurnId: latestTurnId(live.conversation ?? undefined),
										pendingMutations: live.pendingMutations,
										pendingMutationsReady: live.pendingMutationsReady,
									},
									retryCanSend(),
								);
								if (action === null || action.kind !== "retry") return action;
								// Eligibility includes a current live service binding. Without
								// one, fail closed: keep the action visible but disabled rather
								// than enabled and silently refused at activation.
								const disabled = documentBusy || entry.service === null;
								return disabled && !action.disabled ? { ...action, disabled: true } : action;
							}}
							onErrorAction={runErrorAction}
							documentChips={documentChips}
							fileContext={fileContext}
						/>
					</View>
				</View>
			);
		},
		[
			findKey,
			noteEntryOffset,
			colors.palette.accentBg,
			listRows,
			route.params.hubId,
			route.params.ref,
			presentation,
			snapshot,
			forkMessage,
			connected,
			focused,
			quote,
			liveRun,
			conversation,
			documentBusy,
			subagentTree,
			openSubagent,
			openSession,
			answerFor,
			retryCanSend,
			runErrorAction,
			documentChips,
			fileContext,
		],
	);

	return (
		<SafeAreaView
			edges={detailPaneWidth === null ? ["left", "right"] : ["right"]}
			style={[styles.fill, { backgroundColor: colors.background }]}
		>
			{sessionMenuOpen ? (
				<SessionMenu
					title={currentTitle ?? route.params.title}
					hubName={activeProfile?.name ?? "Hub"}
					menu={menuFacts}
					deletionAvailable={deletionAvailable}
					close={() => setSessionMenuOpen(false)}
					choose={openSessionDestination}
					onAction={(action) => chooseSessionActionRef.current(action)}
				/>
			) : null}
			<KeyboardAvoidingView
				style={styles.fill}
				behavior={Platform.OS === "ios" ? "padding" : "height"}
				keyboardVerticalOffset={headerHeight - underNavBar}
			>
				<View testID="session-bottom-bar-room" style={styles.fill} onLayout={bottomBarRoom.onLayout}>
					<View style={{ flex: 1 }}>
						{/* The ghost rows read the screen's state and actions here
						    (GhostRowContext), so the transcript's other cells keep theirs. */}
						<GhostRowContext.Provider value={ghostRowHost}>
							<FlatList
								ref={timeline}
								// Where the transcript rests depends on its viewport and the
								// bar, so it shows once both have laid out and the opening has
								// landed, and never draws a frame at a place it then leaves.
								style={{ opacity: listLaidOut && !openingHidden ? 1 : 0 }}
								onLayout={(event) => {
									readerViewportHeight.current = event.nativeEvent.layout.height;
									setLayoutRevision((revision) => revision + 1);
									// The viewport changed (the keyboard, a dock): while following,
									// the end stays in view.
									if (follow.state.current.following)
										(timeline.current?.getScrollResponder() as ScrollViewInstance | null)?.scrollToEnd({
											animated: false,
										});
								}}
								data={listRows}
								// Cells re-render only for a new renderItem or new rows, and
								// renderItem changes with everything a row reads (the live run
								// included): a screen render that changes nothing a row reads
								// (typing in the composer, which a ghost row reads by context)
								// leaves them alone, where FlatList otherwise rebuilds its
								// renderer, and so every visible cell, on every render (#3247).
								strictMode
								CellRendererComponent={readerCellRenderer}
								// A row keeps its reader key when history records it, so the
								// list keeps its cell (a streamed reply's wire id changes).
								keyExtractor={sessionListKey}
								renderItem={renderItem}
								// The end keeps a fixed room for what floats over it (spec 8.3),
								// so Next never sits on the last line and nothing coming or
								// going there moves the list.
								contentContainerStyle={{
									// A short transcript rests just above the composer (spec 8.5):
									// it fills the viewport above the bar's inset, so at rest it is
									// at its end with nothing under the bar. The viewport is a ref;
									// its onLayout bumps layoutRevision, which renders this again.
									minHeight: listContentMinHeight(readerViewportHeight.current, listUnderBar),
									justifyContent: "flex-end",
									paddingHorizontal: TRANSCRIPT_GUTTER_PT,
									paddingTop: 16 + reservedTop,
									paddingBottom: listUnderBar.endPadding + transcriptEnd,
								}}
								contentInset={listUnderBar.contentInset}
								// Dragging the transcript lowers the keyboard: following the finger
								// as in Messages on iOS, and at the drag's start on Android, which
								// has no interactive dismissal.
								keyboardDismissMode={Platform.OS === "ios" ? "interactive" : "on-drag"}
								scrollIndicatorInsets={listUnderBar.scrollIndicatorInsets}
								// Older history loading above never moves what you read.
								maintainVisibleContentPosition={{ minIndexForVisible: 0 }}
								onContentSizeChange={(_width, height) => {
									readerContentHeight.current = height;
									restoreAfterLayout();
									if (follow.state.current.following)
										(timeline.current?.getScrollResponder() as ScrollViewInstance | null)?.scrollToEnd({
											animated: false,
										});
								}}
								scrollEventThrottle={100}
								onScroll={(event) => {
									const y = event.nativeEvent.contentOffset.y;
									listOffset.current = y;
									findLandingUnseen.current = false;
									headerHiding.onScroll(y, follow.state.current.touch !== "none");
									if (!focused) return;
									const end = atEnd(event.nativeEvent);
									if (end) turnsSeen.current = latestSettledTurn(conversation) ?? turnsSeen.current;
									follow.dispatch({ type: "scroll", atEnd: end, keys: () => new Set(timelineRows.map(readerKey)) });
									settleAtEnd(end && follow.state.current.touch === "none");
									if (captureSuppressed.current) return;
									// Older history loads as you near the top (spec 8.2) once you
									// move the list. With no finger on it, and the app neither
									// following the end nor restoring (which returns above), the
									// list moved for an assistive scroll. The drag and coast events
									// check too, since a short flick or an overscroll may report no
									// scroll between them.
									if (follow.state.current.touch === "none" && !follow.state.current.following)
										follow.dispatch({ type: "assistiveScroll" });
									if (!follow.state.current.following) pageOlderNear(y);
									const visible = readerAnchorRow(timelineRows, readerMeasurements.current, y);
									if (visible) {
										readerAnchor.current = captureReaderAnchor(
											route.params.hubId,
											route.params.ref,
											visible,
											y,
											[...readerMeasurements.current.values()],
											Date.now(),
											bindingInstance,
											turnsSeen.current,
										);
										const anchor = readerAnchor.current;
										const measurement = readerMeasurements.current.get(readerKey(visible));
										// Where you scrolled is where the anchor is, so there is nothing
										// to restore until the anchor changes or its row reflows. The
										// trade-off: every scroll re-captures the anchor and so arms a
										// restore only for that exact row; one that reflows (a text-size
										// change) restores, one whose y merely moves never does.
										if (anchor && measurement)
											appliedReaderRestore.current = {
												key: measurement.key,
												height: measurement.height,
												offset: y,
												clamped: false,
											};
									}
								}}
								onScrollBeginDrag={(event) => {
									// A finger on the list while it opens: show it where it is.
									landOpening();
									follow.dispatch({ type: "dragBegin" });
									pageOlderNear(event?.nativeEvent.contentOffset.y);
									captureSuppressed.current = false;
									if (restoreFrame.current !== null) cancelAnimationFrame(restoreFrame.current);
									restoreFrame.current = null;
								}}
								// Letting go at the end, or a flick settling there, follows it
								// again (spec 8.2); a row landing mid-drag never moves the list
								// under the finger.
								onScrollEndDrag={(event) => {
									follow.dispatch({ type: "dragEnd", atEnd: atEnd(event.nativeEvent) });
									settleAtEnd(atEnd(event.nativeEvent));
									pageOlderNear(event.nativeEvent.contentOffset.y);
									readerPositions.save(readerAnchor.current);
									setLayoutRevision((revision) => revision + 1);
								}}
								onMomentumScrollBegin={(event) => {
									follow.dispatch({ type: "momentumBegin" });
									pageOlderNear(event?.nativeEvent.contentOffset.y);
								}}
								onMomentumScrollEnd={(event) => {
									follow.dispatch({ type: "momentumEnd", atEnd: atEnd(event.nativeEvent) });
									settleAtEnd(atEnd(event.nativeEvent));
									pageOlderNear(event.nativeEvent.contentOffset.y);
									readerPositions.save(readerAnchor.current);
									setLayoutRevision((revision) => revision + 1);
								}}
								onScrollToIndexFailed={({ index, averageItemLength }) => {
									// A match beyond the measured rows: move near it, so the
									// rows on the way render, then try again.
									if (findJumping.current) {
										const progress = furthestMeasuredRowBeforeTarget(timelineRows, index, [
											...readerMeasurements.current.values(),
										]);
										if (!findAttempts.current.retryUnmeasured(progress)) return;
										timeline.current?.scrollToOffset({
											offset: index * Math.max(1, averageItemLength),
											animated: false,
										});
										findRetryFrame.current = requestAnimationFrame(retryFindMatch);
										return;
									}
									const anchor = readerAnchor.current;
									const targetIndex = anchor ? resolveReaderAnchor(anchor, timelineRows) : null;
									if (targetIndex !== null && readerMeasurements.current.has(readerKey(timelineRows[targetIndex])))
										return;
									const measurementProgress =
										targetIndex === null
											? -1
											: furthestMeasuredRowBeforeTarget(timelineRows, targetIndex, [
													...readerMeasurements.current.values(),
												]);
									if (!readerRestoreAttempts.current.retryUnmeasured(measurementProgress)) return;
									appliedReaderRestore.current = null;
									restoreFrame.current = requestAnimationFrame(() => {
										restoreFrame.current = null;
										const anchor = readerAnchor.current;
										if (!anchor || follow.state.current.touch !== "none") return;
										captureSuppressed.current = true;
										timeline.current?.scrollToOffset({
											offset: Math.max(0, index * Math.max(1, averageItemLength) + anchor.withinItemOffset),
											animated: false,
										});
									});
								}}
								keyboardShouldPersistTaps="handled"
								ListHeaderComponent={
									<View style={{ gap: 12, paddingBottom: 16 }}>
										{readFailures >= 3 ? (
											<Text
												testID="session-read-retrying"
												style={{
													fontSize: 13,
													lineHeight: 18,
													color: colors.palette.inkLow,
												}}
											>
												Couldn't load this session. Trying again on its own.
											</Text>
										) : null}
										{/* A failed read says so above, once, and retries on its own. */}
										<ErrorMessage message={snapshot.status === "error" ? null : snapshot.error} />
										{/* A subagent's bar already says what you can do instead. */}
										{connected &&
										permitted &&
										!subagentBar &&
										!permitted.send &&
										!permitted.steer &&
										!permitted.queue ? (
											<View testID="sending-unavailable">
												<Copy muted>Sending is unavailable for this session.</Copy>
											</View>
										) : null}
										{/* Until the conversation first loads, three quiet blocks stand
										    in for it, above any ghost already waiting. A loaded
										    conversation with no rows shows nothing: the composer's
										    placeholder invites. */}
										{conversation ? null : <TranscriptSkeleton />}
									</View>
								}
							/>
						</GhostRowContext.Provider>
						<SessionHeader
							glassTop={navGlass ? headerHeight : undefined}
							onLayout={(event) => setSessionHeader({ height: event.nativeEvent.layout.height, onGlass: navGlass })}
							status={connectionText}
							chips={chips}
							find={
								find ? (
									<FindBar
										query={find.query}
										label={
											find.exhausted ? "No older matches" : find.query.trim() ? matchLabel(findHits, findCurrent) : ""
										}
										searchingOlder={
											find.seeking &&
											!olderHistory.permanent &&
											(olderHistory.pending ||
												snapshot.loadingOlder ||
												!connected ||
												!service ||
												(findHits.length === 0 && olderPage !== null))
										}
										error={find.seeking && olderHistory.permanent ? errorText(olderHistory.error) : undefined}
										settled={!find.seeking}
										exhausted={find.exhausted}
										matches={find.query.trim() ? matchPosition(findHits, findCurrent) : null}
										onQuery={(query) => setFind(newFind(query))}
										onStep={stepFind}
										onDone={() => {
											cancelFind();
											Keyboard.dismiss();
											setFind(null);
										}}
										onGlass={navGlass}
									/>
								) : undefined
							}
							hidden={headerHiding.hidden}
							composerFocus={composerFocus}
							onChip={openChip}
							notes={
								notesPreview ? (
									<NotesBar
										onGlass={navGlass}
										preview={notesPreview}
										onPress={() => {
											Keyboard.dismiss();
											// Showing your note, the editor opens with the caret at its end.
											navigation.navigate("NotesSheet", {
												hubId: route.params.hubId,
												ref: route.params.ref,
												focusEditor: notesPreview.glyph === "person",
											});
										}}
									/>
								) : undefined
							}
						/>
						<FloatingStack
							toast={toaster.toast ? <Toast toast={toaster.toast} dismiss={toaster.dismiss} /> : null}
							next={
								nextTarget ? (
									<NextCapsule target={nextTarget} onOpen={() => openNext(nextTarget)} onHold={chooseNext} />
								) : null
							}
							pill={newCount > 0 ? <NewContentPill count={newCount} onPress={jumpToLive} /> : null}
							barHeight={barHeight}
							composerFocus={composerFocus}
							onRoom={noteFloatingRoom}
						/>
					</View>
					{/* The bottom bar (spec 8.1): the tray or a dock and the composer,
					    over the transcript's end so the transcript runs under its glass,
					    and never taller than four fifths of its room. */}
					<BarFrame
						testID="session-bottom-bar"
						style={{
							position: "absolute",
							left: 0,
							right: 0,
							bottom: 0,
							maxHeight:
								bottomBarRoom.height === null
									? (`${BAR_MAX_SHARE * 100}%` as const)
									: bottomBarRoom.height * BAR_MAX_SHARE,
							paddingTop: 8,
						}}
						onLayout={bottomBar.onLayout}
					>
						{activeProfile && conversation ? (
							<VoiceControls
								target={{
									hub: activeProfile,
									ref: route.params.ref,
									instanceId: conversation.instanceId ?? "",
									manager: conversation.manager === true,
									voiceAvailable:
										client?.initializeResult?.features != null &&
										"voice" in client.initializeResult.features &&
										client.initializeResult.features.voice === true,
									// A hub that stamps voiceArm says which sessions can arm;
									// an older hub keeps the earlier behavior.
									armable:
										client?.initializeResult?.features?.voiceArmV1 === true
											? conversation.capabilities?.voiceArm === true
											: true,
								}}
							/>
						) : null}
						<ScrollView
							style={{ ...shrinkingScroller, marginBottom: 4 }}
							contentContainerStyle={{ gap: 4, paddingHorizontal: 12 }}
							keyboardShouldPersistTaps="handled"
							nestedScrollEnabled
						>
							{composerShown ? null : composerErrors}
							<View style={{ flexDirection: "row", flexWrap: "wrap", gap: 4 }}>
								{controlsState?.error &&
								(controlsState.lastAction === "changeModel" ||
									controlsState.lastAction === "setVisionModel" ||
									controlsState.lastAction === "setReasoningEffort") ? (
									<Button
										text
										quiet
										label="Review settings error"
										onPress={() => openModelSheet(controlsState.lastAction === "setVisionModel" ? "vision" : "model")}
									/>
								) : null}
							</View>
						</ScrollView>
						{/* Only the dock's slot gives up height, so a dock taller than the
						    room left scrolls its body and keeps its answer controls on
						    screen (spec 8.4); the tray and the composer keep theirs. */}
						<View style={{ flexShrink: 1 }}>
							{acpPermission && (
								<ACPPermissionDock
									key={`${route.params.ref}:${acpPermission.requestId}`}
									card={acpPermission}
									decide={
										connected && client
											? (optionId) =>
													client.request("evener/acp/permission/resolve", {
														ref: route.params.ref,
														requestId: acpPermission.requestId,
														optionId,
													})
											: null
									}
								/>
							)}
							{bottom.dock === "approval" && approval ? (
								<ApprovalDock
									// A new approval starts with nothing decided.
									key={approval.escalationId}
									request={approval}
									// Null while the hub is away: the dock still says what
									// waits, without Allow or Deny.
									controls={approvalControls}
									waiting={(conversation?.pendingEscalations.length ?? 1) - 1}
									onDecided={(allowed) => {
										if (allowed) haptic("success");
										toaster.show({
											text: allowed ? "Allowed once" : "Denied",
											kind: allowed ? "approval:allowed" : "approval:denied",
										});
									}}
								/>
							) : null}
							{(bottom.dock === "question" || bottom.dock === "foldedQuestion") && questionBatch ? (
								<QuestionDock
									questions={questionBatch.questions}
									draft={questionDraft}
									ready={
										(ready || offlineAdmits) &&
										!!permitted?.send &&
										draft.loaded &&
										!draft.error &&
										unconfirmedSend === null
									}
									waitsForConnection={!connected}
									sending={draft.submitting || questionBatch.sending}
									folded={bottom.dock === "foldedQuestion"}
									onFold={setQuestionFolded}
									onOtherAnswer={() => {
										setComposerBack(true);
										requestAnimationFrame(() => composerInput.current?.focus());
									}}
									onSend={(selections) => {
										void sendAnswers(questionBatch, composeQuestionAnswers(questionBatch.questions, selections));
									}}
									error={answerError}
									composerFocus={composerFocus}
									fileContext={fileContext}
								/>
							) : null}
						</View>
						{subagentOf ? (
							<SubagentPanel
								hubId={route.params.hubId}
								ref={route.params.ref}
								coordinator={subagentOf}
								inFront={focused}
								barShown={subagentBar}
								showToast={showSubagentToast}
								onRow={setSubagentRow}
								onTreeThread={setCoordinatorThread}
								navigation={navigation as never}
							/>
						) : null}
						{composerShown ? (
							<Composer
								value={draft.record.draft}
								editable={canCompose && draft.loaded}
								mayRest={draftMayRest}
								onChangeText={(text) => {
									// Native drafts use "/" as a shortcut. ACP drafts keep it as text.
									if (!foreignHarness && text === "/" && draft.record.draft === "" && commandsHost) {
										openCommands();
										return;
									}
									document.edit(text);
								}}
								inputRef={composerInput}
								focus={composerFocus}
								placeholder={composerPlaceholder(onlineAction, answering)}
								// Under an open dock, whose own button reads "Send answer",
								// this Send says it sends what you typed.
								sendLabel={bottom.dock === "question" ? "Send your answer" : composerSendLabel}
								sendEnabled={sendEnabled}
								// While the turn runs and the field is empty, Stop takes
								// Send's slot: it can act only from a reachable hub (spec
								// 8.5), and a stop already in flight disables it. An image
								// attachment keeps Send: an image-only draft is a message.
								// The screen owns the whole emptiness test, since only it
								// sees the images as well as the text.
								stop={
									showStop
										? {
												onStop: () => {
													void stop();
												},
												disabled: stopping || pending,
											}
										: undefined
								}
								onSend={() => {
									void send();
								}}
								onPhotoLibrary={acceptsAttachments ? () => choosePhoto("library") : undefined}
								onCamera={acceptsAttachments ? () => choosePhoto("camera") : undefined}
								onCommands={canCompose && commandsHost ? openCommands : undefined}
								settings={bottom.modelChip ? composerSettings : null}
								above={
									<>
										{composerErrors}
										<ImageAttachments document={document} selection={imageSelection} />
										{unsupportedImages && (
											<ErrorMessage message="This harness accepts only text. Remove the photos to send your draft." />
										)}
										<ErrorMessage message={imageState.error} />
									</>
								}
							/>
						) : conversation?.status.type === "restartRequired" ? (
							<SessionNotice
								kind="restartNeeded"
								busy={restart.busy || controlsState?.pending === "forceStop"}
								disabled={!controls}
								error={restart.error}
								onPress={() => void restart.restart()}
							/>
						) : reconnectHarness ? (
							<>
								<SessionNotice
									kind="reconnectHarness"
									busy={controlsState?.pending === "resume"}
									disabled={!controls || !connected || !!controlsState?.pending}
									error={controlsState?.lastAction === "resume" ? controlsState.error : null}
									onPress={() => void controls?.resume()}
								/>
								{controlsState?.lastAction === "resume" && controlsState.harnessDiagnostic ? (
									<HarnessDiagnosticDetails
										key="resume-failure"
										diagnostic={controlsState.harnessDiagnostic.diagnostic}
										text={controlsState.harnessDiagnostic.text}
										testID="resume-harness-diagnostic"
									/>
								) : (
									savedHarnessFailure
								)}
							</>
						) : harnessFailure ? (
							<>
								<SessionNotice kind="harnessFailed" busy={false} text={harnessFailure} />
								{savedHarnessFailure}
							</>
						) : null}
					</BarFrame>
				</View>
			</KeyboardAvoidingView>
		</SafeAreaView>
	);
}
