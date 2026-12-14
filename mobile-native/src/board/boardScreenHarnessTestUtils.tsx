// The BoardScreen suites' shared harness: the connection and hub doubles the
// Board reads through, the mount ceremony, the file-level lifecycle around
// every case, and the fixtures every suite's rows are built from. Importing
// this module arms its react-native mock and hooks, so it must be a suite's
// FIRST import - any import that reaches react-native earlier loads the real
// one. Only the three BoardScreen suites import it: the stateless tree
// queries live on in boardScreenTestUtils, and the TestUtils suffix is what
// the repo's appwire testing-subpath import policy requires. The mutable
// singletons are fresh per test file (the forks pool isolates files); suites
// keep their own and pair-only fixtures and their describe blocks.
//
// Everything here was byte-identical across the three suites except: the
// harness now always carries the safe-area insets (the default equals the
// literal the rowActions/projects mocks returned), the react-native mock
// reads them through harness.insets and carries rowActions' SafeAreaView arm,
// and beforeEach re-arms insets and clears the action sheet - behavior-neutral
// for the suites that never read either.

import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import type {
	AnyNotification,
	AppwireClientLike,
	ArchivedListParams,
	ConnectionState,
	HubNotice,
	NavigationInvalidationTarget,
	NavigationProjectSummary,
	NavigationReadParams,
	NavigationSessionSummary,
	SearchParams,
	SessionActivity,
	SessionSeenMark,
	SessionSeenSetParams,
	Thread,
} from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { manifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import type { ReactTestRenderer } from "react-test-renderer";
import { act } from "react-test-renderer";
import { afterEach, beforeEach, vi } from "vitest";
import { DocumentMemory } from "../reader/documentMemory";
import type { ConversationClientLike } from "../conversation/services/conversation";
import { render, screenConnection, settleMicrotasks, systemGlass, unmountMountedTrees } from "../renderNative.testkit";
import { BoardScreen } from "./BoardScreen";

export const harness = {
	connection: {} as Record<string, unknown>,
	readerMemory: null as DocumentMemory | null,
	kv: new Map<string, string>(),
	drafts: new Map<string, Set<string>>(),
	focused: true,
	/** The navigator's stack, for whether only sheets cover the Board. */
	stack: { index: 0, routes: [{ key: "Sessions", name: "Sessions" }] },
	focusListeners: new Set<(focused: boolean) => void>(),
	actionSheet: vi.fn(),
	prompt: vi.fn(),
	sqlite: new Map<string, unknown>(),
	/** What AccessibilityInfo says of Reduce Motion. */
	reduceMotion: false,
	/** Dynamic Type's scale, as useWindowDimensions reports it. */
	fontScale: 1,
	/** The window's safe-area insets, as the landscape and split tests set them. */
	insets: { top: 47, bottom: 34, left: 0, right: 0 },
	/** AppState's change listeners. */
	appState: new Set<(state: string) => void>(),
	announce: vi.fn(),
};

vi.mock("react-native", async () => {
	const native = (await import("../renderNative.testkit")).nativeModuleMock();
	return {
		...native,
		Alert: { ...native.Alert, prompt: (...args: unknown[]) => harness.prompt(...args) },
		ActionSheetIOS: { showActionSheetWithOptions: (...args: unknown[]) => harness.actionSheet(...args) },
		AccessibilityInfo: {
			...native.AccessibilityInfo,
			announceForAccessibility: (...args: unknown[]) => harness.announce(...args),
			isReduceMotionEnabled: () => Promise.resolve(harness.reduceMotion),
		},
		AppState: {
			currentState: "active",
			addEventListener: (_type: string, listener: (state: string) => void) => {
				harness.appState.add(listener);
				return { remove: () => harness.appState.delete(listener) };
			},
		},
		useWindowDimensions: () => ({ fontScale: harness.fontScale, scale: 2, width: 390, height: 844 }),
	};
});

vi.mock("react-native-reanimated", async () => (await import("../renderNative.testkit")).reanimatedModuleMock());

vi.mock("@react-navigation/elements", () => ({ useHeaderHeight: () => 64 }));

vi.mock("react-native-gesture-handler/ReanimatedSwipeable", async () =>
	(await import("../renderNative.testkit")).gestureHandlerModuleMock(),
);

vi.mock("react-native-gesture-handler", async () =>
	(await import("../renderNative.testkit")).gestureDetectorModuleMock(),
);

// Stop goes through the process's real mutation runtime, over an in-memory
// SQLite double (one per database name, as the device keeps one file). The
// runtime and its double live for the whole file, so every test shares one
// outbox: records are keyed by hub and session, and hubId() gives each test
// its own hub. A test must never assert on the outbox as a whole.
vi.mock("expo-sqlite", async () => {
	const { openSqliteSyncDouble } = await import("../sqliteSync.testkit");
	return {
		openDatabaseSync: (name: string) => {
			if (!harness.sqlite.has(name)) harness.sqlite.set(name, openSqliteSyncDouble().port);
			return harness.sqlite.get(name);
		},
	};
});

// The organization journal names each change it records.
vi.mock("react-native-enriched-markdown", () => ({ EnrichedMarkdownText: "EnrichedMarkdownText" }));

vi.mock("expo-clipboard", () => ({ setStringAsync: async () => {} }));

vi.mock("expo-secure-store", () => ({
	getItemAsync: async (key: string) =>
		JSON.stringify({
			id: key.replace("evener.hub.", ""),
			name: "Owner",
			origin: "https://unused.test",
			token: "reader-test-token",
		}),
}));

// A process relaunch replaces only the singleton, with real DocumentMemory
// re-reading unchanged platform storage. No trail or callback result is canned.
vi.mock("../reader/nativeDocumentMemory", async (importOriginal) => {
	const actual = await importOriginal<typeof import("../reader/nativeDocumentMemory")>();
	return { ...actual, documentMemory: (id: string) => harness.readerMemory ?? actual.documentMemory(id) };
});

vi.mock("react-native-safe-area-context", () => ({
	SafeAreaView: "SafeAreaView",
	useSafeAreaInsets: () => harness.insets,
}));

// Focus follows harness.focused, which setFocused changes on demand; like
// the real hook, the effect runs on focus and its cleanup on blur.
vi.mock("@react-navigation/native", async () => {
	const { useEffect, useState } = await import("react");
	const useIsFocused = () => {
		const [focused, setFocused] = useState(harness.focused);
		useEffect(() => {
			harness.focusListeners.add(setFocused);
			return () => {
				harness.focusListeners.delete(setFocused);
			};
		}, []);
		return focused;
	};
	return {
		useFocusEffect: (effect: () => undefined | (() => void)) => {
			const focused = useIsFocused();
			useEffect(() => (focused ? effect() : undefined), [focused, effect]);
		},
		useIsFocused,
		useNavigationState: <T,>(select: (state: typeof harness.stack) => T) => select(harness.stack),
	};
});

vi.mock("expo-sqlite/kv-store", () => ({
	Storage: {
		getItemSync: (key: string) => harness.kv.get(key) ?? null,
		setItemSync: (key: string, value: string) => harness.kv.set(key, value),
		removeItemSync: (key: string) => harness.kv.delete(key),
	},
}));

vi.mock("../nativeDrafts", () => ({
	drafts: { refsWithDrafts: (hubId: string) => harness.drafts.get(hubId) ?? new Set<string>() },
}));

vi.mock("../ConnectionProvider", () => ({
	useConnection: () => harness.connection,
}));

const NOW = Date.UTC(2026, 8, 26, 12, 0);

export const minutesAgo = (minutes: number) => new Date(NOW - minutes * 60_000).toISOString();

beforeEach(() => {
	vi.useFakeTimers();
	vi.setSystemTime(NOW);
	harness.focused = true;
	harness.stack = { index: 0, routes: [{ key: "Sessions", name: "Sessions" }] };
	harness.reduceMotion = false;
	harness.fontScale = 1;
	harness.insets = { top: 47, bottom: 34, left: 0, right: 0 };
	harness.readerMemory = null;
	harness.actionSheet.mockClear();
});

export function setFocused(focused: boolean) {
	harness.focused = focused;
	act(() => {
		for (const listener of harness.focusListeners) listener(focused);
	});
}

afterEach(() => {
	unmountMountedTrees();
	vi.useRealTimers();
	systemGlass.reset();
});

// Each test uses its own hub, because nativeBoardMemory keeps one SeenMarkers
// per hub, and the mutation runtime one outbox, for the life of the module.
let hubCount = 0;

export function hubId() {
	hubCount += 1;
	return `hub-${hubCount}`;
}

/** A device that finished first run an hour ago, so rows updated since then
 * are unseen. */
export function adoptedAnHourAgo(hub: string) {
	harness.kv.set(`evener.native.seen.${hub}`, JSON.stringify({ adopted: true, epoch: minutesAgo(60), sessions: {} }));
}

export const session = (ref: string, over: Partial<NavigationSessionSummary> = {}): NavigationSessionSummary => ({
	ref,
	host_id: "local",
	session_id: ref,
	title: ref,
	project: "evener",
	state: "idle",
	kind: "session",
	live: true,
	children: [],
	updated_at: minutesAgo(5),
	...over,
});

export const failing = session("local:fail", { title: "Fix retry loop", state: "errored", updated_at: minutesAgo(2) });

export const asking = session("local:ask", {
	title: "Pick a name",
	state: "awaiting",
	ask_pending: true,
	updated_at: minutesAgo(3),
});

export const working = session("local:work", { title: "Build docs", state: "active", updated_at: minutesAgo(1) });

export const shipIt = session("local:done", { title: "Ship it", updated_at: minutesAgo(4) });

export const idleOne = session("local:idle-1", { title: "Old chore", dormant: true, updated_at: minutesAgo(120) });

export const idleTwo = session("local:idle-2", { title: "Older chore", dormant: true, updated_at: minutesAgo(240) });

export interface Fleet {
	live: NavigationSessionSummary[][];
	needsYou: NavigationSessionSummary[];
	pins: Array<{ id: string; name: string; count: number }>;
	/** Each category's sessions, by id. */
	pinned: Record<string, NavigationSessionSummary[]>;
	manifest: ReturnType<typeof manifest>;
	/** Sessions only search finds, as past results: the Board doesn't list them. */
	searchOnly?: NavigationSessionSummary[];
	/** What evener/activity/read answers (S5): absent, the hub predates S5
	 * and answers method-not-found; null, the read fails as a timeout would. */
	activity?: SessionActivity[] | null;
	/** Whether evener/search fails. */
	searchFails?: boolean;
	/** What evener/notices/list answers (S11); absent, the hub predates S11
	 * and answers method-not-found. */
	notices?: HubNotice[];
	/** Whether evener/notices/list fails, as a timeout would. */
	noticesFail?: boolean;
	/** Each project catalog's projects; a catalog left out is empty. */
	catalogs?: Partial<Record<ProjectCatalogName, NavigationProjectSummary[]>>;
	/** Each project tier's sessions, keyed `${projectKey}:${tier}`, paged by the
	 * read's limit. As on the hub, navigation serves the archived tier empty and
	 * evener/archived/list serves its rows. */
	projectPages?: Record<string, NavigationSessionSummary[]>;
}

type ProjectCatalogName = "projects" | "archived_projects" | "test_runs";

export const keptNote = session("local:kept", { title: "Kept note", live: false, updated_at: minutesAgo(600) });

export const oldPlan = session("local:plan", { title: "Old plan", live: false, updated_at: minutesAgo(900) });

const releaseNotes = session("local:notes", { title: "Release notes", live: false, updated_at: minutesAgo(1200) });

export const fleet: Fleet = {
	// The ask is in the hub's needs_you section only: bands union it.
	live: [[failing, working, shipIt, idleOne, idleTwo]],
	needsYou: [failing, asking],
	pins: [
		{ id: "pins-1", name: "Mine", count: 3 },
		{ id: "pins-2", name: "Empty", count: 0 },
	],
	pinned: { "pins-1": [keptNote, oldPlan, releaseNotes], "pins-2": [] },
	manifest: manifest({
		sources: [{ id: "local", label: "Laptop", kind: "local", online: true }],
		sections: { live: { count: 5 }, needs_you: { count: 2 }, pin_sections: { count: 2 } },
		catalogs: { projects: { count: 4 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
	}),
};

/** A hub that answers navigation reads by params, and search and the
 * notices from the fleet; `hold` keeps a navigation read
 * unanswered until the test releases it, and `fail` rejects it. It accepts
 * every category rename and delete and every project or session favorite and
 * archive (`mutations` records them, and a favorite or archive shows in the
 * catalog or the session's location after), unless `refuse` says to reject
 * one, and `holdChanges` keeps them unanswered until `release`. It accepts
 * every seen mark, and `seen` records each call's marks. It answers a
 * session's thread/read from its row's state and applies every
 * turn/interrupt, recording both in `threadCalls`. It records every
 * thread/shutdown and session rename in `mutations` too, and accepts each
 * unless `refuse` says to reject it with the hub's "session not found". */
export function hub(
	shape: Fleet,
	hold: (params: NavigationReadParams) => boolean = () => false,
	fail: (params: NavigationReadParams) => boolean = () => false,
	{ holdChanges = false, refuse = false } = {},
) {
	const requests: NavigationReadParams[] = [];
	const archivedReads: ArchivedListParams[] = [];
	const activityReads: unknown[] = [];
	const noticeReads: string[] = [];
	const searches: string[] = [];
	const mutations: Array<{ method: string; params: unknown }> = [];
	const threadCalls: Array<{ method: string; params: unknown }> = [];
	// The sessions the hub has archived, by ref.
	const archivedRefs = new Set<string>();
	// The category each session the hub has pinned sits in, by ref.
	const pinnedRefs = new Map<string, string>();
	const sessionRows = () => [...shape.live.flat(), ...shape.needsYou, ...Object.values(shape.pinned).flat()];
	const projectRows = (catalog: string | undefined, key: string) =>
		(catalog && shape.projectPages?.[`${catalog}:${key}`]) || shape.projectPages?.[key] || [];
	const seen: SessionSeenMark[][] = [];
	const listeners = new Set<(event: AnyNotification) => void>();
	const held: Array<() => void> = [];
	const answer = (params: NavigationReadParams) => {
		const offset = params.offset ?? 0;
		if (params.resource === "manifest") return shape.manifest;
		if (params.resource === "pin_catalog") return { pin_sections: shape.pins, remaining: 0 };
		if (params.resource === "location") {
			const row = sessionRows().find((candidate) => candidate.ref === params.ref);
			if (!row) return {};
			const pinSection = pinnedRefs.get(row.ref);
			return pinSection ? { session: row, pin_section_id: pinSection } : { session: row };
		}
		if (params.resource === "pin_section") {
			const rows = shape.pinned[params.sectionId ?? ""];
			if (!rows) throw new Error(`no category ${params.sectionId}`);
			return { sessions: rows, remaining: 0 };
		}
		if (params.resource === "catalog") {
			const projects = shape.catalogs?.[params.catalog as ProjectCatalogName] ?? [];
			const page = projects.slice(offset, offset + (params.limit ?? 50));
			return { projects: page, remaining: projects.length - offset - page.length };
		}
		if (params.resource === "project_page") {
			const rows = params.tier === "archived" ? [] : projectRows(params.catalog, `${params.projectKey}:${params.tier}`);
			const page = rows.slice(offset, offset + (params.limit ?? 50));
			return { sessions: page, remaining: rows.length - offset - page.length };
		}
		if (params.section === "needs_you") return { sessions: shape.needsYou, remaining: 0 };
		// Live pages are consecutive: each page's offset is the rows before it.
		let before = 0;
		for (const [index, page] of shape.live.entries()) {
			if (before === offset) {
				const after = shape.live.slice(index + 1).reduce((sum, rest) => sum + rest.length, 0);
				return { sessions: page, remaining: after };
			}
			before += page.length;
		}
		throw new Error(`no Live page at offset ${offset}`);
	};
	const client: ConversationClientLike & Pick<AppwireClientLike, "state" | "onStateChange"> = Object.assign(
		new FakeClient("ready"),
		{
			request: (method, params) =>
				new Promise((resolve, reject) => {
					if (method === "thread/read" || method === "turn/interrupt") {
						threadCalls.push({ method, params });
						const { ref } = params as { ref: string };
						if (method === "thread/read") {
							const row = sessionRows().find((candidate) => candidate.ref === ref);
							resolve({
								thread: threadOf(ref, row?.state === "active" ? "active" : "idle", row?.turn_ended_at),
							} as never);
						} else
							resolve({
								receipt: {
									clientMutationId: (params as { clientMutationId: string }).clientMutationId,
									disposition: "applied",
									threadId: `thread:${ref}`,
									projectionState: "pending",
								},
							} as never);
						return;
					}
					if (method === "thread/shutdown" || method === "evener/thread/name/set") {
						mutations.push({ method, params });
						if (refuse) reject(new Error("session not found"));
						else resolve({} as never);
						return;
					}
					if (
						method === "evener/pin-section/rename" ||
						method === "evener/pin-section/delete" ||
						method === "evener/favorite/set" ||
						method === "evener/archive/set" ||
						method === "evener/session-pin/assign"
					) {
						mutations.push({ method, params });
						const respond = () => {
							if (refuse) {
								reject(new Error("request timed out"));
								return;
							}
							if (method === "evener/archive/set") {
								const change = params as { kind: string; id: string; archived: boolean };
								if (change.kind === "session") {
									// This hub's session is named by its bare id, another host's by its ref.
									const ref = change.id.includes(":") ? change.id : `local:${change.id}`;
									if (change.archived) archivedRefs.add(ref);
									else archivedRefs.delete(ref);
								}
								for (const catalog of Object.values(shape.catalogs ?? {}))
									for (const project of catalog ?? [])
										if (project.key === change.id) project.is_archived = change.archived;
							}
							if (method === "evener/session-pin/assign") {
								// A new category's name makes it, or reuses one that has it.
								const pin = params as { sessionRef: string; sectionId?: string; sectionName?: string };
								let sectionId = pin.sectionId;
								if (!sectionId) {
									const name = pin.sectionName ?? "";
									const existing = shape.pins.find((section) => section.name === name);
									sectionId = existing?.id ?? `made-${name.toLowerCase()}`;
									if (!existing) shape.pins = [...shape.pins, { id: sectionId, name, count: 0 }];
								}
								pinnedRefs.set(pin.sessionRef, sectionId);
							}
							if (method === "evener/favorite/set") {
								const change = params as { id: string; favorited: boolean };
								for (const catalog of Object.values(shape.catalogs ?? {}))
									for (const project of catalog ?? [])
										if (project.key === change.id) project.favorite = change.favorited;
							}
							resolve({ ok: true, navigation: { generation_id: "generation-test", targets: [] } } as never);
						};
						if (holdChanges) held.push(respond);
						else respond();
						return;
					}
					if (method === "evener/session/seen/set") {
						seen.push((params as SessionSeenSetParams).sessions);
						resolve({
							ok: true,
							changed: true,
							navigation: { generation_id: "generation-test", targets: [] },
						} as never);
						return;
					}
					if (method === "evener/search") {
						// Search matches titles: the Board's sessions are live, and
						// sessions only search finds are past.
						const query = ((params as SearchParams).query ?? "").toLowerCase();
						searches.push(query);
						if (shape.searchFails) {
							reject(new Error("request timed out"));
							return;
						}
						const board = [...shape.live.flat(), ...shape.needsYou].filter(
							(row, index, all) => all.findIndex((other) => other.ref === row.ref) === index,
						);
						const found = (rows: NavigationSessionSummary[], state?: string) =>
							rows
								.filter((row) => row.title.toLowerCase().includes(query))
								.map((row) => ({
									id: row.session_id,
									title: row.title,
									project: row.project,
									state: state ?? row.state,
									age: "5m",
									ref: row.ref,
									...(row.ask_pending ? { askPending: true } : {}),
								}));
						resolve({ live: found(board), past: found(shape.searchOnly ?? [], "ended") } as never);
						return;
					}
					if (method === "evener/notices/list") {
						noticeReads.push(method);
						if (shape.noticesFail) reject(new Error("request timed out"));
						else if (shape.notices) resolve({ notices: shape.notices } as never);
						else reject(new WireError("no such method", -32601));
						return;
					}
					if (method === "evener/activity/read") {
						activityReads.push(params);
						if (shape.activity) resolve({ sessions: shape.activity } as never);
						else if (shape.activity === null) reject(new Error("request timed out"));
						else reject(new WireError("no such method", -32601));
						return;
					}
					if (method === "evener/archived/list") {
						// The cursor is the offset of the next page.
						const read = params as ArchivedListParams;
						archivedReads.push(read);
						const rows = projectRows(read.catalog, `${read.projectKey}:archived`);
						const offset = Number(read.cursor ?? 0);
						const page = rows.slice(offset, offset + (read.limit || 50));
						const next = offset + page.length;
						resolve({
							sessions: page,
							total: rows.length,
							...(next < rows.length ? { nextCursor: String(next) } : {}),
						} as never);
						return;
					}
					if (method !== "evener/navigation/read") throw new Error(`unexpected ${method}`);
					const read = params as NavigationReadParams;
					requests.push(read);
					if (fail(read)) {
						reject(new Error("request timed out"));
						return;
					}
					const respond = () => {
						const response = wireSnapshot(
							{ ...read, representationVersion: 3, offset: read.offset ?? 0, limit: read.limit ?? 50 },
							answer(read),
							`etag-${read.resource}-${read.offset ?? 0}`,
							1,
							"generation-test",
						);
						if (read.resource === "location")
							(response.data as { metadata: Record<string, unknown> }).metadata.tier = archivedRefs.has(read.ref ?? "")
								? "archived"
								: "current";
						resolve(response);
					};
					if (hold(read)) held.push(respond);
					else respond();
				}),
			onNotification: (listener) => {
				listeners.add(listener);
				return () => listeners.delete(listener);
			},
		} as Omit<ConversationClientLike, "state" | "onReady" | "onStateChange">,
	);
	return {
		client,
		requests,
		archivedReads,
		activityReads,
		noticeReads,
		searches,
		noticesChanged: (notices: HubNotice[]) => {
			for (const listener of listeners)
				listener({ method: "evener/notices/changed", params: { notices } } as AnyNotification);
		},
		mutations,
		threadCalls,
		seen,
		invalidate: (sequence: number, targets: NavigationInvalidationTarget[]) => {
			for (const listener of listeners)
				listener({
					method: "evener/navigation/invalidated",
					params: { generationId: "generation-test", sequence, targets },
				});
		},
		release: () => {
			for (const respond of held.splice(0)) respond();
		},
	};
}

export function navigation() {
	return { navigate: vi.fn(), setOptions: vi.fn(), dispatch: vi.fn(), getState: () => undefined };
}

export type Navigation = ReturnType<typeof navigation>;

export function connect(hub: string, client: unknown, state: ConnectionState, over: Record<string, unknown> = {}) {
	harness.connection = {
		...screenConnection(client, state),
		activeProfile: { id: hub, name: "Work hub" },
		...over,
	};
}

export function screen(nav: Navigation) {
	return <BoardScreen navigation={nav as never} route={{ key: "Sessions", name: "Sessions" } as never} />;
}

export async function mount(nav: Navigation) {
	const tree = render(screen(nav));
	await settleMicrotasks();
	return tree;
}

export function rerender(tree: ReactTestRenderer, nav: Navigation) {
	act(() => tree.update(screen(nav)));
}

/** Presses the one control with this label, leaving out the chips, which
 * share their labels with the section rows they scroll to. */
export function pressLabel(tree: ReactTestRenderer, label: string) {
	const target = tree.root.find(
		(node) =>
			node.type === ("Pressable" as never) && node.props.accessibilityLabel === label && node.props.testID !== "chip",
	);
	act(() => target.props.onPress());
}

/** Mounts the Board with instances for its scroller and search field, the
 * way the chip jumps and the Search item reach them. */
export async function mountWithInstances(nav: Navigation) {
	const scrollTo = vi.fn();
	const focus = vi.fn();
	const blur = vi.fn();
	const tree = render(screen(nav), {
		createNodeMock: (element) => (element.type === ("TextInput" as never) ? { focus, blur } : { scrollTo }),
	});
	await settleMicrotasks();
	return { tree, scrollTo, focus, blur };
}

/** The search field at the top of the Board's scroller, driven the way a
 * person drives it. */
export function searchField(tree: ReactTestRenderer) {
	const input = () =>
		tree.root.find(
			(node) => node.type === ("TextInput" as never) && node.props.accessibilityLabel === "Search sessions",
		);
	return {
		input,
		focus: () => act(() => input().props.onFocus()),
		type: async (text: string) => {
			act(() => input().props.onChangeText(text));
			await advance(250);
		},
		cancel: () => pressLabel(tree, "Cancel search"),
	};
}

export async function advance(ms: number) {
	act(() => {
		vi.advanceTimersByTime(ms);
	});
	await settleMicrotasks();
}

export const evenerProject = (over: Partial<NavigationProjectSummary> = {}): NavigationProjectSummary => ({
	key: "evener",
	name: "evener",
	working_dir: "/home/jesse/git/evener",
	session_count: 2,
	...over,
});

/** A session's read: running a turn while `status` is active, its last turn
 * ended at `turnEndedAt` (the row's turn_ended_at, the daemon's one stamp). */
function threadOf(ref: string, status: string, turnEndedAt?: string): Thread {
	return {
		id: `thread:${ref}`,
		sessionId: ref,
		preview: "",
		ephemeral: false,
		modelProvider: "anthropic",
		createdAt: 1,
		updatedAt: 1,
		status: { type: status },
		cwd: "/tmp",
		cliVersion: "1.0.0",
		source: "local",
		turns: [],
		evener: {
			ref,
			instanceId: `instance:${ref}`,
			capabilities: {
				send: true,
				steer: true,
				interrupt: true,
				compact: true,
				clear: true,
				forkFromTurn: true,
				shutdown: true,
				changeModel: true,
				changeVisionModel: true,
				sharedNotes: true,
				queue: true,
				goal: true,
				rename: true,
			},
			queue: { revision: 0, depth: 0, preview: [] },
			...(status === "active" ? { activeTurnId: `turn:${ref}` } : {}),
			...(turnEndedAt ? { lastTurnEndedAt: Date.parse(turnEndedAt) } : {}),
		},
	};
}
