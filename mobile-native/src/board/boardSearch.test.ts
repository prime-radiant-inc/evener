import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import type {
	AnyNotification,
	NavigationProjectSummary,
	SearchParams,
	SearchResponse,
	SearchResult,
} from "@evener/appwire-client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ConversationClientLike } from "../conversation/services/conversation";
import { reconnectDelay } from "../hubConnection";
import { createSearchController, projectResults, searchResultMark, sessionResults } from "./boardSearch";

/** A hub that holds every evener/search until the test answers it. */
function boundary() {
	const requests: Array<{
		method: string;
		params: SearchParams;
		resolve: (value: SearchResponse) => void;
		reject: (error: Error) => void;
	}> = [];
	const client: ConversationClientLike = Object.assign(new FakeClient("ready"), {
		request: (method, params) =>
			new Promise((resolve, reject) => {
				requests.push({ method, params: params as SearchParams, resolve: resolve as never, reject });
			}),
		onNotification: (_listener: (event: AnyNotification) => void) => () => {},
	} as Omit<ConversationClientLike, "state" | "onReady" | "onStateChange">);
	return { client, requests };
}
const result = (id: string, over: Partial<SearchResult> = {}): SearchResult => ({
	id,
	title: id,
	project: "evener",
	state: "idle",
	age: "2m",
	ref: `local:${id}`,
	...over,
});
async function settle() {
	for (let step = 0; step < 10; step++) await Promise.resolve();
}

describe("the search controller", () => {
	beforeEach(() => vi.useFakeTimers());
	afterEach(() => vi.useRealTimers());

	it("asks the hub 250ms after the last keystroke, once", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("f");
		vi.advanceTimersByTime(200);
		search.setQuery("fix");
		vi.advanceTimersByTime(249);
		expect(hub.requests).toHaveLength(0);
		vi.advanceTimersByTime(1);
		expect(hub.requests.map((request) => [request.method, request.params])).toEqual([
			["evener/search", { query: "fix" }],
		]);
		expect(search.getSnapshot()).toMatchObject({ query: "fix", searching: true, results: null });
		const answer = { live: [result("a")], past: [result("b")] };
		hub.requests[0].resolve(answer);
		await settle();
		expect(search.getSnapshot()).toEqual({ query: "fix", results: answer, searching: false, failed: false });
	});

	it("keeps the newest query's answer when an older one lands late", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("old");
		vi.advanceTimersByTime(250);
		search.setQuery("new");
		vi.advanceTimersByTime(250);
		expect(hub.requests.map((request) => request.params.query)).toEqual(["old", "new"]);
		const newest = { live: [result("new")], past: [] };
		hub.requests[1].resolve(newest);
		await settle();
		hub.requests[0].resolve({ live: [result("old")], past: [] });
		await settle();
		expect(search.getSnapshot()).toMatchObject({ query: "new", results: newest, failed: false });
	});

	it("clears stale results the moment the query changes", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		hub.requests[0].resolve({ live: [result("a")], past: [] });
		await settle();
		search.setQuery("fixes");
		expect(search.getSnapshot()).toEqual({ query: "fixes", results: null, searching: false, failed: false });
	});

	it("asks nothing for an empty query, or for the same query with spaces around it", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("   ");
		vi.advanceTimersByTime(250);
		expect(hub.requests).toHaveLength(0);
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		const answer = { live: [result("a")], past: [] };
		hub.requests[0].resolve(answer);
		await settle();
		search.setQuery("fix ");
		vi.advanceTimersByTime(250);
		expect(hub.requests).toHaveLength(1);
		expect(search.getSnapshot().results).toBe(answer);
		// Emptying the field drops the query and its results.
		search.setQuery("");
		expect(search.getSnapshot()).toEqual({ query: "", results: null, searching: false, failed: false });
	});

	it("says a search failed, and tries again when the query changes", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		hub.requests[0].reject(new Error("request timed out"));
		await settle();
		expect(search.getSnapshot()).toEqual({ query: "fix", results: null, searching: false, failed: true });
		search.setQuery("fixes");
		expect(search.getSnapshot().failed).toBe(false);
		vi.advanceTimersByTime(250);
		expect(hub.requests).toHaveLength(2);
	});

	it("re-asks a failed search on its own, until an answer lands", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		hub.requests[0].reject(new Error("request timed out"));
		await settle();
		expect(search.getSnapshot().failed).toBe(true);
		// The re-ask waits the backoff's first step, then asks the same query.
		vi.advanceTimersByTime(reconnectDelay(1) - 1);
		expect(hub.requests).toHaveLength(1);
		vi.advanceTimersByTime(1);
		expect(hub.requests.map((request) => request.params.query)).toEqual(["fix", "fix"]);
		const answer = { live: [result("a")], past: [] };
		hub.requests[1].resolve(answer);
		await settle();
		expect(search.getSnapshot()).toMatchObject({ results: answer, failed: false });
		// Answered: nothing re-asks again.
		const asked = hub.requests.length;
		vi.advanceTimersByTime(reconnectDelay(2) * 2);
		expect(hub.requests).toHaveLength(asked);
	});

	it("grows the re-ask's backoff with each failure in a row", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		hub.requests[0].reject(new Error("request timed out"));
		await settle();
		vi.advanceTimersByTime(reconnectDelay(1));
		expect(hub.requests).toHaveLength(2);
		hub.requests[1].reject(new Error("request timed out"));
		await settle();
		vi.advanceTimersByTime(reconnectDelay(2) - 1);
		expect(hub.requests).toHaveLength(2);
		vi.advanceTimersByTime(1);
		expect(hub.requests).toHaveLength(3);
	});

	it("a query change clears the pending re-ask and asks the new query afresh", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		hub.requests[0].reject(new Error("request timed out"));
		await settle();
		search.setQuery("fixes");
		// The failed query's re-ask died with the query change: only the new
		// query's debounced ask runs.
		vi.advanceTimersByTime(reconnectDelay(1) * 2);
		expect(hub.requests.map((request) => request.params.query)).toEqual(["fix", "fixes"]);
		expect(search.getSnapshot()).toMatchObject({ query: "fixes", failed: false });
	});

	it("a client swap clears the pending re-ask and asks on the new client", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		hub.requests[0].reject(new Error("request timed out"));
		await settle();
		const next = boundary();
		search.setClient(next.client);
		// The failure belonged to the old client; the new one asks at once and
		// nothing re-asks the old query later.
		expect(next.requests.map((request) => request.params.query)).toEqual(["fix"]);
		expect(search.getSnapshot().failed).toBe(false);
		vi.advanceTimersByTime(reconnectDelay(1) * 2);
		expect(next.requests).toHaveLength(1);
		expect(hub.requests).toHaveLength(1);
	});

	it("drops an answer that lands after the query changed, before the new query is asked", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		search.setQuery("fixes");
		hub.requests[0].resolve({ live: [result("fix")], past: [] });
		await settle();
		expect(search.getSnapshot()).toEqual({ query: "fixes", results: null, searching: false, failed: false });
		expect(hub.requests).toHaveLength(1);
	});

	it("stops saying a search failed once the client goes", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setClient(hub.client);
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		hub.requests[0].reject(new Error("request timed out"));
		await settle();
		expect(search.getSnapshot().failed).toBe(true);
		search.setClient(null);
		expect(search.getSnapshot()).toEqual({ query: "fix", results: null, searching: false, failed: false });
	});

	it("waits for a client, drops a search when the client goes, and asks again on a new one", async () => {
		const hub = boundary();
		const search = createSearchController();
		search.setQuery("fix");
		vi.advanceTimersByTime(250);
		expect(search.getSnapshot()).toMatchObject({ query: "fix", searching: false });
		// A client arriving with a query waiting asks at once.
		search.setClient(hub.client);
		expect(hub.requests).toHaveLength(1);
		search.setClient(null);
		expect(search.getSnapshot().searching).toBe(false);
		hub.requests[0].resolve({ live: [result("stale")], past: [] });
		await settle();
		expect(search.getSnapshot().results).toBeNull();
		const next = boundary();
		search.setClient(next.client);
		expect(next.requests.map((request) => request.params.query)).toEqual(["fix"]);
	});

	it("tells subscribers about each change and stops after dispose", async () => {
		const hub = boundary();
		const search = createSearchController();
		const heard = vi.fn();
		search.subscribe(heard);
		search.setClient(hub.client);
		search.setQuery("fix");
		expect(heard).toHaveBeenCalledTimes(1);
		search.dispose();
		vi.advanceTimersByTime(250);
		expect(hub.requests).toHaveLength(0);
	});
});

describe("session results", () => {
	const live = [result("live-1"), result("live-2")];
	const past = [result("past-1")];

	it("lists live results, then past ones, in All", () => {
		expect(sessionResults({ live, past }, "all").map((row) => row.result.id)).toEqual(["live-1", "live-2", "past-1"]);
		expect(sessionResults({ live, past }, "all").every((row) => !row.nested && !row.indirect)).toBe(true);
	});

	it("lists only live results in Live", () => {
		expect(sessionResults({ live, past }, "live").map((row) => row.result.id)).toEqual(["live-1", "live-2"]);
	});

	it("lists a live session once, when the past index has it too", () => {
		// The hub's past index holds live sessions' records, and evener/search
		// doesn't leave them out of its past results.
		const livePast = result("live-2", { state: "ended", age: "5m" });
		const rows = sessionResults({ live, past: [livePast, ...past] }, "all");
		expect(rows.map((row) => row.result.id)).toEqual(["live-1", "live-2", "past-1"]);
		expect(rows[1]?.result).toBe(live[1]);
	});

	it("groups a matching subagent under a greyed anchor for a session with no row", () => {
		const child = result("sub", {
			state: "ended",
			age: "2h",
			topLevel: { id: "root", ref: "local:root", title: "Root", state: "ended", age: "3h" },
		});
		const rows = sessionResults({ live: [], past: [child, ...past] }, "all");
		expect(rows.map((row) => row.result.ref)).toEqual(["local:root", "local:sub", "local:past-1"]);
		expect(rows[0]?.indirect).toBe(true);
		expect(rows[0]?.result.title).toBe("Root");
		expect(rows[1]?.nested).toBe(true);
		expect(rows[2]?.nested).toBe(false);
	});

	it("nests a matched live parent's ended subagent hits under its row", () => {
		const child = result("sub", {
			state: "ended",
			age: "2h",
			topLevel: { id: "live-1", ref: "local:live-1", title: "live-1", state: "active", age: "now" },
		});
		const rows = sessionResults({ live, past: [child, ...past] }, "all");
		expect(rows.map((row) => row.result.id)).toEqual(["live-1", "sub", "live-2", "past-1"]);
		expect(rows[1]?.nested).toBe(true);
		expect(rows[1]?.indirect).toBe(false);
	});
});

describe("project results", () => {
	const project = (key: string, name: string, workingDir?: string): NavigationProjectSummary => ({
		key,
		name,
		session_count: 1,
		...(workingDir === undefined ? {} : { working_dir: workingDir }),
	});
	const catalog = [
		project("evener", "evener", "/home/jesse/git/evener"),
		project("docs", "Docs site", "/srv/www/handbook"),
		project("tools", "", "/home/jesse/git/Evener-tools"),
		// The hub may send a project with no working directory.
		project("scratch", "Scratch"),
	];
	const keys = (query: string) => projectResults(catalog, query).map((found) => found.key);

	it("matches a project's name or working directory, ignoring case, in the catalog's order", () => {
		expect(keys("EVENER")).toEqual(["evener", "tools"]);
		expect(keys("docs")).toEqual(["docs"]);
		expect(keys("handbook")).toEqual(["docs"]);
		expect(keys("scratch")).toEqual(["scratch"]);
	});

	it("finds nothing for an empty query, or one nothing matches", () => {
		expect(keys("")).toEqual([]);
		expect(keys("zebra")).toEqual([]);
	});
});

describe("a search result's mark", () => {
	const mark = (over: Partial<SearchResult>) => searchResultMark(result("r", over));

	it("marks the states that explain themselves first, whatever flags ride along", () => {
		const flags = { askPending: true, approvalPending: true };
		expect(mark({ state: "errored", ...flags })).toBe("failed");
		expect(mark({ state: "restartRequired", ...flags })).toBe("restartNeeded");
		expect(mark({ state: "warning", ...flags })).toBe("warning");
		expect(mark({ state: "ended", ...flags })).toBe("shutDown");
		expect(mark({ state: "notLoaded", ...flags })).toBe("shutDown");
	});

	it("marks a pending question before a pending approval", () => {
		expect(mark({ state: "awaiting", askPending: true, approvalPending: true })).toBe("question");
		// Only an awaiting session holds a question, as on the Board.
		expect(mark({ state: "active", askPending: true })).toBe("working");
	});

	it("marks an awaited answer, after a pending question", () => {
		expect(mark({ state: "awaiting", awaitingAnswer: true })).toBe("awaitingAnswer");
		expect(mark({ state: "awaiting", askPending: true, awaitingAnswer: true })).toBe("question");
	});

	it("marks a pending approval, which leaves the state active", () => {
		expect(mark({ state: "active", approvalPending: true })).toBe("approval");
		expect(mark({ state: "idle", approvalPending: true })).toBe("approval");
	});

	it("marks an active session working", () => {
		expect(mark({ state: "active" })).toBe("working");
	});

	it("leaves a finished awaiting turn idle, as the Board does", () => {
		expect(mark({ state: "awaiting" })).toBe("idle");
	});

	it("leaves everything else unmarked, with no unread dot: a result has no seen state", () => {
		expect(mark({ state: "idle" })).toBe("idle");
		expect(mark({ state: "somethingNew" })).toBe("idle");
	});
});
