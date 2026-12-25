// The app's connection over the real shared client: a network that accepts
// the dial and stays silent must not hold the app on "connecting".
import { act } from "react-test-renderer";
import { FakeSocket } from "@evener/appwire-client/testing/fakeSocket";
import { afterEach, expect, it, vi } from "vitest";
import { type HubTokenSource, useHubConnection } from "./hubConnection";
import { renderHook, unmountMountedTrees } from "./renderNative.testkit";

// The budget of an ordinary request, which also bounds opening the socket.
const DEADLINE_MS = 30_000;

async function elapse(ms: number): Promise<void> {
	await act(async () => {
		await vi.advanceTimersByTimeAsync(ms);
	});
}

afterEach(() => {
	unmountMountedTrees();
	vi.unstubAllGlobals();
	vi.useRealTimers();
});

it("dials once more after a first socket that never opens, and connects when the network answers", async () => {
	vi.useFakeTimers();
	const sockets: FakeSocket[] = [];
	vi.stubGlobal(
		"WebSocket",
		class extends FakeSocket {
			constructor() {
				super({ autoInitialize: true });
				sockets.push(this);
			}
		},
	);
	const repository: HubTokenSource = { token: async () => "secret" };
	const setError = vi.fn();
	const hook = renderHook(() => useHubConnection(repository, "hub-a", "https://a.test", true, 0, setError));
	await elapse(0);
	expect(sockets).toHaveLength(1);
	expect(hook.result.current.state).toBe("connecting");

	await elapse(DEADLINE_MS);
	await elapse(0);
	expect(sockets[0]?.closeRequests).toHaveLength(1);
	expect(sockets).toHaveLength(2);

	await act(async () => sockets[1]?.open());
	expect(hook.result.current.state).toBe("ready");
	expect(hook.result.current.fatal).toBe(false);
	await elapse(DEADLINE_MS);
	expect(sockets).toHaveLength(2);
	expect(hook.result.current.state).toBe("ready");
});
