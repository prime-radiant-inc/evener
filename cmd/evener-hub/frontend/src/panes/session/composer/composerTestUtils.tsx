import type { Thread, ThreadCapabilities, ThreadReadResponse } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { askUserArgs, askUserQuestion } from "@evener/appwire-client/testing/askUserFixtures";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, beforeAll, beforeEach, expect, vi } from "vitest";
import { appliedReceipt } from "../../../mutationReceiptTestUtils";
import { resetActivitySidebarStoreForTests } from "../../../shell/activitybar/activitySidebarStore";
import { ClientProvider } from "../../../shell/clientContext";
import { paletteStore } from "../../../shell/palette/paletteController";
import { resetWorkspaceStoreForTests } from "../../../shell/workspace";
import { installLocalStorage, MemoryStorage } from "../../../storageTestUtils";
import { useCommandCatalog } from "../../../stores/commandCatalog";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { MutationOutboxIndexedDB } from "../../../stores/mutationOutboxIndexedDB";
import { resetPrefsStoreForTests } from "../../../stores/prefs";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { ALL_CAPABILITIES as FULL_CAPABILITIES } from "../../../threadTestUtils";
import { Toast } from "../../../widgets";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import { settleActivityDiscovery } from "../testing/activityDiscovery";
import { createTestComposerSource } from "../testing/composerSource";
import { installImageDecode } from "../testing/imageEncoding";
import { PendingRowStack } from "../transcript/messages/PendingRowStack";
import { resetAskDockStoreForTests } from "./askDock/askDockStore";
import { Composer as ComposerView } from "./Composer";
import { resetComposerFocusStoreForTests } from "./composerFocus";
import { resetPendingTurnsStoreForTests } from "./queue/pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "./queue/testing/flushPendingTurnsProjection";
import { resetQuoteInsertStoreForTests } from "./quoteInsert";
import { recoveryComposerDraft } from "./recovery/recoveryDraft";
import { defaultCompositionOwner } from "./sourceState";

export function Composer(props: React.ComponentProps<typeof ComposerView>) {
  const client = connectionStore.getState().client;
  if (!client) throw new Error("Composer test rendered without a connected client");
  return (
    <ClientProvider client={client}>
      <ComposerView {...props} />
    </ClientProvider>
  );
}

/** Registers the lifecycle hooks every Composer suite shares. */
export function installComposerSuite(): void {
  beforeAll(async () => {
    installLocalStorage(new MemoryStorage());
    await import("../index");
  });

  beforeEach(() => {
    globalThis.indexedDB = new IDBFactory();
    localStorage.clear();
    resetPrefsStoreForTests();
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    resetWorkspaceStoreForTests();
    resetPendingTurnsStoreForTests();
    // askDockStore reconciles reactively off threadsStore (registered once at
    // module load - askDockStore.ts's own header comment), so its byRef map
    // outlives resetThreadsStoreForTests() the same way the toast store
    // outlives RTL's cleanup below: without this, a pending-ask batch minted
    // for "ref_a" in one test would still be sitting there for the next
    // test's own "ref_a" mount.
    resetAskDockStoreForTests();
    resetQuoteInsertStoreForTests();
    resetComposerFocusStoreForTests();
    // useCommandCatalog is module state the same way, and is entirely unused
    // by every other test in the suites - only the slash-completion tests ever
    // populate it - so resetting it here is purely additive isolation, never a
    // behavior change for the rest of the suite.
    useCommandCatalog.setState(useCommandCatalog.getInitialState());
    // The toast store is module state that outlives RTL's own cleanup, so a
    // toast pushed by one test would otherwise still be in the next test's
    // tree and make a getByText for the same message ambiguous.
    resetToastStoreForTests();
    paletteStore.setState({ open: false, query: "" });
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    vi.useRealTimers();
    resetActivitySidebarStoreForTests();
    resetWorkspaceStoreForTests();
  });
}

// What the HUB stamps for a thread with no daemon behind it
// (cmd/evener-hub/app_threadread.go's pastThreadCapabilities): send stays true
// because turn/start alone carries the auto-resume retry loop that wakes the
// session (app_rpc.go's resumeTurnStartThread), while steer, interrupt and
// queue are false because the hub cannot carry them out for a thread with no
// daemon - it resumes on send alone. This is what the client holds for a
// "notLoaded" status.
//
// The false queue bit here is the HUB's stub, not a daemon's answer: the
// submit router reads it as authoritative only for a live snapshot status
// (sendQueueAvailability.ts's pending-send tier), so the auto-resume window
// still queues the second message rather than disabling the composer.
export const PAST_THREAD_CAPABILITIES: ThreadCapabilities = {
  send: true,
  steer: false,
  interrupt: false,
  compact: true,
  clear: false,
  forkFromTurn: true,
  shutdown: true,
  changeModel: true,
  changeVisionModel: true,
  queue: false,
  goal: true,
  sharedNotes: true,
  rename: true,
};

export function testThread(ref: string, overrides: Partial<Thread> = {}): Thread {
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
    evener: { ref, mutationStateAuthoritative: true, capabilities: FULL_CAPABILITIES, queue: { revision: 0 } },
    ...overrides,
  };
}

export function readResponse(ref: string, overrides: Partial<Thread> = {}): ThreadReadResponse {
  return { thread: testThread(ref, overrides) };
}

export function acpThread(ref: string): Thread {
  const thread = testThread(ref);
  thread.evener.harness = "pi";
  thread.evener.capabilities = { ...FULL_CAPABILITIES, fileInput: false };
  return thread;
}

export async function mountComposerWithHandle(
  ref: string,
  overrides: Partial<Thread> = {},
  options: {
    focused?: boolean;
    prepare?: (fake: FakeClient) => void;
    holdMountProjection?: boolean;
    source?: ReturnType<typeof createTestComposerSource>;
  } = {},
) {
  const fake = connectReadyFakeClient(options.prepare);
  const source = options.source ?? createTestComposerSource(ref);
  fake.on("thread/read", () => readResponse(ref, overrides));
  await threadsStore.getState().ensureThread(ref);
  const view = render(
    <ClientProvider client={fake}>
      <Toast />
      <Composer ref={ref} source={source} focused={options.focused ?? false} />
      {/* The pending rows render as the transcript's trailing row in
          production (ConversationBody); mounted beside the composer here so
          the queue/edit/cancel controls the journeys drive exist, same as
          the retired strip's place in this harness. */}
      <PendingRowStack ref={ref} />
    </ClientProvider>,
  );
  await settleActivityDiscovery(ref);
  // The mount starts its own pending-turns refresh; leaving it in flight lets
  // its state update land during a later bare await, outside act. A test that
  // holds or observes that work open asks to keep it in flight.
  if (!options.holdMountProjection) await flushPendingTurnsProjectionForTests();
  return { fake, ...view };
}

export async function mountComposer(
  ref: string,
  overrides: Partial<Thread> = {},
  options: { focused?: boolean; holdMountProjection?: boolean } = {},
): Promise<FakeClient> {
  return (await mountComposerWithHandle(ref, overrides, options)).fake;
}

export function notAcceptedError(clientMutationId: string): WireError {
  return new WireError("validation failed", -32602, {
    clientMutationId,
    mutationOutcome: "notAccepted",
    retryDisposition: "none",
  });
}

// Registers the accepted turn/start answer the composer suites share: an
// applied receipt for the request's mutation id on `threadId` and a turn
// `turn_1` in progress with an empty items view.
export function acceptTurnStart(fake: FakeClient, threadId = "thread_a"): void {
  fake.on("turn/start", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, threadId),
    turn: { id: "turn_1", status: "inProgress", itemsView: "" },
  }));
}

// `intent` overrides the record's method and input; the default is a turn/start
// carrying `text`, and a drain rejected with nothing queued carries no input.
// `intent.unattributed` leaves the row without a thread id and without a
// composition owner stamp.
export async function seedRejectedRecovery(
  storage: MutationOutboxIndexedDB,
  ref: string,
  text: string,
  intent: { method?: string; input?: unknown[]; unattributed?: boolean } = {},
  ownerId?: string | null,
) {
  const method = intent.method ?? "turn/start";
  const input = intent.input ?? [{ type: "text", text }];
  const outbox = await storage.enqueueIntent({
    targetRef: ref,
    ...(intent.unattributed ? {} : { threadId: "thread_a" }),
    method,
    payload: { ref, input },
    attachments: [],
    optimisticDisplay: { method, input },
  });
  const recovered = await storage.transferToRecovery(outbox.clientMutationId, "rejected");
  if (!recovered) throw new Error("failed to seed recovery");
  return intent.unattributed ? recovered : stampRecoveryOwner(storage, recovered, ownerId);
}

// Shaped exactly as composerMutationIntent writes a real submit: the payload
// text is the PROSE the marker was translated to at the submit boundary, and
// the untranslated composer text rides alongside it. Seeding raw markers into
// the payload instead would let this fixture pass on a projection that only
// ever reads the payload back.
export async function seedRejectedRecoveryWithAttachment(
  storage: MutationOutboxIndexedDB,
  ref: string,
  ownerId?: string | null,
) {
  const input = [
    { type: "text" as const, text: "edit me (attached image 1: proof.png)" },
    { type: "image" as const, mediaType: "image/png", data: "AQID", name: "proof.png" },
  ];
  const outbox = await storage.enqueueIntent({
    targetRef: ref,
    threadId: "thread_a",
    method: "turn/start",
    payload: { ref, input },
    attachments: [
      {
        presentationId: "presentation-1",
        marker: 1,
        name: "proof.png",
        mediaType: "image/png",
        blob: new Blob([new Uint8Array([1, 2, 3])], { type: "image/png" }),
      },
    ],
    optimisticDisplay: { method: "turn/start", input },
    composerText: "edit me [image 1]",
  });
  const recovered = await storage.transferToRecovery(outbox.clientMutationId, "rejected");
  if (!recovered) throw new Error("failed to seed attachment recovery");
  return stampRecoveryOwner(storage, recovered, ownerId);
}

// A recovery row a pane wrote in production carries that pane's composer seat
// as its composition owner. A seeded row defaults to the ref's default
// composition owner - the seat a default mount's source mints - so a plain
// seed/restore test round-trips like the pane's own work, while a test that
// passes an explicit different owner (or omits stamping via transferToRecovery
// directly) can pin cross-seat and legacy-row behavior.
export async function stampRecoveryOwner(
  storage: MutationOutboxIndexedDB,
  recovered: NonNullable<Awaited<ReturnType<MutationOutboxIndexedDB["transferToRecovery"]>>>,
  ownerId?: string | null,
): Promise<NonNullable<Awaited<ReturnType<MutationOutboxIndexedDB["transferToRecovery"]>>>> {
  if (ownerId === null) return recovered;
  const owner = ownerId ?? defaultCompositionOwner(recovered.targetRef);
  const stamped = await storage.updateRecoveryInput(
    recovered.clientMutationId,
    recovered.payload.input as never[],
    undefined,
    undefined,
    undefined,
    undefined,
    undefined,
    0,
    undefined,
    owner,
  );
  if (!stamped) throw new Error("failed to stamp recovery owner");
  return stamped;
}

// What is saved of a message opened for editing, together with the draft it
// joined. It lives in the message's recovery row, not in the ref's own draft.
export async function openedComposition(ref: string) {
  await flushPendingTurnsProjectionForTests();
  return act(async () => {
    const storage = new MutationOutboxIndexedDB();
    const [message] = await storage.listRecovery(ref);
    storage.close();
    if (!message) throw new Error("no saved message");
    return recoveryComposerDraft(message);
  });
}

// --- ask-pending fixture ----------------------------------------------------
//
// askPending (Composer.tsx's own doc comment on the field) is NOT read off
// the thread directly - it comes from useAskDockPending(ref), which reads
// askDockStore, which reconciles itself off liveAskQuestions(model)
// (deriveAskQuestions.ts): a scan of the hydrated thread's OWN turns for a
// completed, unanswered ask_user commandExecution item after the last plain
// user message. There was no way to reach that state from this file before -
// nothing here ever gave a thread any turns at all - so every gate keyed on
// askPending (the timing caption's own !askPending clause, the input row's
// hidden/inert) went untested in both directions (kata yh13).
//
// pendingAskTurns is a Partial<Thread> overrides fragment - spread it into
// mountComposer's own `overrides` (alongside a "status"/"evener" override, if
// the test also needs the session busy) rather than calling it standalone,
// since a real ask-pending thread is still just a thread with turns, not a
// different shape.
export function pendingAskTurns(): Pick<Thread, "turns"> {
  return {
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          {
            type: "commandExecution",
            id: "item_ask_1",
            turnId: "turn_1",
            toolName: "ask_user",
            callId: "call_ask_1",
            status: "completed",
            argumentsJson: askUserArgs([askUserQuestion({ recommended: false })]),
          },
        ],
      },
    ],
  };
}

export function currentWorkEvener({ task = false, goal = false }: { task?: boolean; goal?: boolean }) {
  return {
    ref: "ref_a",
    capabilities: FULL_CAPABILITIES,
    queue: { revision: 0 },
    ...(task
      ? { tasks: { total: 1, done: 0, current: { id: 1, description: "Finish the focused composer test" } } }
      : {}),
    ...(goal ? { goal: { objective: "Keep the session focused", status: "active" as const, iterations: 1 } } : {}),
  };
}

export function textarea(): HTMLDivElement {
  return screen.getByRole("textbox", { name: /^message$/i }) as HTMLDivElement;
}

// The composer's controls are addressed by their stable data-testid, not by
// accessible name: two different buttons in this tree start with "Steer"
// (this component's own and the pending stack's "Steer queue now"), and the
// submit button's own name tracks the send/queue routing and the keyboard
// hint. The accessible names are still a real contract - see the dedicated
// "spoken name" tests below - they just aren't how tests navigate.
export function submitButton(): HTMLButtonElement {
  return screen.getByTestId("composer-submit") as HTMLButtonElement;
}

export function steerButton(): HTMLButtonElement {
  return screen.getByTestId("composer-steer") as HTMLButtonElement;
}

export function stopButton(): HTMLButtonElement {
  return screen.getByTestId("composer-stop") as HTMLButtonElement;
}

export function routedCalls(fake: FakeClient): string[] {
  return fake.calls.filter((c) => c.method === "turn/start" || c.method === "turn/queue").map((c) => c.method);
}

// A press is judged on the session's controls at the moment it lands, not on
// the render that offered the button. Here the status frame and the press
// share one task (no render between them), so the render-time verdict still
// says active while the store says idle; the handler has to ask the store.
// Each test folds the frame and presses inside one act(): React defers the
// re-render the frame schedules until the act scope exits, after the press.
export function foldStatusFrame(fake: FakeClient, statusType: string): void {
  fake.emitNotification({
    method: "thread/status/changed",
    params: { threadId: "thr_ref_a", ref: "ref_a", status: { type: statusType } },
  });
  expect(threadsStore.getState().threads.get("ref_a")?.status.type).toBe(statusType);
}

// --- attachments (paste -> tile -> submit) ----------------------------------

export function installCanvasStubs(): void {
  installImageDecode({ mode: "settle" });
}

// The third decode stub, alongside installCanvasStubs (settles) and
// installFailingDecodeStub (rejects) below: this one never settles either
// way, so a staged item stays pending === true for the whole test.
//
// Pending is a real, separately-reachable state, not merely "not finished
// yet": the tile has no image to draw, submit is blocked, and removing the
// item has to cancel a decode that is still in flight (useAttachments'
// removedWhilePendingRef, kata kt4j). Stalling the decode is what pins a
// test to that state - the marker text lands synchronously with the paste,
// so waiting on it can return either side of a settling decode.
//
// What this stub no longer has to defend against is an element swap
// mid-gesture: pending and settled are one tile with one remove button now
// (kata 39xe), so a captured node stays connected across the transition
// rather than being unmounted under the interaction (kata 3rxj's flake).
export function installStalledDecodeStub(): void {
  installImageDecode({ mode: "stall" });
}

// The fourth decode stub: settles on demand rather than on a microtask
// (installCanvasStubs) or never (installStalledDecodeStub). release()
// resolves only once the whole encode chain - Image.onload, canvas.toBlob,
// Blob.arrayBuffer - has actually delivered its bytes, so a caller can
// await the pending -> settled transition as a real completion instead of
// polling for its side effects.
export function installGatedDecodeStub(): { release: () => Promise<void> } {
  return installImageDecode({ mode: "gated" });
}

// --- inline slash-command completion (Beautiful UI prompt-bar port) --------
//
// "/" is a literal keystroke everywhere in this composer (see the leading-
// "/" tests just above), including on an otherwise-empty composer, so it
// always reaches handleTextChange and the trailing-token parser
// (slashCompletion.ts) the same way. Most cases below still type the slash
// after some other text anyway, purely to also exercise the "mid-draft, not
// just at the very start" shape of that parser.

export const REVIEW_RELEASE_CATALOG = [
  { name: "review", description: "review the diff" },
  { name: "release", description: "cut a release" },
];

export function slashMenu() {
  return screen.getByTestId("composer-slash-menu");
}

export function slashOptions() {
  return within(slashMenu()).getAllByRole("option");
}
