import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { WireError } from "@evener/appwire-client";
import type { Source } from "@evener/appwire-client";
import { type ConversationClientLike, createNewSessionService } from "./conversation/services/newSession";
import { type CreationDraft, CreationDraftRepository } from "./creationDraftRepository";
import { creationImageDraft } from "./creationImageDraft";
import { ImageSelection } from "./imageSelection";
import { createNewSessionStore } from "./newSession";
import { openSqliteSyncDouble } from "./sqliteSync.testkit";

function deferred() {
	let resolve!: (value: unknown) => void;
	let reject!: (error: Error) => void;
	const promise = new Promise<unknown>((yes, no) => {
		resolve = yes;
		reject = no;
	});
	return { promise, resolve, reject };
}
const model = {
	provider: "p",
	model: "a",
	reasoningEffortLevels: ["low", "high"],
};
function setup() {
	const calls: {
		method: string;
		params: unknown;
		response: ReturnType<typeof deferred>;
	}[] = [];
	const service = createNewSessionService({
		request(method: string, params: unknown) {
			const response = deferred();
			calls.push({ method, params, response });
			return response.promise;
		},
	} as ConversationClientLike);
	const store = createNewSessionStore("hub-a");
	store.getState().bind(service);
	return { store, calls };
}
it("starts once with hub defaults and preserves exact prompt", async () => {
	const { store, calls } = setup();
	store.getState().setPrompt("  hello\n ");
	void store.getState().setCwd(" /project ");
	const pending = store.getState().submit();
	expect(await store.getState().submit()).toEqual({ status: "blocked" });
	const starts = calls.filter((c) => c.method === "thread/start");
	expect(starts).toHaveLength(1);
	expect(starts[0]?.params).toEqual({
		cwd: "/project",
		input: [{ type: "text", text: "  hello\n " }],
	});
	starts[0]?.response.resolve({
		thread: { id: "t", evener: { ref: "canonical/t" } },
		turn: {},
	});
	expect(await pending).toMatchObject({
		status: "created",
		hubId: "hub-a",
		thread: { evener: { ref: "canonical/t" } },
	});
});
it("starts as Manager only when chosen", async () => {
	const { store, calls } = setup();
	void store.getState().setCwd("/project");
	store.getState().setManager(true);
	const pending = store.getState().submit();
	const start = calls.find((c) => c.method === "thread/start");
	expect(start?.params).toMatchObject({ cwd: "/project", manager: true });
	start?.response.resolve({ thread: { id: "t", evener: { ref: "local:t" } }, turn: {} });
	expect(await pending).toMatchObject({ status: "created" });
});
it("omits manager from the wire when not chosen", async () => {
	const { store, calls } = setup();
	void store.getState().setCwd("/project");
	const pending = store.getState().submit();
	const start = calls.find((c) => c.method === "thread/start");
	expect(start?.params).not.toHaveProperty("manager");
	start?.response.resolve({ thread: { id: "t", evener: { ref: "local:t" } }, turn: {} });
	expect(await pending).toMatchObject({ status: "created" });
});
it("resets dependent selections and suppresses obsolete model catalogs", async () => {
	const { store, calls } = setup();
	const first = store.getState().setCwd("/one");
	const second = store.getState().setCwd("/two");
	calls[1]?.response.resolve({ data: [model] });
	await second;
	store.getState().selectModel(model);
	store.getState().setReasoning("high");
	expect(store.getState().reasoning).toBe("high");
	const third = store.getState().setCwd("/three");
	expect(store.getState()).toMatchObject({
		model: null,
		reasoning: "",
		models: [],
	});
	calls[0]?.response.resolve({ data: [model] });
	await first;
	expect(store.getState().models).toEqual([]);
	calls[2]?.response.resolve({ data: [{ provider: "q", model: "b" }] });
	await third;
	store.getState().selectModel(model);
	expect(store.getState().model).toBeNull();
	store.getState().selectModel(store.getState().models[0] ?? null);
	store.getState().setReasoning("high");
	expect(store.getState().reasoning).toBe("");
	expect(calls[2]?.params).toEqual({ cwd: "/three" });
});
it("preserves input and explicitly reports failure without retry", async () => {
	const { store, calls } = setup();
	void store.getState().setCwd("/project");
	store.getState().setPrompt("keep me");
	const pending = store.getState().submit();
	calls[1]?.response.reject(new Error("lost reply"));
	expect(await pending).toEqual({ status: "failed" });
	expect(store.getState()).toMatchObject({
		cwd: "/project",
		prompt: "keep me",
		submitting: false,
	});
	expect(store.getState().error).toBeTruthy();
	expect(calls.filter((c) => c.method === "thread/start")).toHaveLength(1);
});
it("suppresses completion and metadata after disconnect", async () => {
	const { store, calls } = setup();
	const metadata = store.getState().loadMetadata();
	void store.getState().setCwd("/project");
	const pending = store.getState().submit();
	store.getState().bind(null);
	calls[0]?.response.resolve({ data: ["/obsolete"] });
	calls[1]?.response.resolve({ data: [model] });
	calls[2]?.response.resolve({ thread: { evener: { ref: "old" } }, turn: {} });
	await metadata;
	expect(await pending).toEqual({ status: "obsolete" });
	expect(store.getState()).toMatchObject({
		projects: [],
		models: [],
	});
});

it("retains hub A creation uncertainty when a delayed start completes after switching to hub B", async () => {
	const saved = new Map<string, CreationDraft>();
	const storage = () => ({
		read: (hubId: string) => saved.get(hubId) ?? null,
		write: (hubId: string, draft: CreationDraft) => {
			saved.set(hubId, structuredClone(draft));
		},
		clear: (hubId: string) => saved.delete(hubId),
	});
	const calls: ReturnType<typeof deferred>[] = [];
	const service = createNewSessionService({
		request(_method: string, _params: unknown) {
			const response = deferred();
			calls.push(response);
			return response.promise;
		},
	} as ConversationClientLike);
	const hubA = createNewSessionStore("hub-a", storage);
	hubA.getState().setCwd("/a");
	hubA.getState().setPrompt("keep A");
	hubA.getState().bind(service);
	const pending = hubA.getState().submit();
	expect(calls).toHaveLength(1);

	hubA.getState().bind(null);
	const hubB = createNewSessionStore("hub-b", storage);
	hubB.getState().setCwd("/b");
	hubB.getState().setPrompt("keep B");
	calls[0]?.resolve({
		thread: { evener: { ref: "hub-a/session" } },
		turn: {},
	});

	expect(await pending).toEqual({ status: "obsolete" });
	expect(hubB.getState()).toMatchObject({ cwd: "/b", prompt: "keep B" });
	expect(saved.get("hub-a")).toMatchObject({
		cwd: "/a",
		prompt: "keep A",
		unconfirmed: true,
	});
	expect(saved.get("hub-b")).toMatchObject({
		cwd: "/b",
		prompt: "keep B",
		unconfirmed: false,
	});

	const returnedA = createNewSessionStore("hub-a", storage);
	expect(returnedA.getState()).toMatchObject({
		cwd: "/a",
		prompt: "keep A",
		unconfirmedCreation: true,
	});
	expect(calls).toHaveLength(1);
});

it("keeps explicit choices when blurring an unchanged project directory", async () => {
	const { store, calls } = setup();
	const initial = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await initial;
	store.getState().selectModel(model);
	store.getState().setReasoning("high");
	const blur = store.getState().loadModels();
	calls[1]?.response.resolve({ data: [model] });
	await blur;
	expect(store.getState().model).toEqual(model);
	expect(store.getState().reasoning).toBe("high");
});

it("retains metadata failure across model success and clears it only after metadata succeeds", async () => {
	const { store, calls } = setup();
	const metadata = store.getState().loadMetadata();
	calls[0]?.response.reject(new Error("projects unavailable"));
	await metadata;
	expect(store.getState().metadataError).not.toBeNull();
	const models = store.getState().loadModels();
	calls[1]?.response.resolve({ data: [model] });
	await models;
	expect(store.getState().metadataError).toBeTruthy();
	const retry = store.getState().loadMetadata();
	calls[2]?.response.resolve({ data: ["/project"] });
	await retry;
	expect(store.getState().metadataError).toBeNull();
	expect(store.getState().projects).toEqual(["/project"]);
});

it("retains model failure across metadata success until model recovery", async () => {
	const { store, calls } = setup();
	const models = store.getState().loadModels();
	calls[0]?.response.reject(new Error("models unavailable"));
	await models;
	expect(store.getState().modelError).not.toBeNull();
	const metadata = store.getState().loadMetadata();
	calls[1]?.response.resolve({ data: [] });
	await metadata;
	expect(store.getState().modelError).toBeTruthy();
	const retry = store.getState().loadModels();
	calls[2]?.response.resolve({ data: [model] });
	await retry;
	expect(store.getState().modelError).toBeNull();
});

it("shows the hub rejection while retaining the draft without replay", async () => {
	const { store, calls } = setup();
	void store.getState().setCwd("/project");
	store.getState().setPrompt("keep me");
	const pending = store.getState().submit();
	calls[1]?.response.reject(new WireError("model is required", -32602));
	expect(await pending).toEqual({ status: "failed" });
	expect(store.getState().error).toContain("model is required");
	expect(store.getState()).toMatchObject({
		cwd: "/project",
		prompt: "keep me",
		submitting: false,
	});
	expect(calls.filter((c) => c.method === "thread/start")).toHaveLength(1);
});

it("retains available model and reasoning when refreshing the same project", async () => {
	const { store, calls } = setup();
	const initial = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await initial;
	store.getState().selectModel(model);
	store.getState().setReasoning("high");
	const refresh = store.getState().loadModels(true);
	expect(await store.getState().submit()).toEqual({ status: "blocked" });
	calls[1]?.response.resolve({ data: [model] });
	await refresh;
	expect(calls).toHaveLength(2);
	expect(store.getState()).toMatchObject({ model, reasoning: "high" });
	const changed = store.getState().loadModels(true);
	calls[2]?.response.resolve({
		data: [{ ...model, reasoningEffortLevels: ["low"] }],
	});
	await changed;
	expect(store.getState().model?.model).toBe("a");
	expect(store.getState().reasoning).toBe("");
	const removed = store.getState().loadModels(true);
	calls[3]?.response.resolve({ data: [] });
	await removed;
	expect(store.getState().model).toBeNull();
});

// The hub announces a refreshed model list on evener/auth/updated (#3539). The
// form's list is read again in place: the picker keeps showing it (no loading
// state, no emptied list) until the new one lands, the chosen model stays when
// it is still listed, and a failed read keeps the list.
it("refreshes a loaded model list in place", async () => {
	const { store, calls } = setup();
	const initial = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await initial;
	store.getState().selectModel(model);
	store.getState().setReasoning("high");

	const refresh = store.getState().refreshModels();
	expect(store.getState()).toMatchObject({ loadingModels: false, models: [model] });
	const added = { provider: "p", model: "b" };
	calls[1]?.response.resolve({ data: [model, added] });
	await refresh;
	expect(store.getState()).toMatchObject({ models: [model, added], model, reasoning: "high", modelError: null });

	const failed = store.getState().refreshModels();
	calls[2]?.response.reject(new Error("hub unavailable"));
	await failed;
	expect(store.getState()).toMatchObject({ models: [model, added], modelError: null, loadingModels: false });
});

// A start takes the form as it was sent: a refreshed list landing while it is
// out changes nothing on the form, the way every other list change waits for
// the start to finish.
it("leaves a form that is starting alone when a refreshed list lands", async () => {
	const { store, calls } = setup();
	const initial = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await initial;
	store.getState().selectModel(model);
	store.getState().setReasoning("high");
	store.getState().setPrompt("go");

	const refresh = store.getState().refreshModels();
	const start = store.getState().submit();
	expect(store.getState().submitting).toBe(true);
	calls.find((call) => call.method === "model/list" && call !== calls[0])?.response.resolve({ data: [] });
	await refresh;
	expect(store.getState()).toMatchObject({ model, reasoning: "high", models: [model] });
	// An announcement while the start is out reads nothing.
	const reads = calls.filter((call) => call.method === "model/list").length;
	await store.getState().refreshModels();
	expect(calls.filter((call) => call.method === "model/list")).toHaveLength(reads);
	calls
		.find((call) => call.method === "thread/start")
		?.response.resolve({
			thread: { id: "t", evener: { ref: "canonical/t" } },
			turn: {},
		});
	await start;
});

// An announcement that arrives while a load or a start is out is not
// dropped: the form's list is read again once it settles (Jesse, 2026-09-30).
it("reads the list again after a load when an announcement arrived during it", async () => {
	const { store, calls } = setup();
	const initial = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await initial;
	const load = store.getState().loadModels(true);
	await store.getState().refreshModels();
	const reads = () => calls.filter((call) => call.method === "model/list");
	expect(reads()).toHaveLength(2);
	reads()[1]?.response.resolve({ data: [model] });
	await load;
	expect(reads()).toHaveLength(3);
	const added = { provider: "p", model: "b" };
	reads()[2]?.response.resolve({ data: [model, added] });
	await flush();
	expect(store.getState().models).toEqual([model, added]);
});

it("reads the list again after a start when an announcement arrived during it", async () => {
	const { store, calls } = setup();
	const initial = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await initial;
	store.getState().setPrompt("go");
	const start = store.getState().submit();
	await store.getState().refreshModels();
	const reads = () => calls.filter((call) => call.method === "model/list");
	expect(reads()).toHaveLength(1);
	calls.find((call) => call.method === "thread/start")?.response.reject(new Error("hub unavailable"));
	await start;
	expect(reads()).toHaveLength(2);
});

// A refreshed list that lands while a start is out is the other way an
// announcement meets a start: it is read again once the start settles.
it("reads the list again after a start when a refreshed list landed during it", async () => {
	const { store, calls } = setup();
	const initial = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await initial;
	store.getState().setPrompt("go");
	const refresh = store.getState().refreshModels();
	const start = store.getState().submit();
	const reads = () => calls.filter((call) => call.method === "model/list");
	reads()[1]?.response.resolve({ data: [] });
	await refresh;
	expect(reads()).toHaveLength(2);
	expect(store.getState().models).toEqual([model]);
	calls.find((call) => call.method === "thread/start")?.response.reject(new Error("hub unavailable"));
	await start;
	expect(reads()).toHaveLength(3);
});

it("refreshes nothing before the form's list is loaded", async () => {
	const { store, calls } = setup();
	void store.getState().setCwd("/project");
	const before = calls.length;
	await store.getState().refreshModels();
	expect(calls).toHaveLength(before);
});

it("starts with per-launch overrides using the web scalar precedence without saving defaults", async () => {
	const { store, calls } = setup();
	const loading = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await loading;
	store.getState().selectModel(model);
	store.getState().setReasoning("low");
	store.getState().setLaunchOverrides({
		model: "q/advanced",
		reasoningEffort: "high",
		maxRounds: 0,
		env: { EMPTY: "" },
		modelFallbacks: [],
	});
	const pending = store.getState().submit();
	const start = calls.find((c) => c.method === "thread/start");
	expect(start?.params).toEqual({
		cwd: "/project",
		model: "q/advanced",
		reasoningEffort: "high",
		launchOverrides: {
			model: "q/advanced",
			reasoningEffort: "high",
			maxRounds: 0,
			env: { EMPTY: "" },
			modelFallbacks: [],
		},
	});
	expect(calls.filter((c) => c.method === "evener/launch/setLayer")).toHaveLength(0);
	start?.response.reject(new Error("reply lost"));
	expect(await pending).toEqual({ status: "failed" });
	expect(store.getState().launchOverrides.maxRounds).toBe(0);
	store.getState().bind(null);
	expect(store.getState().launchOverrides.env).toEqual({ EMPTY: "" });
});

it("keeps per-launch drafts isolated by hub and snapshots caller-owned values", () => {
	const a = createNewSessionStore("a");
	const b = createNewSessionStore("b");
	const overrides = { env: { MODE: "test" } };
	a.getState().setLaunchOverrides(overrides);
	overrides.env.MODE = "changed";
	expect(a.getState().launchOverrides.env).toEqual({ MODE: "test" });
	expect(b.getState().launchOverrides).toEqual({});
	a.getState().setLaunchOverrides({});
	expect(a.getState().launchOverrides).toEqual({});
});

it("lets composer choices replace advanced model and reasoning without retaining a hidden override", async () => {
	const { store, calls } = setup();
	const loading = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await loading;
	store.getState().setLaunchOverrides({
		model: "q/old",
		reasoningEffort: "high",
		maxRounds: 7,
	});
	store.getState().selectModel(model);
	expect(store.getState()).toMatchObject({
		model,
		reasoning: "high",
		launchOverrides: { maxRounds: 7 },
	});
	store.getState().setLaunchOverrides({
		model: "p/a",
		reasoningEffort: "high",
		maxRounds: 7,
	});
	store.getState().setReasoning("low");
	expect(store.getState()).toMatchObject({
		reasoning: "low",
		launchOverrides: { model: "p/a", maxRounds: 7 },
	});
	store.getState().selectModel(null);
	expect(store.getState()).toMatchObject({
		model: null,
		reasoning: "",
		launchOverrides: { maxRounds: 7 },
	});
});

it("submits composer reasoning for a model selected through session options", async () => {
	const { store, calls } = setup();
	const loading = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await loading;
	store.getState().setLaunchOverrides({ model: "p/a", maxRounds: 7 });
	store.getState().setReasoning("low");
	const pending = store.getState().submit();
	const start = calls.find((call) => call.method === "thread/start");
	expect(start?.params).toMatchObject({
		model: "p/a",
		reasoningEffort: "low",
		launchOverrides: { maxRounds: 7 },
	});
	start?.response.resolve({
		thread: { id: "t", evener: { ref: "canonical/t" } },
		turn: {},
	});
	expect(await pending).toMatchObject({ status: "created" });
});

it("revalidates advanced-model composer reasoning on a project-settings round trip", async () => {
	const { store, calls } = setup();
	const loading = store.getState().setCwd("/project");
	calls[0]?.response.resolve({ data: [model] });
	await loading;
	store.getState().setLaunchOverrides({ model: "p/a", maxRounds: 7 });
	store.getState().setReasoning("low");
	const refresh = store.getState().loadModels(true);
	calls[1]?.response.resolve({ data: [model] });
	await refresh;
	expect(store.getState()).toMatchObject({
		model: null,
		reasoning: "low",
		launchOverrides: { model: "p/a", maxRounds: 7 },
	});
	const changed = store.getState().loadModels(true);
	calls[2]?.response.resolve({
		data: [{ ...model, reasoningEffortLevels: ["high"] }],
	});
	await changed;
	expect(store.getState().reasoning).toBe("");
});

it("sends opening images with translated anchors and retains them after an uncertain start", async () => {
	const { store, calls } = setup();
	void store.getState().setCwd("/project");
	store.getState().setPrompt("Look: ");
	store.getState().addImage({
		id: "image-a",
		marker: 1,
		name: "sample.png",
		mediaType: "image/png",
		data: "AQID",
	});
	const pending = store.getState().submit();
	const start = calls.find((call) => call.method === "thread/start");
	expect(start?.params).toMatchObject({
		input: [
			{ type: "text", text: "Look: (attached image 1: sample.png)" },
			{
				type: "image",
				name: "sample.png",
				mediaType: "image/png",
				data: "AQID",
			},
		],
	});
	store.getState().removeImage("image-a");
	expect(store.getState().images).toHaveLength(1);
	start?.response.reject(new Error("lost reply"));
	expect(await pending).toEqual({ status: "failed" });
	store.getState().bind(null);
	expect(store.getState().images[0]?.data).toBe("AQID");
	expect(store.getState().prompt).toBe("Look: [image 1]");
	expect(createNewSessionStore("another-hub").getState().images).toEqual([]);
	store.getState().removeImage("image-a");
	expect(store.getState().images).toEqual([]);
	expect(store.getState().prompt).toBe("Look: ");
});

it("supports image-only creation and snapshots image bytes before sending", async () => {
	const { store, calls } = setup();
	void store.getState().setCwd("/project");
	const image = {
		id: "image-a",
		marker: 1,
		mediaType: "image/png",
		data: "AQID",
	};
	store.getState().addImage(image);
	image.data = "changed";
	store.getState().setPrompt("  ");
	const pending = store.getState().submit();
	const start = calls.find((call) => call.method === "thread/start");
	expect(start?.params).toMatchObject({
		input: [{ type: "image", mediaType: "image/png", data: "AQID" }],
	});
	start?.response.resolve({
		thread: { id: "t", evener: { ref: "local:t" } },
		turn: {},
	});
	expect(await pending).toMatchObject({ status: "created" });
});

it("uses the shared picker pipeline without attaching late results to an abandoned creation form", async () => {
	const { store } = setup();
	const document = creationImageDraft(store);
	const encoding = deferred();
	const started = deferred();
	const selection = new ImageSelection(document, {
		id: () => "photo",
		capture: async () => [],
		pick: async () => [
			{
				uri: "file:///photo.jpg",
				name: "photo.jpg",
				type: "image/jpeg",
				size: 10,
			},
		],
		encode: async () => {
			started.resolve(null);
			return { data: (await encoding.promise) as string, mediaType: "image/jpeg" };
		},
	});
	const choosing = selection.choose();
	await started.promise;
	expect(selection.getSnapshot().busy).toBe(true);
	selection.cancel();
	encoding.resolve("AQID");
	await choosing;
	expect(store.getState().images).toEqual([]);
	await selection.choose();
	expect(document.imagePreviews()).toEqual([{ marker: 2, name: "photo.jpg", mediaType: "image/jpeg", data: "AQID" }]);
	expect(store.getState().prompt).toBe("[image 2]");
	document.removeImage("photo");
	expect(document.imagePreviews()).toEqual([]);
	expect(store.getState().prompt).toBe("");
});

const answer = (calls: ReturnType<typeof setup>["calls"], method: string, forwarded: string | null, value: unknown) => {
	const call = calls.find(
		(c) => c.method === method && (forwarded === null || (c.params as { method?: string }).method === forwarded),
	);
	if (!call) throw new Error(`no ${forwarded ?? method} request`);
	calls.splice(calls.indexOf(call), 1);
	call.response.resolve(value);
};
const flush = () => new Promise((resolve) => setTimeout(resolve, 0));

// changeHost ends by reading the new host's models, so each test answers that
// read before awaiting the change.
it("reads another host's projects and models through the hub, and starts there (Review Focus 1)", async () => {
	const { store, calls } = setup();
	const moving = store.getState().changeHost("paradise-park", "paradise-park");
	answer(calls, "evener/host/request", "evener/projects/recent", { data: ["/Users/jesse/git/evener"] });
	await flush();
	expect(store.getState()).toMatchObject({ source: "paradise-park", cwd: "/Users/jesse/git/evener", hostNote: null });
	answer(calls, "evener/host/request", "model/list", { data: [model] });
	await moving;
	const started = store.getState().submit();
	const start = calls.find((c) => c.method === "thread/start");
	expect(start?.params).toMatchObject({ cwd: "/Users/jesse/git/evener", source: "paradise-park" });
	answer(calls, "thread/start", null, { thread: { id: "t", evener: { ref: "paradise-park:t" } }, turn: {} });
	expect(await started).toMatchObject({ status: "created" });
});

it("keeps the project when the new host has it, and moves it with a note when it doesn't (ruling 17)", async () => {
	const { store, calls } = setup();
	await store.getState().setCwd("/home/jesse/git/evener", false);
	const kept = store.getState().changeHost("paradise-park", "paradise-park");
	answer(calls, "evener/host/request", "evener/path/validate", { path: "/home/jesse/git/evener", valid: true });
	answer(calls, "evener/host/request", "evener/projects/recent", { data: ["/Users/jesse/git/docs"] });
	await flush();
	expect(store.getState()).toMatchObject({ cwd: "/home/jesse/git/evener", hostNote: null });
	answer(calls, "evener/host/request", "model/list", { data: [model] });
	await kept;
	const moved = store.getState().changeHost("local", "magic-kingdom");
	answer(calls, "evener/path/validate", null, { path: "/home/jesse/git/evener", valid: false });
	answer(calls, "evener/projects/recent", null, { data: ["/home/jesse/git/docs"] });
	await flush();
	expect(store.getState()).toMatchObject({
		cwd: "/home/jesse/git/docs",
		hostNote: "evener isn't on magic-kingdom, so the project changed to docs.",
	});
	answer(calls, "model/list", null, { data: [model] });
	await moved;
});

it("keeps the project when the new host can't say whether it has it", async () => {
	const { store, calls } = setup();
	await store.getState().setCwd("/home/jesse/git/evener", false);
	const moving = store.getState().changeHost("paradise-park", "paradise-park");
	const validate = calls.find((c) => (c.params as { method?: string }).method === "evener/path/validate");
	validate?.response.reject(new Error("host went away"));
	answer(calls, "evener/host/request", "evener/projects/recent", { data: ["/Users/jesse/git/docs"] });
	await flush();
	expect(store.getState()).toMatchObject({ cwd: "/home/jesse/git/evener", hostNote: null });
	answer(calls, "evener/host/request", "model/list", { data: [model] });
	await moving;
});

it("drops answers for the host it just left (Review Focus 2)", async () => {
	const { store, calls } = setup();
	const leaving = store.getState().changeHost("paradise-park", "paradise-park");
	const staleRecent = calls.find((c) => (c.params as { method?: string }).method === "evener/projects/recent");
	const arriving = store.getState().changeHost("local", "magic-kingdom");
	answer(calls, "evener/projects/recent", null, { data: ["/home/jesse/git/evener"] });
	await flush();
	answer(calls, "model/list", null, { data: [model] });
	await arriving;
	staleRecent?.response.resolve({ data: ["/Users/jesse/git/elsewhere"] });
	await leaving;
	expect(store.getState()).toMatchObject({ source: "local", cwd: "/home/jesse/git/evener" });
	expect(store.getState().projects).toEqual(["/home/jesse/git/evener"]);
	expect(calls.some((c) => (c.params as { method?: string }).method === "model/list")).toBe(false);
});

it("drops the host-change line once you choose a project yourself", async () => {
	const { store } = setup();
	store.setState({ hostNote: "evener isn't on paradise-park, so the project changed to docs." });
	await store.getState().setCwd("/Users/jesse/git/evener", false);
	expect(store.getState().hostNote).toBeNull();
});

it("applies a setup and settles its model against the host's list", async () => {
	const { store, calls } = setup();
	store.getState().applySetup({
		host: "local",
		cwd: "/project",
		model: { provider: "p", model: "a" },
		effort: "high",
		overrides: { sandbox: "read-only", enabledPlugins: ["superpowers"] },
	});
	expect(store.getState()).toMatchObject({
		source: "local",
		cwd: "/project",
		reasoning: "high",
		launchOverrides: { sandbox: "read-only", enabledPlugins: ["superpowers"] },
	});
	answer(calls, "model/list", null, { data: [model] });
	await flush();
	expect(store.getState().model).toEqual(model);
	expect(store.getState().reasoning).toBe("high");
});

it.each([
	[
		"a setup",
		(store: ReturnType<typeof setup>["store"]) =>
			store.getState().applySetup({ host: "local", cwd: "/project", model: null, effort: "", overrides: {} }),
	],
])("drops a stale per-launch model and effort when %s is applied, as choosing a model does", (_name, apply) => {
	const { store } = setup();
	store.getState().setLaunchOverrides({ model: "p/stale", reasoningEffort: "max", sandbox: "read-only" });
	apply(store);
	const overrides = store.getState().launchOverrides;
	expect(overrides.model).toBeUndefined();
	expect(overrides.reasoningEffort).toBeUndefined();
});

it("restores a draft's host, and a draft saved before hosts as the hub's own machine (ruling 28)", () => {
	const saved = new Map<string, CreationDraft>();
	const storage = () => ({
		read: (hubId: string) => saved.get(hubId) ?? null,
		write: (hubId: string, draft: CreationDraft) => {
			saved.set(hubId, structuredClone(draft));
		},
		clear: (hubId: string) => saved.delete(hubId),
	});
	const draft: CreationDraft = {
		cwd: "/project",
		prompt: "",
		harness: "",
		model: null,
		reasoning: "",
		launchOverrides: {},
		images: [],
		unconfirmed: false,
	};
	saved.set("before", draft);
	saved.set("remote", { ...draft, source: "paradise-park" });
	expect(createNewSessionStore("before", storage).getState().source).toBe("local");
	const remote = createNewSessionStore("remote", storage);
	expect(remote.getState().source).toBe("paradise-park");
	remote.getState().setPrompt("hello");
	expect(saved.get("remote")).toMatchObject({ source: "paradise-park", prompt: "hello" });
});

it("keeps the new host's projects when the old host's recent list answers late", async () => {
	const { store, calls } = setup();
	const metadata = store.getState().loadMetadata();
	const staleRecent = calls.find((c) => c.method === "evener/projects/recent");
	const moving = store.getState().changeHost("paradise-park", "paradise-park");
	answer(calls, "evener/host/request", "evener/projects/recent", { data: ["/Users/jesse/git/evener"] });
	await flush();
	answer(calls, "evener/host/request", "model/list", { data: [model] });
	await moving;
	if (staleRecent) calls.splice(calls.indexOf(staleRecent), 1);
	staleRecent?.response.resolve({ data: ["/home/jesse/git/evener"] });
	await metadata;
	expect(store.getState().projects).toEqual(["/Users/jesse/git/evener"]);
});

it("won't start while a host change is still placing the project, even on the hub's default model", async () => {
	const { store, calls } = setup();
	await store.getState().setCwd("/home/jesse/git/evener", false);
	const moving = store.getState().changeHost("paradise-park", "paradise-park");
	expect(store.getState().movingHost).toBe(true);
	expect(await store.getState().submit()).toEqual({ status: "blocked" });
	expect(calls.some((c) => c.method === "thread/start")).toBe(false);
	answer(calls, "evener/host/request", "evener/path/validate", { path: "/home/jesse/git/evener", valid: false });
	answer(calls, "evener/host/request", "evener/projects/recent", { data: ["/Users/jesse/git/docs"] });
	await flush();
	expect(store.getState().movingHost).toBe(false);
	answer(calls, "evener/host/request", "model/list", { data: [model] });
	await moving;
});

it("drops a host change's answers once the connection changes, and stops placing", async () => {
	const { store, calls } = setup();
	await store.getState().setCwd("/Users/jesse/git/evener", false);
	const moving = store.getState().changeHost("paradise-park", "paradise-park");
	const validate = calls.find((c) => (c.params as { method?: string }).method === "evener/path/validate");
	const recent = calls.find((c) => (c.params as { method?: string }).method === "evener/projects/recent");
	store.getState().bind(null);
	expect(store.getState().movingHost).toBe(false);
	validate?.response.resolve({ path: "/Users/jesse/git/evener", valid: false });
	recent?.response.resolve({ data: ["/Users/jesse/git/docs"] });
	await moving;
	expect(store.getState()).toMatchObject({ cwd: "/Users/jesse/git/evener", hostNote: null, movingHost: false });
});

it("keeps a project chosen while a host change was still answering (not the host's recent one)", async () => {
	const { store, calls } = setup();
	const moving = store.getState().changeHost("paradise-park", "paradise-park");
	await store.getState().setCwd("/Users/jesse/git/mine", false);
	answer(calls, "evener/host/request", "evener/projects/recent", { data: ["/Users/jesse/git/evener"] });
	await moving;
	expect(store.getState()).toMatchObject({ source: "paradise-park", cwd: "/Users/jesse/git/mine", hostNote: null });
	expect(store.getState().projects).toEqual(["/Users/jesse/git/evener"]);
	expect(store.getState().movingHost).toBe(false);
});

it("forgets a saved draft's pending model once the form moves somewhere else", async () => {
	const calls: { method: string; params: unknown; response: ReturnType<typeof deferred> }[] = [];
	const service = createNewSessionService({
		request(method: string, params: unknown) {
			const response = deferred();
			calls.push({ method, params, response });
			return response.promise;
		},
	} as ConversationClientLike);
	const { saved, storage } = memoryDrafts();
	saved.set("hub-a", {
		source: "local",
		cwd: "/project",
		prompt: "",
		harness: "",
		model: null,
		reasoning: "",
		launchOverrides: { model: "p/a" },
		images: [],
		unconfirmed: false,
	});
	const store = createNewSessionStore("hub-a", storage);
	store.getState().bind(service);
	const reading = store.getState().loadModels(true);
	const failed = calls.find((c) => c.method === "model/list");
	if (failed) calls.splice(calls.indexOf(failed), 1);
	failed?.response.reject(new Error("offline"));
	await reading;
	const moved = store.getState().setCwd("/other");
	answer(calls, "model/list", null, { data: [model] });
	await moved;
	expect(store.getState().model).toBeNull();
});

it("reads the recent projects of the host an applied setup names, dropping the old host's at once", async () => {
	const { store, calls } = setup();
	const metadata = store.getState().loadMetadata();
	answer(calls, "evener/projects/recent", null, { data: ["/home/jesse/git/evener"] });
	await metadata;
	expect(store.getState().projects).toEqual(["/home/jesse/git/evener"]);
	store
		.getState()
		.applySetup({ host: "paradise-park", cwd: "/Users/jesse/git/evener", model: null, effort: "", overrides: {} });
	expect(store.getState().projects).toEqual([]);
	answer(calls, "evener/host/request", "evener/projects/recent", { data: ["/Users/jesse/git/evener"] });
	answer(calls, "evener/host/request", "model/list", { data: [model] });
	await flush();
	expect(store.getState().projects).toEqual(["/Users/jesse/git/evener"]);
});

it("drops a model list for the place the form left when a setup is applied", async () => {
	const { store, calls } = setup();
	const stale = store.getState().setCwd("/one");
	const staleModels = calls.find((c) => c.method === "model/list");
	store.getState().applySetup({ host: "local", cwd: "/two", model: null, effort: "", overrides: {} });
	if (staleModels) calls.splice(calls.indexOf(staleModels), 1);
	staleModels?.response.resolve({ data: [{ provider: "stale", model: "old" }] });
	await stale;
	expect(store.getState().models).toEqual([]);
	answer(calls, "model/list", null, { data: [model] });
	await flush();
	expect(store.getState().models).toEqual([model]);
});

it("restores a draft with an empty host as the hub's own machine", () => {
	const saved = new Map<string, CreationDraft>();
	const storage = () => ({
		read: (hubId: string) => saved.get(hubId) ?? null,
		write: (hubId: string, draft: CreationDraft) => {
			saved.set(hubId, structuredClone(draft));
		},
		clear: (hubId: string) => saved.delete(hubId),
	});
	saved.set("hub", {
		source: "",
		cwd: "/project",
		prompt: "",
		harness: "",
		model: null,
		reasoning: "",
		launchOverrides: {},
		images: [],
		unconfirmed: false,
	});
	expect(createNewSessionStore("hub", storage).getState().source).toBe("local");
});

function memoryDrafts() {
	const saved = new Map<string, CreationDraft>();
	const storage = () => ({
		read: (hubId: string) => saved.get(hubId) ?? null,
		write: (hubId: string, draft: CreationDraft) => {
			saved.set(hubId, structuredClone(draft));
		},
		clear: (hubId: string) => saved.delete(hubId),
	});
	return { saved, storage };
}

it("discards the saved draft and empties the form, leaving other hubs' drafts alone", async () => {
	const { saved, storage } = memoryDrafts();
	const other = createNewSessionStore("hub-b", storage);
	other.getState().setPrompt("keep me");
	const store = createNewSessionStore("hub-a", storage);
	await store.getState().setCwd("/project", false);
	store.getState().setPrompt("throw me away");
	store.getState().setLaunchOverrides({ enabledPlugins: ["superpowers"] });
	expect(saved.get("hub-a")).toMatchObject({ prompt: "throw me away" });
	store.getState().discard();
	expect(store.getState()).toMatchObject({
		source: "local",
		cwd: "",
		prompt: "",
		images: [],
		model: null,
		reasoning: "",
		launchOverrides: {},
		error: null,
	});
	expect(saved.has("hub-a")).toBe(false);
	expect(saved.get("hub-b")).toMatchObject({ prompt: "keep me" });
	expect(createNewSessionStore("hub-a", storage).getState().prompt).toBe("");
});

it("keeps the plugin selection and sends nothing when the plugin check fails", async () => {
	const { store, calls } = setup();
	await store.getState().setCwd("/project", false);
	store.getState().setLaunchOverrides({ enabledPlugins: ["superpowers"] });
	const started = store.getState().submit();
	const preview = calls.find((c) => c.method === "evener/plugin/preview");
	preview?.response.reject(new Error("socket closed"));
	expect(await started).toEqual({ status: "failed" });
	expect(calls.some((c) => c.method === "thread/start")).toBe(false);
	expect(store.getState().launchOverrides.enabledPlugins).toEqual(["superpowers"]);
	expect(store.getState().error).not.toBeNull();
	expect(store.getState().startMayRepeat()).toBe(false);
});

it("starts with the native default without an explicit harness", async () => {
	const { store, calls } = setup();
	const metadata = store.getState().loadMetadata();
	answer(calls, "evener/projects/recent", null, { data: ["/project"] });
	await metadata;
	await store.getState().setCwd("/project", false);
	const started = store.getState().submit();
	const start = calls.find((c) => c.method === "thread/start");
	expect(start?.params).toEqual({ cwd: "/project" });
	answer(calls, "thread/start", null, { thread: { id: "t", evener: { ref: "canonical/t" } }, turn: {} });
	await started;
});

it("saves the empty form over the draft when the device won't delete it", async () => {
	const { saved, storage } = memoryDrafts();
	const store = createNewSessionStore("hub-a", () => ({
		...storage(),
		clear: () => {
			throw new Error("disk full");
		},
	}));
	await store.getState().setCwd("/project", false);
	store.getState().setPrompt("throw me away");
	store.getState().discard();
	expect(store.getState()).toMatchObject({ cwd: "", prompt: "" });
	expect(saved.get("hub-a")).toMatchObject({ cwd: "", prompt: "" });
});

it("keeps the host's recent models with its list, and drops both when the form moves", async () => {
	const { store, calls } = setup();
	const other = { provider: "q", model: "b" };
	const loading = store.getState().setCwd("/project");
	answer(calls, "model/list", null, { data: [model, other], recent: [other] });
	await loading;
	expect(store.getState().recentModels).toEqual([other]);
	const moving = store.getState().changeHost("paradise-park", "paradise-park");
	expect(store.getState().recentModels).toEqual([]);
	answer(calls, "evener/host/request", "evener/path/validate", { path: "/project", valid: true });
	answer(calls, "evener/host/request", "evener/projects/recent", { data: [] });
	await flush();
	answer(calls, "evener/host/request", "model/list", { data: [model] });
	await moving;
	expect(store.getState().recentModels).toEqual([]);
});

/** A store over `saved`, bound to a hub whose model list is `models`, with every
 * request recorded. */
function restored(draft: Partial<CreationDraft>, models: unknown[]) {
	const { saved, storage } = memoryDrafts();
	saved.set("hub-a", {
		source: "local",
		cwd: "/project",
		prompt: "go",
		harness: "",
		model: null,
		reasoning: "",
		launchOverrides: {},
		images: [],
		unconfirmed: false,
		...draft,
	});
	const requests: { method: string; params: unknown }[] = [];
	const store = createNewSessionStore("hub-a", storage);
	store.getState().bind(
		createNewSessionService({
			request: async (method: string, params: unknown) => {
				requests.push({ method, params });
				if (method === "model/list") return { data: models };
				return { thread: { id: "t", evener: { ref: "local:t" } }, turn: {} };
			},
		} as ConversationClientLike),
	);
	return { store, requests, saved };
}

it("makes a saved per-launch model the form's choice when the host lists it", async () => {
	const { store, requests } = restored({ launchOverrides: { model: "p/a", reasoningEffort: "high", maxRounds: 7 } }, [
		model,
	]);
	await store.getState().loadModels(true);
	expect(store.getState()).toMatchObject({ model, reasoning: "high", launchOverrides: { maxRounds: 7 } });
	await store.getState().submit();
	expect(requests.find((r) => r.method === "thread/start")?.params).toMatchObject({
		model: "a",
		modelProvider: "p",
		reasoningEffort: "high",
		launchOverrides: { maxRounds: 7 },
	});
});

it("never sends a saved per-launch model the host doesn't list", async () => {
	const { store, requests } = restored({ launchOverrides: { model: "gone/old", maxRounds: 7 } }, [model]);
	await store.getState().loadModels(true);
	expect(store.getState().model).toBeNull();
	await store.getState().submit();
	const start = requests.find((r) => r.method === "thread/start")?.params as Record<string, unknown>;
	expect(start).not.toHaveProperty("model");
	expect(start.launchOverrides).toEqual({ maxRounds: 7 });
});

// A per-launch effort with no model, which only an older build could save,
// is dropped: the form's effort belongs to its model, and with Hub default
// there is no model whose levels could take it.
it("drops a saved per-launch effort that came with no model", async () => {
	const { store, requests } = restored({ launchOverrides: { reasoningEffort: "high", maxRounds: 7 } }, [model]);
	await store.getState().loadModels(true);
	expect(store.getState()).toMatchObject({ model: null, reasoning: "", launchOverrides: { maxRounds: 7 } });
	await store.getState().submit();
	const start = requests.find((r) => r.method === "thread/start")?.params as Record<string, unknown>;
	expect(start).not.toHaveProperty("reasoningEffort");
	expect(start.launchOverrides).toEqual({ maxRounds: 7 });
});

describe("a start that lands clears only the draft it started", () => {
	function repository() {
		const { port } = openSqliteSyncDouble();
		const drafts = new CreationDraftRepository(port);
		return () => drafts;
	}
	function heldHub() {
		const starts: ReturnType<typeof deferred>[] = [];
		const service = createNewSessionService({
			request(method: string) {
				if (method === "thread/start") {
					const start = deferred();
					starts.push(start);
					return start.promise;
				}
				return Promise.resolve({ data: [] });
			},
		} as unknown as ConversationClientLike);
		return { service, starts };
	}
	const landed = { thread: { id: "t", evener: { ref: "local:t" } }, turn: {} };

	it("clears the draft and empties the form when the draft is still the one it started", async () => {
		const storage = repository();
		const { service, starts } = heldHub();
		const store = createNewSessionStore("hub-a", storage);
		store.getState().bind(service);
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("fix the flaky test");
		const started = store.getState().submit();
		await flush();
		starts[0]?.resolve(landed);
		expect(await started).toMatchObject({ status: "created" });
		expect(storage().read("hub-a")).toBeNull();
		expect(store.getState()).toMatchObject({ cwd: "", prompt: "" });
	});

	/** A repository whose clear or write fails once `failing` says so. */
	function failingRepository(failing: { clear?: boolean; write?: boolean }) {
		const drafts = repository();
		return () => ({
			read: (hubId: string) => drafts().read(hubId),
			write: (hubId: string, draft: CreationDraft) => {
				if (failing.write) throw new Error("disk full");
				drafts().write(hubId, draft);
			},
			clear: (hubId: string) => {
				if (failing.clear) throw new Error("disk full");
				drafts().clear(hubId);
			},
		});
	}

	it("keeps the draft, held, when the device won't clear it after the start lands", async () => {
		const failing = { clear: false };
		const storage = failingRepository(failing);
		const { service, starts } = heldHub();
		const store = createNewSessionStore("hub-a", storage);
		store.getState().bind(service);
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("fix the flaky test");
		const started = store.getState().submit();
		await flush();
		failing.clear = true;
		starts[0]?.resolve(landed);
		expect(await started).toMatchObject({ status: "created" });
		// The session exists: the draft stays, and Start can't send it again.
		expect(storage().read("hub-a")).toMatchObject({ prompt: "fix the flaky test", unconfirmed: true });
		expect(store.getState()).toMatchObject({
			prompt: "fix the flaky test",
			error: expect.stringContaining("The session was created"),
		});
		expect(store.getState().startMayRepeat()).toBe(true);
		expect(await store.getState().submit()).toEqual({ status: "blocked" });
		expect(starts).toHaveLength(1);
	});

	it("keeps the draft, held, when saving the host's fill-ins failed while the start was out", async () => {
		const failing = { write: false };
		const storage = failingRepository(failing);
		let models: unknown[] = [model];
		const start = deferred();
		const store = createNewSessionStore("hub-a", storage);
		store.getState().bind(
			createNewSessionService({
				request: (method: string) => (method === "model/list" ? Promise.resolve({ data: models }) : start.promise),
			} as unknown as ConversationClientLike),
		);
		await store.getState().setCwd("/project");
		store.getState().selectModel(model);
		store.getState().setReasoning("high");
		store.getState().setPrompt("go");
		const started = store.getState().submit();
		await flush();
		// The host drops the effort, and the device won't save the change.
		failing.write = true;
		models = [{ ...model, reasoningEffortLevels: ["low"] }];
		await store.getState().loadModels(true);
		start.resolve(landed);
		expect(await started).toMatchObject({ status: "created" });
		// What's stored is this start's draft before the fill-in: it stays, held.
		expect(storage().read("hub-a")).toMatchObject({ prompt: "go", reasoning: "high", unconfirmed: true });
		expect(store.getState()).toMatchObject({ prompt: "go", error: expect.stringContaining("The session was created") });
		expect(store.getState().startMayRepeat()).toBe(true);
	});
});

it("changes nothing in a form whose start is on its way (#3104)", async () => {
	const { store, calls } = setup();
	await store.getState().setCwd("/project", false);
	store.getState().setPrompt("go");
	store.getState().selectModel(null);
	const started = store.getState().submit();
	await flush();
	const before = { ...store.getState() };
	await store.getState().setCwd("/elsewhere");
	store.getState().setPrompt("something else");
	store.getState().setReasoning("high");
	store.getState().selectModel(model);
	store.getState().setLaunchOverrides({ maxRounds: 3 });
	store.getState().addImage({ id: "photo", marker: 1, mediaType: "image/png", data: "AQID" });
	await store.getState().changeHost("paradise-park", "paradise-park");
	store.getState().applySetup({ host: "paradise-park", cwd: "/elsewhere", model: null, effort: "high", overrides: {} });
	store.getState().discard();
	expect(store.getState()).toMatchObject({
		source: before.source,
		cwd: before.cwd,
		prompt: before.prompt,
		images: before.images,
		reasoning: before.reasoning,
		model: before.model,
		launchOverrides: before.launchOverrides,
		submitting: true,
	});
	answer(calls, "thread/start", null, { thread: { id: "t", evener: { ref: "local:t" } }, turn: {} });
	await started;
});

describe("a start that may already exist (#3104)", () => {
	it("holds the same draft back after a rebind leaves its start uncertain, until the draft changes", async () => {
		const { store, calls } = setup();
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("go");
		expect(store.getState().startMayRepeat()).toBe(false);
		const started = store.getState().submit();
		await flush();
		// The connection comes back as a new one while the start is out.
		store.getState().bind(null);
		expect(store.getState()).toMatchObject({ submitting: false, unconfirmedCreation: true });
		expect(store.getState().startMayRepeat()).toBe(true);
		store.getState().setPrompt("go, and also fix the docs");
		expect(store.getState().startMayRepeat()).toBe(false);
		store.getState().setPrompt("go");
		expect(store.getState().startMayRepeat()).toBe(true);
		// The old request settles later, on the connection it went out on.
		answer(calls, "thread/start", null, { thread: { id: "t", evener: { ref: "local:t" } }, turn: {} });
		expect(await started).toEqual({ status: "obsolete" });
	});

	it("holds back a restored draft whose start couldn't be confirmed", () => {
		const { saved, storage } = memoryDrafts();
		saved.set("hub-a", {
			source: "local",
			cwd: "/project",
			prompt: "go",
			harness: "",
			model: null,
			reasoning: "",
			launchOverrides: {},
			images: [],
			unconfirmed: true,
		});
		const store = createNewSessionStore("hub-a", storage);
		expect(store.getState().startMayRepeat()).toBe(true);
		store.getState().discard();
		expect(store.getState().startMayRepeat()).toBe(false);
	});
});

it("retires for a removed hub: unbound, marked retired, and starts nothing more (#3104)", async () => {
	const { store, calls } = setup();
	await store.getState().setCwd("/project", false);
	store.getState().setPrompt("go");
	const started = store.getState().submit();
	await flush();
	expect(store.getState().retired).toBe(false);
	store.getState().retire();
	expect(store.getState()).toMatchObject({ retired: true, submitting: false });
	answer(calls, "thread/start", null, { thread: { id: "t", evener: { ref: "local:t" } }, turn: {} });
	expect(await started).toEqual({ status: "obsolete" });
	expect(await store.getState().submit()).toEqual({ status: "blocked" });
});

describe("an uncertain start across a reopen (#3104)", () => {
	/** A draft whose start went out, then lost its connection: uncertain. */
	async function uncertain() {
		const { saved, storage } = memoryDrafts();
		const own = createNewSessionStore("hub-a", storage);
		own.getState().bind(
			createNewSessionService({
				// The start never answers; nothing else is asked.
				request: () => new Promise(() => {}),
			} as unknown as ConversationClientLike),
		);
		await own.getState().setCwd("/project", false);
		own.getState().setPrompt("go");
		void own.getState().submit();
		await flush();
		own.getState().bind(null);
		return { own, saved, storage };
	}

	it("still holds the unchanged draft after the app reopens", async () => {
		const { storage } = await uncertain();
		const reopened = createNewSessionStore("hub-a", storage);
		expect(reopened.getState()).toMatchObject({ unconfirmedCreation: true, prompt: "go" });
		expect(reopened.getState().startMayRepeat()).toBe(true);
	});

	it("doesn't hold a draft edited since, after the app reopens", async () => {
		const { own, saved, storage } = await uncertain();
		own.getState().setPrompt("go, and fix the docs");
		expect(saved.get("hub-a")).toMatchObject({ prompt: "go, and fix the docs", unconfirmed: false });
		const reopened = createNewSessionStore("hub-a", storage);
		expect(reopened.getState().startMayRepeat()).toBe(false);
		// Put back as sent, it says a start may exist again.
		own.getState().setPrompt("go");
		expect(saved.get("hub-a")).toMatchObject({ prompt: "go", unconfirmed: true });
	});
});

describe("idempotent thread/start with clientMutationId", () => {
	function sqliteStorage() {
		const { database, port } = openSqliteSyncDouble();
		const drafts = new CreationDraftRepository(port);
		return { database, storage: () => drafts };
	}

	function capableClient(
		handler: (method: string, params: unknown) => Promise<unknown>,
		threadStartIdempotency = true,
	): ConversationClientLike {
		return {
			state: "ready",
			onReady: () => () => {},
			onStateChange: () => () => {},
			onNotification: () => () => {},
			initializeResult: {
				serverInfo: { name: "hub", version: "1.0.0" },
				protocolVersion: "evener-appwire-v7",
				sourceId: "local",
				features: {
					threadList: true,
					threadTurnsList: true,
					turnStart: true,
					turnSteer: true,
					threadClear: true,
					threadShutdown: true,
					forkFromTurn: true,
					tasks: true,
					transcriptList: true,
					modelList: true,
					directoryComplete: true,
					auth: true,
					threadStartIdempotency,
				},
			},
			request: handler as ConversationClientLike["request"],
		};
	}

	it("persists clientMutationId in SQLite before dispatch, survives disconnect and reopen, retries with the same ID, and clears cleanly", async () => {
		const { database, storage } = sqliteStorage();
		try {
			const sentIds: string[] = [];
			const firstReply = deferred();
			let attempt = 0;
			const firstClient = capableClient(async (method, params) => {
				if (method === "thread/start") {
					const startParams = params as { clientMutationId?: string };
					sentIds.push(startParams.clientMutationId ?? "");
					expect(storage().read("hub-a")).toMatchObject({
						unconfirmed: true,
						clientMutationId: startParams.clientMutationId,
					});
					attempt += 1;
					if (attempt === 1) return firstReply.promise;
				}
				return { data: [] };
			});
			const store = createNewSessionStore("hub-a", storage);
			store.getState().bind(createNewSessionService(firstClient));
			await store.getState().setCwd("/project", false);
			store.getState().setPrompt("retry me");

			const pending = store.getState().submit();
			await flush();
			expect(sentIds).toHaveLength(1);
			const initialId = sentIds[0];
			expect(initialId).toBeTruthy();

			// Disconnect mid-flight -> store allows safe retry once reconnected.
			store.getState().bind(null);
			firstReply.reject(new Error("socket closed"));
			expect(await pending).toEqual({ status: "obsolete" });
			expect(storage().read("hub-a")?.clientMutationId).toBe(initialId);

			// Simulate app restart reading from SQLite.
			const reopened = createNewSessionStore("hub-a", storage);
			expect(reopened.getState().unconfirmedCreation).toBe(true);
			expect(reopened.getState().error).toBeTruthy();

			const retryService = createNewSessionService(
				capableClient(async (method, params) => {
					if (method === "thread/start") {
						const startParams = params as { clientMutationId?: string };
						sentIds.push(startParams.clientMutationId ?? "");
						if (sentIds.length === 2) throw new Error("transient drop");
						return {
							thread: { id: "t-rec", evener: { ref: "local:t-rec" } },
							turn: { id: "turn_1", status: "inProgress" },
						};
					}
					return { data: [] };
				}),
			);
			reopened.getState().bind(retryService);
			expect(reopened.getState().supportsStartIdempotency).toBe(true);
			expect(reopened.getState().startMayRepeat()).toBe(false);

			expect(await reopened.getState().submit()).toEqual({ status: "failed" });
			expect(reopened.getState().startMayRepeat()).toBe(false);
			expect(storage().read("hub-a")?.clientMutationId).toBe(initialId);

			const outcome = await reopened.getState().submit();
			expect(outcome).toMatchObject({ status: "created", thread: { evener: { ref: "local:t-rec" } } });
			expect(sentIds).toEqual([initialId, initialId, initialId]);
			expect(reopened.getState().error).toBeNull();
			expect(storage().read("hub-a")).toBeNull();
		} finally {
			database.close();
		}
	});

	it("retries a saved pre-upgrade markerless photo launch under its original mutation ID and returns the existing session", async () => {
		const { database, storage } = sqliteStorage();
		try {
			const originalId = "saved-photo-launch-mutation-id";
			storage().write("hub-a", {
				source: "local",
				cwd: "/project",
				prompt: "Look: [image 1]",
				harness: "",
				model: null,
				reasoning: "",
				manager: false,
				launchOverrides: {},
				images: [{ id: "image-a", marker: 1, name: "sample.png", mediaType: "image/png", data: "AQID" }],
				unconfirmed: true,
				clientMutationId: originalId,
			});

			// Simulate a hub that already accepted the pre-upgrade markerless
			// photo thread/start under originalId and hashes the canonical input.
			const canonical = (value: unknown): string =>
				JSON.stringify(value, (_key, v) =>
					v && typeof v === "object" && !Array.isArray(v)
						? Object.fromEntries(
								Object.keys(v as Record<string, unknown>)
									.sort()
									.map((k) => [k, (v as Record<string, unknown>)[k]]),
							)
						: v,
				);
			const preUpgradeInput = [
				{ type: "text", text: "Look: (attached image 1: sample.png)" },
				{ type: "image", name: "sample.png", mediaType: "image/png", data: "AQID" },
			];
			const sentStarts: Array<{ clientMutationId?: string; input?: unknown }> = [];
			const retryService = createNewSessionService(
				capableClient(async (method, params) => {
					if (method === "thread/start") {
						const startParams = params as { clientMutationId?: string; input?: unknown };
						sentStarts.push(startParams);
						if (
							startParams.clientMutationId === originalId &&
							canonical(startParams.input) === canonical(preUpgradeInput)
						) {
							return {
								thread: { id: "t-existing", evener: { ref: "local:t-existing" } },
								turn: { id: "turn_1", status: "inProgress" },
							};
						}
						throw new WireError("mutation ID already used for another payload", -32600, {
							clientMutationId: startParams.clientMutationId,
							mutationOutcome: "notAccepted",
							retryDisposition: "none",
						});
					}
					return { data: [] };
				}),
			);

			const reopened = createNewSessionStore("hub-a", storage);
			reopened.getState().bind(retryService);
			expect(reopened.getState().unconfirmedCreation).toBe(true);
			expect(reopened.getState().startMayRepeat()).toBe(false);

			const outcome = await reopened.getState().submit();
			expect(outcome).toMatchObject({ status: "created", thread: { evener: { ref: "local:t-existing" } } });
			expect(sentStarts).toEqual([
				expect.objectContaining({
					clientMutationId: originalId,
					input: preUpgradeInput,
				}),
			]);
			expect(storage().read("hub-a")).toBeNull();
		} finally {
			database.close();
		}
	});

	it("retries an ACP start with its original wire input and key after hidden model and effort eviction", async () => {
		const { storage } = memoryDrafts();
		let models = [model];
		const starts: Array<{ clientMutationId: string }> = [];
		const service = createNewSessionService(
			capableClient(async (method, params) => {
				if (method === "model/list") return { data: models };
				if (method === "evener/harnesses/list") return { data: [{ id: "pi", label: "Pi", kind: "acp" }] };
				if (method === "thread/start") {
					starts.push(params as { clientMutationId: string });
					throw new Error("disconnected");
				}
				return { data: [] };
			}),
		);
		const store = createNewSessionStore("hub-a", storage);
		store.getState().bind(service);
		await store.getState().setCwd("/project");
		store.getState().selectModel(model);
		store.getState().setReasoning("high");
		await store.getState().loadHarnesses();
		store.getState().selectHarness("pi");
		store.getState().setPrompt("go");
		await store.getState().submit();
		const original = starts[0]?.clientMutationId;
		expect(original).toBeTruthy();
		models = [];
		await store.getState().loadModels(true);
		expect(storage().read("hub-a")).toMatchObject({ model: null, reasoning: "", unconfirmed: true });
		const reopened = createNewSessionStore("hub-a", storage);
		reopened.getState().bind(service);
		await reopened.getState().loadHarnesses();
		await reopened.getState().submit();
		const request = {
			cwd: "/project",
			harness: "pi",
			input: [{ type: "text", text: "go" }],
			clientMutationId: original,
		};
		expect(starts).toEqual([request, request]);
		reopened.getState().setPrompt("changed");
		await reopened.getState().submit();
		expect(starts[2]?.clientMutationId).toBeTruthy();
		expect(starts[2]?.clientMutationId).not.toBe(original);
	});

	it("clears clientMutationId on draft edits, model-list changes, host switches, notAccepted, and blocked errors", async () => {
		const { database, storage } = sqliteStorage();
		try {
			const sentIds: Array<string | undefined> = [];
			let mode: "transient" | "notAccepted" | "blocked" | "ok" = "transient";
			let listedModels = [model];
			const store = createNewSessionStore("hub-a", storage);
			store.getState().bind(
				createNewSessionService(
					capableClient(async (method, params) => {
						if (method === "model/list") return { data: listedModels };
						if (method === "evener/host/request") {
							const req = params as { method: string };
							if (req.method === "evener/path/validate") return { path: "/project", valid: true };
							if (req.method === "model/list") return { data: listedModels };
							return { data: [] };
						}
						if (method === "thread/start") {
							sentIds.push((params as { clientMutationId?: string }).clientMutationId);
							if (mode === "transient") throw new Error("socket closed");
							if (mode === "notAccepted") {
								throw new WireError("bad cwd", -32602, {
									evenerErrorInfo: "invalidParams",
									mutationOutcome: "notAccepted",
								});
							}
							if (mode === "blocked") {
								throw new WireError("uncertain", -32000, {
									evenerErrorInfo: "mutationOutcomeUnknown",
									mutationOutcome: "unknown",
									retryDisposition: "blocked",
								});
							}
							return { thread: { id: "t-ok", evener: { ref: "local:t-ok" } }, turn: {} };
						}
						return { data: [] };
					}),
				),
			);
			store.getState().setSources([
				{ id: "local", label: "this host", kind: "local", online: true, threadStartIdempotency: true },
				{ id: "cap-remote", label: "cap-remote", kind: "appwire", online: true, threadStartIdempotency: true },
			]);

			await store.getState().setCwd("/project");
			store.getState().selectModel(model);
			store.getState().setReasoning("high");
			store.getState().setPrompt("v1");
			await store.getState().submit();
			const id1 = sentIds[0];
			expect(id1).toBeTruthy();

			// Model-list refresh with SAME model+effort keeps clientMutationId.
			await store.getState().loadModels(true);
			expect(storage().read("hub-a")?.clientMutationId).toBe(id1);

			// Model-list eviction dropping effort clears clientMutationId so retry never hits ConflictingMutationID.
			listedModels = [{ ...model, reasoningEffortLevels: ["low"] }];
			await store.getState().loadModels(true);
			expect(storage().read("hub-a")?.clientMutationId).toBeUndefined();
			expect(store.getState().startMayRepeat()).toBe(true);

			// Editing prompt clears unconfirmed hold and mints fresh ID.
			store.getState().setPrompt("v2");
			expect(store.getState().startMayRepeat()).toBe(false);
			await store.getState().submit();
			const id2 = sentIds[1];
			expect(id2).toBeTruthy();
			expect(id2).not.toBe(id1);

			// Switching host clears clientMutationId and omits on unsettled/unlisted or older remote; keys capable remote.
			await store.getState().changeHost("cap-remote", "cap-remote");
			expect(storage().read("hub-a")?.clientMutationId).toBeUndefined();
			await store.getState().submit();
			const id3 = sentIds[2];
			expect(id3).toBeTruthy();
			expect(id3).not.toBe(id2);

			// notAccepted clears clientMutationId and allows immediate fresh submit.
			mode = "notAccepted";
			await store.getState().submit();
			expect(sentIds[3]).toBe(id3);
			expect(storage().read("hub-a")?.clientMutationId).toBeUndefined();
			expect(store.getState().unconfirmedCreation).toBe(false);
			expect(store.getState().startMayRepeat()).toBe(false);

			// blocked clears clientMutationId and sets startMayRepeat() === true until edited.
			mode = "blocked";
			await store.getState().submit();
			const id4 = sentIds[4];
			expect(id4).toBeTruthy();
			expect(id4).not.toBe(id3);
			expect(storage().read("hub-a")?.clientMutationId).toBeUndefined();
			expect(store.getState().startMayRepeat()).toBe(true);
			expect(await store.getState().submit()).toEqual({ status: "blocked" });

			store.getState().setPrompt("v3");
			expect(store.getState().startMayRepeat()).toBe(false);
			mode = "ok";
			expect(await store.getState().submit()).toMatchObject({ status: "created" });
			expect(sentIds[5]).not.toBe(id4);
		} finally {
			database.close();
		}
	});

	it("keeps the key of a start whose answer was lost when the host cannot be reached for the retry", async () => {
		const { database, storage } = sqliteStorage();
		try {
			const sentIds: Array<string | undefined> = [];
			const unreachable = new WireError("host unreachable", -32014, {
				evenerErrorInfo: "sessionUnavailable",
				mutationOutcome: "notAccepted",
				retryDisposition: "none",
			});
			let failure: Error | null = unreachable;
			const open = () => {
				const store = createNewSessionStore("hub-a", storage);
				store.getState().bind(
					createNewSessionService(
						capableClient(async (method, params) => {
							if (method === "model/list") return { data: [model] };
							if (method !== "thread/start") return { data: [] };
							sentIds.push((params as { clientMutationId?: string }).clientMutationId);
							if (failure) throw failure;
							return { thread: { id: "t-ok", evener: { ref: "local:t-ok" } }, turn: {} };
						}),
					),
				);
				return store;
			};
			const store = open();
			await store.getState().setCwd("/project");
			store.getState().selectModel(model);
			store.getState().setPrompt("run it once");

			// No earlier press is in doubt: the refusal is final.
			await store.getState().submit();
			expect(store.getState().unconfirmedCreation).toBe(false);
			expect(storage().read("hub-a")?.clientMutationId).toBeUndefined();

			failure = new Error("socket closed");
			await store.getState().submit();
			const inDoubt = sentIds[1];
			expect(inDoubt).toBeTruthy();
			expect(inDoubt).not.toBe(sentIds[0]);

			failure = unreachable;
			await store.getState().submit();
			expect(sentIds[2]).toBe(inDoubt);
			expect(store.getState().unconfirmedCreation).toBe(true);
			expect(store.getState().startMayRepeat()).toBe(false);

			// The doubt outlives the app along with the key.
			const reopened = open();
			await reopened.getState().loadModels();
			await reopened.getState().submit();
			expect(sentIds[3]).toBe(inDoubt);
			expect(storage().read("hub-a")?.clientMutationId).toBe(inDoubt);

			failure = null;
			expect(await reopened.getState().submit()).toMatchObject({ status: "created" });
			expect(sentIds[4]).toBe(inDoubt);
		} finally {
			database.close();
		}
	});

	it("keeps older hubs and older or unsettled remote hosts keyless with startMayRepeat === true after failure", async () => {
		const { database, storage } = sqliteStorage();
		try {
			const sent: Array<Record<string, unknown>> = [];
			const store = createNewSessionStore("hub-a", storage);
			const sources: Source[] = [
				{ id: "local", label: "this host", kind: "local", online: true, threadStartIdempotency: true },
				{ id: "older-remote", label: "older-remote", kind: "appwire", online: true, threadStartIdempotency: false },
			];
			store.getState().bind(
				createNewSessionService(
					capableClient(async (method, params) => {
						if (method === "evener/host/request") {
							const req = params as { method: string };
							if (req.method === "evener/path/validate") return { path: "/remote", valid: true };
							return { data: [] };
						}
						if (method === "thread/start") {
							sent.push(params as Record<string, unknown>);
							throw new Error("drop");
						}
						return { data: [] };
					}, true),
				),
			);
			// Remote host with unsettled sources (null) stays keyless.
			await store.getState().changeHost("older-remote", "older-remote");
			await store.getState().setCwd("/remote", false);
			store.getState().setPrompt("remote");
			expect(store.getState().supportsStartIdempotency).toBe(false);
			expect(await store.getState().submit()).toEqual({ status: "failed" });
			expect("clientMutationId" in (sent[0] ?? {})).toBe(false);
			expect(store.getState().startMayRepeat()).toBe(true);

			// Once manifest settles showing threadStartIdempotency: false, still keyless & held.
			store.getState().setPrompt("remote-2");
			store.getState().setSources(sources);
			expect(store.getState().supportsStartIdempotency).toBe(false);
			expect(await store.getState().submit()).toEqual({ status: "failed" });
			expect("clientMutationId" in (sent[1] ?? {})).toBe(false);
			expect(store.getState().startMayRepeat()).toBe(true);
		} finally {
			database.close();
		}
	});
});

it("keeps an uncertain draft uncertain when the host's models fill in what an older build saved (#3104)", async () => {
	const { store, saved } = restored({ launchOverrides: { model: "p/a", reasoningEffort: "high" }, unconfirmed: true }, [
		model,
	]);
	expect(store.getState().startMayRepeat()).toBe(true);
	await store.getState().loadModels(true);
	// The model the draft named is now the form's own: not an edit.
	expect(store.getState()).toMatchObject({ model, reasoning: "high" });
	expect(store.getState().startMayRepeat()).toBe(true);
	expect(saved.get("hub-a")).toMatchObject({ unconfirmed: true });
	// A real edit still makes it a new draft.
	store.getState().setPrompt("go, and fix the docs");
	expect(store.getState().startMayRepeat()).toBe(false);
	expect(saved.get("hub-a")).toMatchObject({ unconfirmed: false });
});

it("persists nothing once retired, even with its start still out (#3104)", async () => {
	const { saved, storage } = memoryDrafts();
	const store = createNewSessionStore("hub-a", storage);
	const starts: ReturnType<typeof deferred>[] = [];
	store.getState().bind(
		createNewSessionService({
			request: () => {
				const start = deferred();
				starts.push(start);
				return start.promise;
			},
		} as unknown as ConversationClientLike),
	);
	await store.getState().setCwd("/project", false);
	store.getState().setPrompt("go");
	const started = store.getState().submit();
	await flush();
	// The hub is removed: its drafts go first, then its store retires.
	saved.clear();
	store.getState().retire();
	expect(store.getState().retired).toBe(true);
	starts.at(-1)?.resolve({ thread: { id: "t", evener: { ref: "local:t" } }, turn: {} });
	expect(await started).toEqual({ status: "obsolete" });
	// Nothing the retired store does afterwards reaches storage.
	store.getState().setPrompt("anything");
	store.getState().retryStorage();
	expect(saved.size).toBe(0);
});

it("clears the draft it sent even when the host's models change it while the start is out (#3104)", async () => {
	const { saved, storage } = memoryDrafts();
	let models: unknown[] = [model];
	const start = deferred();
	const store = createNewSessionStore("hub-a", storage);
	store.getState().bind(
		createNewSessionService({
			request: (method: string) => (method === "model/list" ? Promise.resolve({ data: models }) : start.promise),
		} as unknown as ConversationClientLike),
	);
	await store.getState().setCwd("/project");
	store.getState().selectModel(model);
	store.getState().setReasoning("high");
	store.getState().setPrompt("go");
	const started = store.getState().submit();
	await flush();
	// A sheet reopened mid-start reloads the host's models, which no longer
	// offer that effort: the host changes the draft, the person doesn't.
	models = [{ ...model, reasoningEffortLevels: ["low"] }];
	await store.getState().loadModels(true);
	expect(store.getState().reasoning).toBe("");
	start.resolve({ thread: { id: "t", evener: { ref: "local:t" } }, turn: {} });
	expect(await started).toMatchObject({ status: "created" });
	expect(saved.has("hub-a")).toBe(false);
	expect(store.getState()).toMatchObject({ prompt: "", unconfirmedCreation: false });
	expect(store.getState().startMayRepeat()).toBe(false);
});

it("refuses to start a draft whose start may exist, whatever a form shows (#3104)", async () => {
	const { store, requests } = restored({ unconfirmed: true }, []);
	await store.getState().loadModels(true);
	expect(store.getState().startMayRepeat()).toBe(true);
	expect(await store.getState().submit()).toEqual({ status: "blocked" });
	expect(requests.map((request) => request.method)).not.toContain("thread/start");
	// Changed, it is a new draft, and starts.
	store.getState().setPrompt("go, and fix the docs");
	expect(await store.getState().submit()).toMatchObject({ status: "created" });
});

describe("a start the hub answers with an error (#3104)", () => {
	function refusing(error: Error) {
		const { saved, storage } = memoryDrafts();
		const store = createNewSessionStore("hub-a", storage);
		store.getState().bind(
			createNewSessionService({
				request: async (method: string) => {
					if (method === "thread/start") throw error;
					return { data: [] };
				},
			} as unknown as ConversationClientLike),
		);
		return { store, saved };
	}

	it("isn't held when the hub says it refused the start before any session existed (#3184)", async () => {
		const { store, saved } = refusing(
			new WireError("cwd is not a directory", -32602, {
				evenerErrorInfo: "invalidParams",
				mutationOutcome: "notAccepted",
			}),
		);
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("go");
		expect(await store.getState().submit()).toEqual({ status: "failed" });
		expect(store.getState().startMayRepeat()).toBe(false);
		expect(store.getState().error).toContain("cwd is not a directory");
		expect(saved.get("hub-a")).toMatchObject({ prompt: "go", unconfirmed: false });
		// Started again, it goes out.
		expect(await store.getState().submit()).toEqual({ status: "failed" });
	});

	it("a refused start keeps the harness diagnostic", async () => {
		const { store } = refusing(
			new WireError("harness could not start", -32602, {
				evenerErrorInfo: "invalidParams",
				mutationOutcome: "notAccepted",
				diagnostic: { id: "pi", launcher: "session", class: "sandbox_refused", headline: "H", nextStep: "N" },
				diagnosticText: "DETAIL-MARKER",
			}),
		);
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("go");
		expect(await store.getState().submit()).toEqual({ status: "failed" });
		expect(store.getState().diagnostic?.diagnostic.class).toBe("sandbox_refused");
		expect(store.getState().diagnostic?.text).toBe("DETAIL-MARKER");
		expect(store.getState().prompt).toBe("go");
	});

	async function failedStart() {
		const store = createNewSessionStore("hub-a");
		store.getState().bind(
			createNewSessionService({
				request: async (method: string) => {
					if (method === "evener/harnesses/list")
						return {
							data: [
								{ id: "pi", label: "Pi", kind: "acp" },
								{ id: "other", label: "Other", kind: "acp" },
							],
						};
					if (method === "thread/start")
						throw new WireError("harness refused", -32602, {
							evenerErrorInfo: "invalidParams",
							mutationOutcome: "notAccepted",
							diagnostic: { id: "pi", launcher: "session", class: "sandbox_refused", headline: "H", nextStep: "N" },
							diagnosticText: "TEXT-MARKER",
						});
					return { data: [] };
				},
			} as unknown as ConversationClientLike),
		);
		await store.getState().loadHarnesses();
		store.getState().selectHarness("pi");
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("go");
		expect(await store.getState().submit()).toEqual({ status: "failed" });
		expect(store.getState().diagnostic).not.toBeNull();
		return store;
	}

	it("a start's diagnostic leaves with the harness or host that failed", async () => {
		const byHarness = await failedStart();
		const message = byHarness.getState().error;
		byHarness.getState().selectHarness("other");
		expect(byHarness.getState().diagnostic).toBeNull();
		expect(byHarness.getState().error).toBe(message);

		const byHost = await failedStart();
		await byHost.getState().changeHost("paradise-park", "paradise-park");
		expect(byHost.getState().diagnostic).toBeNull();
		expect(byHost.getState().error).toBe(message);
	});

	it("a setup that moves the harness or host clears the start's diagnostic and keeps its error", async () => {
		const byHarness = await failedStart();
		const message = byHarness.getState().error;
		const { source } = byHarness.getState();
		byHarness
			.getState()
			.applySetup({ host: source, harness: "other", cwd: "/project", model: null, effort: "", overrides: {} });
		expect(byHarness.getState().diagnostic).toBeNull();
		expect(byHarness.getState().error).toBe(message);

		const byHost = await failedStart();
		byHost
			.getState()
			.applySetup({ host: "paradise-park", harness: "pi", cwd: "/project", model: null, effort: "", overrides: {} });
		expect(byHost.getState().diagnostic).toBeNull();
		expect(byHost.getState().error).toBe(message);
	});

	it("a setup that keeps the host and harness keeps the start's diagnostic", async () => {
		const store = await failedStart();
		const { source, harness } = store.getState();
		store.getState().applySetup({ host: source, harness, cwd: "/project", model: null, effort: "", overrides: {} });
		expect(store.getState().diagnostic).not.toBeNull();
	});

	it("an uncertain start keeps the harness diagnostic too", async () => {
		const { store } = refusing(
			new WireError("no answer", -32603, {
				evenerErrorInfo: "mutationOutcomeUnknown",
				mutationOutcome: "unknown",
				retryDisposition: "blocked",
				diagnostic: { id: "pi", launcher: "session", class: "timed_out", headline: "H", nextStep: "N" },
			}),
		);
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("go");
		expect(await store.getState().submit()).toEqual({ status: "failed" });
		expect(store.getState().diagnostic?.diagnostic.class).toBe("timed_out");
	});

	it("a start failure without a diagnostic has none, and a new submit clears a stale one", async () => {
		let failure: Error = new WireError("refused", -32602, {
			evenerErrorInfo: "invalidParams",
			mutationOutcome: "notAccepted",
			diagnostic: { id: "pi", launcher: "session", class: "sandbox_refused", headline: "H", nextStep: "N" },
		});
		const store = createNewSessionStore("hub-a");
		store.getState().bind(
			createNewSessionService({
				request: async (method: string) => {
					if (method === "thread/start") throw failure;
					return { data: [] };
				},
			} as unknown as ConversationClientLike),
		);
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("go");
		await store.getState().submit();
		expect(store.getState().diagnostic).not.toBeNull();
		failure = new WireError("plain failure", -32603);
		await store.getState().submit();
		expect(store.getState().diagnostic).toBeNull();
	});

	it("is held when the hub refused it as invalid without saying no session existed, as an older hub does (#3184)", async () => {
		const { store, saved } = refusing(new WireError("skill input is not supported", -32602));
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("go");
		expect(await store.getState().submit()).toEqual({ status: "failed" });
		expect(store.getState().startMayRepeat()).toBe(true);
		expect(store.getState().error).not.toBeNull();
		expect(saved.get("hub-a")).toMatchObject({ prompt: "go", unconfirmed: true });
	});

	it("is held when the hub failed it in a way that leaves open whether it ran", async () => {
		const { store, saved } = refusing(new WireError("the hub is shutting down", -32000));
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("go");
		expect(await store.getState().submit()).toEqual({ status: "failed" });
		expect(store.getState().startMayRepeat()).toBe(true);
		expect(store.getState().error).not.toBeNull();
		expect(saved.get("hub-a")).toMatchObject({ prompt: "go", unconfirmed: true });
	});
});

it("rechecks the restored owner after draft storage becomes readable", async () => {
	let readable = false;
	const draft: CreationDraft = {
		source: "rack",
		cwd: "/repo",
		prompt: "go",
		harness: "custom",
		model: null,
		reasoning: "",
		launchOverrides: {},
		images: [],
		unconfirmed: false,
	};
	const store = createNewSessionStore("hub", () => ({
		read: () => {
			if (!readable) throw new Error("locked");
			return draft;
		},
		write() {},
		clear() {},
	}));
	store.getState().bind(
		createNewSessionService({
			request: async (method: string) => {
				if (method === "evener/harnesses/list")
					return { data: [{ id: "custom", kind: "external", label: "Local only" }] };
				if (method === "thread/start") return { thread: {}, turn: {} };
				return { data: [] };
			},
		} as unknown as ConversationClientLike),
	);
	await store.getState().loadHarnesses();
	readable = true;
	store.getState().retryStorage();
	expect(await store.getState().submit()).toEqual({ status: "blocked" });
});

// The form cannot know when storage works again, and the person may have
// stopped typing, so it looks for itself.
describe("a New session draft storage refused", () => {
	const saved: CreationDraft = {
		source: "local",
		cwd: "/repo",
		prompt: "saved before",
		harness: "",
		model: null,
		reasoning: "",
		launchOverrides: {},
		images: [],
		unconfirmed: false,
	};
	function failingDrafts(held: CreationDraft | null) {
		const device = { works: true, held };
		const working = <T>(action: () => T): T => {
			if (!device.works) throw new Error("storage unavailable");
			return action();
		};
		const storage = () => ({
			read: () => working(() => device.held),
			write: (_hubId: string, draft: CreationDraft) => working(() => void (device.held = structuredClone(draft))),
			clear: () => working(() => void (device.held = null)),
		});
		return { device, storage };
	}
	beforeEach(() => void vi.useFakeTimers());
	afterEach(() => void vi.useRealTimers());

	it("is saved once storage works again, with nothing more typed", () => {
		const { device, storage } = failingDrafts(null);
		const store = createNewSessionStore("hub-a", storage);
		device.works = false;
		store.getState().setPrompt("typed while it failed");
		vi.advanceTimersByTime(3_000);
		expect(store.getState().storageError).not.toBeNull();
		device.works = true;
		vi.advanceTimersByTime(30_000);
		expect(store.getState().storageError).toBeNull();
		expect(device.held).toMatchObject({ prompt: "typed while it failed" });
	});

	it("is read once storage works again, and shows what was saved", () => {
		const { device, storage } = failingDrafts(saved);
		device.works = false;
		const store = createNewSessionStore("hub-a", storage);
		vi.advanceTimersByTime(3_000);
		expect(store.getState().storageLoaded).toBe(false);
		device.works = true;
		vi.advanceTimersByTime(30_000);
		expect(store.getState()).toMatchObject({ storageLoaded: true, storageError: null, prompt: "saved before" });
	});

	it("takes no choice before it was read, so the read replaces none", async () => {
		const { device, storage } = failingDrafts(saved);
		device.works = false;
		const store = createNewSessionStore("hub-a", storage);
		const form = store.getState();
		const choices = () => {
			const { source, cwd, model, launchOverrides, manager } = store.getState();
			return { source, cwd, model, launchOverrides, manager };
		};
		const before = choices();
		await form.changeHost("remote", "Remote");
		await form.setCwd("/other");
		form.selectModel(null);
		form.setLaunchOverrides({ maxRounds: 3 });
		form.setManager(true);
		expect(choices()).toEqual(before);
		device.works = true;
		vi.advanceTimersByTime(30_000);
		store.getState().setLaunchOverrides({ maxRounds: 3 });
		expect(store.getState()).toMatchObject({ cwd: "/repo", launchOverrides: { maxRounds: 3 } });
	});

	it("is not tried again once the hub is removed", () => {
		const { device, storage } = failingDrafts(null);
		const store = createNewSessionStore("hub-a", storage);
		device.works = false;
		store.getState().setPrompt("typed");
		store.getState().retire();
		expect(vi.getTimerCount()).toBe(0);
	});
});
