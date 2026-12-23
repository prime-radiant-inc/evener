import { createFixtureHub, type FixtureClient } from "../fixtureHub";
import { initialThreads, PARENT, parentRefs, QUESTION, summaries } from "./data";

export { CHILD, PARENT, QUESTION, RESUMED } from "./data";

export function createEditorialClient(): FixtureClient {
  return createFixtureHub({
    serverName: "Editorial fixture — no live hub",
    version: "fixture",
    threads: initialThreads(),
    summaries: structuredClone(summaries),
    parentRefs,
    project: {
      key: "editorial",
      name: "Fixture only · no live hub",
      workingDir: "/fixture/editorial",
      sessionRefs: [PARENT, QUESTION],
    },
    sources: [],
    // A fixture repo URL keeps the forge link renderable.
    gitHead: { head: "fixture-branch", originUrl: "git@github.com:fixture/editorial.git" },
    tasks: [
      {
        id: 1,
        type: "verify",
        description: "Review fixture evidence",
        status: "in_progress",
        prompt: "Review fixture-only evidence",
      },
    ],
    model: { provider: "fixture", model: "scripted" },
    // The parent states no intent, so its row keeps the state word.
    activity: (ref) => (ref === PARENT ? { ref, minutes: [0], runningSubagents: 0 } : undefined),
    respond: (_hub, { turnId, text, clientMutationId }) => ({
      status: "completed",
      items: [
        { id: `${turnId}-user`, type: "userMessage", turnId, text, clientMutationId },
        { id: `${turnId}-reply`, type: "agentMessage", turnId, text: `Fixture acknowledged: ${text}` },
      ],
    }),
  }).client;
}
