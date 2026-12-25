import { WireError } from "@evener/appwire-client";
import { describe, expect, it, vi } from "vitest";
import { CommandArgumentError, CommandNotSentError, submitComposerCommand } from "./composerCommand";
import { createConversationService } from "./conversation/services/conversation";
import { DraftDocument } from "./draftDocument";

type Submit = Parameters<typeof submitComposerCommand>;

function clearing(clear: () => Promise<never>) {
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
	const context = { isCurrent: () => true } as unknown as Submit[2];
	return { document, run: () => submitComposerCommand(document, { clear } as unknown as Submit[1], context) };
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

	it("goes back to the composer when the session has not been read", async () => {
		const request = vi.fn();
		const service = createConversationService({ request, onNotification: () => () => undefined } as never);
		const { document, run } = clearing(() => service.clear() as Promise<never>);
		await expect(run()).rejects.toBeInstanceOf(CommandNotSentError);
		expect(request).not.toHaveBeenCalled();
		expect(document.getSnapshot().record).toMatchObject({ draft: "/clear", unconfirmed: null });
	});
});
