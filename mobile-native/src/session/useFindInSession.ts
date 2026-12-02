import { type RefObject, useCallback, useEffect, useLayoutEffect, useMemo, useRef } from "react";
import type { FlatList } from "react-native";
import type { MobileConversation } from "../projectedRows";
import { type ReaderMeasurement, ReaderRestoreAttempts, readerKey } from "../readerPosition";
import { atEnd, type useLiveEndFollow } from "./liveEndFollow";
import {
	type FindMatchTarget,
	type FindState,
	findMatchTargets,
	openDisclosuresForFindMatch,
	selectedTargetIndex,
	stepMatch,
} from "./findInSession";
import type { TimelineRow } from "../timeline";

/** What Find reads from its screen: the list and its reading position, the
 * connection and the store's older-history paging. */
export interface FindInSessionInputs {
	hubId?: string;
	sessionRef?: string;
	find: FindState | null;
	setFind(find: FindState | null): void;
	timelineRows: readonly TimelineRow[];
	answersByRow: ReadonlyMap<string, string>;
	answerStandIns: ReadonlyMap<string, string>;
	conversation: MobileConversation | null;
	focused: boolean;
	status: string;
	loadingOlder: boolean;
	olderPage: string | null;
	service: unknown;
	connected: boolean;
	olderHistory: { permanent: boolean };
	isCurrentReader(): boolean;
	findOlder(): void;
	follow: ReturnType<typeof useLiveEndFollow>;
	timeline: RefObject<FlatList | null>;
	/** The list's measured cells, which place a group's entries in the content. */
	readerMeasurements: RefObject<Map<string, ReaderMeasurement>>;
	listOffset: RefObject<number>;
	readerContentHeight: RefObject<number>;
	readerViewportHeight: RefObject<number>;
	listUnderBar: { contentInset?: Parameters<typeof atEnd>[0]["contentInset"] };
	captureSuppressed: RefObject<boolean>;
}

/** Find in session (ruling 29): the matches among the loaded rows, stepping
 * between them, seeking older history when none is left, and bringing the
 * current match into view. */
export function useFindInSession({
	hubId = "",
	sessionRef = "",
	find,
	setFind,
	timelineRows,
	answersByRow,
	answerStandIns,
	conversation,
	focused,
	status,
	loadingOlder,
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
}: FindInSessionInputs) {
	const findQuery = find?.query ?? "";
	const matchTargets = useMemo(
		() => findMatchTargets(timelineRows, findQuery, conversation?.delegates, answersByRow),
		[timelineRows, findQuery, conversation?.delegates, answersByRow],
	);
	const findHits = useMemo(() => matchTargets.map((_, index) => index), [matchTargets]);
	// A selected row the transcript stopped showing hands its place to the
	// question row whose recap now carries it (hideAnswerMessages' stand-in):
	// the answer is still on screen, so the selection must not evaporate and
	// send Find paging past the match it was showing.
	const selectedKey = find?.key ?? null;
	const findCurrent = selectedTargetIndex(timelineRows, matchTargets, selectedKey, answerStandIns);
	const activeTarget = findCurrent === null ? null : (matchTargets[findCurrent] ?? null);
	// The wash lands on the match itself: the row, or the entry inside a
	// details group that the target names.
	const findKey = activeTarget?.key ?? null;
	const activeRowIndex = activeTarget?.rowIndex ?? null;
	const findRowKey = activeRowIndex === null ? null : readerKey(timelineRows[activeRowIndex]);
	function stepFind(direction: 1 | -1) {
		if (!find) return;
		const next = stepMatch(findHits, findCurrent, direction);
		const target = next === null ? undefined : matchTargets[next];
		if (target)
			setFind({
				...find,
				key: target.key,
				seeking: false,
				exhausted: false,
			});
		// Nothing older is loaded: look in older history.
		else if (direction === -1) setFind({ ...find, seeking: true, exhausted: false });
	}
	// While seeking, find the newest match older than the current one (or
	// the newest of all), loading one older page at a time until a match
	// appears or history ends.
	useEffect(() => {
		if (!isCurrentReader() || !find?.seeking || !focused || status !== "open" || !conversation) return;
		// A resumed search first reloads its saved boundary; newer matches
		// in the fresh window have already been searched.
		// The saved key, not the remapped one: a stand-in resolves to a row we
		// have, while a saved key naming nothing here means the boundary is not
		// loaded yet, which is the case this branch reloads.
		const next = find.key !== null && findCurrent === null ? null : stepMatch(findHits, findCurrent, -1);
		const target = next === null ? undefined : matchTargets[next];
		if (target) {
			setFind({ ...find, key: target.key, seeking: false });
			return;
		}
		if (loadingOlder) return;
		const pageKey = olderPage;
		if (!pageKey) {
			// Stepped past the oldest match: say so. With none at all, the
			// label already reads "No matches".
			setFind({ ...find, seeking: false, exhausted: findHits.length > 0 });
			return;
		}
		// Failure or disconnection leaves the search incomplete. Demand resumes
		// when this reader is active, without another Find step.
		if (!service || !connected || olderHistory.permanent) return;
		// Paging older history reads away from the live end, so new rows stop
		// pulling the list down while find looks.
		if (follow.state.current.following) {
			findLeftTheEnd.current = true;
			follow.dispatch({ type: "unfollow" });
		}
		findOlder();
	});
	// A search that ends with no match, or find closing, gives the end back to
	// a list find unfollowed, when the list is still there. A jump to a match
	// is reading, and keeps it.
	const findLeftTheEnd = useRef(false);
	useEffect(() => {
		if (!findLeftTheEnd.current || (find !== null && (find.seeking || find.key !== null))) return;
		findLeftTheEnd.current = false;
		const stillAtEnd = atEnd({
			contentOffset: { y: listOffset.current },
			contentSize: { height: readerContentHeight.current },
			layoutMeasurement: { height: readerViewportHeight.current },
			contentInset: listUnderBar.contentInset,
		});
		if (stillAtEnd) follow.dispatch({ type: "follow" });
	});
	// The current match comes into view, 30% down the list. A row the list
	// hasn't measured fails the jump (onScrollToIndexFailed, while
	// findJumping holds); the list then moves near it and tries again, for as
	// long as each try measures rows closer to it, as the reader's restore
	// does (ReaderRestoreAttempts.retryUnmeasured). A retry belongs to the
	// match it started for: a new match or closing find cancels it, and it
	// finds its row again when it runs, since older pages may have prepended.
	const findJumping = useRef(false);
	const findAttempts = useRef(new ReaderRestoreAttempts());
	const findRetryFrame = useRef<number | null>(null);
	const findKeyNow = useRef<string | null>(null);
	const activeTargetNow = useRef<FindMatchTarget | null>(null);
	useLayoutEffect(() => {
		findKeyNow.current = findKey;
		activeTargetNow.current = activeTarget;
	});
	// Each `details` entry's measured distance from the top of its group's
	// cell. The entry's own layout is reported by the screen that renders it;
	// until it arrives, a jump lands on the group and this measures the rest.
	const entryOffsets = useRef(new Map<string, number>());
	// The entry the jump has already landed on. Later layout of that group
	// (a wake above it opening) moves the entry, and the reader's stay there
	// wins over following it.
	const findEntryLanded = useRef<string | null>(null);
	// The jump's own scroll has not been reported yet. A reader restore queued
	// by the group's re-layout would otherwise run against the anchor from
	// before the jump and pull the list back off the match.
	const findLandingUnseen = useRef(false);
	function cancelFindRetry() {
		if (findRetryFrame.current !== null) cancelAnimationFrame(findRetryFrame.current);
		findRetryFrame.current = null;
	}
	function retryFindMatch() {
		findRetryFrame.current = null;
		const target = activeTargetNow.current;
		if (target === null || findEntryLanded.current === target.key) return;
		// Rows can prepend between the frame and now, so the latest render's
		// target carries the row it resolves to today.
		scrollToFindMatchNow.current(target);
	}
	function scrollToFindMatch(target: FindMatchTarget) {
		findLeftTheEnd.current = false;
		follow.dispatch({ type: "unfollow" });
		// The reading position follows the jump, so nothing pulls the list back.
		captureSuppressed.current = false;
		findJumping.current = true;
		const cell = readerMeasurements.current.get(readerKey(timelineRows[target.rowIndex]));
		const entryOffset = target.entry === undefined ? undefined : entryOffsets.current.get(target.key);
		if (cell !== undefined && entryOffset !== undefined) {
			// A group taller than the viewport: land on the entry, not the
			// group, where the index jump would put a row: a third of the way
			// down the viewport, clear of the header.
			const desired = cell.y + entryOffset - readerViewportHeight.current * 0.3;
			timeline.current?.scrollToOffset({ offset: Math.max(0, desired), animated: true });
			findEntryLanded.current = target.key;
			findLandingUnseen.current = true;
		} else {
			timeline.current?.scrollToIndex({ index: target.rowIndex, viewPosition: 0.3, animated: true });
		}
		findJumping.current = false;
	}
	const scrollToFindMatchNow = useRef(scrollToFindMatch);
	useLayoutEffect(() => {
		scrollToFindMatchNow.current = scrollToFindMatch;
	});
	// A group entry reports where it laid out. When it is the current match,
	// the jump that started before it measured lands on the entry now.
	const noteEntryOffset = useCallback((entryKey: string, offset: number | null, forgetLanding = false) => {
		if (offset === null) {
			entryOffsets.current.delete(entryKey);
			if (forgetLanding && findEntryLanded.current === entryKey) findEntryLanded.current = null;
			return;
		}
		const previous = entryOffsets.current.get(entryKey);
		entryOffsets.current.set(entryKey, offset);
		if (previous === offset || entryKey !== findKeyNow.current) return;
		if (findEntryLanded.current === entryKey) return;
		const target = activeTargetNow.current;
		if (target !== null && target.key === entryKey) scrollToFindMatchNow.current(target);
	}, []);
	const activeTargetKey = activeTarget?.key ?? null;
	// biome-ignore lint/correctness/useExhaustiveDependencies: only a new current match scrolls; rows prepending above it keep it in view.
	useEffect(() => {
		cancelFindRetry();
		findAttempts.current.reset();
		findEntryLanded.current = null;
		findLandingUnseen.current = false;
		if (activeTarget !== null) scrollToFindMatch(activeTarget);
		return cancelFindRetry;
	}, [activeTargetKey]);
	useEffect(() => {
		if (activeTarget === null) return;
		openDisclosuresForFindMatch(
			hubId,
			sessionRef,
			timelineRows[activeTarget.rowIndex],
			findQuery,
			conversation?.delegates,
			answersByRow,
			activeTarget.entry,
		);
	}, [activeTarget, answersByRow, conversation?.delegates, findQuery, hubId, sessionRef, timelineRows]);
	return {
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
	};
}
