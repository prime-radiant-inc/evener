// ConnectionProvider's wiring for New session's creation stores (#3104): a
// removed hub's store is retired with the rest of that hub's data, and a start
// bound to a client the connection has left is let go. The provider is real;
// only its native edges (secure storage, the connection itself, device
// storage) are stand-ins.
import { act } from "react-test-renderer";
import { beforeEach, expect, it, vi } from "vitest";
import type { ConversationClientLike } from "./conversation/services/conversation";
import { ConnectionProvider, useConnection } from "./ConnectionProvider";
import { drafts } from "./nativeDrafts";
import type { DraftStorage } from "./newSession";
import { bindCreation, creationStore } from "./newSession/creations";
import { PENDING_DELETED_HUBS_KEY } from "./pendingDeletedHubs";
import { render, settle } from "./renderNative.testkit";

const harness = vi.hoisted(() => ({
	secure: new Map<string, string>(),
	kv: new Map<string, string>(),
	secureFails: false,
	client: null as unknown,
	ids: 0,
	connection: null as unknown,
	clearWebData: vi.fn(async (_hubId: string) => {}),
	appState: new Set<(state: string) => void>(),
	draftsWork: true,
	savedDrafts: new Map<string, string>(),
}));
vi.mock("react-native", async () => ({
	...(await import("./renderNative.testkit")).nativeModuleMock(),
	AppState: {
		currentState: "active",
		addEventListener: (_type: string, listener: (state: string) => void) => {
			harness.appState.add(listener);
			return { remove: () => harness.appState.delete(listener) };
		},
	},
}));
vi.mock("expo-secure-store", () => ({
	getItemAsync: async (key: string) => {
		if (harness.secureFails) throw new Error("secure storage unavailable");
		return harness.secure.get(key) ?? null;
	},
	setItemAsync: async (key: string, value: string) => void harness.secure.set(key, value),
	deleteItemAsync: async (key: string) => void harness.secure.delete(key),
}));
vi.mock("expo-sqlite/kv-store", () => ({
	Storage: {
		getItemSync: (key: string) => harness.kv.get(key) ?? null,
		setItemSync: (key: string, value: string) => void harness.kv.set(key, value),
		removeItemSync: (key: string) => void harness.kv.delete(key),
	},
}));
vi.mock("./hubConnection", async (importOriginal) => ({
	...(await importOriginal<typeof import("./hubConnection")>()),
	useHubConnection: () => ({ client: harness.client, state: harness.client ? "ready" : "closed", fatal: false }),
}));
vi.mock("./nativeDrafts", async () => {
	const { DraftLibrary } = await import("./draftLibrary");
	return {
		drafts: new DraftLibrary(() => ({
			read: () => ({ draft: "", unconfirmed: null }),
			write: ({ sessionRef }, record) => {
				if (!harness.draftsWork) throw new Error("storage unavailable");
				harness.savedDrafts.set(sessionRef, record.draft);
			},
			transfer: () => {},
			removeHub: () => {},
			imageInputs: () => [],
			refsWithDrafts: () => new Set<string>(),
			captureDestination: () => undefined,
		})),
	};
});
vi.mock("./hubWeb/clearHubWebData", () => ({ clearHubWebData: harness.clearWebData }));
vi.mock("./nativeLocation", () => ({ locations: { read: () => null, write: () => {} } }));
vi.mock("./nativeReaderPosition", () => ({ readerPositions: { removeHub: () => {} } }));
vi.mock("./nativeOrganization", () => ({ removeOrganizationData: () => {} }));

const noDrafts: DraftStorage = () => ({ read: () => null, write: () => {}, clear: () => {} });
/** A client whose requests never answer, as a connection that has gone quiet. */
const quietClient = () => ({ request: () => new Promise(() => {}) }) as unknown as ConversationClientLike;

function Probe() {
	harness.connection = useConnection();
	return null;
}
async function mount() {
	const tree = render(
		<ConnectionProvider>
			<Probe />
		</ConnectionProvider>,
	);
	await settle();
	return {
		tree,
		connection: () => harness.connection as ReturnType<typeof useConnection>,
		rerender: async () => {
			await act(async () => {
				tree.update(
					<ConnectionProvider>
						<Probe />
					</ConnectionProvider>,
				);
			});
			await settle();
		},
	};
}

beforeEach(() => {
	harness.secure.clear();
	harness.kv.clear();
	harness.secureFails = false;
	harness.client = null;
	harness.clearWebData.mockReset();
	harness.clearWebData.mockResolvedValue(undefined);
	harness.draftsWork = true;
	harness.savedDrafts.clear();
});

it("retires a removed hub's New session store with the rest of its data", async () => {
	const app = await mount();
	await act(async () => {
		await app.connection().saveHub({ name: "magic-kingdom", origin: "https://magic-kingdom:9180", token: "t" });
	});
	const hubId = app.connection().profiles[0]?.id ?? "";
	const store = creationStore(hubId, noDrafts);
	await act(async () => app.connection().removeHub(hubId));
	await settle();
	expect(store.getState().retired).toBe(true);
	expect(harness.clearWebData).toHaveBeenCalledWith(hubId);
	expect(creationStore(hubId, noDrafts)).not.toBe(store);
});

// The app may not get another turn to run once it has left the front.
it.each(["background", "active"])("saves what storage refused as soon as the app goes to %s", async (state) => {
	await mount();
	const creations = new Map<string, string>();
	const form = creationStore(`hub-${state}`, () => ({
		read: () => null,
		write: (hubId, draft) => {
			if (!harness.draftsWork) throw new Error("storage unavailable");
			creations.set(hubId, draft.prompt);
		},
		clear: () => {},
	}));
	const composer = drafts.open({ hubId: `hub-${state}`, sessionRef: state });
	harness.draftsWork = false;
	composer.edit("a message");
	form.getState().setPrompt("a new session");
	harness.draftsWork = true;
	act(() => {
		for (const listener of harness.appState) listener(state);
	});
	expect(harness.savedDrafts.get(state)).toBe("a message");
	expect(composer.getSnapshot().error).toBeNull();
	expect(creations.get(`hub-${state}`)).toBe("a new session");
	expect(form.getState().storageError).toBeNull();
});

it("lets go of a start bound to a client the connection has left", async () => {
	const first = quietClient();
	harness.client = first;
	const app = await mount();
	const store = creationStore("hub-held", noDrafts);
	bindCreation(store, first);
	await act(async () => {
		await store.getState().setCwd("/project", false);
		store.getState().setPrompt("go");
		void store.getState().submit();
	});
	await settle();
	expect(store.getState().submitting).toBe(true);
	// The connection comes back as a new client.
	harness.client = quietClient();
	await app.rerender();
	expect(store.getState()).toMatchObject({ submitting: false, unconfirmedCreation: true });
});

it("finishes orphaned hub removals at launch and leaves saved hubs alone", async () => {
	harness.kv.set(PENDING_DELETED_HUBS_KEY, JSON.stringify(["hub-orphan", "hub-saved"]));
	harness.secure.set("evener.hubs", JSON.stringify(["hub-saved"]));
	harness.secure.set(
		"evener.hub.hub-saved",
		JSON.stringify({ id: "hub-saved", name: "saved", origin: "https://saved:9180", token: "t" }),
	);
	const app = await mount();
	await settle();
	expect(harness.clearWebData).toHaveBeenCalledTimes(1);
	expect(harness.clearWebData).toHaveBeenCalledWith("hub-orphan");
	expect(JSON.parse(harness.kv.get(PENDING_DELETED_HUBS_KEY) ?? "[]")).toEqual([]);
	expect(app.connection().profiles.map((profile) => profile.id)).toEqual(["hub-saved"]);
});

it("keeps pending hub removals when the saved hubs cannot load", async () => {
	harness.kv.set(PENDING_DELETED_HUBS_KEY, JSON.stringify(["hub-orphan"]));
	harness.secureFails = true;
	const app = await mount();
	await settle();
	expect(harness.clearWebData).not.toHaveBeenCalled();
	expect(JSON.parse(harness.kv.get(PENDING_DELETED_HUBS_KEY) ?? "[]")).toEqual(["hub-orphan"]);
	expect(app.connection().error).toBeTruthy();
});

it("leaves a saved hub's data alone when its record cannot be read", async () => {
	harness.kv.set(PENDING_DELETED_HUBS_KEY, JSON.stringify(["hub-saved"]));
	harness.secure.set("evener.hubs", JSON.stringify(["hub-saved"]));
	harness.secure.set("evener.hub.hub-saved", "{not json");
	const app = await mount();
	await settle();
	expect(harness.clearWebData).not.toHaveBeenCalled();
	expect(JSON.parse(harness.kv.get(PENDING_DELETED_HUBS_KEY) ?? "[]")).toEqual([]);
	expect(app.connection().profiles).toEqual([]);
});

it("keeps pending hub removals when the saved hub index cannot be parsed", async () => {
	harness.kv.set(PENDING_DELETED_HUBS_KEY, JSON.stringify(["hub-orphan"]));
	harness.secure.set("evener.hubs", "{not json");
	const app = await mount();
	await settle();
	expect(harness.clearWebData).not.toHaveBeenCalled();
	expect(JSON.parse(harness.kv.get(PENDING_DELETED_HUBS_KEY) ?? "[]")).toEqual(["hub-orphan"]);
	expect(app.connection().profiles).toEqual([]);
});
