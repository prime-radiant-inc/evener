import type { ModelListResponse } from "@evener/appwire-client";
import { describe, expect, it, vi } from "vitest";
import { CommandNotSentError, submitComposerCommand } from "./composerCommand";
import { createConversationService } from "./conversation/services/conversation";
import { DraftDocument } from "./draftDocument";
import { ForkActions } from "./forkActions";
import type { ForkCheckpoint, ForkCheckpointRepository, ForkTarget } from "./forkCheckpointRepository";
import { submitGoalCommand } from "./goalCommand";
import { SessionControls } from "./sessionControls";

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
	it.each([
		"/clear",
		"/compact",
		"/shutdown",
		"/aside",
		"/goal ship it",
		"/model provider/model",
		"/reasoning-effort high",
	])("%s goes back to the composer as not sent", async (draft) => {
		const { document, request, service } = unread(draft);
		await expect(submitComposerCommand(document, service, context)).rejects.toBeInstanceOf(CommandNotSentError);
		expect(request).not.toHaveBeenCalled();
		expect(document.getSnapshot().record).toMatchObject({ draft, unconfirmed: null });
	});

	it("leaves the draft alone when the goal was to be cleared", async () => {
		const { document, request, service } = unread("half a message");
		await expect(submitGoalCommand(document, service, true)).rejects.toBeInstanceOf(CommandNotSentError);
		expect(request).not.toHaveBeenCalled();
		expect(document.getSnapshot().record).toMatchObject({ draft: "half a message", unconfirmed: null });
	});
});

type Service = ConstructorParameters<typeof SessionControls>[0];

describe("an action of the session's sheets that the phone refuses by itself", () => {
	const controls = (service: Service) =>
		new SessionControls(
			service,
			async () => undefined,
			() => undefined,
			() => true,
			() => null,
			() => true,
			{ data: [{ provider: "provider", model: "model" }] } as unknown as ModelListResponse,
		);

	it.each<[string, (sheet: SessionControls) => Promise<unknown>]>([
		["rename", (sheet) => sheet.rename("new name")],
		["compact", (sheet) => sheet.compact()],
		["shutdown", (sheet) => sheet.shutdown()],
		["change model", (sheet) => sheet.changeModel("provider", "model")],
		["change vision model", (sheet) => sheet.changeVisionModel("provider", "model")],
	])("%s is told apart from one that may have been applied", async (_name, act) => {
		const { request, service } = unread("");
		const lost = async () => Promise.reject(new Error("the connection was lost"));
		const [refused, unknown] = [
			controls(service),
			controls({ ...service, rename: lost, compact: lost, shutdown: lost, changeModel: lost, setVisionModel: lost }),
		];
		expect(await act(refused)).toBe(false);
		expect(await act(unknown)).toBe(false);
		expect(request).not.toHaveBeenCalled();
		expect(refused.getSnapshot()).toMatchObject({ pending: null, unread: { model: null, vision: null } });
		expect(refused.getSnapshot().error).not.toBeNull();
		expect(refused.getSnapshot().error).not.toBe(unknown.getSnapshot().error);
	});
});

describe("a fork that the phone refuses by itself", () => {
	const target: ForkTarget = { instanceId: "one", entryIndex: 3, preview: "a message" };
	const fork = (saved: ForkCheckpoint | null) => {
		let checkpoint = saved;
		const repository = {
			load: () => checkpoint,
			begin: () => {
				checkpoint = { id: "fork-1", target };
				return checkpoint;
			},
			removeIf: () => {
				checkpoint = null;
				return true;
			},
		} as unknown as ForkCheckpointRepository;
		const { request, service } = unread("");
		const repeatable = { ...service, supportsForkIdempotency: () => true };
		const actions = new ForkActions(
			repository,
			repeatable,
			{} as never,
			"hub",
			() => true,
			() => "one",
		);
		return { actions, request, saved: () => checkpoint };
	};

	it("leaves no request to review", async () => {
		const { actions, request, saved } = fork(null);
		expect(await actions.create(target)).toBeNull();
		expect(request).not.toHaveBeenCalled();
		expect(saved()).toBeNull();
		expect(actions.getSnapshot()).toMatchObject({ pending: false, checkpoint: null, storageUnavailable: false });
	});

	it("keeps an earlier request that may have made one", async () => {
		const earlier: ForkCheckpoint = { id: "fork:0", target };
		const { actions, request, saved } = fork(earlier);
		expect(await actions.create(target)).toBeNull();
		expect(request).not.toHaveBeenCalled();
		expect(saved()).toEqual(earlier);
		// The refusal is reported, so the request was tried and not held back.
		expect(actions.getSnapshot()).toMatchObject({ pending: false, checkpoint: earlier, storageUnavailable: false });
		expect(actions.getSnapshot().error).not.toBeNull();
	});
});
