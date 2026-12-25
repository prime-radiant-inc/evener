import type { AppwireClientLike, ThreadReadResponse } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { describe, expect, it, vi } from "vitest";

vi.mock("expo-crypto", () => ({ randomUUID: () => crypto.randomUUID(), getRandomValues: (a: Uint8Array) => a }));
vi.mock("expo-sqlite", () => ({ openDatabaseSync: () => undefined }));
vi.mock("react-native", () => ({ View: "View" }));
vi.mock("./ui", () => ({ ErrorMessage: "ErrorMessage" }));
vi.mock("./sheet/Grouped", () => ({ Button: "Button" }));

import { projectNativeMutationRecovery } from "./MutationRecoveryPanel";
import { NativeMutationRuntime, nativeMutationTargetKey } from "./nativeMutationRuntime";
import { ghosts, type RecoveryGhostRow } from "./session/ghosts";
import { openSqliteSyncDouble } from "./sqliteSync.testkit";

const REF = "local:one";
const TARGET = nativeMutationTargetKey("hub", REF);

/** Presses Stop, answers it with an error of this data, and returns what the
 * phone still holds of it. */
async function refuseStop(data: Record<string, unknown>) {
	const runtime = new NativeMutationRuntime(openSqliteSyncDouble().port);
	const request = vi.fn(async (_method: string, params: { clientMutationId: string }) => {
		throw new WireError("refused", -32013, { clientMutationId: params.clientMutationId, ...data });
	});
	const client = { state: "ready", request, onStateChange: () => () => undefined } as unknown as AppwireClientLike;
	runtime.registerTarget("hub", REF, client);
	await runtime.submit({
		kind: "interrupt",
		hubId: "hub",
		targetRef: REF,
		threadId: "one",
		instanceId: "one",
		input: [],
	});
	const lease = runtime.beginAuthoritativeRead("hub", REF, client);
	if (!lease) throw new Error("no read lease");
	await runtime.reconcileAuthoritativeRead(lease, {
		thread: {
			id: "one",
			status: { type: "active" },
			turns: [],
			evener: { ref: REF, instanceId: "one", mutationStateAuthoritative: true, queue: { depth: 0 } },
		},
	} as unknown as ThreadReadResponse);
	await vi.waitFor(async () => {
		expect(request).toHaveBeenCalledTimes(1);
		const { outbox } = await runtime.read(TARGET);
		expect(outbox.filter((record) => record.state === "submitting")).toEqual([]);
	});
	const snapshot = await runtime.read(TARGET);
	return { outbox: snapshot.outbox, rows: projectNativeMutationRecovery(TARGET, snapshot) };
}

const notAccepted = { mutationOutcome: "notAccepted", retryDisposition: "none" };

describe("a refused Stop", () => {
	it.each(["turnNotRunning", "sessionUnavailable"])("leaves nothing behind after %s", async (evenerErrorInfo) => {
		const { outbox, rows } = await refuseStop({ evenerErrorInfo, ...notAccepted });
		expect(outbox).toEqual([]);
		expect(rows).toEqual([]);
	});

	it("stays as a Stop after any other refusal", async () => {
		const { rows } = await refuseStop({ evenerErrorInfo: "conflict", ...notAccepted, cause: "journaledRejection" });
		expect(rows).toMatchObject([{ status: "rejected", stop: true, actions: ["discard"] }]);
	});

	it("stays to be confirmed while its outcome is unknown", async () => {
		const { outbox, rows } = await refuseStop({
			evenerErrorInfo: "sessionUnavailable",
			mutationOutcome: "unknown",
			retryDisposition: "blocked",
		});
		expect(outbox).toMatchObject([{ method: "turn/interrupt", state: "blockedUnknown" }]);
		expect(rows).toEqual([]);
	});

	it("does not read as a refused message", () => {
		const row: RecoveryGhostRow = { clientMutationId: "one", status: "rejected", text: "", actions: ["discard"] };
		const show = (recovery: RecoveryGhostRow) => ghosts(null, [], null, [recovery], true)[0];
		const [message, stop] = [show(row), show({ ...row, stop: true })];
		expect(stop.text).not.toBe(message.text);
		expect(stop.caption).not.toBe(message.caption);
	});
});
