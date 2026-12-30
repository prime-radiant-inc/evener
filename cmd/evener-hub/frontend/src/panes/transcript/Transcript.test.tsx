import type { Thread, ThreadReadResponse } from "@evener/appwire-client";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { lazy } from "react";
import { afterAll, afterEach, beforeEach, expect, test, vi } from "vitest";
import { ClientProvider } from "../../shell/clientContext";
import { conversationPaneLifetime } from "../../shell/paneLifetime";
import { registerPaneForTests } from "../../shell/paneRegistry";
import {
  conversationOpenParentRef,
  registerDockviewApi,
  resetWorkspaceStoreForTests,
  workspaceStore,
} from "../../shell/workspace";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { answerActivityRead } from "../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests } from "../../stores/threads";
import { connectReadyFakeClient } from "../../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES } from "../../threadTestUtils";
import { resetSubagentModuleStoreForTests } from "../session/transcript/tools/subagentModuleStore";
import { resetTranscriptPagingForTests } from "../session/transcript/useTranscript";
import { returnFromAgentCascade } from "../zoom/actions";
import { installJobLogGeometry } from "./JobLogTestUtils";
import Transcript from "./testing/CommittedTranscript";

// A minimal, test-only "session" pane registration - mirrors
// subagentModule.test.tsx's own precedent: real registerPane/paneFor/openPane
// machinery, without pulling in the actual (heavier) panes/session module.
afterAll(
  registerPaneForTests({
    id: "session",
    title: () => "test session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  }),
);

// Full capability set: the read-only pane must ignore all of it (no composer/
// controls), so the fixture is deliberately permissive - a read-only render
// that leaked a control would still have every capability enabled to leak.

function testThread(ref: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id: `thr_${ref}`,
    sessionId: `sess_${ref}`,
    preview: "test",
    ephemeral: false,
    modelProvider: "anthropic/claude-sonnet-4-5",
    createdAt: 1000,
    updatedAt: 1000,
    status: { type: "idle" },
    cwd: "/tmp/project",
    cliVersion: "1.0.0",
    source: "evener",
    evener: { ref, capabilities: CAPABILITIES, queue: { revision: 0 } },
    ...overrides,
  };
}

function readResponse(ref: string, overrides: Partial<Thread> = {}): ThreadReadResponse {
  return { thread: testThread(ref, overrides) };
}

function connectFakeClient(): FakeClient {
  return connectReadyFakeClient((fake) => {
    fake.on("evener/thread/activity/read", answerActivityRead);
  });
}

let restoreGeometry: () => void;

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetTranscriptPagingForTests();
  resetSubagentModuleStoreForTests();
  resetWorkspaceStoreForTests();
  restoreGeometry = installJobLogGeometry(500);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  registerDockviewApi(null); // never leak a fake dockview host to another test
  resetWorkspaceStoreForTests();
  restoreGeometry();
});

test("a legacy session ref recovers as its live conversation", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));

  render(
    <ClientProvider client={fake}>
      <Transcript params={{ ref: "ref_a" }} paneId="p1" focused={false} />
    </ClientProvider>,
  );

  // The read-only session transcript pane is gone; a stale layout or URL
  // that still names one reopens the conversation's content — resolved to
  // its title here — never a dead surface.
  await waitFor(() => expect(screen.getByText("ref_a")).toBeTruthy());
});

test("a legacy session-ref transcript pane mounts a usable composer", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));

  render(
    <ClientProvider client={fake}>
      <Transcript params={{ ref: "ref_a" }} paneId="p1" focused={false} />
    </ClientProvider>,
  );

  // The pane record migrates from the removed transcript type to the live
  // session type, so Session resolves the record's lifetime: the conversation
  // is not just history, it keeps its live composer.
  await screen.findByRole("textbox", { name: "Message" });
  expect(workspaceStore.getState().panes.find((pane) => pane.id === "p1")?.type).toBe("session");
});

test("a legacy transcript pane's parent context survives the migration", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_child"));

  render(
    <ClientProvider client={fake}>
      <Transcript params={{ ref: "ref_child", parentRef: "ref_parent" }} paneId="p1" focused={false} />
    </ClientProvider>,
  );

  // The migrated conversation records the legacy params' parentRef as its
  // open-parent edge, so its Back walk still reaches the pane it was opened
  // from — the same edge the saved-layout migration records.
  await screen.findByRole("textbox", { name: "Message" });
  const migrated = workspaceStore.getState().panes.find((pane) => pane.id === "p1");
  expect(migrated?.type).toBe("session");
  expect(migrated && conversationOpenParentRef(migrated)).toBe("ref_parent");
});

// A legacy cascade saved without an inspection origin Returns by retyping its
// pane back to the source descriptor it was opened from (actions.ts's
// intentFor keeps a legacy source's own type, "transcript"), not by closing to
// a bound origin. When that source conversation is ALSO already open beside
// it, the retyped pane is the ref's second conversation view: the migration
// guard leaves it typed "transcript" (migrating would put two panes on one
// conversation), and Session resolves no lifetime for a transcript record, so
// the selected view has no composer. Closing the conflicting conversation must
// let the migration re-evaluate its workspace membership and recover the view.
test("a legacy cascade Returned beside a live conversation recovers when the duplicate closes", async () => {
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  const liveId = workspaceStore.getState().openPane("session", { ref: "ref_a" });
  const returnedId = workspaceStore
    .getState()
    .openPane(
      "sessionZoom",
      { ref: "ref_child", source: { type: "transcript", params: { ref: "ref_a" } }, edges: [] },
      { slot: "secondary" },
    );
  returnFromAgentCascade(returnedId);
  // The Return left the pane as the legacy source conversation it named,
  // beside the live one that already holds the ref.
  const returned = workspaceStore.getState().panes.find((pane) => pane.id === returnedId);
  expect(returned?.type).toBe("transcript");
  if (!returned) throw new Error("returned pane missing");
  // The pane's lifetime carries its retained work (composer draft, read view);
  // the close-triggered migration must keep it, not replace the record.
  const lifetime = conversationPaneLifetime(returned);

  render(
    <ClientProvider client={fake}>
      <Transcript params={{ ref: "ref_a" }} paneId={returnedId} focused={false} />
    </ClientProvider>,
  );

  // Beside the live conversation the retyped pane stays a transcript with no
  // composer: it is not the ref's unit view, so it must not migrate.
  expect(workspaceStore.getState().panes.find((pane) => pane.id === returnedId)?.type).toBe("transcript");
  expect(screen.queryByRole("textbox", { name: "Message" })).toBeNull();

  // The conflicting conversation closing is the migration's cue to re-run; the
  // selected view then recovers as the live conversation with its composer.
  act(() => workspaceStore.getState().closePane(liveId));
  await screen.findByRole("textbox", { name: "Message" });
  const migrated = workspaceStore.getState().panes.find((pane) => pane.id === returnedId);
  expect(migrated?.type).toBe("session");
  expect(migrated && conversationPaneLifetime(migrated)).toBe(lifetime);
});

// --- "Open this shell transcript in a pane": a "job:<id>" ref is a shell
// job's output log, not a thread. The pane serves it through evener/jobs/output
// against the owning session (parentRef), never through thread/read. --------

test("a job: ref renders the shell job's output log via evener/jobs/output, never thread/read", async () => {
  const fake = connectFakeClient();
  fake.on("evener/jobs/output", () => ({
    data: {
      offsetBytes: 0,
      bytesReturned: 18,
      totalBytes: 18,
      retainedStartBytes: 0,
      encoding: "utf8",
      data: "hello from the job",
    },
  }));

  render(
    <ClientProvider client={fake}>
      <Transcript params={{ ref: "job:job_x", parentRef: "ref_parent" }} paneId="p1" focused={false} />
    </ClientProvider>,
  );

  await waitFor(() => expect(screen.getByText("hello from the job")).toBeTruthy());
  const outputCalls = fake.calls.filter((call) => call.method === "evener/jobs/output");
  expect(outputCalls).toHaveLength(1);
  expect(outputCalls[0]?.params).toEqual({ ref: "ref_parent", jobId: "job_x", maxBytes: 65536 });
  expect(fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(0);
});

test("a job: ref without a parentRef reports the transcript unavailable and issues no request", async () => {
  const fake = connectFakeClient();

  render(
    <ClientProvider client={fake}>
      <Transcript params={{ ref: "job:job_x" }} paneId="p1" focused={false} />
    </ClientProvider>,
  );

  await waitFor(() => expect(screen.getByText(/unavailable/i)).toBeTruthy());
  expect(fake.calls.filter((call) => call.method === "evener/jobs/output")).toHaveLength(0);
});
