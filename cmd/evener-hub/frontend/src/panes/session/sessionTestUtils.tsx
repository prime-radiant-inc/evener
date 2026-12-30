import type { Thread, ThreadReadResponse } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render } from "@testing-library/react";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import type { ReactNode } from "react";
import { afterEach, beforeAll, beforeEach, vi } from "vitest";
import { resetActivitySidebarStoreForTests } from "../../shell/activitybar/activitySidebarStore";
import { ClientProvider } from "../../shell/clientContext";
import * as StatusBarModule from "../../shell/statusbar/StatusBar";
import { resetMobileViewportForTests } from "../../shell/useIsMobile";
import { resetWorkspaceStoreForTests } from "../../shell/workspace";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { MutationOutboxIndexedDB } from "../../stores/mutationOutboxIndexedDB";
import { navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { resetThreadsStoreForTests, setMutationStorageForTests, threadsStore } from "../../stores/threads";
import { ALL_CAPABILITIES as CAPABILITIES } from "../../threadTestUtils";
import { requireClass } from "../../widgets/internal/requireClass";
import { resetToastStoreForTests } from "../../widgets/toast/store";
import virtualListStyles from "../../widgets/virtuallist/virtuallist.module.css";
import * as SessionChromeModule from "./chrome/SessionChrome";
import { resetAskDockStoreForTests } from "./composer/askDock/askDockStore";
import * as ComposerModule from "./composer/Composer";
import { refreshPendingTurnsProjection, resetPendingTurnsStoreForTests } from "./composer/queue/pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "./composer/queue/testing/flushPendingTurnsProjection";
import "./index";
import "./testing/editorGeometry";
import { CommittedSession as Session } from "./testing/CommittedSession";
import { resetTranscriptPagingForTests } from "./transcript/useTranscript";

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
    evener: { ref, capabilities: CAPABILITIES, queue: { revision: 0 } },
    ...overrides,
  };
}

export function readResponse(ref: string, overrides: Partial<Thread> = {}): ThreadReadResponse {
  return { thread: testThread(ref, overrides) };
}

// Like readResponse, but stamped with the same live-history identity
// ("1"/epoch 1/"inc-1") this file's history/updated fixtures carry, so a
// thread/read a test pairs with a live history/updated notification hydrates
// straight into the versioned-history path instead of getting invalidated by
// a boot-generation mismatch (EMPTY_HISTORY's "" vs the frame's "1") the
// instant the first live frame lands.
export function versionedReadResponse(ref: string, overrides: Partial<Thread> = {}): ThreadReadResponse {
  return {
    thread: testThread(ref, overrides),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 0 },
  };
}

// The pane's clock tests fake the now-tick's interval and Date, and nothing
// else. Faking every timer would also fake setImmediate and
// requestAnimationFrame, which fake-indexeddb and the transcript's virtualizer
// schedule on, and advanceTimersByTimeAsync yields one real macrotask per fake
// timer it fires: a 21s advance would take about 750 real turns (the storage
// steps of ten discovery scans and a scroll-reconcile frame loop), enough for a
// starved host to push the test past its timeout. With only these faked, the
// same advance fires about seventeen timers. setTimeout stays real as well:
// the storage's 10s transaction deadlines and the projection flush's 4s stall
// tripwire run on it, and a long fake advance would fire them while
// fake-indexeddb's work still runs in real time. The discovery scans the faked
// interval still starts run on real IndexedDB, so a test settles them with the
// projection flush after it advances, before the file's afterEach resets the
// pending-turns store they publish into.
export const FAKE_CLOCK_ONLY: Parameters<typeof vi.useFakeTimers>[0] = {
  toFake: ["setInterval", "clearInterval", "Date"],
};

export function setNavigationTitle(
  ref: string,
  title: string,
  topLevel = true,
  fields: Record<string, unknown> = {},
): void {
  const key = { kind: "location", ref } as const;
  const data = {
    generation_id: "generation_test",
    revision: 1,
    ref,
    top_level_ref: topLevel ? ref : "local:continuation",
    top_level: topLevel,
    session: {
      ref,
      host_id: "local",
      session_id: ref,
      title,
      project: "test-project",
      state: "idle",
      kind: topLevel ? "session" : "fork",
      live: true,
      children: [],
      ...fields,
    },
  };
  navigationStore.setState({
    mode: "v3",
    clientGenerationID: "generation_test",
    resources: new Map([
      [
        keyID(key),
        {
          key,
          data,
          loadedRevision: 1,
          targetRevision: null,
          forceToken: 0,
          etag: "etag",
          loading: false,
          stale: false,
          error: null,
          generationID: "generation_test",
        },
      ],
    ]),
  });
}

// R09: the resume the standalone Resume button used to run now runs from the
// store, driven by a send on the Send-resumes face. Tests that used to click
// the button drive the same sequence with this send. The parked row is a real
// outbox row the tests that inspect storage account for.
export async function resumeViaSend(ref: string, text = "resume and continue"): Promise<void> {
  await act(async () => {
    await threadsStore.getState().send(ref, text);
  });
}

// --- seen divider (kata g2ez) --------------------------------------------

export function turnFixture(id: string, text: string) {
  return {
    id,
    status: "completed" as const,
    itemsView: "full" as const,
    items: [{ id: `${id}-item`, turnId: id, type: "userMessage", text, status: "completed" as const }],
  };
}

// --- transcript/flow integration (wave 4 T4) -----------------------------
//
// useTranscriptScroll.test.ts proves the scroll-decision LOGIC exhaustively
// against a fully fake VirtualListHandle; none of that proves Session.tsx
// actually wires virtualListRef into the REAL VirtualList correctly (a
// wrong prop name, a ref that never reaches the widget, etc. would slip
// past every test in that file, and past every OTHER test in this file,
// which never touch scroll state at all). These two tests close that gap
// against the real component tree, using the same real-DOM property-stub
// technique virtuallist.test.tsx's own scrollToIndex test already
// establishes as this project's way to fake geometry jsdom won't compute.
const ROOT_CLASS = requireClass(virtualListStyles.root, "virtuallist.module.css", "root");

// A separate export: the requireclass contract test reads any line that mentions a
// CSS module and starts with `export` as an import it failed to parse.
export { ROOT_CLASS };

export function scrollRootOf(container: HTMLElement): HTMLElement {
  return container.querySelector(`.${ROOT_CLASS}`) as HTMLElement;
}

/**
 * The distinct turn identities among the rendered transcript rows. A turn
 * flattens to one row per item plus its footer row, so counting rows no
 * longer counts turns; this reads the identity a whole-turn assertion means.
 */
export function renderedTurnIds(): string[] {
  const ids = new Set<string>();
  for (const row of document.querySelectorAll<HTMLElement>('[data-testid="transcript-row"][data-turn-id]')) {
    const turnId = row.dataset.turnId;
    if (turnId !== undefined) ids.add(turnId);
  }
  return [...ids];
}

export function stubScrolledAway(el: HTMLElement) {
  // Give the port real scrollable geometry and put the reader at the bottom
  // before the wheel: an upward wheel at scrollTop 0 cannot move the port, so
  // the gesture would be ignored and the following-bottom intent would stay
  // set for a reader who did leave.
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 5000 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
  Object.defineProperty(el, "scrollTop", { configurable: true, writable: true, value: 4500 });
  // A reader reaches this position with a wheel (or scrollbar); the wheel is
  // what tells the scroll hook the reader left the end rather than a passive
  // measurement correction moving the content under them. Both the wheel and
  // the scroll it causes update React state, so they run inside act.
  act(() => {
    el.dispatchEvent(new WheelEvent("wheel", { deltaY: -100, bubbles: true }));
    // scrollTop is writable (unlike scrollHeight/clientHeight): jumpToBottom
    // pins the true bottom by assigning it directly, and tests observe that.
    el.scrollTop = 0;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
}

// The hub pushes evener/thread/resync when its roster discovers the old daemon
// gone; the store re-hydrates on it, so the pane leaves the degraded state on
// its own with no button press. emitDaemonGoneResync is the one emission every
// daemon-exit test here drives; the read-held variant below keeps its own act
// because it holds the reconciliation read open inside it.
export const emitDaemonGoneResync = (client: FakeClient) =>
  act(async () => {
    client.emitNotification({ method: "evener/thread/resync", params: { ref: "ref_a", threadId: "thr_ref_a" } });
  });

// The session footer's composer boundary is swapped for a visible stub ONLY to
// prove Session.tsx mounts it with the right ref and no longer adds a
// standalone SessionChrome sibling. Composer.test.tsx proves the real composer
// owns the inline SessionChrome; its marker is mirrored inside this boundary so
// a Session suite can pin the Session-level placement without duplicating
// Composer's own behavior tests.
//
// vi.spyOn, not a hoisted vi.mock, so individual tests can hand the real
// Composer/SessionChrome back mid-file and render them. A suite re-stubs in
// its beforeEach too, not just once at load: a test that restores a slot
// without re-stubbing it (test.each has no onTestFinished) would otherwise
// leave the real component in place for every later test in that file.
export function stubSessionSlots(): void {
  vi.spyOn(ComposerModule, "Composer").mockImplementation(({ ref }: { ref: string }) => (
    <div data-testid="composer-slot">
      {ref}
      <div data-testid="session-chrome-inline" />
    </div>
  ));
  vi.spyOn(SessionChromeModule, "SessionChrome").mockImplementation(({ ref }: { ref: string }) => (
    <div data-testid="session-chrome">{ref}</div>
  ));
  vi.spyOn(StatusBarModule, "StatusBar").mockImplementation(() => <></>);
}

// jsdom performs no real layout (every element's offsetHeight is 0, no
// ResizeObserver) - VirtualList's own test suite stubs this for the exact
// same reason (see widgets/virtuallist/virtuallist.test.tsx's file-level
// comment): without it, @tanstack/react-virtual sees a 0px-tall viewport
// and never renders a single row, which wouldn't exercise TurnBlock at all.
const CONTAINER_HEIGHT = 500;

// jsdom computes no layout, so the transcript's scroll port reads as
// zero-tall (every scroll* property is 0). The offsetHeight stub below is what
// gives it a rendered box, which is what scrollMetrics.shouldAutoLoadOlder
// requires before it reads "nothing overflows" as the "too short to fill"
// shape - so a pane rendered here pages on its own, the way a real browser's
// short first page does. LoadOlderRow's own suite drives the geometry and the
// resize re-check explicitly.

/**
 * Registers the lifecycle hooks every Session suite shares and returns the
 * durable mutation storage installed for the current test. The suite restores
 * its slot stubs by hand, so this installer never restores mocks.
 */
export function installSessionSuite(): () => MutationOutboxIndexedDB {
  let mutationStorage: MutationOutboxIndexedDB | undefined;
  let offsetHeightDescriptor: PropertyDescriptor | undefined;

  beforeAll(() => {
    installLocalStorage(new MemoryStorage());
  });

  beforeEach(() => {
    stubSessionSlots();
    globalThis.indexedDB = new IDBFactory();
    globalThis.IDBKeyRange = IDBKeyRange;
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    resetTranscriptPagingForTests();
    resetAskDockStoreForTests();
    resetNavigationStoreForTests();
    resetActivitySidebarStoreForTests();
    resetMobileViewportForTests();
    mutationStorage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(mutationStorage);
    resetPendingTurnsStoreForTests();
    localStorage.clear();
    offsetHeightDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
    Object.defineProperty(HTMLElement.prototype, "offsetHeight", { configurable: true, value: CONTAINER_HEIGHT });
  });

  afterEach(() => {
    cleanup();
    resetPendingTurnsStoreForTests();
    resetAskDockStoreForTests();
    resetActivitySidebarStoreForTests();
    resetMobileViewportForTests();
    resetWorkspaceStoreForTests();
    resetToastStoreForTests();
    window.history.pushState({}, "", "/");
    vi.useRealTimers();
    vi.unstubAllGlobals();
    if (offsetHeightDescriptor) {
      Object.defineProperty(HTMLElement.prototype, "offsetHeight", offsetHeightDescriptor);
    }
  });

  return () => {
    if (!mutationStorage) throw new Error("installSessionSuite: no mutation storage is installed for this test");
    return mutationStorage;
  };
}

/** Durably enqueues one pending "hello" turn/start for `ref` in
 * `mutationStorage`, optionally marked attempted, and settles the pending-turns
 * projection; returns its client mutation id. */
export async function seedPendingSend(
  mutationStorage: MutationOutboxIndexedDB,
  ref = "ref_a",
  options: { attempted?: boolean } = {},
): Promise<string> {
  const record = await mutationStorage.enqueueIntent({
    targetRef: ref,
    threadId: `thr_${ref}`,
    method: "turn/start",
    payload: { ref, input: [{ type: "text", text: "hello" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "hello" }] },
  });
  if (options.attempted) await mutationStorage.markAttempted(record.clientMutationId);
  await refreshPendingTurnsProjection(ref);
  await flushPendingTurnsProjectionForTests();
  return record.clientMutationId;
}

/** Renders a committed Session on pane `p1` inside the provider for `client`,
 * with optional trailing siblings. */
export function renderFocusedSession(client: FakeClient, ref: string, siblings?: ReactNode) {
  return render(
    <ClientProvider client={client}>
      <Session params={{ ref }} paneId="p1" focused={true} />
      {siblings}
    </ClientProvider>,
  );
}
