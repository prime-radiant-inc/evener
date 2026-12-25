import { describe, expect, it, vi } from "vitest";
import { CommandNotSentError, submitComposerCommand } from "./composerCommand";
import { createConversationService } from "./conversation/services/conversation";
import { DraftDocument } from "./draftDocument";
import { submitGoalCommand } from "./goalCommand";

type Context = Parameters<typeof submitComposerCommand>[2];

/** A composer holding this text, over the real service of a session that has
 * not been read: the service refuses every action before it sends anything. */
function unread(draft: string) {
	let stored = { draft, unconfirmed: null } as never;
	const repository = {
		read: () => stored,
		write: (_destination: unknown, record: never) => {
			stored = record;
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
	const request = vi.fn();
	const service = createConversationService({ request, onNotification: () => () => undefined } as never);
	return { document, request, service };
}

const context = {
	isCurrent: () => true,
	turn: () => null,
	reasoning: () => ({ supportsReasoning: true, reasoningEffort: "low", reasoningEffortLevels: ["low", "high"] }),
} as unknown as Context;

describe("a command the phone refuses by itself", () => {
	it.each(["/clear", "/compact", "/shutdown", "/aside", "/goal ship it", "/reasoning-effort high"])(
		"%s goes back to the composer as not sent",
		async (draft) => {
			const { document, request, service } = unread(draft);
			await expect(submitComposerCommand(document, service, context)).rejects.toBeInstanceOf(CommandNotSentError);
			expect(request).not.toHaveBeenCalled();
			expect(document.getSnapshot().record).toMatchObject({ draft, unconfirmed: null });
		},
	);

	it("leaves the draft alone when the goal was to be cleared", async () => {
		const { document, request, service } = unread("half a message");
		await expect(submitGoalCommand(document, service, true)).rejects.toBeInstanceOf(CommandNotSentError);
		expect(request).not.toHaveBeenCalled();
		expect(document.getSnapshot().record).toMatchObject({ draft: "half a message", unconfirmed: null });
	});
});
