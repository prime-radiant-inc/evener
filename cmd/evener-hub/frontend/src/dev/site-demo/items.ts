// Builders for the transcript items the demo's sessions are written in.
import type { ThreadItem } from "@evener/appwire-client";

let serial = 0;

export function says(text: string): ThreadItem {
  return { id: `says-${++serial}`, type: "agentMessage", text };
}

export function userSays(text: string): ThreadItem {
  return { id: `user-${++serial}`, type: "userMessage", text };
}

/** A tool call. One without output is still running. */
export function tool(id: string, toolName: string, description: string, args: object, output?: string): ThreadItem {
  return {
    id,
    type: "commandExecution",
    callId: `call-${id}`,
    toolName,
    description,
    argumentsJson: JSON.stringify(args),
    status: output === undefined ? "inProgress" : "completed",
    ...(output === undefined ? {} : { output }),
  };
}

export function shell(id: string, description: string, command: string, output: string, exitCode = 0): ThreadItem {
  return { ...tool(id, "shell", description, { command }, output), exitCode };
}

export function questionItem(question: object): ThreadItem {
  return tool(
    "question",
    "ask_user",
    "Asking before converting existing data",
    { questions: [question] },
    "questions posted; answers arrive in the user's reply after your turn ends",
  );
}
