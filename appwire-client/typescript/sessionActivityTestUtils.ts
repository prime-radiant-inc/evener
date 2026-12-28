import { type SessionActivitySnapshot, SessionActivityStore } from "./sessionActivityStore";
import { FakeClient } from "./testing/fakeClient";
import { activityChangedNotification } from "./testing/notifications";
import type {
  JobActivityJob,
  SessionActivityContext,
  SessionActivityResource,
  SessionActivityScope,
  SessionActivitySummary,
  SessionDelegate,
  SessionJobsResponse,
  ThreadReadResponse,
} from "./types.gen";
export const activityRef = "remote:session";
export const activityContext = (epoch = "epoch-1"): SessionActivityContext => ({
  ref: activityRef,
  sessionId: "session",
  rootRef: activityRef,
  ancestors: [],
  ancestryKnown: true,
  epoch,
  availability: "live",
});
export const summaryFixture = (scope: SessionActivityScope = "session"): SessionActivitySummary => ({
  context: activityContext(),
  scope,
  delegates: { known: false, total: 0, active: 0, failed: 0, completed: 0 },
  jobs: { known: true, total: 201, active: 2, failed: 1, completed: 198 },
  watches: { known: true, total: 0, active: 0, failed: 0, completed: 0 },
});
export const jobFixture = (jobId = "shell-1", status = "running"): JobActivityJob => ({
  jobId,
  ownerSessionId: "session",
  ownerRef: activityRef,
  type: "shell",
  status,
  terminal: status !== "running",
  background: true,
  hasOutput: false,
  description: jobId,
  startedAt: "2026-09-30T12:00:00Z",
  outputBytes: 0,
});
export const delegateFixture = (delegateId = "delegate-1"): SessionDelegate => ({
  runGeneration: 1,
  delegateId,
  ownerRef: activityRef,
  rootRef: activityRef,
  childRef: `remote:${delegateId}`,
  description: "work",
  task: "inspect",
  type: "delegate",
  lifecycle: "idle",
  phase: "done",
  status: "completed",
  terminal: true,
  resumable: true,
  projectionRevision: 1,
});
export const jobsFixture = (
  jobs: JobActivityJob[] = [jobFixture()],
  nextCursor?: string,
  epoch = "epoch-1",
): SessionJobsResponse => ({
  context: activityContext(epoch),
  scope: "session",
  jobs,
  page: { complete: nextCursor === undefined, issues: [], ...(nextCursor === undefined ? {} : { nextCursor }) },
});
export const threadFixture = (): ThreadReadResponse => ({
  thread: {
    id: "session",
    sessionId: "session",
    preview: "",
    ephemeral: false,
    modelProvider: "scripted",
    createdAt: 0,
    updatedAt: 0,
    status: { type: "idle" },
    cwd: "/scratch",
    cliVersion: "test",
    source: "evener",
    evener: {
      ref: activityRef,
      capabilities: {
        send: false,
        steer: false,
        interrupt: false,
        compact: false,
        clear: false,
        forkFromTurn: false,
        shutdown: false,
        changeModel: false,
        changeVisionModel: false,
        queue: false,
        goal: false,
        sharedNotes: false,
        rename: false,
      },
      queue: { revision: 0 },
    },
  },
});
export function serveDelegates(
  client: FakeClient,
  delegates: SessionDelegate[],
  context: SessionActivityContext = activityContext(),
): void {
  client.on("evener/thread/delegates/list", ({ scope }) => ({
    context,
    scope: scope ?? "session",
    page: { complete: true, issues: [] },
    delegates,
  }));
}
export function activityClient(state: "ready" | "connecting" = "ready"): FakeClient {
  const client = new FakeClient(state);
  client.on("thread/read", () => threadFixture());
  client.on("thread/unsubscribe", () => ({}));
  client.on("evener/thread/activity/read", ({ scope }) => summaryFixture(scope));
  serveDelegates(client, [delegateFixture()]);
  client.on("evener/thread/jobs/list", () => jobsFixture());
  client.on("evener/thread/watches/list", ({ scope }) => ({
    context: activityContext(),
    scope: scope ?? "session",
    page: { complete: true, issues: [] },
    watches: [],
  }));
  return client;
}
export function activityChanged(
  client: FakeClient,
  resources: SessionActivityResource[],
  sessionId = "session",
  ref = activityRef,
): void {
  client.emitNotification(activityChangedNotification({ ref, threadId: "session", sessionId }, resources));
}
export async function activityState(store: SessionActivityStore, ready: () => boolean): Promise<void> {
  if (ready()) return;
  await new Promise<void>((resolve) => {
    const release = store.subscribe(() => {
      if (ready()) {
        release();
        resolve();
      }
    });
  });
}

const ownedStores: SessionActivityStore[] = [];

export function createOwnedStore(
  client = activityClient(),
  scope: "session" | "subtree" = "session",
  retained?: SessionActivitySnapshot,
): SessionActivityStore {
  const store = new SessionActivityStore(client, activityRef, {
    scope,
    retained,
    clock: {
      setTimeout: (callback, ms) => setTimeout(callback, ms),
      clearTimeout: (handle) => clearTimeout(handle as ReturnType<typeof setTimeout>),
    },
  });
  ownedStores.push(store);
  return store;
}

export function trackOwnedStore(store: SessionActivityStore): void {
  ownedStores.push(store);
}

export function disposeOwnedStores(): void {
  for (const store of ownedStores.splice(0)) store.dispose();
}
