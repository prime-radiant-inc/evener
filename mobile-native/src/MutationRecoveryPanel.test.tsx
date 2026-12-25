// The recovery-panel contract: the surface that enumerates one exact
// composite target's durable recovery rows (the landed slice-3 projection),
// offers a restore of a rejected row's text and an exact-target discard of a
// single row. The projection, the action gate and the discard wrapper are
// pure; the rows show as ghosts at the transcript's end (session/ghosts.ts and
// session/GhostRows.test.tsx), and the failure line renders through the
// shared native testkit so a green run is proof about the real component.

import { act } from "react-test-renderer";
import { expect, it, onTestFinished, vi } from "vitest";
import type {
	MutationAttachmentRef,
	MutationPersistenceSnapshot,
	MutationRecoveryRecord,
} from "@evener/appwire-client/state/mutation";
import { TABLES } from "./mutationOutboxStorage";
import { NativeMutationRuntime } from "./nativeMutationRuntime";
import {
	discardRecoveredMutation,
	nativeMutationRecoveryActions,
	projectNativeMutationRecovery,
	recordCarriesAttachments,
	recoveredComposerText,
	RecoveryFailure,
	recoveryFailureMessage,
	type RecoveryPanelSurface,
	useRecoveryPanel,
} from "./MutationRecoveryPanel";
import { render, renderedText, renderHook, settle } from "./renderNative.testkit";
import { ghosts } from "./session/ghosts";
import type { SqliteSync } from "./sqliteSync";
import { openSqliteSyncDouble } from "./sqliteSync.testkit";
import type { NativeMutationRecoveryRuntime } from "./useNativeMutationRecovery";

vi.mock("react-native", async () => (await import("./renderNative.testkit")).nativeModuleMock());
// The consumer hook module reaches the runtime's native edges at import time;
// the tests never acquire a real runtime (they inject `acquire`), so inert
// mocks are enough to make the module load.
vi.mock("expo-sqlite", () => ({ openDatabaseSync: vi.fn() }));
it("recovers an actual SQLite read failure through offline Retry", async () => {
	const opened = openSqliteSyncDouble();
	let failReads = true;
	const port: SqliteSync = {
		execSync: (sql) => opened.port.execSync(sql),
		runSync: (sql, ...params) => opened.port.runSync(sql, ...params),
		getFirstSync: (sql, ...params) => opened.port.getFirstSync(sql, ...params),
		getAllSync: (sql, ...params) => {
			if (failReads && sql.includes(`FROM ${TABLES.recovery}`)) throw new Error("read failed");
			return opened.port.getAllSync(sql, ...params);
		},
	};
	const runtime = new NativeMutationRuntime(port, { createMutationId: () => "sqlite-row" });
	const { result } = renderHook(() => useRecoveryPanel({ hubId: "hub-a", targetRef: "ref-a", acquire: () => runtime }));
	await settle();
	expect(result.current.failed).toBe(true);
	expect(result.current.snapshot).toBeNull();

	failReads = false;
	act(() => result.current.retry());
	await settle();
	expect(result.current.failed).toBe(false);
	expect(result.current.snapshot?.recovery).toEqual([]);
	opened.database?.close();
});

const TARGET_A = JSON.stringify(["hub-a", "ref-a"]);
const TARGET_B = JSON.stringify(["hub-b", "ref-b"]);

function recovery(
	targetRef: string,
	clientMutationId: string,
	intentSequence: number,
	kind: "rejected" | "orphaned",
	extra: Partial<MutationRecoveryRecord<MutationAttachmentRef>> = {},
): MutationRecoveryRecord<MutationAttachmentRef> {
	return {
		version: 1,
		clientMutationId,
		targetRef,
		threadId: "thread",
		method: "turn/start",
		payload: { input: [{ type: "text", text: clientMutationId }] },
		attachments: [],
		optimisticDisplay: {},
		intentSequence,
		createdAt: intentSequence,
		state: "blockedUnknown",
		composerText: clientMutationId,
		recoveryKind: kind,
		...extra,
	};
}

function snapshot(
	records: MutationRecoveryRecord<MutationAttachmentRef>[],
): MutationPersistenceSnapshot<MutationAttachmentRef> {
	return { outbox: [], optimistic: [], recovery: records };
}

// The rows the surface's read shows for its own target, as the screen
// projects them.
function recoveryRowCount(surface: RecoveryPanelSurface): number {
	return projectNativeMutationRecovery(surface.targetKey, surface.snapshot).length;
}

it("ties a refused promotion to its queue entry only while the record holds none of the person's own text", () => {
	const promotion = (id: string, extra: Partial<MutationRecoveryRecord<MutationAttachmentRef>> = {}) =>
		recovery(TARGET_A, id, 1, "rejected", {
			method: "turn/promoteQueuedAsSteer",
			payload: { expectedEntryId: "queue_1" },
			composerText: undefined,
			...extra,
		});
	const rows = projectNativeMutationRecovery(
		TARGET_A,
		snapshot([
			promotion("a-refused"),
			promotion("b-edited", { compositionRevision: 1 }),
			promotion("c-in-composer", { recoveryKind: "editing" }),
			promotion("d-session-gone", { recoveryKind: "orphaned" }),
			promotion("e-other-method", { method: "turn/cancelQueued" }),
		]),
	);
	expect(rows.map((row) => row.promotedEntryId)).toEqual(["queue_1", undefined, undefined, undefined, undefined]);
});

it("projects only the exact target's recovery rows, in intent order", () => {
	const rows = projectNativeMutationRecovery(
		TARGET_A,
		snapshot([
			recovery(TARGET_A, "second", 2, "orphaned"),
			recovery(TARGET_B, "other", 1, "rejected"),
			recovery(TARGET_A, "first", 1, "rejected"),
		]),
	);

	expect(rows.map((row) => row.clientMutationId)).toEqual(["first", "second"]);
	expect(rows.map((row) => row.targetKey)).toEqual([TARGET_A, TARGET_A]);
	expect(rows.map((row) => row.status)).toEqual(["rejected", "orphaned"]);
});

it("offers restore for a refused or orphaned record whose text can come back", () => {
	const eligible = recovery(TARGET_A, "eligible", 1, "rejected");
	expect(nativeMutationRecoveryActions(eligible)).toEqual(["restore", "discard"]);
	// No text a restore could write.
	expect(
		nativeMutationRecoveryActions(
			recovery(TARGET_A, "no-text", 1, "rejected", {
				composerText: undefined,
				payload: { input: [] },
			}),
		),
	).toEqual(["discard"]);
	// An attachment a text-only restore would silently drop.
	expect(
		nativeMutationRecoveryActions(
			recovery(TARGET_A, "image", 1, "rejected", {
				payload: {
					input: [{ type: "image", mediaType: "image/png", data: "AQID" }],
				},
			}),
		),
	).toEqual(["discard"]);
	// Its session is gone, so the text can go elsewhere.
	expect(nativeMutationRecoveryActions(recovery(TARGET_A, "orphan", 1, "orphaned"))).toEqual(["restore", "discard"]);
});

it("carries restoreOffered from the record alone, and the row's actions agree with it", () => {
	const rows = projectNativeMutationRecovery(TARGET_A, snapshot([recovery(TARGET_A, "rejected", 1, "rejected")]));
	// The record offers Restore, so the row reports restoreOffered and carries
	// the restore action. Whether the composer can take it right now is the
	// ghost's canEdit, decided at render time, not a projection input.
	expect(rows[0].restoreOffered).toBe(true);
	expect(rows[0].actions).toEqual(["restore", "discard"]);
});

it("keeps a refused Stop refused, whatever became of its earlier attempt", () => {
	const stop = recovery(TARGET_A, "stop", 1, "rejected", { method: "turn/interrupt", payload: {}, composerText: "" });
	const message = recovery(TARGET_A, "message", 2, "rejected");
	const rows = projectNativeMutationRecovery(TARGET_A, snapshot([stop, message]));
	expect(ghosts(null, [], null, rows, true).map((ghost) => ghost.state)).toEqual(["refused", "unconfirmed"]);
});

it("offers an ordinary eligible rejected record restore and discard", () => {
	const rows = projectNativeMutationRecovery(TARGET_A, snapshot([recovery(TARGET_A, "rejected", 1, "rejected")]));
	expect(rows[0].actions).toEqual(["restore", "discard"]);
});

it("never offers restore for a rejected interrupt, even when it somehow carries text", () => {
	const interrupt = recovery(TARGET_A, "interrupt", 1, "rejected", {
		method: "turn/interrupt",
		composerText: "stop",
	});
	expect(nativeMutationRecoveryActions(interrupt)).toEqual(["discard"]);
	const rows = projectNativeMutationRecovery(TARGET_A, snapshot([interrupt]));
	expect(rows[0].actions).toEqual(["discard"]);
});

it("reports the payload's text when a record carries no composer text", () => {
	expect(
		recoveredComposerText(
			recovery(TARGET_A, "no-composer", 1, "rejected", {
				composerText: undefined,
				payload: {
					input: [
						{ type: "text", text: "one" },
						{ type: "image", mediaType: "image/png", data: "AQID" },
						{ type: "text", text: "two" },
					],
				},
			}),
		),
	).toBe("one\ntwo");
});

it("discards exactly the row's clientMutationId through the target's own projection", async () => {
	const discard = vi.fn(async () => true);
	const projection = { targetKey: TARGET_A, discard };
	const row = projectNativeMutationRecovery(TARGET_A, snapshot([recovery(TARGET_A, "row-1", 1, "rejected")]))[0];

	expect(await discardRecoveredMutation(projection, row)).toBe(true);
	expect(discard).toHaveBeenCalledTimes(1);
	expect(discard).toHaveBeenCalledWith("row-1");
});

it("refuses to discard a row another target owns, so a discard is never blanket", async () => {
	const discard = vi.fn(async () => true);
	const foreign = projectNativeMutationRecovery(TARGET_B, snapshot([recovery(TARGET_B, "foreign", 1, "rejected")]))[0];

	expect(await discardRecoveredMutation({ targetKey: TARGET_A, discard }, foreign)).toBe(false);
	expect(discard).not.toHaveBeenCalled();
});

it("surfaces a read error with its own words", () => {
	const tree = render(<RecoveryFailure error={new Error("recovery table unavailable")} onRetry={() => {}} />);
	expect(renderedText(tree)).toContain("recovery table unavailable");
});

function fakeRuntime(overrides: Partial<NativeMutationRecoveryRuntime> = {}): NativeMutationRecoveryRuntime {
	return {
		read: async (targetKey) => ({
			outbox: [],
			optimistic: [],
			recovery: [recovery(targetKey, "row-1", 1, "rejected")],
		}),
		subscribeStorage: () => () => {},
		discardRecovery: async () => true,
		acceptsWrites: () => true,
		...overrides,
	};
}

it("counts no rows while the snapshot is empty and counts them when rows arrive", async () => {
	const targetKey = JSON.stringify(["hub-a", "ref-a"]);
	let rows: MutationRecoveryRecord<MutationAttachmentRef>[] = [];
	const runtime = fakeRuntime({
		read: async () => ({ outbox: [], optimistic: [], recovery: rows }),
	});
	const { result } = renderHook(() =>
		useRecoveryPanel({
			hubId: "hub-a",
			targetRef: "ref-a",
			acquire: () => runtime,
		}),
	);
	await settle();
	expect(recoveryRowCount(result.current)).toBe(0);

	rows = [recovery(targetKey, "row-1", 1, "rejected")];
	act(() => result.current.retry());
	await settle();
	expect(recoveryRowCount(result.current)).toBe(1);
});

it("surfaces a failed offline runtime acquisition and clears it on retry", async () => {
	let mode: "fail" | "ok" = "fail";
	const acquire = () => {
		if (mode === "fail") throw new Error("mutations db unavailable");
		return fakeRuntime();
	};
	const { result } = renderHook(() =>
		useRecoveryPanel({
			hubId: "hub-a",
			targetRef: "ref-a",
			acquire,
		}),
	);
	await settle();

	expect(result.current.error).toBeInstanceOf(Error);
	expect(result.current.failed).toBe(true);
	expect(recoveryFailureMessage(result.current.error)).toBe("mutations db unavailable");
	expect(recoveryRowCount(result.current)).toBe(0);

	mode = "ok";
	act(() => result.current.retry());
	await settle();

	expect(result.current.error).toBeNull();
	expect(result.current.failed).toBe(false);
	expect(recoveryRowCount(result.current)).toBe(1);
});

it("surfaces a rejected discard instead of leaving an unhandled rejection", async () => {
	const runtime = fakeRuntime({
		discardRecovery: async () => {
			throw new Error("discard failed");
		},
	});
	const { result } = renderHook(() =>
		useRecoveryPanel({
			hubId: "hub-a",
			targetRef: "ref-a",
			acquire: () => runtime,
		}),
	);
	await settle();
	const row = projectNativeMutationRecovery(result.current.targetKey, result.current.snapshot)[0];

	act(() => {
		result.current.discard(row);
	});
	await settle();

	expect(result.current.error).toBeInstanceOf(Error);
	expect(recoveryFailureMessage(result.current.error)).toBe("discard failed");
});

it("leaves no failure after a successful discard", async () => {
	const runtime = fakeRuntime();
	const { result } = renderHook(() =>
		useRecoveryPanel({
			hubId: "hub-a",
			targetRef: "ref-a",
			acquire: () => runtime,
		}),
	);
	await settle();
	const row = projectNativeMutationRecovery(result.current.targetKey, result.current.snapshot)[0];

	act(() => {
		result.current.discard(row);
	});
	await settle();

	expect(result.current.error).toBeNull();
});

it("offers a retry beside a surfaced error", () => {
	const onRetry = vi.fn();
	const tree = render(<RecoveryFailure error={new Error("read failed")} onRetry={onRetry} />);
	const retry = tree.root.findByProps({ accessibilityLabel: "Retry" });
	act(() => retry.props.onPress());
	expect(onRetry).toHaveBeenCalledOnce();
});

it("refreshes a failed read on retry", async () => {
	let failing = true;
	const runtime = fakeRuntime({
		read: async (targetKey) => {
			if (failing) throw new Error("read failed");
			return {
				outbox: [],
				optimistic: [],
				recovery: [recovery(targetKey, "row-1", 1, "rejected")],
			};
		},
	});
	const { result } = renderHook(() =>
		useRecoveryPanel({
			hubId: "hub-a",
			targetRef: "ref-a",
			acquire: () => runtime,
		}),
	);
	await settle();
	expect(result.current.error).toBeInstanceOf(Error);
	expect(result.current.failed).toBe(true);
	expect(recoveryRowCount(result.current)).toBe(0);

	failing = false;
	act(() => result.current.retry());
	await settle();

	expect(result.current.error).toBeNull();
	expect(recoveryRowCount(result.current)).toBe(1);
});

it("shows a failure with no rows, and its Retry is reachable", () => {
	const onRetry = vi.fn();
	const tree = render(<RecoveryFailure error={new Error("mutations db unavailable")} onRetry={onRetry} />);
	expect(renderedText(tree)).toContain("mutations db unavailable");
	const retry = tree.root.findByProps({ accessibilityLabel: "Retry" });
	act(() => retry.props.onPress());
	expect(onRetry).toHaveBeenCalledOnce();
});

it("treats a record with attachment metadata as carrying attachments even without a payload image item", () => {
	const record = recovery(TARGET_A, "meta-attachment", 1, "rejected", {
		composerText: "look [image 1]",
		attachments: [
			{
				presentationId: "presentation-1",
				marker: 1,
				name: "proof.png",
				mediaType: "image/png",
			},
		],
		payload: { input: [{ type: "text", text: "look [image 1]" }] },
	});
	expect(recordCarriesAttachments(record)).toBe(true);
	const rows = projectNativeMutationRecovery(TARGET_A, snapshot([record]));
	expect(rows[0].carriesAttachments).toBe(true);
	expect(rows[0].actions).toEqual(["discard"]);
});

it("withholds restore for a rejected record that carries an image, which the ghost explains", () => {
	const record = recovery(TARGET_A, "with-image", 1, "rejected", {
		payload: {
			input: [
				{ type: "text", text: "look [image 1]" },
				{
					type: "image",
					mediaType: "image/png",
					data: "AQID",
					name: "proof.png",
				},
			],
		},
		composerText: "look [image 1]",
	});
	expect(recordCarriesAttachments(record)).toBe(true);
	const rows = projectNativeMutationRecovery(TARGET_A, snapshot([record]));
	expect(rows[0].carriesAttachments).toBe(true);
	expect(rows[0].actions).toEqual(["discard"]);
});

it("clears an offline acquisition failure when Retry succeeds", async () => {
	let calls = 0;
	const runtime = fakeRuntime();
	const acquire = () => {
		calls += 1;
		if (calls === 1) throw new Error("mutations db unavailable");
		return runtime;
	};
	const { result } = renderHook(() =>
		useRecoveryPanel({
			hubId: "hub-a",
			targetRef: "ref-a",
			acquire,
		}),
	);
	await settle();
	expect(result.current.error).toBeInstanceOf(Error);

	act(() => result.current.retry());
	await settle();

	expect(result.current.error).toBeNull();
	expect(recoveryRowCount(result.current)).toBe(1);
});

it("clears an in-scope discard failure after a later successful discard", async () => {
	let fail = true;
	const runtime = fakeRuntime({
		discardRecovery: async () => {
			if (fail) throw new Error("discard failed");
			return true;
		},
	});
	const { result } = renderHook(() =>
		useRecoveryPanel({
			hubId: "hub-a",
			targetRef: "ref-a",
			acquire: () => runtime,
		}),
	);
	await settle();
	const row = projectNativeMutationRecovery(result.current.targetKey, result.current.snapshot)[0];
	act(() => {
		result.current.discard(row);
	});
	await settle();
	expect(result.current.error).toBeInstanceOf(Error);

	fail = false;
	act(() => {
		result.current.discard(row);
	});
	await settle();
	expect(result.current.error).toBeNull();
});

it("scopes a discard failure to its target, so switching targets shows the new target's rows", async () => {
	const runtime = fakeRuntime({
		discardRecovery: async () => {
			throw new Error("discard failed");
		},
	});
	let hubId = "hub-a";
	let targetRef = "ref-a";
	const { result, rerender } = renderHook(() =>
		useRecoveryPanel({
			hubId,
			targetRef,
			acquire: () => runtime,
		}),
	);
	await settle();
	const row = projectNativeMutationRecovery(result.current.targetKey, result.current.snapshot)[0];
	act(() => {
		result.current.discard(row);
	});
	await settle();
	expect(result.current.error).toBeInstanceOf(Error);

	hubId = "hub-b";
	targetRef = "ref-b";
	rerender();
	await settle();

	expect(result.current.error).toBeNull();
	expect(recoveryRowCount(result.current)).toBe(1);
});

it("withholds restore for an image input carried by path or metadata without inline data", () => {
	const record = recovery(TARGET_A, "path-image", 1, "rejected", {
		composerText: "look [image 1]",
		attachments: [],
		payload: {
			input: [
				{ type: "text", text: "look [image 1]" },
				{ type: "image", path: "file:///proof.png", mediaType: "image/png" },
			],
		},
	});
	expect(recordCarriesAttachments(record)).toBe(true);
	const rows = projectNativeMutationRecovery(TARGET_A, snapshot([record]));
	expect(rows[0].carriesAttachments).toBe(true);
	expect(rows[0].actions).toEqual(["discard"]);
});

it("does not resurface a stale acquisition failure after a target round-trip", async () => {
	const runtime = fakeRuntime();
	let targetRef = "ref-a";
	const acquire = () => {
		if (targetRef === "ref-a") throw new Error("mutations db unavailable");
		return runtime;
	};
	const { result, rerender } = renderHook(() =>
		useRecoveryPanel({
			hubId: "hub-a",
			targetRef,
			acquire,
		}),
	);
	await settle();
	expect(result.current.error).toBeInstanceOf(Error);

	targetRef = "ref-b";
	rerender();
	await settle();
	expect(result.current.error).toBeNull();

	targetRef = "ref-a";
	rerender();
	await settle();
	expect(result.current.error).toBeNull();
	expect(result.current.failed).toBe(false);
});

it("ignores a stale discard rejection that lands after a newer discard", async () => {
	let rejectFirst: (error: unknown) => void = () => {};
	const first = new Promise<boolean>((_resolve, reject) => {
		rejectFirst = reject;
	});
	let calls = 0;
	const runtime = fakeRuntime({
		discardRecovery: () => {
			calls += 1;
			return calls === 1 ? first : Promise.resolve(true);
		},
	});
	const { result } = renderHook(() =>
		useRecoveryPanel({
			hubId: "hub-a",
			targetRef: "ref-a",
			acquire: () => runtime,
		}),
	);
	await settle();
	const row = projectNativeMutationRecovery(result.current.targetKey, result.current.snapshot)[0];
	act(() => {
		result.current.discard(row);
	});
	act(() => {
		result.current.discard(row);
	});
	await settle();
	expect(result.current.error).toBeNull();

	await act(async () => {
		rejectFirst(new Error("stale discard failed"));
		await Promise.resolve();
	});
	await settle();
	expect(result.current.error).toBeNull();
});

it("returns a string error's own message", () => {
	expect(recoveryFailureMessage("boom")).toBe("boom");
});

it.each(["open", "read"] as const)(
	"tries a failed %s again by itself with growing pauses, until storage works",
	async (step) => {
		vi.useFakeTimers();
		onTestFinished(() => void vi.useRealTimers());
		const wait = (ms: number) =>
			act(async () => {
				await vi.advanceTimersByTimeAsync(ms);
			});
		let failing = true;
		let tries = 0;
		const attempt = () => {
			tries += 1;
			if (failing) throw new Error("unable to open database file");
		};
		const working = fakeRuntime();
		const runtime = fakeRuntime({
			read: async (targetKey) => {
				if (step === "read") attempt();
				return working.read(targetKey);
			},
		});
		const acquire = () => {
			if (step === "open") attempt();
			return runtime;
		};
		const { result, unmount } = renderHook(() => useRecoveryPanel({ hubId: "hub-a", targetRef: "ref-a", acquire }));
		await settle();
		for (const pause of [1000, 2000, 4000]) {
			const before = tries;
			await wait(pause - 1);
			expect(tries).toBe(before);
			await wait(1);
			expect(tries).toBe(before + 1);
			expect(result.current.failed).toBe(true);
		}
		failing = false;
		await wait(8000);
		expect(result.current.failed).toBe(false);
		expect(recoveryRowCount(result.current)).toBe(1);

		const settled = tries;
		await wait(120_000);
		expect(tries).toBe(settled);
		failing = true;
		act(() => result.current.retry());
		await settle();
		unmount();
		const last = tries;
		await vi.advanceTimersByTimeAsync(120_000);
		expect(tries).toBe(last);
	},
);

it("keeps a failed discard on screen, and does not discard again by itself", async () => {
	vi.useFakeTimers();
	onTestFinished(() => void vi.useRealTimers());
	const discardRecovery = vi.fn(async () => {
		throw new Error("database or disk is full");
	});
	const runtime = fakeRuntime({ discardRecovery, acceptsWrites: () => false });
	const { result } = renderHook(() => useRecoveryPanel({ hubId: "hub-a", targetRef: "ref-a", acquire: () => runtime }));
	await settle();
	act(() => result.current.discard(projectNativeMutationRecovery(TARGET_A, result.current.snapshot)[0]));
	await settle();
	await act(async () => {
		await vi.advanceTimersByTimeAsync(120_000);
	});
	expect(result.current.failed).toBe(true);
	expect(discardRecovery).toHaveBeenCalledOnce();
});
