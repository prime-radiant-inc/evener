// A retained native binding for one coordinator. The shared owner controls
// network reads, retries and membership; this binding projects loaded evidence.
import {
	type ActivityTree,
	type SessionActivitySummary,
	type SessionActivityPresentation,
	type SessionActivitySnapshot,
	SessionActivityStore,
	projectSessionActivity,
	acquireThreadSubscription,
	liveBootGeneration,
	retiresBootGeneration,
	type ThreadSubscriptionLease,
} from "@evener/appwire-client";
import type { ConversationClientLike } from "../conversation/services/conversation";

export interface SubagentTreeSnapshot {
	tree: ActivityTree | null;
	summary: SessionActivitySummary | null;
	pages: Pick<SessionActivitySnapshot, "delegates" | "jobs"> | null;
	loading: boolean;
	failed: boolean;
	unsupported: boolean;
	ended: boolean;
	partial: boolean;
	missing: string[];
	hasMore: boolean;
	coordinatorModel: string | null;
	/** What the coordinator is called now, once a read or a rename has said. */
	coordinatorName: string | null;
}

export class SubagentTree {
	private client: ConversationClientLike | null = null;
	private store: SessionActivityStore | null = null;
	private detachStore: (() => void) | null = null;
	private followLease: ThreadSubscriptionLease | null = null;
	private presentation: SessionActivityPresentation | null = null;
	private retained: SessionActivitySnapshot | null = null;
	private coordinatorModel: string | null = null;
	private modelGeneration = 0;
	private coordinatorName: string | null = null;
	/** Counts the renames heard, so a read sent before one can't undo it. */
	private renames = 0;
	private stopRenames: (() => void) | null = null;
	private observedSessionID: string | null = null;
	private followedBootGeneration: string | undefined;
	/** The generation the retained rows wear while no store is connected. */
	private retainedBootGeneration: string | undefined;
	private activityObservers = 0;
	private stopActivity: (() => void)[] = [];
	private snapshot: SubagentTreeSnapshot;
	private listeners = new Set<() => void>();

	constructor(
		readonly ref: string,
		readonly threadId: string,
	) {
		this.snapshot = this.build();
	}
	getSnapshot = (): SubagentTreeSnapshot => this.snapshot;
	subscribe = (listener: () => void): (() => void) => {
		this.listeners.add(listener);
		return () => {
			this.listeners.delete(listener);
		};
	};
	setClient(client: ConversationClientLike | null): Promise<void> {
		if (client === this.client) return Promise.resolve();
		this.modelGeneration += 1;
		this.detachStore?.();
		this.detachStore = null;
		this.stopActivity.forEach((stop) => stop());
		this.stopActivity = [];
		this.stopRenames?.();
		this.stopRenames = null;
		this.retained = this.store?.retainedSnapshot() ?? this.retained;
		// retainedSnapshot() returns the store's own state when it strips no
		// hold; a distinct snapshot means a row lost an unattributable wait.
		const strippedUnresolvedHold = this.store !== null && this.retained !== this.store.getSnapshot();
		// The rows the new store retains wear samples the outgoing store
		// attributed to the generation it adopted -- which can be a replacement
		// relay recovery announced to the store directly, one no follow read ever
		// named. The remembered follow generation cannot stand in for it: telling
		// the fresh store that older generation would make the follow read's
		// naming of the replacement retire the very samples it published.
		const retainedBootGeneration =
			this.store?.bootGeneration ?? this.retainedBootGeneration ?? this.followedBootGeneration;
		this.retainedBootGeneration = retainedBootGeneration;
		this.store?.dispose();
		this.store = null;
		this.followLease?.release();
		this.followLease = null;
		this.client = client;
		if (!client) {
			// The Agents list renders the cached presentation, not the store's
			// pages, so a row whose unresolved wait was stripped above must not
			// keep displaying it for the whole disconnect. Only such a snapshot is
			// reprojected: projecting a context-only state would fabricate an empty
			// tree before any collection returned, and the lists show no loading
			// skeleton once a tree exists.
			if (strippedUnresolvedHold && this.retained) this.presentation = projectSessionActivity(this.retained);
			this.publish();
			return Promise.resolve();
		}
		const store = new SessionActivityStore(client, this.ref, {
			scope: "subtree",
			retained: this.retained ?? undefined,
		});
		this.store = store;
		this.retained = null;
		// Before the store's own first page can land: the retained rows are
		// ordered under the generation that published them, so the replacement's
		// live sample is the one the follow read then leaves standing.
		store.adoptBootGeneration(retainedBootGeneration);
		this.retainedBootGeneration = undefined;
		this.detachStore = store.subscribe(() => {
			const state = store.getSnapshot();
			const next = projectSessionActivity(state);
			if (next.context) {
				if (this.observedSessionID && next.context.sessionId !== this.observedSessionID) {
					this.presentation = null;
					this.coordinatorModel = null;
					this.coordinatorName = null;
					this.modelGeneration += 1;
				}
				this.observedSessionID = next.context.sessionId;
			}
			// Context can land before collections. Keep the retained rows until the
			// replacement supplies membership evidence, including a proven empty set.
			if (next.tree && (state.delegates.rows.length > 0 || state.jobs.rows.length > 0 || next.complete))
				this.presentation = next;
			this.publish();
		});
		this.stopRenames = client.onNotification((notification) => {
			if (notification.method !== "evener/thread/name/changed") return;
			const { ref, threadId, name } = notification.params;
			if (ref !== this.ref && threadId !== (this.observedSessionID ?? this.threadId)) return;
			this.renames += 1;
			this.coordinatorName = name || null;
			this.publish();
		});
		store.start();
		this.observeCollections();
		const read = store.refresh();
		this.publish();
		return read;
	}
	observeActivity(): () => void {
		this.activityObservers += 1;
		if (this.activityObservers === 1) this.observeCollections();
		let released = false;
		return () => {
			if (released) return;
			released = true;
			this.activityObservers -= 1;
			if (this.activityObservers === 0) {
				this.stopActivity.forEach((stop) => stop());
				this.stopActivity = [];
			}
		};
	}
	private observeCollections(): void {
		if (this.store && this.activityObservers > 0 && this.stopActivity.length === 0)
			this.stopActivity = [this.store.observe("delegates"), this.store.observe("jobs")];
	}
	/** The follow read names the daemon serving the coordinator, and the store
	 * must hold that identity: a rebooted coordinator retires the replaced
	 * daemon's holds, and a row that keeps a retired generation's wait would
	 * show one nothing can release.
	 *
	 * A success carrying `daemonless` is saved-history provenance, not proof the
	 * coordinator's daemon exited (docs/product/history-content.md), so it
	 * adopts nothing and the standing holds of the still-running daemon stay.
	 *
	 * The remembered generation outlives the store, because a client swap
	 * reuses the rows the retired store retained. A fresh store does not know
	 * whose samples those rows wear, so it is told that first — ordering the
	 * rows under the generation that published them — and only then the
	 * replacement, which is what retires them. Only a store that has learned no
	 * source of its own is told: fresh pages or frames may already be the
	 * replacement's, and walking such a store back to the generation it replaced
	 * would retire exactly the samples the replacement published. A read naming
	 * no generation (an older peer) and one the tree has already moved past both
	 * change nothing. */
	private adoptFollowedBootGeneration(bootGeneration: string | undefined): void {
		const adopted = liveBootGeneration(bootGeneration);
		if (adopted === undefined) return;
		const previous = this.followedBootGeneration;
		if (previous === adopted) return;
		if (retiresBootGeneration(previous, adopted)) return;
		const store = this.store;
		if (store) {
			if (previous !== undefined && store.bootGeneration === undefined) store.adoptBootGeneration(previous);
			store.adoptBootGeneration(adopted);
		}
		this.followedBootGeneration = adopted;
	}
	async follow(): Promise<void> {
		const client = this.client;
		const modelGeneration = this.modelGeneration;
		const renames = this.renames;
		if (!client) return;
		this.followLease ??= acquireThreadSubscription(client, this.ref);
		try {
			const response = await this.followLease.read({ includeTurns: false });
			if (
				client === this.client &&
				modelGeneration === this.modelGeneration &&
				(!this.observedSessionID || response.thread.id === this.observedSessionID)
			) {
				this.adoptFollowedBootGeneration(response.bootGeneration);
				this.coordinatorModel = response.thread.modelProvider || null;
				if (renames === this.renames) this.coordinatorName = response.thread.name || null;
				this.publish();
			}
		} catch {
			/* The shared activity owner retains and recovers its own reads. */
		}
	}
	reload(): Promise<void> {
		return this.store?.refresh() ?? Promise.resolve();
	}
	loadMore(resource?: "delegates" | "jobs"): Promise<void> {
		const store = this.store;
		return store
			? Promise.all(
					(resource ? [resource] : (["delegates", "jobs"] as const)).map((name) => store.loadMore(name)),
				).then(() => {})
			: Promise.resolve();
	}
	private build(): SubagentTreeSnapshot {
		const state = this.store?.getSnapshot();
		const current = state ? projectSessionActivity(state) : this.presentation;
		const tree = this.presentation?.tree ?? null;
		const errors = state ? [state.summaryState, state.delegates, state.jobs] : [];
		const missing = [...new Set((current ?? this.presentation)?.issues.map((issue) => issue.ref) ?? [])];
		return {
			tree,
			summary: state?.summary ?? this.presentation?.summary ?? null,
			pages: state ? { delegates: state.delegates, jobs: state.jobs } : null,
			loading: tree === null && this.client !== null && errors.some((read) => read.loading || read.pending),
			failed: tree === null && errors.some((read) => read.error !== null && !read.permanent),
			unsupported: errors.some((read) => read.permanent),
			ended: false,
			partial:
				tree !== null && (current?.complete !== true || errors.some((read) => read.unavailable || read.error !== null)),
			missing,
			hasMore: !!state && (state.delegates.hasMore || state.jobs.hasMore),
			coordinatorModel: this.coordinatorModel,
			coordinatorName: this.coordinatorName,
		};
	}
	private publish(): void {
		this.snapshot = this.build();
		for (const listener of [...this.listeners]) listener();
	}
}

// The most recent coordinators keep their last tree after every screen lets
// go, so coming back shows it at once and reads in place.
const RETAINED = 8;
interface HeldTree {
	hubId: string;
	tree: SubagentTree;
	holders: number;
}
const trees = new Map<string, HeldTree>();

export function subagentTree(hubId: string, ref: string, threadId: string): SubagentTree {
	const key = JSON.stringify([hubId, ref]);
	let entry = trees.get(key);
	if (entry) trees.delete(key);
	else entry = { hubId, tree: new SubagentTree(ref, threadId), holders: 0 };
	trees.set(key, entry);
	for (const [other, candidate] of trees) {
		if (trees.size <= RETAINED) break;
		if (candidate.holders === 0 && candidate !== entry) trees.delete(other);
	}
	return entry.tree;
}

/** Holds a tree for a mounted screen. Once no screen holds it, it stops
 * reading and keeps its tree. */
export function holdSubagentTree(
	tree: SubagentTree,
	{ collections = true }: { collections?: boolean } = {},
): () => void {
	const entry = [...trees.values()].find((candidate) => candidate.tree === tree);
	if (!entry) return () => {};
	entry.holders += 1;
	const releaseActivity = collections ? tree.observeActivity() : () => {};
	let released = false;
	return () => {
		if (released) return;
		released = true;
		releaseActivity();
		entry.holders -= 1;
		if (entry.holders === 0) void entry.tree.setClient(null);
	};
}

export function forgetSubagentTrees(hubId: string): void {
	for (const [key, entry] of trees)
		if (entry.hubId === hubId) {
			void entry.tree.setClient(null);
			trees.delete(key);
		}
}
