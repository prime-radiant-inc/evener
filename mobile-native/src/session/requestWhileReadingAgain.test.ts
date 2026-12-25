import "../conversationPlatform.testkit";
import type { ThreadReadResponse } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { describe, expect, it } from "vitest";
import { evenerWith, makeThread, makeTurn, V6_HISTORY_BASELINE } from "../conversation/state/conversationTestUtils";
import { NativeMutationRuntime } from "../nativeMutationRuntime";
import { openSqliteSyncDouble } from "../sqliteSync.testkit";
import { NativeConversationSessions } from "./nativeConversationSessions";

const thread = makeThread({
	turns: [makeTurn({ id: "t1", status: "inProgress" })],
	evener: evenerWith({ activeTurnId: "t1" }),
});
const answer = (): ThreadReadResponse => ({ thread, ...V6_HISTORY_BASELINE });

const reads = (client: FakeClient) => client.calls.filter(({ method }) => method === "thread/read").length;

describe("a request made while the session is being read again", () => {
	it("goes out when the phone's storage failed as that read began and works by now", async () => {
		const { port } = openSqliteSyncDouble();
		let works = false;
		let runtime: NativeMutationRuntime | undefined;
		const sessions = new NativeConversationSessions({
			runtime: () => {
				if (!works) throw new Error("no storage");
				runtime ??= new NativeMutationRuntime(port);
				return runtime;
			},
			flushOutbox: () => undefined,
		});
		const { entry, release } = sessions.attach("hub", "ref-1");
		const first = new FakeClient();
		first.on("thread/read", answer);
		sessions.setConnection("hub", first);
		await entry.readSettled();

		const second = new FakeClient();
		let letRead = () => {};
		const held = new Promise<void>((resolve) => {
			letRead = resolve;
		});
		second.on("thread/read", async () => {
			await held;
			return answer();
		});
		sessions.setConnection("hub", null);
		sessions.setConnection("hub", second);
		await expect.poll(() => reads(second)).toBe(1);
		works = true;
		void entry.mutationSubmitter
			.submit({
				kind: "promote",
				hubId: "hub",
				targetRef: "ref-1",
				threadId: thread.id,
				instanceId: thread.evener.instanceId ?? "",
				input: [],
				queueEntry: { index: 0, id: "queued-1" },
			})
			.catch(() => undefined);
		letRead();
		await expect.poll(() => reads(second)).toBe(2);
		await expect.poll(() => second.calls.some(({ method }) => method === "turn/promoteQueuedAsSteer")).toBe(true);
		release();
		runtime?.stop();
	});
});
