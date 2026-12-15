// useHubConnection is the piece of ConnectionProvider that adopts the
// package's createConnectionStore: the client-swap safety and
// state-following, wired to whichever hub profile the caller names. These
// tests fake the client createHubClient would otherwise build over a real
// socket, and drive it exactly the way a hub connection transitions, to prove
// the hook still reports the same {client, state} shape ConnectionProvider's
// consumers have always read.
import { act } from "react-test-renderer";
import { afterEach, expect, it, type Mock, vi } from "vitest";
import type { ConnectionState, TerminalReason } from "@evener/appwire-client";
import { HubTransportError } from "@evener/appwire-client/hubOrigin";
import { connectionFailure } from "./connectionRecovery";
import { clientServesHub } from "./connectionIdentity";
import {
	FATAL_RETRY_MS,
	type HubConnection,
	type HubTokenSource,
	reconnectDelay,
	useHubConnection,
} from "./hubConnection";
import { renderHook, unmountMountedTrees } from "./renderNative.testkit";

const harness = vi.hoisted(() => ({ client: null as unknown }));
vi.mock("./connection", () => ({
	createHubClient: () => harness.client,
}));

/** Just enough of AppwireClient's surface for the hook to drive: a
 * connect() a test settles by calling succeed()/fail(), state transitions
 * broadcast to every onStateChange listener the way the real client's do
 * (synchronously, before connect()'s own promise settles). */
class FakeHubClient {
	state: ConnectionState = "idle";
	terminalReason: TerminalReason = null;
	private handlers = new Set<(s: ConnectionState) => void>();
	private settle: ((ok: boolean) => void) | null = null;
	get listenerCount(): number {
		return this.handlers.size;
	}
	onStateChange(cb: (s: ConnectionState) => void): () => void {
		this.handlers.add(cb);
		return () => this.handlers.delete(cb);
	}
	connect(): Promise<void> {
		this.transition("connecting");
		return new Promise((resolve, reject) => {
			this.settle = (ok) => (ok ? resolve() : reject(new Error("closed")));
		});
	}
	close(): void {
		this.transition("closed");
	}
	succeed(): void {
		this.transition("ready");
		this.settle?.(true);
	}
	fail(reason: TerminalReason = null): void {
		this.terminalReason = reason;
		this.transition("closed");
		this.settle?.(false);
	}
	private transition(next: ConnectionState): void {
		this.state = next;
		for (const handler of [...this.handlers]) handler(next);
	}
}

interface HubConnectionInputs {
	repository: HubTokenSource;
	activeId: string | undefined;
	activeOrigin: string | undefined;
	foreground: boolean;
	attempt: number;
	setError: Mock<(message: string | null) => void>;
}

/** Mounts useHubConnection over a mutable input record: a test changes one
 * field on `input` and calls `hook.rerender()` to open a fresh connection,
 * rather than rebuilding the six-argument call each time. `renders`
 * accumulates every render's result, in order - not just the settled
 * `hook.result.current` - for the two tests below where the race is in an
 * intermediate render. */
function mount(overrides: Partial<HubConnectionInputs> = {}) {
	const input: HubConnectionInputs = {
		repository: { token: async (id: string) => `tok-${id}` },
		activeId: "hub-a",
		activeOrigin: "https://a.test",
		foreground: true,
		attempt: 0,
		setError: vi.fn<(message: string | null) => void>(),
		...overrides,
	};
	const renders: HubConnection[] = [];
	const hook = renderHook(() => {
		const result = useHubConnection(
			input.repository,
			input.activeId,
			input.activeOrigin,
			input.foreground,
			input.attempt,
			input.setError,
		);
		renders.push(result);
		return result;
	});
	return { hook, input, renders, setError: input.setError };
}

/** Fails `current` with `reason`, after installing a fresh client as the one
 * the hook's next dial gets; returns that client. */
async function failInto(current: FakeHubClient, reason: TerminalReason = null): Promise<FakeHubClient> {
	const next = new FakeHubClient();
	harness.client = next;
	await act(async () => {
		current.fail(reason);
	});
	return next;
}

/** Advances the fake clock by `ms` inside act(), so a retry that falls due
 * redials before the test looks. */
async function elapse(ms: number): Promise<void> {
	await act(async () => {
		vi.advanceTimersByTime(ms);
	});
}

afterEach(() => {
	unmountMountedTrees();
	vi.restoreAllMocks();
	vi.useRealTimers();
});

it("stays idle with no client until a profile, origin and foreground are all present", () => {
	const { hook, setError } = mount({ activeId: undefined, activeOrigin: undefined });
	expect(hook.result.current).toEqual({ client: null, state: "idle", fatal: false });
	expect(setError).toHaveBeenCalledWith(null);
});

it("does not redial a hub whose credential transport is blocked", async () => {
	vi.useFakeTimers();
	const token = vi.fn(async () => {
		throw new HubTransportError();
	});
	const { hook, setError } = mount({ repository: { token } });
	await act(async () => {});
	expect(hook.result.current).toEqual({ client: null, state: "closed", fatal: false });
	expect(setError).toHaveBeenCalled();
	expect(setError).not.toHaveBeenCalledWith(connectionFailure(null).message);
	await elapse(FATAL_RETRY_MS * 2);
	expect(token).toHaveBeenCalledTimes(1);
	expect(hook.result.current.state).toBe("closed");
});

it("connects and follows the client's transitions the same way native has always read them", async () => {
	const fake = new FakeHubClient();
	harness.client = fake;
	const { hook, setError } = mount();
	// Before the token fetch resolves there is still no client, but the hub
	// is known, so the same "connecting" default PluginsPage etc. have
	// always read applies.
	expect(hook.result.current).toEqual({ client: null, state: "connecting", fatal: false });
	await act(async () => {});
	expect(hook.result.current).toEqual({ client: fake, state: "connecting", fatal: false });
	act(() => fake.succeed());
	expect(hook.result.current).toEqual({ client: fake, state: "ready", fatal: false });
	expect(setError).toHaveBeenLastCalledWith(null);
	await act(async () => {
		fake.fail("protocol");
	});
	// The client stays put on close - only the reconnect wall's `state` check
	// leaves "ready"; the failed connection is still what a retry recycles.
	expect(hook.result.current).toEqual({ client: fake, state: "closed", fatal: true });
	// Structural: the branch connectionFailure("protocol") selects, not its
	// prose (docs/developing-evener/testing.md, "Prompt Prose Is Not a Test
	// Oracle" - this message is UI copy, not a wire contract).
	expect(setError).toHaveBeenLastCalledWith(connectionFailure("protocol").message);
});

it("walls a hub below the protocol floor like any other version verdict", async () => {
	const fake = new FakeHubClient();
	harness.client = fake;
	const { hook, setError } = mount();
	await act(async () => {});
	act(() => fake.succeed());
	await act(async () => {
		fake.fail("hub-below-floor");
	});
	expect(hook.result.current).toEqual({ client: fake, state: "closed", fatal: true });
	// Structural: the branch connectionFailure("hub-below-floor") selects, not
	// its prose (docs/developing-evener/testing.md, "Copy Is Not a Test Oracle").
	expect(setError).toHaveBeenLastCalledWith(connectionFailure("hub-below-floor").message);
});

it.each([
	{
		label: "a switched hub",
		change: { activeId: "hub-b", activeOrigin: "https://b.test" },
	},
	{ label: "a bumped retry", change: { attempt: 1 } },
])("never returns the previous client once $label has moved past it", async ({ change }) => {
	const first = new FakeHubClient();
	harness.client = first;
	const { hook, input, renders } = mount();
	await act(async () => {});
	act(() => first.succeed());
	expect(hook.result.current).toEqual({ client: first, state: "ready", fatal: false });

	const second = new FakeHubClient();
	harness.client = second;
	Object.assign(input, change);
	renders.length = 0;
	// The teardown effect for the previous generation has not run yet at the
	// moment this rerender's first pass happens (passive effects fire after
	// commit), so this is exactly the window the store could still hold the
	// previous client while every input already names the new generation.
	hook.rerender();
	for (const result of renders) expect(result.client).not.toBe(first);
	await act(async () => {});
	act(() => second.succeed());
	expect(hook.result.current).toEqual({ client: second, state: "ready", fatal: false });
});

it("a bumped attempt reopens the hub through a fresh client, tearing down the old one first", async () => {
	const first = new FakeHubClient();
	harness.client = first;
	const { hook, input } = mount();
	await act(async () => {});
	act(() => first.succeed());
	expect(hook.result.current).toEqual({ client: first, state: "ready", fatal: false });
	const second = new FakeHubClient();
	harness.client = second;
	input.attempt = 1;
	hook.rerender();
	// Teardown runs before the new attempt's effect body: the retired
	// client's listener is gone and its socket is closed.
	expect(first.listenerCount).toBe(0);
	expect(first.state).toBe("closed");
	await act(async () => {});
	expect(hook.result.current).toEqual({ client: second, state: "connecting", fatal: false });
	act(() => second.succeed());
	expect(hook.result.current).toEqual({ client: second, state: "ready", fatal: false });
});

it("reports fatal only for a protocol close, clearing again once a fresh attempt connects", async () => {
	const first = new FakeHubClient();
	harness.client = first;
	const { hook, input } = mount();
	await act(async () => {});
	act(() => first.succeed());
	expect(hook.result.current.fatal).toBe(false);
	await act(async () => {
		first.fail("protocol");
	});
	expect(hook.result.current.fatal).toBe(true);
	const second = new FakeHubClient();
	harness.client = second;
	input.attempt = 1;
	hook.rerender();
	await act(async () => {});
	// A fresh attempt's own generation starts with no verdict yet - fatal is
	// the PREVIOUS generation's own failure, not carried into a new one.
	expect(hook.result.current.fatal).toBe(false);
	act(() => second.succeed());
	expect(hook.result.current.fatal).toBe(false);
});

it("does not report fatal for an ordinary transport close", async () => {
	// Fake timers hold the retry this close arms, so the test sees the close.
	vi.useFakeTimers();
	const fake = new FakeHubClient();
	harness.client = fake;
	const { hook } = mount();
	await act(async () => {});
	act(() => fake.succeed());
	await act(async () => {
		fake.fail(null);
	});
	expect(hook.result.current).toEqual({
		client: fake,
		state: "closed",
		fatal: false,
	});
});

it("releases the client's listener on unmount", async () => {
	const fake = new FakeHubClient();
	harness.client = fake;
	const { hook } = mount();
	await act(async () => {});
	expect(fake.listenerCount).toBeGreaterThan(0);
	hook.unmount();
	expect(fake.listenerCount).toBe(0);
});

// Round 59's Medium: the record of which hub a client proved ready under
// belongs to the connection layer — written at dial success, for the hub the
// client was dialed for — so a connecting mount under any route can never
// attribute a client to a hub it does not serve (connectionIdentity).
it("records the hub a client was dialed for, at dial success", async () => {
	const fake = new FakeHubClient();
	harness.client = fake;
	const { hook } = mount();
	await act(async () => {});
	act(() => fake.succeed());
	expect(hook.result.current).toEqual({ client: fake, state: "ready", fatal: false });
	// The dialed hub holds; every other hub is refused until a re-dial.
	expect(clientServesHub(fake, "hub-a")).toBe(true);
	expect(clientServesHub(fake, "hub-b")).toBe(false);
});

// Round 61's Low: proving a hub identity is what readiness establishes. A
// client whose dial is still connecting, or failed outright, has proved
// nothing — recording it would let a gated consumer bind a client that never
// reached its hub.
it("does not record a client that never proved ready", async () => {
	const fake = new FakeHubClient();
	harness.client = fake;
	const { hook } = mount();
	await act(async () => {});
	expect(hook.result.current.state).toBe("connecting");
	// A still-connecting client has established nothing, so it must stay
	// unknown to the record. The record only ever withholds a client it
	// KNOWS proved ready under a different hub, so the discriminating probe
	// is a second hub: recorded under hub-a it would be refused for hub-b;
	// unknown, it is not (querying hub-a cannot tell the two apart — the
	// record passes an unknown client exactly as it passes its own).
	expect(clientServesHub(fake, "hub-b")).toBe(true);
	act(() => fake.fail());
	expect(hook.result.current.state).toBe("closed");
	// A failed dial establishes nothing either — the client stays unknown.
	expect(clientServesHub(fake, "hub-b")).toBe(true);
	// Unmount before the test ends, or the failed dial's catch handler and the
	// retry timer this close armed run after it, outside act().
	hook.unmount();
});

// Round 85's follow-up: a token fetch that fails outright is this attempt's
// terminal verdict — the catch writes "closed" to the core with no client
// ever created, and the hook must expose it rather than derive "connecting"
// from the client's absence: a failed reconnect is not a still-connecting
// one, and reading it as connecting keeps the retry affordance hidden behind
// a spinner forever. The initial pre-connection phase keeps its "connecting"
// report, and the verdict never outlives its attempt: a fresh attempt that
// fetches and dials fine leaves "closed" behind.
it("reports closed, not connecting, when token acquisition fails", async () => {
	// Fake timers hold the retry this close arms, so the test sees the close
	// (the same hazard "does not report fatal for an ordinary transport
	// close" has: a real 0ms retry can fire inside the test's own act() and
	// redial before an assertion reads the state it armed on).
	vi.useFakeTimers();
	const fake = new FakeHubClient();
	harness.client = fake;
	const { hook, input, setError } = mount({
		repository: { token: () => Promise.reject(new Error("no token")) },
	});
	// Before the rejection settles: the initial pre-connection "connecting".
	expect(hook.result.current).toEqual({ client: null, state: "connecting", fatal: false });
	await act(async () => {});
	// The token-fetch failure is terminal: closed, not still-connecting.
	expect(hook.result.current).toEqual({ client: null, state: "closed", fatal: false });
	// Structural: the branch connectionFailure(null) selects, not its prose.
	expect(setError).toHaveBeenLastCalledWith(connectionFailure(null).message);
	// The verdict belongs to this attempt only.
	input.repository = { token: async () => "tok-ok" };
	input.attempt = 1;
	hook.rerender();
	expect(hook.result.current.state).toBe("connecting");
	await act(async () => {});
	act(() => fake.succeed());
	expect(hook.result.current).toEqual({ client: fake, state: "ready", fatal: false });
});

it("waits at once, then 1, 2, 4, 8 and 16 seconds, then every 30 seconds", () => {
	expect([0, 1, 2, 3, 4, 5, 6, 12].map(reconnectDelay)).toEqual([0, 1000, 2000, 4000, 8000, 16000, 30000, 30000]);
});

it.each([
	{ label: "NaN", input: Number.NaN, expected: 0 },
	{ label: "positive infinity", input: Number.POSITIVE_INFINITY, expected: 0 },
	{ label: "negative infinity", input: Number.NEGATIVE_INFINITY, expected: 0 },
	{ label: "a fraction short of a step", input: 1.9, expected: 1000 },
	{ label: "a fraction just past a step", input: 2.1, expected: 2000 },
	{ label: "a fraction below one", input: 0.5, expected: 0 },
])("treats $label failures as $expected ms, not NaN or a fractional wait", ({ input, expected }) => {
	expect(reconnectDelay(input)).toBe(expected);
});

it("a caller-bumped attempt cancels a pending auto-retry timer, leaving exactly one connection attempt", async () => {
	vi.useFakeTimers();
	const first = new FakeHubClient();
	harness.client = first;
	const { hook, input } = mount();
	await act(async () => {});
	const second = await failInto(first);
	await elapse(0);
	// Backed off to the 1s step: this failure arms reconnectDelay(1).
	const third = await failInto(second);
	input.attempt = 1;
	hook.rerender();
	await act(async () => {});
	expect(third.state).toBe("connecting");
	act(() => third.succeed());
	expect(hook.result.current.state).toBe("ready");
	// The stale auto-retry the earlier failure armed must not survive the
	// manual retry: advancing past its old 1s delay must not reopen the
	// now-ready connection a second time.
	await elapse(1000);
	expect(hook.result.current).toEqual({ client: third, state: "ready", fatal: false });
	expect(third.listenerCount).toBe(2);
});

it("tries a closed connection again on its own, backing off between attempts", async () => {
	vi.useFakeTimers();
	const first = new FakeHubClient();
	harness.client = first;
	const { hook } = mount();
	await act(async () => {});
	const second = await failInto(first);
	expect(hook.result.current.state).toBe("closed");
	await elapse(0);
	expect(second.state).toBe("connecting");
	const third = await failInto(second);
	await elapse(999);
	expect(third.state).toBe("idle");
	await elapse(1);
	expect(third.state).toBe("connecting");
	await act(async () => {
		third.succeed();
	});
	expect(hook.result.current.state).toBe("ready");
});

it("starts the backoff over once a connection reaches ready", async () => {
	vi.useFakeTimers();
	const first = new FakeHubClient();
	harness.client = first;
	mount();
	await act(async () => {});
	const second = await failInto(first);
	await elapse(0);
	await act(async () => {
		second.succeed();
	});
	const third = await failInto(second);
	await elapse(0);
	expect(third.state).toBe("connecting");
});

it("tries a close no retry can fix again once a minute, saying Update needed throughout", async () => {
	// No screen offers Reconnect (spec principle 2), so this is how the phone
	// finds a hub that was updated while it waited: it never fails closed.
	vi.useFakeTimers();
	const first = new FakeHubClient();
	harness.client = first;
	const { hook, renders, setError } = mount();
	await act(async () => {});
	const second = await failInto(first, "protocol");
	expect(hook.result.current.fatal).toBe(true);
	await elapse(FATAL_RETRY_MS - 1);
	expect(second.state).toBe("idle");
	const from = renders.length;
	setError.mockClear();
	await elapse(1);
	expect(second.state).toBe("connecting");
	// The verdict and its sentence hold while it dials, so "Update needed"
	// never flickers.
	expect(renders.slice(from).every((render) => render.fatal)).toBe(true);
	expect(setError).not.toHaveBeenCalledWith(null);
	// Still incompatible: the next try is a minute on.
	const third = await failInto(second, "protocol");
	await elapse(FATAL_RETRY_MS - 1);
	expect(third.state).toBe("idle");
	await elapse(1);
	expect(third.state).toBe("connecting");
	// The hub was updated: it connects, and the verdict clears.
	await act(async () => {
		third.succeed();
	});
	expect(hook.result.current).toMatchObject({ state: "ready", fatal: false });
});

it("keeps fatal retries out of the transport backoff", async () => {
	vi.useFakeTimers();
	const first = new FakeHubClient();
	harness.client = first;
	mount();
	await act(async () => {});
	let current = first;
	for (let tries = 0; tries < 3; tries++) {
		current = await failInto(current, "protocol");
		await elapse(FATAL_RETRY_MS);
	}
	// The hub now answers, but the network drops: that is a first transport
	// failure, retried at once.
	const next = await failInto(current);
	await elapse(0);
	expect(next.state).toBe("connecting");
});

it("leaves a backgrounded app alone and tries at once on returning", async () => {
	vi.useFakeTimers();
	const first = new FakeHubClient();
	harness.client = first;
	const { hook, input } = mount();
	await act(async () => {});
	const second = await failInto(first);
	// rerender() runs its own act(), so it stays outside the async ones.
	input.foreground = false;
	hook.rerender();
	await elapse(60_000);
	expect(second.state).toBe("idle");
	input.foreground = true;
	hook.rerender();
	await act(async () => {});
	expect(second.state).toBe("connecting");
});

it.each([
	{
		label: "a switched hub",
		change: { activeId: "hub-b", activeOrigin: "https://b.test" },
	},
	{ label: "a bumped attempt", change: { attempt: 1 } },
])("$label resets the backoff to the start, not where it left off", async ({ change }) => {
	vi.useFakeTimers();
	const first = new FakeHubClient();
	harness.client = first;
	const { hook, input } = mount();
	await act(async () => {});
	const second = await failInto(first);
	await elapse(0);
	const third = await failInto(second);
	await elapse(1000);
	// Backed off to the 2s step: this failure arms reconnectDelay(2).
	await failInto(third);
	const fresh = new FakeHubClient();
	harness.client = fresh;
	Object.assign(input, change);
	hook.rerender();
	await act(async () => {});
	expect(fresh.state).toBe("connecting");
	const afterFreshFailure = await failInto(fresh);
	// A fresh generation's first failure backs off from the start (spec 14: at
	// once) - it must not continue the old generation's count. Elapsing only
	// 0ms distinguishes reconnectDelay(0) from the 2s the old count would give.
	await elapse(0);
	expect(afterFreshFailure.state).toBe("connecting");
});
