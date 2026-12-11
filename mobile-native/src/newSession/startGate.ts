// Why Start is disabled, and which row says so (spec 11; rulings 20 and 21).
// Only what the phone itself checked blames a row; a hub rejection after
// Start is shown as the hub said it.
import type { HostRow } from "@evener/appwire-client";
import { LOCAL_HOST } from "@evener/appwire-client";

export type HostReach = "local" | "connected" | "offline" | "missing" | "pending";

/** Where the chosen host stands. Before the hub lists its hosts the answer is
 * pending, and pending never blocks: the hub checks the host at Start, as the
 * web learned not to guess from a list still in flight (Spawn.tsx,
 * submittedSource). */
export function hostReach(host: string, rows: readonly HostRow[] | null): HostReach {
	if (host === LOCAL_HOST) return "local";
	if (rows === null) return "pending";
	const row = rows.find((candidate) => candidate.name === host);
	if (!row) return "missing";
	return row.attached ? "connected" : "offline";
}

export interface StartInput {
	/** The connection is ready for this hub. */
	ready: boolean;
	/** Storage loading, a start or model read in flight, or images processing. */
	busy: boolean;
	cwd: string;
	host: string;
	hostLabel: string;
	reach: HostReach;
	/** The plugin preview's blocking problems (pluginSelectionIssues). */
	pluginIssues: readonly { name: string; reason: string }[];
	/** A chosen model's name when the host's model list failed to load, so
	 * the hub can't be asked for it (submit needs the list to start on it). */
	unconfirmedModel: string | null;
	/** A start of this very draft may already exist (the store's
	 * startMayRepeat), so starting it again could make a second session. The
	 * store refuses it; this only holds Start. */
	startMayRepeat: boolean;
	/** A chosen Memory off this start would carry (the draft's
	 * memoryEnabled === false), which the chosen host must be able to honor. */
	memoryOff: boolean;
	/** A confinement the draft's Access choice remembers (its label) that the
	 * chosen installed harness cannot honor; null when none is held. */
	acpConfinement: string | null;
	/** Whether the chosen host's launch schema offers the memory option; null
	 * while the hub hasn't answered or couldn't. A Memory off waits for the
	 * hub's confirmation rather than trusting silence. */
	hostOffersMemory: boolean | null;
}

export interface StartBlock {
	/** The row the reason belongs to, or null when no row is to blame. */
	field: "host" | "project" | "model" | "plugins" | "moreOptions" | "access" | null;
	/** The sentence to show, or null when the row or the status line already
	 * says it. */
	message: string | null;
}

export function startBlock(input: StartInput): StartBlock | null {
	if (!input.ready || input.busy) return { field: null, message: null };
	// The store refuses to start such a draft, and its error already says why
	// and what to do, so Start is held here without a second line.
	if (input.startMayRepeat) return { field: null, message: null };
	if (input.reach === "offline")
		return { field: "host", message: `${input.hostLabel} is offline. Connect it or choose another host.` };
	if (input.reach === "missing")
		return { field: "host", message: `${input.hostLabel} is no longer a host on this hub. Choose another host.` };
	if (!input.cwd.trim()) return { field: "project", message: null };
	if (input.unconfirmedModel !== null)
		return {
			field: "model",
			message: `Couldn't load this host's models, so ${input.unconfirmedModel} can't be used. Choose Hub default to start.`,
		};
	if (input.pluginIssues.length > 0)
		return {
			field: "plugins",
			message: input.pluginIssues.map((issue) => `${issue.name}: ${issue.reason}`).join("\n"),
		};
	// An installed harness runs outside Evener's sandbox, so a confinement the
	// draft remembers from a native session cannot be honored there. Dropping
	// it would start unrestricted without anyone choosing that, so Start is
	// held until the Access choice is cleared.
	if (input.acpConfinement !== null)
		return {
			field: "access",
			message: `${input.acpConfinement} access can't be applied to an installed harness. Clear it in Access to start.`,
		};
	// An older host would silently drop the choice, and a schema that hasn't
	// answered can't say it won't, so Start is held until the hub confirms
	// the host honors it — or the choice is cleared or another host chosen.
	if (input.memoryOff && input.hostOffersMemory !== true)
		return {
			field: "moreOptions",
			message: `${input.hostLabel} can't turn memory off for a session. Clear it in More options or choose another host.`,
		};
	return null;
}
