import { WireError } from "@evener/appwire-client";
import { describe, expect, it } from "vitest";
import {
	CommandArgumentError,
	type ComposerCommandSession,
	CommandNotSentError,
	submitComposerCommand,
} from "./composerCommand";
import { DraftDocument } from "./draftDocument";

type Submit = Parameters<typeof submitComposerCommand>;

function clearing(answer: () => Promise<never>, clear: boolean | "session not read yet" = true) {
	const records = new Map<string, unknown>();
	const repository = {
		read: () => (records.get("draft") ?? { draft: "/clear", unconfirmed: null }) as never,
		write: (_destination: unknown, record: unknown) => {
			records.set("draft", record);
		},
		imageInputs: () => [],
	};
	const document = new DraftDocument(
		() => repository as never,
		{ hubId: "hub", sessionRef: "local:one" } as never,
		() => "image",
		() => "capture",
		() => "park",
	);
	let requests = 0;
	const service = {
		clear: () => {
			requests += 1;
			return answer();
		},
	} as unknown as Submit[1];
	const context = {
		isCurrent: () => true,
		turn: () =>
			typeof clear === "boolean" ? ({ capabilities: { clear } } as unknown as ComposerCommandSession) : null,
	} as unknown as Submit[2];
	return { document, requests: () => requests, run: () => submitComposerCommand(document, service, context) };
}

const refusal = (mutationOutcome: string, retryDisposition: string) => async (): Promise<never> => {
	throw new WireError("refused", -1, { clientMutationId: "clear-1", mutationOutcome, retryDisposition });
};

describe("a refused /clear", () => {
	it("goes back to the composer when the hub did not accept it", async () => {
		const { document, run } = clearing(refusal("notAccepted", "none"));
		await expect(run()).rejects.toBeInstanceOf(CommandNotSentError);
		expect(document.getSnapshot().record).toMatchObject({ draft: "/clear", unconfirmed: null });
	});

	it("stays to be confirmed when its outcome is unknown", async () => {
		const { document, run } = clearing(refusal("unknown", "blocked"));
		await expect(run()).rejects.not.toBeInstanceOf(CommandArgumentError);
		expect(document.getSnapshot().record.unconfirmed).toBe("/clear");
	});

	it("sends nothing while the session cannot be cleared", async () => {
		const { document, requests, run } = clearing(refusal("unknown", "blocked"), false);
		await expect(run()).rejects.toBeInstanceOf(CommandArgumentError);
		expect(requests()).toBe(0);
		expect(document.getSnapshot().record).toMatchObject({ draft: "/clear", unconfirmed: null });
	});

	it("is left to the hub while the session has not been read", async () => {
		const { document, requests, run } = clearing(refusal("notAccepted", "none"), "session not read yet");
		await expect(run()).rejects.toBeInstanceOf(CommandNotSentError);
		expect(requests()).toBe(1);
		expect(document.getSnapshot().record).toMatchObject({ draft: "/clear", unconfirmed: null });
	});
});
