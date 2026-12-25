import type { ConversationGoalActions } from "./conversation/services/conversation";
import { ActionNotSentError } from "./conversation/services/conversation";
import { MutationNotSentError } from "./conversation/state/conversationMutation";
import { CommandNotSentError, composerCommand } from "./composerCommand";
import type { DraftDocument } from "./draftDocument";

/** The web composer treats attached messages as messages, never commands. */
export function goalObjective(text: string, imageCount = 0): string | null {
	const match = composerCommand(text, imageCount);
	return match?.command.id === "goal" ? match.argsText.trim() : null;
}

export async function submitGoalCommand(
	document: DraftDocument,
	service: ConversationGoalActions,
	clear = false,
): Promise<boolean> {
	const record = document.getSnapshot().record;
	const objective = clear ? "" : goalObjective(record.draft, record.images?.length);
	if (objective === null) return false;
	const apply = async () => {
		await service.setGoal(objective);
		return true;
	};
	if (!clear) {
		await document.submitBuiltinCommand(apply);
		return true;
	}
	const outcome = await document.submitText("/goal", () =>
		apply().catch((error: unknown) => {
			throw error instanceof ActionNotSentError ? new MutationNotSentError() : error;
		}),
	);
	if (outcome === "not-sent") throw new CommandNotSentError("The goal can't be changed right now");
	return true;
}
