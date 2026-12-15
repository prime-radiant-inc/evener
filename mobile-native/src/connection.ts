import { AppwireClient } from "@evener/appwire-client";
import type { WebSocketLike } from "@evener/appwire-client";
import {
	hubRPCURL,
	isLocalHubHostname,
	parseHubOrigin,
	requireSecureHubOrigin,
} from "@evener/appwire-client/hubOrigin";

export interface HubProfile {
	id: string;
	name: string;
	origin: string;
}

/** Whether `hubId` is still one of the phone's saved hubs. */
export function hasHub(profiles: readonly Pick<HubProfile, "id">[], hubId: string): boolean {
	return profiles.some((profile) => profile.id === hubId);
}
export interface HubInput {
	name: string;
	origin: string;
	token: string;
}
export interface HubUpdate {
	name: string;
	origin?: string;
	token?: string;
}

const hasPairingControl = (value: string) =>
	[...value].some((character) => {
		const code = character.codePointAt(0) ?? 0;
		return code <= 0x1f || code === 0x7f;
	});
const invalidPairingURL = () => new Error("Invalid pairing URL.");

/** Parses the hub's /auth/<PathEscape(token)> QR/paste format without I/O. */
export function parsePairingURL(input: string): {
	origin: string;
	token: string;
} {
	if (typeof input !== "string" || input.length === 0 || hasPairingControl(input) || input.includes("\\"))
		throw invalidPairingURL();
	const match = /^(https?):\/\/([^/?#]+)(\/[^?#]*)$/.exec(input);
	if (!match || match[2].includes("@")) throw invalidPairingURL();
	let url: URL;
	try {
		url = new URL(input);
	} catch {
		throw invalidPairingURL();
	}
	if (!url.hostname || url.username || url.password || url.search || url.hash) throw invalidPairingURL();
	const path = match[3];
	if (url.pathname !== path) throw invalidPairingURL();
	if (!path.startsWith("/auth/") || path.slice(6).length === 0 || path.slice(6).includes("/"))
		throw invalidPairingURL();
	let token: string;
	try {
		token = decodeURIComponent(path.slice(6));
	} catch {
		throw invalidPairingURL();
	}
	if (!token || hasPairingControl(token)) throw invalidPairingURL();
	try {
		return { origin: parseHubOrigin(`${match[1]}://${match[2]}`), token };
	} catch {
		throw invalidPairingURL();
	}
}
export interface SecureStorage {
	getItemAsync(key: string): Promise<string | null>;
	setItemAsync(key: string, value: string): Promise<void>;
	deleteItemAsync(key: string): Promise<void>;
}

export function connectionTarget(input: string): string {
	return hubRPCURL(requireSecureHubOrigin(input));
}

const INDEX = "evener.hubs";
function key(id: string): string {
	if (!/^[a-zA-Z0-9-]+$/.test(id)) throw new Error("Invalid hub identifier.");
	return `evener.hub.${id}`;
}

/** The index's hub ids, or null when a present index cannot name hubs. */
function parseSavedIds(raw: string | null): string[] | null {
	if (!raw) return [];
	let ids: unknown;
	try {
		ids = JSON.parse(raw);
	} catch {
		return null;
	}
	if (!Array.isArray(ids) || !ids.every((id) => typeof id === "string" && /^[a-zA-Z0-9-]+$/.test(id))) return null;
	return ids;
}

/** Each credential is a separate secure item; the index contains only IDs. */
export class HubProfiles {
	constructor(private storage: SecureStorage) {}
	private writes: Promise<unknown> = Promise.resolve();
	private write<T>(operation: () => Promise<T>): Promise<T> {
		const result = this.writes.then(operation);
		this.writes = result.catch(() => undefined);
		return result;
	}
	private async ids(): Promise<string[]> {
		// An index that will not parse, and one that parses to anything but a
		// list of hub ids, are the same thing: neither names a hub anyone could
		// open. Both read as empty, so list() shows an empty roster and the user
		// can save a hub again; failing instead would leave an app with a
		// damaged index no way back in. savedIds() reports the same damage so
		// the launch sweep leaves pending deletions alone.
		return parseSavedIds(await this.storage.getItemAsync(INDEX)) ?? [];
	}
	/** The saved id index, or null when the stored index cannot be read as a
	 * list. The launch sweep must not treat an unreadable index as empty. */
	async savedIds(): Promise<string[] | null> {
		return parseSavedIds(await this.storage.getItemAsync(INDEX));
	}
	private async read(id: string, metadataOnly = false): Promise<(HubProfile & { token: string }) | null> {
		const raw = await this.storage.getItemAsync(key(id));
		if (!raw) return null;
		// A record is a single hub the caller asked for by id, so an unreadable
		// one is reported rather than silently skipped — token() must not hand
		// back an empty token for a hub that is actually there but corrupt.
		// list() catches this per record and drops it, so one bad record still
		// does not take the roster down.
		let value: Partial<HubProfile & { token: string }> | null;
		try {
			value = JSON.parse(raw);
		} catch {
			throw new Error("Saved hub could not be read.");
		}
		if (
			value === null ||
			typeof value !== "object" ||
			typeof value.id !== "string" ||
			value.id !== id ||
			typeof value.name !== "string" ||
			typeof value.origin !== "string" ||
			typeof value.token !== "string"
		)
			throw new Error("Saved hub could not be read.");
		if (metadataOnly) parseHubOrigin(value.origin);
		else connectionTarget(value.origin);
		return {
			id: value.id,
			name: value.name,
			origin: value.origin,
			token: value.token,
		};
	}
	async list(): Promise<HubProfile[]> {
		const values = await Promise.all(
			(await this.ids()).map(async (id) => {
				try {
					return await this.read(id, true);
				} catch {
					return null;
				}
			}),
		);
		return values.flatMap((value) => (value ? [{ id: value.id, name: value.name, origin: value.origin }] : []));
	}
	async token(id: string): Promise<string> {
		return (await this.read(id))?.token ?? "";
	}
	update(id: string, input: HubUpdate): Promise<HubProfile> {
		return this.write(async () => {
			if (!(await this.ids()).includes(id)) throw new Error("This hub is no longer saved.");
			const current = await this.read(id, true);
			if (!current) throw new Error("This hub is no longer saved.");
			if (input.origin !== undefined && input.origin !== current.origin) {
				const from = new URL(current.origin);
				if (from.protocol === "https:" || isLocalHubHostname(from.hostname)) throw new Error("Address cannot change.");
				if (input.token === undefined) throw new Error("Enter the hub's token to use a new address.");
				const to = new URL(requireSecureHubOrigin(input.origin));
				if (to.hostname !== from.hostname || (to.host !== from.host && to.host !== from.hostname))
					throw new Error("The replacement must be this hub's HTTPS address.");
				return this.saveProfile({ id, origin: to.origin, name: input.name, token: input.token });
			}
			if (input.token === undefined) {
				return this.saveProfile({ id, origin: current.origin, name: input.name, token: current.token }, true);
			}
			return this.saveProfile({ id, origin: current.origin, name: input.name, token: input.token });
		});
	}
	save(input: HubInput & { id: string }): Promise<HubProfile> {
		return this.write(() => this.saveProfile(input));
	}
	private async saveProfile(input: HubInput & { id: string }, allowBlockedOrigin = false): Promise<HubProfile> {
		const origin = allowBlockedOrigin ? parseHubOrigin(input.origin) : requireSecureHubOrigin(input.origin);
		if (!input.name.trim()) throw new Error("Give this hub a name.");
		if (/[\r\n]/.test(input.token)) throw new Error("The token must be a single line.");
		const profile = {
			id: input.id,
			name: input.name.trim(),
			origin,
		};
		await this.storage.setItemAsync(key(input.id), JSON.stringify({ ...profile, token: input.token.trim() }));
		const ids = await this.ids();
		if (!ids.includes(input.id)) await this.storage.setItemAsync(INDEX, JSON.stringify([...ids, input.id]));
		return profile;
	}
	remove(id: string): Promise<void> {
		return this.write(() => this.removeProfile(id));
	}
	private async removeProfile(id: string): Promise<void> {
		await this.storage.setItemAsync(INDEX, JSON.stringify((await this.ids()).filter((value) => value !== id)));
		await this.storage.deleteItemAsync(key(id));
	}
}

export type NativeSocketFactory = (url: string, options: { headers: Record<string, string> }) => WebSocketLike;
export function createHubClient(origin: string, token: string, socketFactory: NativeSocketFactory): AppwireClient {
	return new AppwireClient({
		url: connectionTarget(origin),
		clientInfo: { name: "evener-native", version: "0.3.0" },
		socketFactory: (url) =>
			socketFactory(url, {
				headers: token ? { Authorization: `Bearer ${token}` } : {},
			}),
	});
}
