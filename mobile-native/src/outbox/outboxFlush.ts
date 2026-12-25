// Sends what no open session is sending (spec 8.5's offline row, ruling 17):
// a message the phone kept while offline, in a session you have since left,
// goes out when the connection returns, as the web's handleReady does
// (cmd/evener-hub/frontend/src/stores/threads.ts); so does anything admitted
// for a session no screen holds, such as a review sent from a Reader opened
// from the Board. The flush takes only targets nobody has registered,
// settles each with a read that leaves the connection's subscription alone
// (NativeMutationRuntime.settleTarget), and lets each go once nothing on it
// is waiting to be sent.
// A session screen owns its own target; the flush only settles one that has
// something waiting, for a screen under the Reader or a subagent, which
// doesn't read while it's covered.
// A message whose outcome is uncertain keeps the flush coming back, for a
// screen's target too: it reads the session again after growing pauses until
// the message is settled, since nothing else may ever wake that session.
//
// The flush opens targets; the runtime sends. A settle's reconcile dispatches
// everything already waiting (reconcileAuthoritativeRead, dispatchTargets),
// and a record committed for a target that is open is discovered and sent on
// commit (MutationOutbox's announceCommit). So a record that lands during or
// after a settle goes either way; the flush only decides when to let a
// registration go.
import type { AppwireClientLike } from "@evener/appwire-client";
import { reconnectDelay } from "../hubConnection";

export type SettleResult = "open" | "reconciled" | "blocked" | "resumed" | "retry" | "stale" | "unregistered";

/** The slice of NativeMutationRuntime the flush uses. */
export interface FlushRuntime {
	readonly storage: {
		listTargetRefs(): Promise<string[]>;
		/** `attempted` separates a message certainly still owed from one whose
		 * first attempt already went out: only the former authorizes a resume,
		 * since the latter may already be delivered and resending could
		 * duplicate it. */
		listOutbox(targetRef: string): Promise<readonly { state: string; method: string; attempted?: boolean }[]>;
	};
	start(): Promise<void>;
	targetClient(hubId: string, targetRef: string): AppwireClientLike | undefined;
	/** True when the target's registration is held by a client that is gone. */
	hasStaleRegistration?(hubId: string, targetRef: string): boolean;
	/** True when the target's last read established that no daemon runs its
	 * session. */
	runsNoDaemon?(hubId: string, targetRef: string): boolean;
	registerTarget(hubId: string, targetRef: string, client: AppwireClientLike | null): () => void;
	settleTarget(
		hubId: string,
		targetRef: string,
		client: AppwireClientLike,
		options?: { mayResumeFenced?: () => Promise<boolean>; rereadOpen?: boolean },
	): Promise<SettleResult>;
	subscribeStorage(listener: (targetRefs: readonly string[]) => void): () => void;
}

/** The hub and ref a composite target key names (nativeMutationTargetKey),
 * or null for a key of any other shape. */
export function parseTargetKey(key: string): { hubId: string; ref: string } | null {
	try {
		const value: unknown = JSON.parse(key);
		if (Array.isArray(value) && value.length === 2 && typeof value[0] === "string" && typeof value[1] === "string")
			return { hubId: value[0], ref: value[1] };
	} catch {
		// Not a composite key: not the flush's to send.
	}
	return null;
}

/** The flush's hold on one target it is sending for. Each claim is its own
 * object, so a late continuation can only ever let go of its own. */
interface Claim {
	release(): void;
	/** Its settle is out: only that settle's end may let it go. */
	settling: boolean;
}

export class OutboxFlush {
	private hubId: string | null = null;
	private client: AppwireClientLike | null = null;
	private generation = 0;
	private readonly owned = new Map<string, Claim>();
	/** Claimed targets whose records changed while their settle was out. */
	private readonly touched = new Set<string>();
	/** Screens' targets this connection is settling for them right now. */
	private readonly settlingForScreens = new Map<string, symbol>();
	private unsubscribe: (() => void) | null = null;
	/** A look again after a read of storage or of a session failed, how many
	 * looks failed in a row, and how many such reads have failed on this
	 * connection (a look that met one doesn't count as a success, and nor does
	 * one that found an uncertain message). */
	private retry: ReturnType<typeof setTimeout> | null = null;
	/** What that look settles: the targets that couldn't be read, or null for
	 * every stored one, when storage couldn't list them. */
	private unread: Set<string> | null = new Set();
	private failures = 0;
	private readFailures = 0;

	/** `runtime` is read at the first ready connection: a message kept from an
	 * earlier launch can only be found in the mutations database. */
	constructor(private readonly runtime: () => FlushRuntime) {}

	/** The active hub and its client while it is ready, else nulls. A new
	 * client flushes, and watches for work no screen will send; losing it lets
	 * every target go. */
	bind(hubId: string | null, client: AppwireClientLike | null): void {
		if (hubId === this.hubId && client === this.client) return;
		for (const claim of this.owned.values()) claim.release();
		this.owned.clear();
		this.touched.clear();
		this.settlingForScreens.clear();
		this.clearRetry();
		this.failures = 0;
		this.readFailures = 0;
		// The runtime calls storage listeners synchronously, and unsubscribing
		// deletes this one at once, so no callback of an earlier bind runs after
		// this line. A check one started before holds the claim it found, and
		// release() lets go of that claim only.
		this.unsubscribe?.();
		this.unsubscribe = null;
		this.hubId = hubId;
		this.client = client;
		this.generation += 1;
		if (hubId === null || client === null) return;
		void this.flush().catch(() => undefined);
	}

	/** Looks again, for a session screen that let go of its target while the
	 * connection was live. */
	flush(): Promise<void> {
		return this.look(null);
	}

	/** Settles every stored target, or those in `only`. */
	private async look(only: ReadonlySet<string> | null): Promise<void> {
		const { hubId, client, generation } = this;
		if (hubId === null || client === null || client.state !== "ready") return;
		let runtime: FlushRuntime;
		let keys: string[];
		try {
			// Opening the mutations database can throw: it is retried like any
			// other storage failure, never thrown into the app.
			runtime = this.runtime();
			this.watch(runtime);
			// A fresh runtime dispatches nothing until started.
			await runtime.start();
			keys = await runtime.storage.listTargetRefs();
		} catch {
			// Storage failed before anything was claimed: look again after a
			// backoff while this connection lasts, as the Board retries a read.
			this.retryLater(generation, only);
			return;
		}
		if (generation !== this.generation) return;
		// A look at every target covers what a pending one would settle.
		if (only === null) this.clearRetry();
		else keys = keys.filter((key) => only.has(key));
		const readFailures = this.readFailures;
		// Every target settles at once, as the web's handleReady does, so a read
		// the hub is slow to answer holds up no other. A claim is taken before a
		// settle's first await, so a flush running beside this one finds the
		// target owned and skips it. Each settle catches its own failure, and
		// says itself whether to look again for what waits there.
		await Promise.all(
			keys.map((key) => {
				const target = parseTargetKey(key);
				if (target === null || target.hubId !== hubId) return undefined;
				// A claim whose registration is gone (a session screen took the
				// target over, then let it go) holds nothing: take it again, or,
				// while its settle is out, have that settle's end look again.
				const claim = this.owned.get(key);
				if (claim !== undefined && runtime.targetClient(hubId, target.ref) === undefined) {
					if (claim.settling) this.touched.add(key);
					else this.owned.delete(key);
				}
				const held = this.owned.get(key);
				const settle =
					held === undefined
						? this.settle(runtime, key, hubId, target.ref, client)
						: this.settleAgain(runtime, key, held, hubId, target.ref, client);
				return settle.catch(() => undefined);
			}),
		);
		// A look that met no storage failure ends the run of failures.
		if (generation === this.generation && this.readFailures === readFailures) this.failures = 0;
	}

	/** Follows storage for the bound connection, once per bind: bind() ends
	 * the watch, and the runtime calls it synchronously, so no callback of an
	 * earlier bind runs after that. */
	private watch(runtime: FlushRuntime): void {
		if (this.unsubscribe === null) this.unsubscribe = runtime.subscribeStorage((keys) => this.changed(runtime, keys));
	}

	dispose(): void {
		this.bind(null, null);
	}

	private async settle(
		runtime: FlushRuntime,
		key: string,
		hubId: string,
		ref: string,
		client: AppwireClientLike,
	): Promise<void> {
		const { generation } = this;
		// A registration whose client is gone is not a holder. An
		// identity-changing resume registers the resolved identity for the
		// runtime's lifetime, so when the connection is replaced that entry
		// survives with a dead client; reading it as an owner made the flush skip
		// this target forever, stranding whatever moved to it.
		const holder = runtime.hasStaleRegistration?.(hubId, ref) ? undefined : runtime.targetClient(hubId, ref);
		if (holder !== undefined) {
			// A session screen holds this target. Under the Reader or a subagent
			// it doesn't read, so after a reconnect its waiting message would
			// wait for a trip back: settle it for the screen, which keeps its
			// registration. Only a screen on this connection: a target held
			// with another client is that client's. A screen's target is never
			// the flush's to claim, so a mark keeps one settle at a time, and
			// only the settle that set it clears it (bind() clears them all).
			if (holder !== client || this.settlingForScreens.has(key)) return;
			const mark = Symbol(key);
			this.settlingForScreens.set(key, mark);
			try {
				// Settle only when the target holds a message that still needs
				// sending or whose outcome is uncertain; a covered screen with
				// nothing owed needs no read at all.
				const uncertain = await this.uncertain(runtime, key);
				if (uncertain) this.readFailures += 1;
				if (uncertain || (await this.waiting(runtime, key))) {
					// The runtime asks the predicate only when it sees a fence, so a
					// healthy settle pays no extra storage read.
					const answer = await runtime.settleTarget(hubId, ref, client, {
						mayResumeFenced: () => this.messageWaiting(runtime, key),
						rereadOpen: uncertain,
					});
					// The screen is not reading here, and a resume writes nothing, so
					// this path owns the follow-up for a settle that resumed but could
					// not finish - the same reason the claim path does.
					if (answer === "resumed") this.retryTargetSoon();
					// The session or storage couldn't be read, or the read couldn't
					// tell: look again after the backoff, since the message is still
					// waiting.
					else if (await this.unsettled(runtime, key, answer)) {
						this.readFailures += 1;
						this.retryLater(generation, [key]);
					}
				}
			} catch {
				// Storage failed: nothing else looks again for a screen's target
				// (changed() leaves it to the screen), so retry on the backoff, as
				// the claim path does.
				this.readFailures += 1;
				this.retryLater(generation, [key]);
			} finally {
				if (this.settlingForScreens.get(key) === mark) this.settlingForScreens.delete(key);
			}
			return;
		}
		const claim: Claim = { release: runtime.registerTarget(hubId, ref, client), settling: true };
		this.owned.set(key, claim);
		this.touched.delete(key);
		let settled = false;
		try {
			if (await this.uncertain(runtime, key).catch(() => false)) this.readFailures += 1;
			// A read an older connection started can't land here: bind() lets
			// that connection's claims go, and the runtime answers a read for a
			// registration that is gone or replaced with "stale", before it
			// reconciles or dispatches anything (isCurrentRead).
			//
			// Resume a fenced target only when it holds a message that still needs
			// sending: a session the person deliberately stopped has no such row,
			// and reconnecting must not restart it behind their back.
			const answer = await runtime.settleTarget(hubId, ref, client, {
				// Asked only when the runtime sees a fence. A failed read answers
				// "no", which leaves the row where a fence always left it and keeps
				// the retry cadence this path has always had.
				mayResumeFenced: () => this.messageWaiting(runtime, key),
			});
			settled = answer === "reconciled" || answer === "open";
			// A settle that resumed but could not finish (a stale read after the
			// resume recycled its transport) leaves the row parked with no storage
			// write to wake this flush, so it owns the next look. A plain "blocked"
			// is a fence or a refused resume and waits as it always did.
			if (answer === "resumed") this.retryTargetSoon();
			// The session couldn't be read while the connection stayed up, such as
			// one on a machine this hub has lost, or the read couldn't tell what
			// became of a message. Only a message still to be sent or settled is
			// worth asking again for, and storage that can't say may hold one.
			else if (await this.unsettled(runtime, key, answer).catch(() => true)) {
				this.readFailures += 1;
				this.retryLater(generation, [key]);
			}
		} catch {
			// A malformed answer or a storage failure: nothing announces that
			// either has passed, so what waits is looked at again after the backoff.
			if (await this.unsettled(runtime, key, "retry").catch(() => true)) {
				this.readFailures += 1;
				this.retryLater(generation, [key]);
			}
		}
		claim.settling = false;
		if (settled) await this.releaseIfDone(runtime, key, claim, generation);
		else this.letGo(key, claim);
	}

	/** Settles a target the flush already holds once more, for a message there
	 * that is uncertain: its registration stays open for what waits behind that
	 * message, but no read is out for it. */
	private async settleAgain(
		runtime: FlushRuntime,
		key: string,
		claim: Claim,
		hubId: string,
		ref: string,
		client: AppwireClientLike,
	): Promise<void> {
		if (claim.settling || !(await this.uncertain(runtime, key))) return;
		if (this.release(key, claim)) await this.settle(runtime, key, hubId, ref, client);
	}

	/** Lets go of a target the flush couldn't settle. A record that landed on
	 * it meanwhile was left to that settle, so look again for it; otherwise it
	 * waits for the next record, connection or backed-off look, so a failing
	 * read never spins. */
	private letGo(key: string, claim: Claim): void {
		if (!this.release(key, claim)) return;
		if (this.touched.delete(key)) void this.flush().catch(() => undefined);
	}

	/** Looks again shortly for one target whose settle could not finish. A
	 * fenced settle that resumed has already cleared the fence, so the next
	 * look dispatches; the delay only keeps a transport that is still being
	 * recycled from answering the retry with another stale read. */
	private retryTargetSoon(): void {
		const timer = setTimeout(() => {
			// Deliberately not generation-checked. The resume recycles its own
			// transport, so the app rebinds this flush and advances the generation
			// while the settle that scheduled this retry is still in flight; a
			// generation guard would throw the retry away in exactly the case it
			// exists for. flush() reads the current binding and no-ops when there
			// is none, which is the only condition that should cancel it.
			void this.flush().catch(() => undefined);
		}, 500);
		timer.unref?.();
	}

	/** A target the flush holds may be done; a record for one nobody holds is
	 * work no screen will send. A claim whose settle is out only notes the
	 * change: that settle's end decides. A target a session screen holds stays
	 * that screen's here: its records come from the screen, or bring their own
	 * settle (a message sent from a screen above it), and settling it on every
	 * change would re-read after each unknown outcome and could resend in a
	 * loop. A message left uncertain is looked at again, whoever holds the
	 * target, but only after the backoff. */
	private changed(runtime: FlushRuntime, keys: readonly string[]): void {
		let unclaimed = false;
		for (const key of keys) {
			const claim = this.owned.get(key);
			if (claim?.settling) {
				this.touched.add(key);
				continue;
			}
			const target = parseTargetKey(key);
			if (target === null || target.hubId !== this.hubId) continue;
			const holder = runtime.targetClient(target.hubId, target.ref);
			if (claim !== undefined) void this.releaseIfDone(runtime, key, claim, this.generation);
			else if (holder === undefined) unclaimed = true;
			else if (holder === this.client) void this.retryIfUncertain(runtime, key, this.generation);
		}
		if (unclaimed) void this.flush().catch(() => undefined);
	}

	/** A target is done once nothing on it is waiting to be sent: what's left
	 * is settled, waits for you in its session (one a Stop held), or is
	 * uncertain and looked at again after the backoff. When storage can't say,
	 * the claim goes and the flush looks again after the backoff too, rather
	 * than holding the target until the next reconnect or storage change. */
	private async releaseIfDone(runtime: FlushRuntime, key: string, claim: Claim, generation: number): Promise<void> {
		let waiting: boolean;
		try {
			waiting = await this.waiting(runtime, key);
		} catch {
			if (!this.release(key, claim)) return;
			this.readFailures += 1;
			this.retryLater(generation, [key]);
			return;
		}
		if (!waiting) this.release(key, claim);
		await this.retryIfUncertain(runtime, key, generation);
	}

	private async retryIfUncertain(runtime: FlushRuntime, key: string, generation: number): Promise<void> {
		if (await this.uncertain(runtime, key).catch(() => false)) this.retryLater(generation, [key]);
	}

	/** Looks again at `keys` (null for every target) after the Board's backoff
	 * (reconnectDelay: 1, 2, 4, 8 and 16 seconds, then every 30), while the
	 * connection the failed look ran on is still bound; bind() stops it. The
	 * targets that could be read stay out of it: one whose resume was refused
	 * would be resumed again each time. */
	private retryLater(generation: number, keys: Iterable<string> | null): void {
		if (generation !== this.generation) return;
		if (keys === null) this.unread = null;
		else for (const key of keys) this.unread?.add(key);
		if (this.retry !== null) return;
		this.failures += 1;
		this.retry = setTimeout(() => {
			const { unread } = this;
			this.clearRetry();
			void this.look(unread).catch(() => undefined);
		}, reconnectDelay(this.failures));
	}

	private clearRetry(): void {
		if (this.retry !== null) clearTimeout(this.retry);
		this.retry = null;
		this.unread = new Set();
	}

	private async waiting(runtime: FlushRuntime, key: string): Promise<boolean> {
		const records = await runtime.storage.listOutbox(key);
		return records.some((record) => record.state === "submitting");
	}

	/** Whether this target holds a message whose outcome the session still has
	 * to tell. A Stop of a session no daemon runs has nothing to wait for: the
	 * read its screen or the next connection makes finds a daemon that can
	 * answer it. */
	private async uncertain(runtime: FlushRuntime, key: string): Promise<boolean> {
		const records = await runtime.storage.listOutbox(key);
		const target = parseTargetKey(key);
		const stopsRest = target !== null && runtime.runsNoDaemon?.(target.hubId, target.ref) === true;
		return records.some(
			(record) => record.state === "blockedUnknown" && !(stopsRest && record.method === "turn/interrupt"),
		);
	}

	/** Whether a settle that answered this has to be repeated: it learned
	 * nothing about a session something waits for, or left a message uncertain.
	 * A fence waits for you to resume the session. */
	private async unsettled(runtime: FlushRuntime, key: string, answer: SettleResult): Promise<boolean> {
		if (answer === "blocked") return false;
		return (answer === "retry" && (await this.waiting(runtime, key))) || (await this.uncertain(runtime, key));
	}

	/** Whether this target holds a message that still needs delivering. This is
	 * the resume decision, and it is narrower than `waiting` in two ways.
	 *
	 * A pending turn/interrupt is not a reason to restart a session - the person
	 * stopped it - so a Stop left across a reconnect must not bring it back. The
	 * Stop still settles through `waiting`, which is what delivers it.
	 *
	 * Nor is a row whose attempt already went out. Its outcome is unknown, not
	 * known-undelivered: the daemon may already hold that message, so resuming
	 * to deliver it again could duplicate it. Stop deliberately preserves those
	 * rows for exactly that reason (`enqueueInterruptAndCancel` cancels only
	 * never-attempted work), so counting them here would restart a session the
	 * person force-stopped, purely because the old uncertain row survived. A
	 * never-attempted row is the only certain evidence of a message still owed,
	 * and so the only thing that authorizes a resume. */
	private async messageWaiting(runtime: FlushRuntime, key: string): Promise<boolean> {
		const records = await runtime.storage.listOutbox(key);
		return records.some(
			(record) => record.state === "submitting" && record.method !== "turn/interrupt" && record.attempted === false,
		);
	}

	/** Lets go of this claim, and only this one: a late continuation of an
	 * older claim, or an older connection's, finds another claim or none, and
	 * leaves it be. True when it let go. */
	private release(key: string, claim: Claim): boolean {
		if (this.owned.get(key) !== claim) return false;
		this.owned.delete(key);
		claim.release();
		return true;
	}
}
