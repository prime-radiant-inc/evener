import { APPWIRE_PROTOCOL_VERSION } from "@evener/appwire-client";
import { describe, expect, it } from "vitest";
import type { WebSocketLike } from "@evener/appwire-client";
import { HubTransportError } from "@evener/appwire-client/hubOrigin";
import { connectionTarget, createHubClient, HubProfiles, parsePairingURL } from "./connection";
import { connectionFailure } from "./connectionRecovery";

describe("hub connections", () => {
	it("parses escaped pairing tokens and rejects unsafe links without exposing input", () => {
		expect(parsePairingURL("https://hub.example:9443/auth/a%26b%23c%25ile")).toEqual({
			origin: "https://hub.example:9443",
			token: "a&b#c%ile",
		});
		for (const input of [
			"https://user:pass@hub.example/auth/token",
			"ftp://hub.example/auth/token",
			"https://hub.example/auth/token?",
			"https://hub.example/auth/token#",
			"https://hub.example/auth/token/extra",
			"https://hub.example/a/../auth/token",
			"https://hub.example/auth/%ZZ",
			"https://hub.example/auth/.",
			"https://hub.example/auth/..",
			"https://hub.example/auth/%2e%2e",
			"http://hub\\@evil/auth/token",
			"http://hub\\evil/auth/token",
			"https://hub.example/auth/to\nken",
		]) {
			expect(() => parsePairingURL(input)).toThrow("Invalid pairing URL.");
		}
	});
	it("normalizes origins and rejects credentials and URL tokens", () => {
		expect(connectionTarget("https://example.com:443/")).toBe("wss://example.com/rpc");
		expect(connectionTarget("http://127.0.0.1:9180")).toBe("ws://127.0.0.1:9180/rpc");
		expect(connectionTarget("http://[::ffff:127.0.0.1]")).toBe("ws://[::ffff:7f00:1]/rpc");
		for (const url of [
			"https://me:secret@hub.test",
			"https://hub.test/?token=secret",
			"https://hub.test/auth",
			"file:///tmp/hub",
			"https://hub.test/#secret",
			"https://hub.test?",
			"https://hub.test/a/..",
			" http://hub.test",
			"http://0.0.0.0:9180",
			"http://127.1",
		])
			expect(() => connectionTarget(url)).toThrow();
	});
	it("requires HTTPS for a public hub and permits plain HTTP on a local network", () => {
		expect(connectionTarget("https://hub.example")).toBe("wss://hub.example/rpc");
		expect(connectionTarget("http://192.168.1.20:9180")).toBe("ws://192.168.1.20:9180/rpc");
		expect(connectionTarget("http://100.64.1.2:9180")).toBe("ws://100.64.1.2:9180/rpc");
		for (const origin of ["http://hub.example", "http://8.8.8.8:9180"]) {
			expect(() => connectionTarget(origin)).toThrow(HubTransportError);
		}
	});
	it("refuses to save a credential for a public plain-HTTP hub", async () => {
		const data = new Map<string, string>();
		const profiles = profilesBackedBy(data);
		await expect(
			profiles.save({ id: "a", name: "Public", origin: "http://hub.example", token: "secret" }),
		).rejects.toThrow(HubTransportError);
		expect(data.size).toBe(0);
	});
	it("does not expose a token saved for a public plain-HTTP hub", async () => {
		const data = new Map<string, string>([
			["evener.hubs", JSON.stringify(["a"])],
			["evener.hub.a", JSON.stringify({ id: "a", name: "Public", origin: "http://hub.example", token: "secret" })],
		]);
		const profiles = profilesBackedBy(data);
		expect(await profiles.list()).toEqual([{ id: "a", name: "Public", origin: "http://hub.example" }]);
		await expect(profiles.update("a", { name: "Renamed" })).resolves.toEqual({
			id: "a",
			name: "Renamed",
			origin: "http://hub.example",
		});
		expect(await profiles.list()).toEqual([{ id: "a", name: "Renamed", origin: "http://hub.example" }]);
		expect(JSON.parse(data.get("evener.hub.a") ?? "{}").token).toBe("secret");
		await expect(profiles.token("a")).rejects.toThrow(HubTransportError);
		await expect(profiles.update("a", { name: "New", token: "replacement" })).rejects.toThrow(HubTransportError);
		await profiles.remove("a");
		expect(await profiles.list()).toEqual([]);
		expect(data.has("evener.hub.a")).toBe(false);
	});
	it("repairs a blocked profile to HTTPS under the same id and credential", async () => {
		const data = new Map<string, string>([
			["evener.hubs", JSON.stringify(["a"])],
			["evener.hub.a", JSON.stringify({ id: "a", name: "Public", origin: "http://hub.example:9180", token: "secret" })],
		]);
		const profiles = profilesBackedBy(data);
		await expect(
			profiles.update("a", { name: "Repaired", origin: "https://hub.example", token: "new" }),
		).resolves.toEqual({ id: "a", name: "Repaired", origin: "https://hub.example" });
		expect(await profiles.token("a")).toBe("new");
		expect(JSON.parse(data.get("evener.hub.a") ?? "{}").id).toBe("a");
	});
	it("requires a replacement credential and the same authority for a repair", async () => {
		const data = new Map<string, string>([
			["evener.hubs", JSON.stringify(["a"])],
			["evener.hub.a", JSON.stringify({ id: "a", name: "Public", origin: "http://hub.example:9180", token: "secret" })],
		]);
		const profiles = profilesBackedBy(data);
		await expect(profiles.update("a", { name: "Repaired", origin: "https://hub.example" })).rejects.toThrow();
		for (const origin of ["https://elsewhere.example", "https://hub.example:9443"]) {
			await expect(profiles.update("a", { name: "Repaired", origin, token: "new" })).rejects.toThrow();
		}
		expect(await profiles.list()).toEqual([{ id: "a", name: "Public", origin: "http://hub.example:9180" }]);
		expect(JSON.parse(data.get("evener.hub.a") ?? "{}").token).toBe("secret");
	});
	it("keeps the saved record when a replacement token is blank or multiline", async () => {
		for (const token of ["", "   ", "first\nsecond"]) {
			const data = new Map<string, string>([
				["evener.hubs", JSON.stringify(["a"])],
				[
					"evener.hub.a",
					JSON.stringify({ id: "a", name: "Public", origin: "http://hub.example:9180", token: "secret" }),
				],
			]);
			const profiles = profilesBackedBy(data);
			await expect(profiles.update("a", { name: "Repaired", origin: "https://hub.example", token })).rejects.toThrow();
			expect(await profiles.list()).toEqual([{ id: "a", name: "Public", origin: "http://hub.example:9180" }]);
			expect(JSON.parse(data.get("evener.hub.a") ?? "{}").token).toBe("secret");
		}
	});
	it("does not change the address of a healthy profile", async () => {
		const data = new Map<string, string>([
			["evener.hubs", JSON.stringify(["a"])],
			["evener.hub.a", JSON.stringify({ id: "a", name: "Secure", origin: "https://hub.example", token: "secret" })],
		]);
		const profiles = profilesBackedBy(data);
		await expect(
			profiles.update("a", { name: "Secure", origin: "https://elsewhere.example", token: "new" }),
		).rejects.toThrow();
		expect(await profiles.list()).toEqual([{ id: "a", name: "Secure", origin: "https://hub.example" }]);
	});
	it("never attaches a token to a public plain-HTTP socket", () => {
		expect(() =>
			createHubClient("http://hub.example", "secret", () => {
				throw new Error("must not dial");
			}),
		).toThrow(HubTransportError);
	});
	it("refuses invalid input before writing a profile or replacing a saved one", async () => {
		const data = new Map<string, string>();
		const writes: string[] = [];
		const profiles = new HubProfiles({
			getItemAsync: async (key) => data.get(key) ?? null,
			setItemAsync: async (key, value) => {
				writes.push(key);
				data.set(key, value);
			},
			deleteItemAsync: async (key) => {
				data.delete(key);
			},
		});
		await profiles.save({ id: "saved", name: "Before", origin: "https://hub.test", token: "first" });
		const before = new Map(data);
		const writeCount = writes.length;
		for (const origin of ["http://hub.test/a/..", "http://127.1", "https://agent:secret-value@hub.test"]) {
			await expect(profiles.save({ id: "saved", name: "After", origin, token: "replacement" })).rejects.toThrow();
		}
		expect(writes).toHaveLength(writeCount);
		expect(data).toEqual(before);
		expect(await profiles.token("saved")).toBe("first");
	});
	it("persists independent named hubs without exposing tokens in the roster", async () => {
		const data = new Map<string, string>();
		const profiles = new HubProfiles({
			getItemAsync: async (k) => data.get(k) ?? null,
			setItemAsync: async (k, v) => {
				data.set(k, v);
			},
			deleteItemAsync: async (k) => {
				data.delete(k);
			},
		});
		const a = await profiles.save({
			id: "a",
			name: "Local",
			origin: "http://localhost:9180",
			token: "first",
		});
		await profiles.save({
			id: "b",
			name: "Remote",
			origin: "https://hub.test",
			token: "second",
		});
		expect(await profiles.list()).toEqual([a, { id: "b", name: "Remote", origin: "https://hub.test" }]);
		expect(await profiles.token("a")).toBe("first");
		await profiles.remove("a");
		expect(await profiles.token("a")).toBe("");
		expect((await profiles.list()).map((p) => p.id)).toEqual(["b"]);
		expect(await profiles.token("b")).toBe("second");
	});
	// Hub profiles over a plain map, so a test can plant exactly the stored
	// bytes it wants to see survive.
	function profilesBackedBy(data: Map<string, string>): HubProfiles {
		return new HubProfiles({
			getItemAsync: async (k) => data.get(k) ?? null,
			setItemAsync: async (k, v) => {
				data.set(k, v);
			},
			deleteItemAsync: async (k) => {
				data.delete(k);
			},
		});
	}
	it("degrades to an empty roster for a corrupt index and reports a corrupt record", async () => {
		const data = new Map<string, string>();
		const profiles = profilesBackedBy(data);
		// A corrupt index is unreadable, not fatal: the roster is empty.
		data.set("evener.hubs", "{not json");
		expect(await profiles.list()).toEqual([]);
		// A corrupt record surfaces the domain error, never a raw SyntaxError.
		data.set("evener.hubs", JSON.stringify(["a"]));
		data.set("evener.hub.a", "{not json");
		await expect(profiles.token("a")).rejects.toThrow("Saved hub could not be read.");
		// list() still degrades around the unreadable record.
		expect(await profiles.list()).toEqual([]);
	});
	it("degrades to an empty roster for an index of the wrong shape", async () => {
		const data = new Map<string, string>();
		const profiles = profilesBackedBy(data);
		// Readable JSON that is not a list of hub ids names no hub either.
		data.set("evener.hubs", JSON.stringify({ not: "an array" }));
		expect(await profiles.list()).toEqual([]);
		data.set("evener.hubs", JSON.stringify(["ok", 42]));
		expect(await profiles.list()).toEqual([]);
	});
	it("reports a record that parses to null as unreadable", async () => {
		const data = new Map<string, string>([
			["evener.hubs", JSON.stringify(["a"])],
			["evener.hub.a", "null"],
		]);
		const profiles = profilesBackedBy(data);
		// Without the null guard this reads a property off null and throws a
		// raw TypeError past the domain error.
		await expect(profiles.token("a")).rejects.toThrow("Saved hub could not be read.");
		expect(await profiles.list()).toEqual([]);
	});
	// Characterization, not regression: every public path already rebuilds its
	// own object, so a stored extra cannot reach a caller whichever way read()
	// returns. This pins that contract against a future projection change.
	it("hands back only the saved hub fields from a record carrying extras", async () => {
		const data = new Map<string, string>([
			["evener.hubs", JSON.stringify(["a"])],
			[
				"evener.hub.a",
				JSON.stringify({
					id: "a",
					name: "Local",
					origin: "https://hub.test",
					token: "secret",
					role: "admin",
				}),
			],
		]);
		const profiles = profilesBackedBy(data);
		expect(await profiles.list()).toEqual([{ id: "a", name: "Local", origin: "https://hub.test" }]);
		expect(Object.keys((await profiles.list())[0] ?? {}).sort()).toEqual(["id", "name", "origin"]);
		expect(await profiles.token("a")).toBe("secret");
	});
	it("retains both hubs when secure writes overlap", async () => {
		const data = new Map<string, string>();
		const profiles = new HubProfiles({
			getItemAsync: async (k) => data.get(k) ?? null,
			setItemAsync: async (k, v) => {
				data.set(k, v);
			},
			deleteItemAsync: async (k) => {
				data.delete(k);
			},
		});
		await Promise.all(["a", "b"].map((id) => profiles.save({ id, name: id, origin: "https://hub.test", token: id })));
		expect((await profiles.list()).map((p) => p.id)).toEqual(["a", "b"]);
	});
	it("skips one corrupt secure record while preserving valid siblings and their secrets", async () => {
		const data = new Map<string, string>([
			["evener.hubs", JSON.stringify(["bad", "good-a", "good-b"])],
			[
				"evener.hub.bad",
				JSON.stringify({
					id: "bad",
					name: "Broken",
					origin: "https://bad.test",
				}),
			],
			[
				"evener.hub.good-a",
				JSON.stringify({
					id: "good-a",
					name: "Good A",
					origin: "https://a.test",
					token: "secret-a",
				}),
			],
			[
				"evener.hub.good-b",
				JSON.stringify({
					id: "good-b",
					name: "Good B",
					origin: "https://b.test",
					token: "secret-b",
				}),
			],
		]);
		const profiles = new HubProfiles({
			getItemAsync: async (key) => data.get(key) ?? null,
			setItemAsync: async (key, value) => {
				data.set(key, value);
			},
			deleteItemAsync: async (key) => {
				data.delete(key);
			},
		});

		expect(await profiles.list()).toEqual([
			{ id: "good-a", name: "Good A", origin: "https://a.test" },
			{ id: "good-b", name: "Good B", origin: "https://b.test" },
		]);
		expect(await profiles.token("good-a")).toBe("secret-a");
		expect(await profiles.token("good-b")).toBe("secret-b");
		expect(data.has("evener.hub.good-a")).toBe(true);
		expect(data.has("evener.hub.good-b")).toBe(true);
	});

	it("uses the shared handshake and an authorization header, never URL credentials", async () => {
		let target = "";
		let headers: Record<string, string> = {};
		const socket: WebSocketLike = {
			onopen: null,
			onmessage: null,
			onerror: null,
			onclose: null,
			send(data) {
				const frame = JSON.parse(data);
				if (frame.method === "initialize")
					queueMicrotask(() =>
						socket.onmessage?.({
							data: JSON.stringify({
								jsonrpc: "2.0",
								id: frame.id,
								result: {
									serverInfo: { name: "test", version: "1" },
									protocolVersion: APPWIRE_PROTOCOL_VERSION,
									sourceId: "local",
									features: Object.fromEntries(
										[
											"threadList",
											"threadTurnsList",
											"turnStart",
											"turnSteer",
											"threadClear",
											"threadShutdown",
											"forkFromTurn",
											"tasks",
											"transcriptList",
											"modelList",
											"directoryComplete",
											"auth",
										].map((k) => [k, true]),
									),
								},
							}),
						}),
					);
			},
			close() {
				socket.onclose?.({ code: 1000 });
			},
		};
		const client = createHubClient("https://hub.test", "secret", (url, options) => {
			target = url;
			headers = options.headers;
			queueMicrotask(() => socket.onopen?.());
			return socket;
		});
		try {
			await client.connect();
			expect(client.state).toBe("ready");
			expect(target).toBe("wss://hub.test/rpc");
			expect(headers).toEqual({ Authorization: "Bearer secret" });
		} finally {
			client.close();
		}
		expect(client.state).toBe("closed");
	});
	it("classifies a shared-client protocol refusal for recovery guidance", async () => {
		const socket: WebSocketLike = {
			onopen: null,
			onmessage: null,
			onerror: null,
			onclose: null,
			send(data) {
				const frame = JSON.parse(data);
				if (frame.method === "initialize")
					queueMicrotask(() =>
						socket.onmessage?.({
							data: JSON.stringify({
								jsonrpc: "2.0",
								id: frame.id,
								error: { code: -32600, message: "invalid request" },
							}),
						}),
					);
			},
			close() {
				socket.onclose?.({ code: 1000 });
			},
		};
		const client = createHubClient("https://hub.test", "", (_url, _options) => {
			queueMicrotask(() => socket.onopen?.());
			return socket;
		});
		await expect(client.connect()).rejects.toThrow();
		// A refusal with no upgradeRequired is a hub below the client's v7
		// floor, not a client that needs updating.
		expect(client.terminalReason).toBe("hub-below-floor");
		expect(connectionFailure(client.terminalReason).kind).toBe("hub-below-floor");
		expect(connectionFailure(null).kind).toBe("transport");
	});
});

it("edits a saved hub without changing its identity or implicitly replacing credentials", async () => {
	const data = new Map<string, string>();
	const profiles = new HubProfiles({
		getItemAsync: async (k) => data.get(k) ?? null,
		setItemAsync: async (k, value) => {
			data.set(k, value);
		},
		deleteItemAsync: async (k) => {
			data.delete(k);
		},
	});
	await profiles.save({
		id: "a",
		name: "Before",
		origin: "https://a.test",
		token: "first",
	});
	await profiles.save({
		id: "b",
		name: "Other",
		origin: "https://b.test",
		token: "second",
	});
	expect(await profiles.update("a", { name: " After " })).toEqual({
		id: "a",
		name: "After",
		origin: "https://a.test",
	});
	expect(await profiles.token("a")).toBe("first");
	await profiles.update("a", { name: "After", token: "replacement" });
	expect(await profiles.token("a")).toBe("replacement");
	await profiles.update("a", { name: "After", token: "" });
	expect(await profiles.token("a")).toBe("");
	expect(await profiles.token("b")).toBe("second");
	await profiles.remove("a");
	await expect(profiles.update("a", { name: "Gone" })).rejects.toThrow();
	expect((await profiles.list()).map((p) => p.id)).toEqual(["b"]);
});
