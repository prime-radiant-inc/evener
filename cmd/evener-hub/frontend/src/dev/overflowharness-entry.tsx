// Browser-verification harness for the transcript's horizontal overflow.
//
// The bug it exists to find: a transcript pane containing a delegation
// module scrolls sideways, clipping the left edge of every line above it.
// jsdom cannot see this - it evaluates no cascade and reports zero for every
// box (kata tzqz) - so the only honest reproduction is a real browser
// measuring real boxes against the real cascade.
//
// Renders the REAL Session pane (not a hand-authored stand-in) at a width
// taken from ?w=, seeded through the REAL reducer so the ThreadModel it
// measures is the one hydrateThread would build from a real wire snapshot.
//
// window.measure() returns, for every scroll container under the pane, how
// far its content escapes its own content box, plus the deepest elements
// responsible - which is the answer the fix has to be aimed at.
import { flushSync } from "react-dom";
import { MotionProvider } from "../motion";
import { ActivitySidebar } from "../shell/activitybar/ActivitySidebar";
import { activityContext, activitySummary } from "../stores/sessionActivityTestUtils";
import { isElementVisible } from "./guardVisibility";
import "../panes/session";
import { askDockStore } from "../panes/session/composer/askDock/askDockStore";
import { writeComposerDraft } from "../panes/session/composer/draft";
import { refreshPendingTurnsProjection } from "../panes/session/composer/queue/pendingTurnsStore";
import Session from "../panes/session/Session";
import Settings from "../panes/settings/Settings";
import "../panes/sessionPanels";
import type {
  NavigationSessionLocation,
  ThreadCapabilities,
  ThreadReadResponse,
  ThreadTurnsListParams,
  ThreadTurnsListResponse,
} from "@evener/appwire-client";
import { hydrateThread, makeTranscriptDisplayConfig } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { activitySidebarStore } from "../shell/activitybar/activitySidebarStore";
import { ClientProvider } from "../shell/clientContext";
import { DockHost } from "../shell/DockHost";
import stackStyles from "../shell/mobile/StackHost.module.css";
import { workspaceStore } from "../shell/workspace";
import { connectionStore } from "../stores/connection";
import { MutationOutboxIndexedDB } from "../stores/mutationOutboxIndexedDB";
import { navigationStore } from "../stores/navigation/store";
import { putThreadModel, threadsStore } from "../stores/threads";
import { initTranscriptDisplay, transcriptDisplayStore } from "../stores/transcriptDisplay";
import { mountHarness } from "./mountHarness";
import { createPagingPrependSettleTracker, createPagingReadyTracker } from "./transcriptSettle";

const params = new URLSearchParams(window.location.search);
window.addEventListener("error", (event) => {
  const target = window as typeof window & { __panelGuardErrors?: string[] };
  target.__panelGuardErrors = [...(target.__panelGuardErrors ?? []), event.error?.stack ?? event.message];
});
window.addEventListener("unhandledrejection", (event) => {
  const target = window as typeof window & { __panelGuardErrors?: string[] };
  target.__panelGuardErrors = [...(target.__panelGuardErrors ?? []), event.reason?.stack ?? String(event.reason)];
});
const width = Number(params.get("w") ?? "1400");
const height = Number(params.get("h") ?? "900");
const theme = params.get("theme");
const settingsMode = params.get("settings") === "1";
const pagingMode = params.get("paging") === "1";
const intentTailMode = params.get("intenttail") === "1";
// ?panels=1&activity=about: the phone's Overview opened on About for a local
// session, whose branch row is resolved through evener/git/head. The fixture
// ref is local: because that lookup (and RepoLocation's locality rule) only
// runs for local sessions.
const panelsMode = params.get("panels") === "1";
const aboutOverviewMode = panelsMode && params.get("activity") === "about";
// ?heldtail=1: the trailing pending-stack fixture for its column
// alignment (see inspectHeldSteerColumn below).
const heldTailMode = params.get("heldtail") === "1";
// ?coldstart=1: the first-reply fixture. The thread is active with no real
// turn yet and holds a pending send - the state useColdStartSkeleton answers -
// so ConversationBody mounts ColdStartSkeleton. The guard measures it at the
// Wide transcript measure.
const coldStartMode = params.get("coldstart") === "1";
// The guard sweeps busy sessions with and without advertised Steer.
const steerMode = params.get("steer") === "1";
// ?ask=1: reconcile one live question into the ask dock after the fixture
// settles, so the guard can measure the composer's pending-question state -
// the chrome's standalone column mount. The static fixture carries no
// ask_user call and no further thread event follows the boot, so the
// injected batch persists for the measurement.
const askMode = params.get("ask") === "1";

// The width a container query or a flex line resolves against: the element's
// content box, which clientWidth includes padding in.
function contentBoxWidth(element: Element): number {
  const style = getComputedStyle(element);
  return (
    element.clientWidth - (Number.parseFloat(style.paddingLeft) || 0) - (Number.parseFloat(style.paddingRight) || 0)
  );
}
if (theme === "light" || theme === "dark") document.documentElement.dataset.theme = theme;

const REF = "overflowharness";

const CAPABILITIES: ThreadCapabilities = {
  send: true,
  steer: steerMode,
  interrupt: true,
  compact: true,
  clear: true,
  forkFromTurn: true,
  shutdown: true,
  changeModel: true,
  changeVisionModel: true,
  queue: true,
  goal: true,
  sharedNotes: true,
  rename: true,
};

// The exact delegation the screenshot was taken from: a long single-sentence
// mandate, a mono meta cluster, and a job-completed notification carrying an
// absolute path. Long content is the point - a short task would not reproduce.
const TASK =
  "Please test delegation by inspecting the current working directory. " +
  "Report the directory and three notable entries. Do not change any files.";

const SYSTEM_PROMPT =
  "## Identity\n\nYou are a careful assistant working inside a transcript UI.\n\n" +
  "## Working agreement\n\n" +
  "Use the available context precisely, explain decisions plainly, and keep useful output readable at narrow widths.\n\n".repeat(
    233,
  );

const RAW_UNBROKEN_PAYLOAD = "R".repeat(12_000);
const CARD_LONG_TOKEN = `https://example.invalid/${"delegate-card-segment".repeat(80)}`;

const snapshot: ThreadReadResponse = {
  thread: {
    id: "thr_overflow",
    sessionId: "sess_overflow",
    name: "List Current Working Directory",
    preview: "delegation",
    ephemeral: false,
    modelProvider: "openai/gpt-5.6-luna",
    createdAt: 1000,
    updatedAt: 1000,
    status: { type: "active" },
    cwd: "/Users/jesse/prime-radiant/toil-suite/evener",
    cliVersion: "1.0.0",
    source: "evener",
    evener: {
      ref: REF,
      capabilities: CAPABILITIES,
      queue: { revision: 0, depth: 12 },
      // Deliberately pressured live footer state, using EvenerThread's actual
      // wire fields. At the narrowest requested pane this keeps supported
      // effort, measured context, and a nonzero queue in the real React tree;
      // at the full-row threshold it also exercises work and goal sizing.
      contextUsed: 67_345,
      contextWindow: 100_001,
      contextPressure: 0.673,
      contextAssumed: false,
      workMillis: 754_000,
      activeTurnStartedAt: 1,
      tasks: {
        total: 4,
        done: 1,
        current: {
          id: 2,
          description:
            "Verify that the responsive focus sentence keeps a long live task readable without pushing the composer controls outside the session pane",
        },
      },
      goal: {
        objective:
          "Keep the session focused on proving the current task and goal remain independently ellipsized across every supported composer width",
        status: "blocked",
        iterations: 12,
      },
      reasoningEffort: "high",
      reasoningEffortLevels: ["low", "medium", "high"],
      supportsReasoning: true,
      cost: "~$0.06",
    },
    turns: [
      {
        id: "turn_1",
        itemsView: "full",
        status: "completed",
        durationMs: 27000,
        items: [
          { type: "userMessage", id: "i1", turnId: "turn_1", text: "Can you test out delegation?" },
          // "reasoning", not "thinking" — the registered item types are
          // agentMessage / reasoning / steering / systemMessage / userMessage /
          // warning (grep registerItemRenderer). An unregistered type silently
          // falls through to RawItemView, the debug fallback, which renders the
          // type name in uppercase mono and exercises none of the real
          // component. A harness that measures the fallback is measuring
          // nothing the app ships.
          { type: "reasoning", id: "i2", turnId: "turn_1", text: "Testing delegation" },
          {
            type: "commandExecution",
            id: "i3",
            turnId: "turn_1",
            toolName: "delegate",
            callId: "call_1",
            status: "completed",
            durationMs: 1500,
            argumentsJson: JSON.stringify({ prompt: TASK, mode: "foreground_timeout", delegateId: "dlg_1" }),
            output: JSON.stringify({ delegate_id: "dlg_1", status: "running", reason: CARD_LONG_TOKEN }),
          },
          {
            // An intent-bearing shell row: the two-line composition (italic
            // rationale over the demoted verb/target line) is the transcript's
            // most common tool-row shape, and this guard is the only thing
            // that measures IT for horizontal escape at every width.
            type: "commandExecution",
            id: "i3b",
            turnId: "turn_1",
            toolName: "shell",
            callId: "call_1b",
            status: "completed",
            durationMs: 800,
            description:
              "Merging the transcript redesign into webui-workspace-shell and verifying the merged result is green",
            argumentsJson: JSON.stringify({
              command:
                "cd ~/prime-radiant/toil-suite/evener/.claude/worktrees/webui-workspace-shell && git merge --no-ff --no-edit transcript-view-design",
            }),
            output: "Merge made by the 'ort' strategy.",
          },
          {
            type: "agentMessage",
            id: "i4",
            turnId: "turn_1",
            text: "Delegation test started. I asked a delegate to inspect the current directory and report back without changing files.",
          },
          {
            type: "systemMessage",
            id: "i5",
            turnId: "turn_1",
            text: "Directory: /Users/jesse/prime-radiant/toil-suite/evener Three notable entries: README.md, go.mod, agent/",
            eventKind: "compaction",
          },
          {
            type: "systemMessage",
            id: "i6",
            turnId: "turn_1",
            text: SYSTEM_PROMPT,
            eventKind: "system_prompt",
          },
          {
            type: "steering",
            id: "i6b",
            turnId: "turn_1",
            // A labelled steering divider (NOT the notification kind, which
            // routes to a card): exercises the rail-icon treatment and the
            // body-size steering row inside the run column.
            steeringKind: "loop-detected",
            text: "You seem to be repeating the same action. Consider a different approach.",
          },
          {
            type: "steering",
            id: "i7",
            turnId: "turn_1",
            steeringKind: "notification",
            text: `<job-notification job_id="job_overflow" event="completed" job_type="delegate" status="completed" output_bytes="4" transcript_ref="local:child">
Job job_overflow completed.
excerpt:
${RAW_UNBROKEN_PAYLOAD}
</job-notification>`,
          },
        ],
      },
    ],
  },
  bootGeneration: "1",
  epoch: 1,
  snapshot: { incarnation: "inc-1", length: 0 },
};

// ?intenttail=1: the reload-shaped fixture for the top-level intent group's
// column alignment. A SETTLED transcript whose final turn ENDS in
// intent-bearing tool calls projects that trailing run as its own virtual-list
// row (TranscriptBody's transcriptRowsForProjection promotes a terminal
// single-turn intent run), rendered OUTSIDE TurnBlock's .turn column. A live
// stream nests the same group mid-turn inside .turn, which is why the
// misalignment the screenshot showed only appeared after a reload. The main
// snapshot's intent row (i3b) sits mid-turn on purpose, so it cannot see this.
const INTENTTAIL_REF = "overflowintenttail";
const intentTailTurn = snapshot.thread.turns?.[0];
if (!intentTailTurn) throw new Error("overflow harness snapshot is missing turn_1");
const intentTailSnapshot: ThreadReadResponse = {
  thread: {
    ...snapshot.thread,
    id: "thr_overflow_intenttail",
    sessionId: "sess_overflow_intenttail",
    evener: { ...snapshot.thread.evener, ref: INTENTTAIL_REF },
    turns: [
      {
        ...intentTailTurn,
        items: [
          ...(intentTailTurn.items ?? []),
          {
            type: "commandExecution",
            id: "i8",
            turnId: "turn_1",
            toolName: "shell",
            callId: "call_2",
            status: "completed",
            durationMs: 900,
            description: "Creating an isolated worktree lane for the timestamp restyling work",
            argumentsJson: JSON.stringify({ command: "git worktree add timestamp-right" }),
            output: "Preparing worktree",
          },
          {
            type: "commandExecution",
            id: "i9",
            turnId: "turn_1",
            toolName: "shell",
            callId: "call_3",
            status: "completed",
            durationMs: 700,
            description: "Locating timestamp rendering in the hub frontend source",
            argumentsJson: JSON.stringify({ command: "rg -l timestamp cmd/evener-hub/frontend/src" }),
            output: "done",
          },
        ],
      },
    ],
  },
};

// ?heldtail=1: the trailing held-steer ghost fixture. PendingRowStack renders
// as Session's trailing virtual-list row, so this reuses the main snapshot's
// settled turn (a real [data-testid="transcript-row"] to measure against) under a
// ref of its own, keeping the thread active (the live gate Session's
// heldSurfaceLive reads). The ghost itself is seeded below through the REAL
// durable outbox path every submission takes, never a direct store write, so
// the rendered row is the one a real held steer produces.
const HELDTAIL_REF = "overflowheld";
const heldTailSnapshot: ThreadReadResponse = {
  thread: {
    ...snapshot.thread,
    id: "thr_overflow_held",
    sessionId: "sess_overflow_held",
    evener: { ...snapshot.thread.evener, ref: HELDTAIL_REF },
  },
};

// ?coldstart=1: the first-reply skeleton fixture. Session renders
// ColdStartSkeleton while the thread is active, holds no authoritative turn,
// and has a pending send; the send is seeded below through the same durable
// outbox path every submission takes, never a direct store write.
const COLDSTART_REF = "overflowcoldstart";
const coldStartSnapshot: ThreadReadResponse = {
  thread: {
    ...snapshot.thread,
    id: "thr_overflow_coldstart",
    sessionId: "sess_overflow_coldstart",
    name: "Cold start",
    turns: [],
    evener: { ...snapshot.thread.evener, ref: COLDSTART_REF },
  },
};

const ABOUT_REF = "local:overflowabout";
const ABOUT_BRANCH = "feature/overflow-about-branch-that-must-not-widen-the-panel";
const aboutSnapshot: ThreadReadResponse = {
  ...snapshot,
  thread: {
    ...snapshot.thread,
    id: "thr_overflow_about",
    sessionId: "sess_overflow_about",
    // About reads session facts, not the transcript; the base snapshot's
    // 12k-character payload would only hydrate and render the hidden pane.
    turns: [],
    evener: { ...snapshot.thread.evener, ref: ABOUT_REF },
  },
};

const PAGING_REF = "overflowpaging";
const PAGING_ITEM_IDS = Array.from({ length: 45 }, (_, index) => `paging-item-${index}`);
PAGING_ITEM_IDS[4] = "item_tool_paging";
PAGING_ITEM_IDS[5] = "item_tool_result_paging";
// This is the independent fixture projection used by the browser assertion;
// it must not be obtained from the reducer's loaded model or rendered anchors.
const PAGING_EXPECTED_IDS = [
  "paging-item-0",
  "paging-item-1",
  "paging-item-2",
  "paging-item-3",
  "item_tool_paging",
  "item_tool_result_paging",
  ...Array.from({ length: 39 }, (_, index) => `paging-item-${index + 6}`),
];
const pagingTurnItems = PAGING_ITEM_IDS.map((id, index) => {
  if (index === 4) {
    return {
      type: "commandExecution",
      id: "item_tool_paging",
      turnId: "paging-turn",
      toolName: "paging_tool",
      callId: "paging-call",
      argumentsJson: JSON.stringify({ command: "printf paging" }),
      status: "completed",
    };
  }
  if (index === 5) {
    return {
      type: "commandExecution",
      id: "item_tool_result_paging",
      turnId: "paging-turn",
      toolName: "paging_tool",
      callId: "paging-call",
      output: "paging result",
      status: "completed",
    };
  }
  return {
    type: index === 0 ? "userMessage" : "agentMessage",
    id,
    turnId: "paging-turn",
    text: index === 0 ? "paging earlier fragment" : `paging item ${index}`,
    status: "completed",
  };
});
const pagingSnapshot: ThreadReadResponse = {
  thread: {
    ...snapshot.thread,
    id: "thr_overflow_paging",
    sessionId: "sess_overflow_paging",
    evener: { ...snapshot.thread.evener, ref: PAGING_REF },
    turns: [
      {
        id: "paging-turn",
        itemsView: "fragment",
        hasEarlierItems: true,
        status: "completed",
        items: pagingTurnItems.slice(5),
      },
    ],
  },
  olderCursor: "opaque-paging-cursor",
};

// One fixture selection for every consumer below (the thread/read handler,
// putThreadModel, the navigation location): the first mode whose flag is set
// wins, and the default row is the main snapshot. A new fixture mode is one
// entry here - previously this selection was written out three times (the
// read handler, activeRef, activeSnapshot) and the copies had to be kept in
// lockstep by hand.
const FIXTURES = [
  { on: pagingMode, ref: PAGING_REF, snapshot: pagingSnapshot },
  { on: intentTailMode, ref: INTENTTAIL_REF, snapshot: intentTailSnapshot },
  { on: heldTailMode, ref: HELDTAIL_REF, snapshot: heldTailSnapshot },
  { on: coldStartMode, ref: COLDSTART_REF, snapshot: coldStartSnapshot },
  { on: aboutOverviewMode, ref: ABOUT_REF, snapshot: aboutSnapshot },
];
const activeFixture = FIXTURES.find((fixture) => fixture.on) ?? { ref: REF, snapshot };
const { ref: activeRef, snapshot: activeSnapshot } = activeFixture;

const fake = new FakeClient("ready");
fake.on("thread/read", () => activeSnapshot);
fake.on("thread/turns/list", (request: ThreadTurnsListParams): ThreadTurnsListResponse => {
  if (!pagingMode || request.ref !== PAGING_REF) return { data: [] };
  return {
    data: [
      {
        id: "paging-turn",
        itemsView: "fragment",
        hasLaterItems: true,
        status: "completed",
        items: pagingTurnItems.slice(0, 5),
      },
    ],
  };
});
fake.on("thread/unsubscribe", () => ({}));
// Only the About fixture asks: every footer-pinned page keeps its geometry
// because no other page's session is local, and no other page has this handler.
if (aboutOverviewMode) fake.on("evener/git/head", () => ({ head: ABOUT_BRANCH }));
const composerRequests: { method: string; at: number; params: unknown }[] = [];
fake.on("evener/sandbox/escalation/resolve", () => ({}));
for (const method of ["turn/queue", "turn/interrupt"] as const) {
  fake.on(method, (request) => {
    composerRequests.push({ method, at: performance.now(), params: request });
    return {
      receipt: {
        clientMutationId: request.clientMutationId,
        disposition: "applied",
        threadId: activeSnapshot.thread.id,
        projectionState: "reflected",
      },
    };
  });
}

fake.on("evener/thread/activity/read", ({ ref, scope }) => ({
  ...activitySummary(ref, scope),
  context: { ...activityContext(ref), sessionId: activeSnapshot.thread.sessionId },
  delegates: { known: true, total: 0, active: 0, failed: 0, completed: 0 },
  jobs: { known: true, total: 0, active: 0, failed: 0, completed: 0 },
}));
fake.on("evener/thread/delegates/list", ({ ref, scope }) => ({
  context: { ...activityContext(ref), sessionId: activeSnapshot.thread.sessionId },
  scope: scope ?? "session",
  delegates: [],
  page: { complete: true, issues: [] },
}));
fake.on("evener/thread/jobs/list", ({ ref, scope }) => ({
  context: { ...activityContext(ref), sessionId: activeSnapshot.thread.sessionId },
  scope: scope ?? "session",
  jobs: [],
  page: { complete: true, issues: [] },
}));
fake.on("evener/thread/watches/list", ({ ref, scope }) => ({
  context: { ...activityContext(ref), sessionId: activeSnapshot.thread.sessionId },
  scope: scope ?? "session",
  watches: [],
  page: { complete: true, issues: [] },
}));
fake.on("evener/tasks/list", () => ({
  data: [
    {
      id: 1,
      type: "verify",
      description:
        "Prove that the focused session task and disclosure stay inside the activity sidebar at a constrained main pane width",
      prompt: "Retain Tasks overflow and collapse behavior in the actual sidebar.",
      status: "in_progress",
    },
  ],
}));
connectionStore.getState().connect(fake);
// putThreadModel keeps the routing index in step with the seeded map
// entry (the store's membership path for threads).
putThreadModel(activeRef, hydrateThread(activeSnapshot, activeRef, 1000));
// The one durable row the held fixture renders from: the same
// enqueueIntent + shared projection refresh every real submission takes
// (seedHeld's exact path in messages/testing/heldSteerTestUtils.ts, minus the
// test-only act flush - the browser has real IndexedDB, and the inspect call
// below frame-waits for the stack the refresh mounts). Floats free of module
// scope: the guard's own settled/inspect sequencing owns the timing.
if (heldTailMode) {
  void (async () => {
    const storage = new MutationOutboxIndexedDB();
    await storage.enqueueIntent({
      targetRef: HELDTAIL_REF,
      method: "turn/steer",
      payload: { ref: HELDTAIL_REF, input: [{ type: "text", text: "held steer column probe" }] },
      attachments: [],
      optimisticDisplay: {
        method: "turn/steer",
        input: [{ type: "text", text: "held steer column probe" }],
      },
    });
    storage.close();
    await refreshPendingTurnsProjection(HELDTAIL_REF);
  })();
}
// The pending send that mounts the first-reply skeleton: the same
// enqueueIntent + shared projection refresh every real submission takes
// (seedPendingSend's path in sessionTestUtils.tsx, minus the test-only act
// flush - the browser has real IndexedDB, and the inspect call frame-waits).
if (coldStartMode) {
  void (async () => {
    const storage = new MutationOutboxIndexedDB();
    await storage.enqueueIntent({
      targetRef: COLDSTART_REF,
      threadId: coldStartSnapshot.thread.id,
      method: "turn/start",
      payload: { ref: COLDSTART_REF, input: [{ type: "text", text: "cold start skeleton probe" }] },
      attachments: [],
      optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "cold start skeleton probe" }] },
    });
    storage.close();
    await refreshPendingTurnsProjection(COLDSTART_REF);
  })();
}
const locationKey = { kind: "location", ref: activeRef } as const;
const location: NavigationSessionLocation = {
  generation_id: "overflow_generation",
  revision: 1,
  ref: activeRef,
  top_level_ref: REF,
  top_level: true,
  tier: "current",
  session: {
    ref: activeRef,
    host_id: "local",
    session_id: activeSnapshot.thread.sessionId,
    title: activeSnapshot.thread.name ?? activeRef,
    project: "",
    state: "active",
    kind: "session",
    live: true,
    tasks: { total: 4, done: 1, cancelled: 0 },
    children: [],
  },
};
navigationStore.setState({
  mode: "v3",
  clientGenerationID: location.generation_id,
  resources: new Map([
    [
      keyID(locationKey),
      {
        key: locationKey,
        data: location,
        loadedRevision: location.revision,
        targetRevision: null,
        forceToken: 0,
        etag: "overflow-location",
        loading: false,
        stale: false,
        error: null,
        generationID: location.generation_id,
      },
    ],
  ]),
});
initTranscriptDisplay();
// This fixture is measured at Wide, but the preference persists per origin
// and the standard sweeps reuse it; override the attribute the layout reads
// instead of writing the stored preference.
if (coldStartMode) document.body.dataset.transcriptMeasure = "wide";
// The browser guard must not inherit a developer's local transcript settings.
// Tools plus both diagnostic families keeps the real system-prompt and raw
// notification disclosure fixtures mounted in both layout classes. Tools
// (not activity) because activity now has expandByDefault=true, which would
// auto-open the notification card and the harness's click-to-expand step
// would then close it.
const guardTranscriptConfig = makeTranscriptDisplayConfig(
  { kind: "preset", level: "tools" },
  {
    systemEvents: true,
    promptEvents: true,
  },
);
transcriptDisplayStore.setState({
  local: { desktop: guardTranscriptConfig, mobile: guardTranscriptConfig },
});

document.body.style.margin = "0";
document.body.style.background = "var(--surface-0)";

if (settingsMode) {
  mountHarness(
    "overflowharness",
    <ClientProvider client={fake}>
      <div id="oh-pane" style={{ width, height }}>
        <Settings params={{ section: "transcript" }} paneId="oh-settings" focused />
      </div>
    </ClientProvider>,
  );
} else if (panelsMode) {
  workspaceStore.getState().openPane("session", { ref: activeRef });
  if (params.get("activity") === "tasks" || aboutOverviewMode) {
    activitySidebarStore.getState().openWith(aboutOverviewMode ? "about" : "tasks");
  }
  mountHarness(
    "overflowharness",
    <ClientProvider client={fake}>
      <MotionProvider>
        <div id="oh-pane" style={{ width, height: 900, display: "flex", position: "relative" }}>
          <div style={{ flex: 1, minWidth: 0, minHeight: 0 }}>
            <DockHost />
          </div>
          {/* On a phone the sidebar is a full-screen overlay (StackHost's
              activityOverlay), not a flex sibling of the workspace. Use the
              real class so a change to the overlay CSS is measured here. */}
          {width < 900 ? (
            <div className={stackStyles.activityOverlay}>
              <ActivitySidebar mobile />
            </div>
          ) : (
            <ActivitySidebar />
          )}
        </div>
      </MotionProvider>
    </ClientProvider>,
  );
} else {
  workspaceStore.setState({
    panes: [{ id: "oh", type: "session", params: { ref: activeRef }, slot: "main" }],
    focusedPaneId: "oh",
  });
  mountHarness(
    "overflowharness",
    <ClientProvider client={fake}>
      <div id="oh-pane" style={{ width, height }}>
        <Session params={{ ref: activeRef }} paneId="oh" focused />
      </div>
    </ClientProvider>,
  );
}

interface Escapee {
  tag: string;
  cls: string;
  overflowPx: number;
  depth: number;
}
interface Scroller {
  tag: string;
  cls: string;
  scrollWidth: number;
  clientWidth: number;
  overflowPx: number;
  escapees: Escapee[];
}

interface DisclosureContract {
  kind: string;
  originalOpen: boolean;
  openDuringOverflowScan: boolean;
  restoredOpen: boolean;
  summaryDisplay: string;
  markerDisplay: string;
  summaryWidth: number;
  bodyWidth: number;
  bodyTextLength: number;
  summaryLeft: number;
  bodyLeft: number;
  bodyTop: number;
  summaryBottom: number;
  expectedWidth: number;
}

interface DisclosureTarget {
  kind: string;
  details: HTMLDetailsElement;
  originalOpen: boolean;
}

interface DetailGeometry {
  found: boolean;
  mobile: boolean;
  triggerReachable: boolean;
  triggerHitTestable: boolean;
  trigger: { left: number; right: number; top: number; bottom: number; width: number; height: number } | null;
  open: boolean;
  overlayContained: boolean;
  panel: { left: number; right: number; top: number; bottom: number; width: number; height: number } | null;
  horizontalOverflowCount: number;
  targets: Array<{ kind: string; label: string; height: number }>;
  fieldsetsFound: number;
  overflowElements: string[];
  fieldsetStacked: boolean;
  fieldsetsNonOverlapping: boolean;
  rootRemPx: number;
  editorContainerWidth: number;
  fieldsetColumns: number;
  sheetBottomAnchored: boolean;
  dialogCentered: boolean;
  overlayScroll: {
    connected: boolean;
    contained: boolean;
    scrollable: boolean;
    beforeTop: number;
    afterTop: number;
    scrollHeight: number;
    clientHeight: number;
  };
  effectiveTargets: Array<{ kind: string; label: string; height: number }>;
}

interface SettingsGeometry {
  mode: "settings";
  cardsFound: number;
  cardsStacked: boolean;
  cardOverflowCount: number;
  previewOverflowCount: number;
  previewInnerScrollCount: number;
  previewsFound: number;
  editors: EditorMeasurement[];
  canvases: PreviewCanvasMeasurement[];
  fieldsets: Array<{ left: number; right: number; top: number; bottom: number }>;
  trigger: null;
  scrollContainers: Array<{
    testId: string;
    scrollWidth: number;
    clientWidth: number;
    scrollHeight: number;
    clientHeight: number;
  }>;
}

interface EditorMeasurement {
  surface: "live" | "settings";
  layout: "desktop" | "mobile";
  ownerTestId: string;
  track: {
    left: number;
    right: number;
    width: number;
    scrollWidth: number;
    clientWidth: number;
  };
  segments: Array<{
    label: string;
    left: number;
    right: number;
    width: number;
    height: number;
    top: number;
    bottom: number;
    localLeft: number;
    localRight: number;
    checked: boolean;
  }>;
}

interface PreviewCanvasMeasurement {
  layout: "desktop" | "mobile";
  testId: string;
  width: number;
  availableWidth: number;
  scrollWidth: number;
  clientWidth: number;
  scrollHeight: number;
  clientHeight: number;
}

function geometryOf(element: Element) {
  const box = element.getBoundingClientRect();
  return {
    left: box.left,
    right: box.right,
    top: box.top,
    bottom: box.bottom,
    width: box.width,
    height: box.height,
  };
}

async function waitForStablePanel(panel: HTMLElement): Promise<void> {
  let previous = "";
  let stableFrames = 0;
  for (let frame = 0; frame < 120; frame += 1) {
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    const box = geometryOf(panel);
    const current = [box.left, box.right, box.top, box.bottom, box.width, box.height]
      .map((value) => value.toFixed(3))
      .join(",");
    const finiteAnimations = document
      .getAnimations()
      .filter((animation) => animation.effect?.getTiming().iterations !== Number.POSITIVE_INFINITY);
    if (current === previous && finiteAnimations.length === 0) {
      stableFrames += 1;
      if (stableFrames >= 2) return;
    } else {
      stableFrames = 0;
    }
    previous = current;
  }
  throw new Error("Detail panel geometry did not stabilize after Advanced opened");
}

function isScrollableElement(element: HTMLElement): boolean {
  if (element.clientWidth <= 1) return false;
  const style = getComputedStyle(element);
  return (
    ((style.overflowX === "auto" || style.overflowX === "scroll") && element.scrollWidth > element.clientWidth + 1) ||
    ((style.overflowY === "auto" || style.overflowY === "scroll") && element.scrollHeight > element.clientHeight + 1)
  );
}

function scrollOverflowElements(root: Element): HTMLElement[] {
  return [root, ...Array.from(root.querySelectorAll<HTMLElement>("*"))].filter(
    (element): element is HTMLElement => element instanceof HTMLElement && isScrollableElement(element),
  );
}

function scrollOverflowCount(root: Element): number {
  return scrollOverflowElements(root).length;
}

function effectiveTargetElement(element: HTMLElement): HTMLElement {
  if (element.getAttribute("role") === "switch") {
    return element.parentElement ?? element;
  }
  if (element.tagName === "SELECT") {
    return element.parentElement?.parentElement ?? element;
  }
  return element;
}

function horizontalOverflowElements(root: Element): HTMLElement[] {
  return [root, ...Array.from(root.querySelectorAll<HTMLElement>("*"))].filter(
    (element): element is HTMLElement =>
      element instanceof HTMLElement &&
      element.clientWidth > 1 &&
      (getComputedStyle(element).overflowX === "auto" || getComputedStyle(element).overflowX === "scroll") &&
      element.scrollWidth > element.clientWidth + 1,
  );
}

function actualScrollContainers(root: Element): HTMLElement[] {
  return [root, ...Array.from(root.querySelectorAll<HTMLElement>("*"))].filter((element): element is HTMLElement => {
    if (!(element instanceof HTMLElement) || element.clientWidth <= 1) return false;
    const style = getComputedStyle(element);
    return [style.overflowX, style.overflowY].some((overflow) => overflow === "auto" || overflow === "scroll");
  });
}

function editorOwner(editor: HTMLElement): {
  surface: "live" | "settings";
  layout: "desktop" | "mobile";
  ownerTestId: string;
} {
  const card = editor.closest<HTMLElement>('[data-testid^="transcript-display-card-"]');
  if (card) {
    const ownerTestId = card.dataset.testid ?? "";
    return {
      surface: "settings",
      layout: ownerTestId.endsWith("-mobile") ? "mobile" : "desktop",
      ownerTestId,
    };
  }
  const owner = editor.closest<HTMLElement>('[data-testid="transcript-detail-control"]');
  return {
    surface: "live",
    layout: window.matchMedia("(max-width: 899px)").matches ? "mobile" : "desktop",
    ownerTestId: owner?.dataset.testid ?? "",
  };
}

function measureEditor(editor: HTMLElement): EditorMeasurement {
  const owner = editorOwner(editor);
  const track = editor.querySelector<HTMLElement>('[role="radiogroup"]');
  if (!track) {
    return {
      ...owner,
      track: { left: 0, right: 0, width: 0, scrollWidth: 0, clientWidth: 0 },
      segments: [],
    };
  }
  const trackBox = geometryOf(track);
  const segments = Array.from(track.querySelectorAll<HTMLButtonElement>('[role="radio"]')).map((segment) => {
    const box = geometryOf(segment);
    return {
      label:
        segment.querySelector<HTMLElement>("span")?.textContent?.trim() ?? segment.getAttribute("aria-label") ?? "",
      left: box.left,
      right: box.right,
      width: box.width,
      height: box.height,
      top: box.top,
      bottom: box.bottom,
      localLeft: box.left - trackBox.left,
      localRight: box.right - trackBox.left,
      checked: segment.getAttribute("aria-checked") === "true",
    };
  });
  return {
    ...owner,
    track: {
      left: trackBox.left,
      right: trackBox.right,
      width: trackBox.width,
      scrollWidth: track.scrollWidth,
      clientWidth: track.clientWidth,
    },
    segments,
  };
}

function measureEditors(root: ParentNode): EditorMeasurement[] {
  return Array.from(root.querySelectorAll<HTMLElement>('section[aria-label="Transcript detail editor"]')).map(
    measureEditor,
  );
}

function measureCanvas(canvas: HTMLElement): PreviewCanvasMeasurement {
  const box = geometryOf(canvas);
  const testId = canvas.dataset.testid ?? "";
  const layout = testId.endsWith("-mobile") ? "mobile" : "desktop";
  const card = canvas.closest<HTMLElement>('[data-testid^="transcript-display-card-"]');
  const cardId = card?.dataset.testid ?? "";
  const section = card?.querySelector<HTMLElement>(`section[aria-labelledby="${cardId}-example-heading"]`);
  const availableWidth = section ? contentBoxWidth(section) : 0;
  return {
    layout,
    testId,
    width: box.width,
    availableWidth,
    scrollWidth: canvas.scrollWidth,
    clientWidth: canvas.clientWidth,
    scrollHeight: canvas.scrollHeight,
    clientHeight: canvas.clientHeight,
  };
}

function measureSettings(): SettingsGeometry {
  const content = document.querySelector<HTMLElement>('[data-testid="settings-content"]');
  if (!content) {
    return {
      mode: "settings",
      cardsFound: 0,
      cardsStacked: false,
      cardOverflowCount: 0,
      previewOverflowCount: 0,
      previewInnerScrollCount: 0,
      previewsFound: 0,
      editors: [],
      canvases: [],
      fieldsets: [],
      trigger: null,
      scrollContainers: [],
    };
  }
  const cards = Array.from(content.querySelectorAll<HTMLElement>('[data-testid^="transcript-display-card-"]'));
  const previews = cards.flatMap((card) =>
    Array.from(
      card.querySelectorAll<HTMLElement>(
        '[data-testid="transcript-display-preview-desktop"], [data-testid="transcript-display-preview-mobile"]',
      ),
    ),
  );
  const canvases = cards.flatMap((card) =>
    Array.from(
      card.querySelectorAll<HTMLElement>(
        '[data-testid="transcript-display-preview-canvas-desktop"], [data-testid="transcript-display-preview-canvas-mobile"]',
      ),
    ),
  );
  const editors = cards.flatMap((card) => measureEditors(card));
  const scrollRoots = [content, ...cards];
  const scrollContainers = Array.from(new Set(scrollRoots.flatMap((root) => actualScrollContainers(root))));
  const cardBoxes = cards.map(geometryOf);
  const firstCard = cardBoxes[0];
  const secondCard = cardBoxes[1];
  const cardsStacked =
    cards.length === 2 &&
    firstCard !== undefined &&
    secondCard !== undefined &&
    secondCard.top >= firstCard.bottom - 1 &&
    cards.every((card) => card.getBoundingClientRect().width > 0);
  return {
    mode: "settings",
    cardsFound: cards.length,
    cardsStacked,
    cardOverflowCount: cards.reduce((count, card) => count + scrollOverflowCount(card), 0),
    previewOverflowCount: previews.reduce((count, preview) => count + scrollOverflowCount(preview), 0),
    previewsFound: previews.length,
    editors,
    canvases: canvases.map(measureCanvas),
    fieldsets: [],
    trigger: null,
    scrollContainers: scrollContainers.map((element) => ({
      testId: element.dataset.testid ?? (element.className || element.tagName.toLowerCase()),
      scrollWidth: element.scrollWidth,
      clientWidth: element.clientWidth,
      scrollHeight: element.scrollHeight,
      clientHeight: element.clientHeight,
    })),
    // A preview's production TranscriptBody is normal flow. Count only
    // descendants other than the preview root here so the assertion names an
    // accidental nested scroll container instead of the card's own box.
    previewInnerScrollCount: previews.reduce(
      (count, preview) =>
        count +
        Array.from(preview.querySelectorAll<HTMLElement>("*")).filter((element) => {
          if (element.clientWidth <= 1) return false;
          const style = getComputedStyle(element);
          return (
            ((style.overflowX === "auto" || style.overflowX === "scroll") &&
              element.scrollWidth > element.clientWidth + 1) ||
            ((style.overflowY === "auto" || style.overflowY === "scroll") &&
              element.scrollHeight > element.clientHeight + 1)
          );
        }).length,
      0,
    ),
  };
}

async function inspectDetail(includeAdvanced = true): Promise<DetailGeometry> {
  const pane = document.getElementById("oh-pane");
  const trigger = findSessionMenuTrigger();
  if (!pane || !trigger) {
    return {
      found: trigger !== undefined,
      mobile: window.matchMedia("(max-width: 899px)").matches,
      triggerReachable: false,
      triggerHitTestable: false,
      trigger: null,
      open: false,
      overlayContained: false,
      panel: null,
      horizontalOverflowCount: 0,
      targets: [],
      fieldsetsFound: 0,
      overflowElements: [],
      fieldsetStacked: false,
      fieldsetsNonOverlapping: false,
      rootRemPx: 0,
      editorContainerWidth: 0,
      fieldsetColumns: 0,
      sheetBottomAnchored: false,
      dialogCentered: false,
      overlayScroll: {
        connected: false,
        contained: false,
        scrollable: false,
        beforeTop: 0,
        afterTop: 0,
        scrollHeight: 0,
        clientHeight: 0,
      },
      effectiveTargets: [],
    };
  }
  const mobile = window.matchMedia("(max-width: 899px)").matches;
  trigger.scrollIntoView({ block: "nearest", inline: "nearest" });
  await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
  const paneBox = pane.getBoundingClientRect();
  const triggerBox = geometryOf(trigger);
  const triggerCenter = { x: (triggerBox.left + triggerBox.right) / 2, y: (triggerBox.top + triggerBox.bottom) / 2 };
  const hit = document.elementFromPoint(triggerCenter.x, triggerCenter.y);
  const triggerHitTestable = hit === trigger || (hit instanceof Node && trigger.contains(hit));
  const triggerReachable =
    !trigger.disabled &&
    visible(trigger) &&
    triggerBox.width > 0 &&
    triggerBox.height > 0 &&
    triggerBox.left >= paneBox.left - 1 &&
    triggerBox.right <= paneBox.right + 1 &&
    triggerBox.top >= paneBox.top - 1 &&
    triggerBox.bottom <= paneBox.bottom + 1;
  trigger.click();
  await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
  const menu = Array.from(document.querySelectorAll<HTMLElement>('[role="menu"]')).find(
    (candidate) => candidate.getAttribute("aria-labelledby") === trigger.id,
  );
  const verbosityItem = Array.from(menu?.querySelectorAll<HTMLElement>('[role="menuitem"]') ?? []).find(
    (item) => item.textContent?.trim() === "Verbosity…",
  );
  if (!verbosityItem) throw new Error("Session actions did not expose pane-only Verbosity…");
  const verbosityTarget = {
    kind: "menuitem",
    label: "Verbosity…",
    height: verbosityItem.getBoundingClientRect().height,
  };
  verbosityItem.click();
  await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
  const finite = document
    .getAnimations()
    .filter((animation) => animation.effect?.getTiming().iterations !== Number.POSITIVE_INFINITY);
  await Promise.all(finite.map((animation) => animation.finished.catch(() => undefined)));

  const panel = Array.from(document.querySelectorAll<HTMLElement>('[role="dialog"][aria-modal="true"]')).find(
    (dialog) => dialog.querySelector("h2")?.textContent?.trim() === "Verbosity",
  );
  if (!panel) {
    return {
      found: true,
      mobile,
      triggerReachable,
      trigger: triggerBox,
      triggerHitTestable,
      open: false,
      overlayContained: false,
      panel: null,
      horizontalOverflowCount: 0,
      targets: [],
      fieldsetsFound: 0,
      overflowElements: [],
      fieldsetStacked: false,
      fieldsetsNonOverlapping: false,
      rootRemPx: 0,
      editorContainerWidth: 0,
      fieldsetColumns: 0,
      sheetBottomAnchored: false,
      dialogCentered: false,
      overlayScroll: {
        connected: false,
        contained: false,
        scrollable: false,
        beforeTop: 0,
        afterTop: 0,
        scrollHeight: 0,
        clientHeight: 0,
      },
      effectiveTargets: [],
    };
  }
  const owner = panel.querySelector<HTMLElement>('[data-testid="transcript-detail-control"]');
  const editor = owner?.querySelector<HTMLElement>('section[aria-label="Transcript detail editor"]');
  if (!owner || !editor) throw new Error("Verbosity Dialog/Sheet does not own its transcript editor");
  await waitForStablePanel(panel);
  if (includeAdvanced) {
    const advanced = Array.from(panel.querySelectorAll<HTMLElement>("summary")).find((summary) =>
      summary.textContent?.trim().startsWith("Customize & advanced"),
    );
    if (!advanced) throw new Error("Detail editor Advanced disclosure is missing");
    advanced.click();
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    const panelAnimations = document
      .getAnimations()
      .filter((animation) => animation.effect?.getTiming().iterations !== Number.POSITIVE_INFINITY);
    await Promise.all(panelAnimations.map((animation) => animation.finished.catch(() => undefined)));
    await waitForStablePanel(panel);
  }
  const panelBox = geometryOf(panel);
  const accessibleName = (element: Element): string => {
    const ariaLabel = element.getAttribute("aria-label");
    if (ariaLabel) return ariaLabel;
    const labelledBy = element.getAttribute("aria-labelledby");
    if (labelledBy) {
      const name = labelledBy
        .split(/\s+/)
        .map((id) => document.getElementById(id)?.textContent ?? "")
        .join(" ")
        .trim();
      if (name) return name.replace(/\s+/g, " ");
    }
    return element.textContent?.trim().replace(/\s+/g, " ").slice(0, 80) ?? "";
  };
  const controls = [
    trigger,
    ...Array.from(panel.querySelectorAll<HTMLElement>("button, select, summary, [role=radio], [role=switch]")),
  ];
  const switchLabels = Array.from(panel.querySelectorAll<HTMLElement>('[role="switch"]')).flatMap((switchElement) => {
    const ids = switchElement.getAttribute("aria-labelledby")?.split(/\s+/) ?? [];
    return ids
      .map((id) => document.getElementById(id))
      .filter((label): label is HTMLElement => label instanceof HTMLElement && panel.contains(label));
  });
  const targets = [
    verbosityTarget,
    ...controls.map((element) => ({
      kind: element === trigger ? "trigger" : (element.getAttribute("role") ?? element.tagName.toLowerCase()),
      label: accessibleName(element),
      height: element.getBoundingClientRect().height,
    })),
    ...switchLabels.map((element) => ({
      kind: "switch-label",
      label: accessibleName(element),
      height: element.getBoundingClientRect().height,
    })),
  ];
  const fieldsets = Array.from(panel.querySelectorAll<HTMLElement>("fieldset"));
  const fieldsetBoxes = fieldsets.map(geometryOf);
  const editorContainerWidth = contentBoxWidth(editor);
  const columnLefts: number[] = [];
  for (const box of fieldsetBoxes) {
    if (!columnLefts.some((left) => Math.abs(left - box.left) <= 0.5)) columnLefts.push(box.left);
  }
  const fieldsetColumns = columnLefts.length;
  const rootRemPx = Number.parseFloat(getComputedStyle(document.documentElement).fontSize);
  const effectiveTargets = [
    verbosityTarget,
    ...controls.map((element) => {
      const effectiveElement = effectiveTargetElement(element);
      return {
        kind: element === trigger ? "trigger" : (element.getAttribute("role") ?? element.tagName.toLowerCase()),
        label: accessibleName(element),
        height: effectiveElement.getBoundingClientRect().height,
      };
    }),
  ];
  const fieldsetStacked =
    fieldsets.length === 3 &&
    fieldsetBoxes.every((box, index) => {
      const previous = fieldsetBoxes[index - 1];
      return index === 0 || (previous !== undefined && box.top >= previous.bottom - 1);
    });
  const fieldsetsNonOverlapping = fieldsetBoxes.every((box, index) =>
    fieldsetBoxes
      .slice(index + 1)
      .every(
        (other) =>
          box.right <= other.left + 1 ||
          other.right <= box.left + 1 ||
          box.bottom <= other.top + 1 ||
          other.bottom <= box.top + 1,
      ),
  );
  const scrollPanel = owner.parentElement;
  if (!scrollPanel) throw new Error("Verbosity Dialog/Sheet scroll owner is missing");
  const beforeTop = scrollPanel.scrollTop;
  const scrollable = scrollPanel.scrollHeight > scrollPanel.clientHeight;
  scrollPanel.scrollTop = scrollPanel.scrollHeight;
  scrollPanel.dispatchEvent(new Event("scroll"));
  await waitForStablePanel(panel);
  const scrolledPanelBox = geometryOf(panel);
  const overlayScroll = {
    connected: panel.isConnected,
    contained:
      scrolledPanelBox.left >= -1 &&
      scrolledPanelBox.right <= window.innerWidth + 1 &&
      scrolledPanelBox.top >= -1 &&
      scrolledPanelBox.bottom <= window.innerHeight + 1,
    scrollable,
    beforeTop,
    afterTop: scrollPanel.scrollTop,
    scrollHeight: scrollPanel.scrollHeight,
    clientHeight: scrollPanel.clientHeight,
  };
  const overflowingElements = horizontalOverflowElements(panel);
  return {
    found: true,
    mobile,
    triggerReachable,
    trigger: triggerBox,
    triggerHitTestable,
    open: true,
    overlayContained:
      panelBox.left >= -1 &&
      panelBox.right <= window.innerWidth + 1 &&
      panelBox.top >= -1 &&
      panelBox.bottom <= window.innerHeight + 1,
    panel: panelBox,
    horizontalOverflowCount: overflowingElements.length,
    targets,
    fieldsetsFound: fieldsets.length,
    effectiveTargets,
    overflowElements: overflowingElements.map(
      (element) =>
        `${element.tagName.toLowerCase()}.${element.className || "(no-class)"} ` +
        `${element.scrollWidth}/${element.clientWidth}x${element.scrollHeight}/${element.clientHeight}`,
    ),
    fieldsetStacked,
    fieldsetsNonOverlapping,
    rootRemPx,
    editorContainerWidth,
    fieldsetColumns,
    sheetBottomAnchored: mobile && panelBox.bottom >= window.innerHeight - 1,
    dialogCentered:
      !mobile &&
      Math.abs((panelBox.left + panelBox.right) / 2 - document.documentElement.clientWidth / 2) <= 1 &&
      Math.abs((panelBox.top + panelBox.bottom) / 2 - document.documentElement.clientHeight / 2) <= 1,
    overlayScroll,
  };
}

// A scroll container is horizontally overflowing when its content is wider
// than its own content box. Reporting the container alone is not actionable,
// so each one also names the deepest descendants whose right edge is past its
// content edge - those, not the container, are what has to be fixed.
//
// Two exclusions, both reported rather than dropped silently.
//
// `overflow-x: hidden` / `clip` is the big one, and getting it wrong inverts
// this guard's meaning. `scrollWidth > clientWidth` is true for ANY element
// whose content exceeds its box, including one deliberately clipping with
// `text-overflow: ellipsis` — which is the recommended FIX for overflow, not
// an instance of it. Only `auto` and `scroll` put a scrollbar under the
// reader's finger, so only they are findings. (This is also exactly why the
// bug that prompted this harness was possible: `overflow-y: auto` with no
// overflow-x declared computes overflow-x to `auto`, not `visible`, so those
// containers ARE scrollable and do get measured.)
//
// The second: the standard visually-hidden recipe (`width: 1px; overflow:
// hidden`) is a 1px box on every page that has one, and is not a pane anyone
// can see or scroll.
// Opens or closes a disclosure the way a reader does - a click on its
// summary - and lets React commit before returning. A store-backed
// Disclosure (the system prompt) mounts its body only while open, so writing
// details.open would leave nothing to measure; a native <details> (the raw
// notification) toggles on the same click.
function setDisclosureTargetOpen(target: DisclosureTarget, open: boolean): void {
  if (target.details.open === open) return;
  const summary = target.details.querySelector<HTMLElement>(":scope > summary");
  if (summary) flushSync(() => summary.click());
}

function disclosureContract(target: DisclosureTarget): DisclosureContract | null {
  const { kind, details, originalOpen } = target;
  const summary = details.firstElementChild;
  const body = details.children[1];
  if (!(summary instanceof HTMLElement) || !(body instanceof HTMLElement) || summary.tagName !== "SUMMARY") return null;

  const summaryBox = summary.getBoundingClientRect();
  const bodyBox = body.getBoundingClientRect();
  const expectedWidth = contentBoxWidth(details);
  const result = {
    kind,
    originalOpen,
    openDuringOverflowScan: originalOpen,
    restoredOpen: originalOpen,
    summaryDisplay: getComputedStyle(summary).display,
    markerDisplay: getComputedStyle(summary, "::marker").display,
    summaryWidth: summaryBox.width,
    bodyWidth: bodyBox.width,
    bodyTextLength: body.textContent?.length ?? 0,
    summaryLeft: summaryBox.left,
    bodyLeft: bodyBox.left,
    bodyTop: bodyBox.top,
    summaryBottom: summaryBox.bottom,
    expectedWidth,
  };
  return result;
}

// Whether a required footer fact (effort, context, queue) is on the screen.
// The definition, and why each clause is there, lives in guardVisibility.ts -
// shared with spawnguard so one word cannot mean two things. The whole weight
// of footer.*Visible rests on it, so it also gets the live fixture below rather
// than a line in MUTATIONS.md.
const visible = isElementVisible;

interface VisibilityProbe {
  rendered: boolean;
  ancestorHidden: boolean;
  visuallyHidden: boolean;
  visibilityHiddenAncestor: boolean;
  zeroArea: boolean;
}

function probeSpan(cssText: string): HTMLSpanElement {
  const el = document.createElement("span");
  el.style.cssText = cssText;
  el.textContent = "probe";
  return el;
}

/**
 * A mutation test for the shared visibility predicate, run every sweep instead
 * of recorded once - and the only fixture either guard has for it, since
 * spawnguard uses the same function.
 *
 * One probe per clause, and every one is load-bearing:
 *
 *   rendered                  the positive control. Without it, a predicate
 *                             that answered "not visible" to everything would
 *                             satisfy every other probe here.
 *   ancestorHidden            the bsq9 regression: a span whose OWN computed
 *                             display is `flex`, inside a `display: none` div -
 *                             the exact shape a footer fact takes when its
 *                             subtree collapses.
 *   visuallyHidden            statusrow.module.css's `.srOnly` recipe verbatim.
 *                             Measured exactly 1x1, so it satisfies the area
 *                             clause: present for the reader it is written for,
 *                             not missing.
 *   visibilityHiddenAncestor  a plain span under a `visibility: hidden` div.
 *                             Geometry alone cannot see this one - the span
 *                             keeps its full box - so it is what pins the
 *                             inherited-visibility clause.
 *   zeroArea                  `transform: scale(0)`: one client rect enclosing
 *                             nothing. Pins the area clause, which the rects
 *                             clause alone does not cover.
 *
 * Mounted outside #oh-pane and position:fixed, so it is invisible to the
 * horizontal-overflow scan and adds nothing to the document's scroll size.
 */
function visibilityProbe(): VisibilityProbe {
  const host = document.createElement("div");
  host.style.cssText = "position:fixed;top:0;left:0";

  const rendered = probeSpan("");
  const hiddenAncestor = document.createElement("div");
  hiddenAncestor.style.cssText = "display:none";
  const underHiddenAncestor = probeSpan("display:flex");
  hiddenAncestor.appendChild(underHiddenAncestor);
  const visuallyHidden = probeSpan(
    "position:absolute;width:1px;height:1px;padding:0;margin:-1px;overflow:hidden;clip:rect(0,0,0,0);white-space:nowrap;border:0",
  );
  const invisibleAncestor = document.createElement("div");
  invisibleAncestor.style.cssText = "visibility:hidden";
  const underInvisibleAncestor = probeSpan("");
  invisibleAncestor.appendChild(underInvisibleAncestor);
  const zeroArea = probeSpan("display:inline-block;transform:scale(0)");

  host.append(rendered, hiddenAncestor, visuallyHidden, invisibleAncestor, zeroArea);
  document.body.appendChild(host);
  try {
    return {
      rendered: visible(rendered),
      ancestorHidden: visible(underHiddenAncestor),
      visuallyHidden: visible(visuallyHidden),
      visibilityHiddenAncestor: visible(underInvisibleAncestor),
      zeroArea: visible(zeroArea),
    };
  } finally {
    host.remove();
  }
}

interface ChatFocusMeasurement {
  toolsRowFocused: boolean;
  groupFound: boolean;
  groupOpen: boolean;
  summaryIsActive: boolean;
  rationaleIsActive: boolean;
  summaryVisible: boolean;
  activeTag: string | null;
  activeTestId: string | null;
}

// The frame-wait every harness inspection shares: poll read() once per
// painted frame for up to 180 frames (~3s), then throw naming the harness
// and what never appeared. One definition, not one per inspect - the settle
// policy (frame budget, rAF cadence) must not drift between checks.
async function waitFor<T>(read: () => T | null | undefined, harness: string, label: string): Promise<T> {
  for (let frame = 0; frame < 180; frame += 1) {
    const value = read();
    if (value !== null && value !== undefined) return value;
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
  }
  throw new Error(`${harness} harness did not settle: ${label}`);
}

// Two painted frames - the settle point after DOM reads/writes, so geometry
// is measured at rest rather than mid-assembly (the same idiom the settled
// promise above resolves on).
function twoPaintedFrames(): Promise<void> {
  return new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
}

// The session menu's trigger, located by the data-session-actions-ref marker
// SessionMenu puts inside its icon; one finder because three probes read it.
// Defaults to the whole document; the verb probe scopes to its pane.
function findSessionMenuTrigger(root: ParentNode = document): HTMLButtonElement | undefined {
  return root.querySelector("[data-session-actions-ref]")?.closest("button") ?? undefined;
}

async function inspectChatFocus(): Promise<ChatFocusMeasurement> {
  const pane = document.getElementById("oh-pane");
  if (!pane) throw new Error("Chat focus harness pane never mounted");
  const layout = transcriptDisplayStore.getState().viewport;
  const original = transcriptDisplayStore.getState().local[layout];
  try {
    transcriptDisplayStore.getState().setLocal(layout, makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }));
    const toolTrigger = await waitFor(
      () => pane.querySelector<HTMLElement>('[data-view-anchor-id="i3b"] [data-testid="tool-row-trigger"]'),
      "Chat focus",
      "Tools row trigger",
    );
    toolTrigger.focus();
    const toolsRowFocused = document.activeElement === toolTrigger;

    transcriptDisplayStore.getState().setLocal(layout, makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }));
    // Open, the intent entry carries its own anchor inside the group; closed,
    // the group's wrapper is the one anchor and lists the entry as a member.
    const rationale = await waitFor(
      () =>
        pane.querySelector<HTMLElement>('[data-view-anchor-id="intent:i3b"]') ??
        Array.from(pane.querySelectorAll<HTMLElement>("[data-view-anchor-members]")).find((anchor) =>
          anchor.dataset.viewAnchorMembers?.split(",").includes("intent:i3b"),
        ) ??
        null,
      "Chat focus",
      "Chat intent rationale",
    );
    await twoPaintedFrames();
    const group =
      rationale.closest<HTMLDetailsElement>('details[data-testid="intent-group"]') ??
      rationale.querySelector<HTMLDetailsElement>(':scope > details[data-testid="intent-group"]');
    const summary = group?.querySelector<HTMLElement>(":scope > summary");
    const active = document.activeElement;
    return {
      toolsRowFocused,
      groupFound: group !== null,
      groupOpen: group?.open ?? false,
      summaryIsActive: active === summary,
      rationaleIsActive: active === rationale,
      summaryVisible: summary ? isElementVisible(summary) : false,
      activeTag: active?.tagName.toLowerCase() ?? null,
      activeTestId: active instanceof HTMLElement ? (active.dataset.testid ?? null) : null,
    };
  } finally {
    if (original) transcriptDisplayStore.getState().setLocal(layout, original);
    else transcriptDisplayStore.getState().clearLocal(layout);
  }
}

interface IntentColumnMeasurement {
  groupFound: boolean;
  groupLeft: number | null;
  groupRight: number | null;
  turnLeft: number | null;
  turnRight: number | null;
}

// The top-level intent group (a terminal or cross-turn intent run promoted to
// its own virtual-list row by transcriptRowsForProjection) must share the
// content column every .turn row reads: same left edge, same right edge. It
// renders without TurnBlock's .turn wrapper, so this measures the two boxes
// against each other - the scan above cannot see the misalignment because
// nothing overflows its scroller, the group is simply wider than the column.
// Run at the ?intenttail=1 fixture under the chat preset (toolIntent on), and
// restores the guard's own config afterwards exactly like inspectChatFocus.
async function inspectIntentColumn(): Promise<IntentColumnMeasurement> {
  const pane = document.getElementById("oh-pane");
  if (!pane) throw new Error("Intent column harness pane never mounted");
  const layout = transcriptDisplayStore.getState().viewport;
  const original = transcriptDisplayStore.getState().local[layout];
  try {
    transcriptDisplayStore.getState().setLocal(layout, makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }));
    const group = await waitFor(
      () =>
        Array.from(pane.querySelectorAll<HTMLDetailsElement>('details[data-testid="intent-group"]')).find(
          // A promoted group's own wrapper carries the transcript row id; a
          // nested (mid-turn) group does not own one, so this picks the
          // top-level row whose column is the check's subject.
          (details) => details.parentElement?.hasAttribute("data-transcript-row-id") === true,
        ),
      "Intent column",
      "top-level intent group",
    );
    const turn = await waitFor(
      // The live list renders no whole-turn box: the virtual row itself is
      // the reading column every row-level span is measured against.
      () => pane.querySelector<HTMLElement>('[data-testid="transcript-row"][data-turn-id]'),
      "Intent column",
      "turn block",
    );
    await twoPaintedFrames();
    // The row box is the Disclosure's wrapper (it carries the virtual row's
    // data-transcript-row-id); only the group's members inside it take the gutter.
    const row = group.closest<HTMLElement>("[data-transcript-row-id]") ?? group;
    const groupRect = row.getBoundingClientRect();
    const turnRect = turn.getBoundingClientRect();
    return {
      groupFound: true,
      groupLeft: groupRect.left,
      groupRight: groupRect.right,
      turnLeft: turnRect.left,
      turnRight: turnRect.right,
    };
  } finally {
    if (original) transcriptDisplayStore.getState().setLocal(layout, original);
    else transcriptDisplayStore.getState().clearLocal(layout);
  }
}

interface HeldSteerColumnMeasurement {
  stackFound: boolean;
  stackLeft: number | null;
  stackRight: number | null;
  turnLeft: number | null;
  turnRight: number | null;
}

// The trailing pending-row stack (PendingRowStack, Session's second
// trailing-row tenant) must share the content column every .turn row reads:
// same left edge, same right edge. It renders as the transcript's trailing
// virtual-list row without TurnBlock's .turn wrapper, so the horizontal-
// overflow scan cannot see this either - nothing escapes a scroller, the
// stack simply starts at the pane's raw left edge while every turn above
// stays clamped and centered. Run at the ?heldtail=1 fixture, whose seeded
// row can mount a few frames after `settled` (the outbox refresh is async),
// so both boxes are frame-waited for before measuring.
async function inspectHeldSteerColumn(): Promise<HeldSteerColumnMeasurement> {
  const pane = document.getElementById("oh-pane");
  if (!pane) throw new Error("Held steer column harness pane never mounted");
  const stack = await waitFor(
    () => pane.querySelector<HTMLElement>('[data-testid="pending-row-stack"]'),
    "Held steer column",
    "held steer stack",
  );
  const turn = await waitFor(
    () => pane.querySelector<HTMLElement>('[data-testid="transcript-row"][data-turn-id]'),
    "Held steer column",
    "turn block",
  );
  await twoPaintedFrames();
  const stackRect = stack.getBoundingClientRect();
  const turnRect = turn.getBoundingClientRect();
  return {
    stackFound: true,
    stackLeft: stackRect.left,
    stackRight: stackRect.right,
    turnLeft: turnRect.left,
    turnRight: turnRect.right,
  };
}

interface ColdStartSkeletonMeasurement {
  measure: string | null;
  skeletonWidth: number;
  contentWidth: number;
  barWidth: number;
  parentContentWidth: number | null;
}

// The first-reply skeleton takes the shared reading measure as a column. Run
// at the ?coldstart=1 fixture with the transcript measure set to Wide: the
// longest bar must fill the column's content box (after .coldStart's own
// padding), and the column itself must fill its parent's content box rather
// than sit at a hard-coded cap. The pending send behind the skeleton is an
// async outbox refresh that can mount it after `settled`, so it is waited for.
async function inspectColdStartSkeleton(): Promise<ColdStartSkeletonMeasurement> {
  const pane = document.getElementById("oh-pane");
  if (!pane) throw new Error("Cold start harness pane never mounted");
  const skeleton = await waitFor(
    () => pane.querySelector<HTMLElement>('[data-testid="cold-start-skeleton"]'),
    "Cold start skeleton",
    "first-reply skeleton",
  );
  await waitFor(
    () => skeleton.querySelector<HTMLElement>('[data-testid="skeleton-line"]'),
    "Cold start skeleton",
    "skeleton bar",
  );
  await twoPaintedFrames();
  const bars = Array.from(skeleton.querySelectorAll<HTMLElement>('[data-testid="skeleton-line"]'));
  const longest = bars.reduce((widest, candidate) =>
    candidate.getBoundingClientRect().width > widest.getBoundingClientRect().width ? candidate : widest,
  );
  const parent = skeleton.parentElement;
  return {
    measure: document.body.dataset.transcriptMeasure ?? null,
    skeletonWidth: skeleton.getBoundingClientRect().width,
    contentWidth: contentBoxWidth(skeleton),
    barWidth: longest.getBoundingClientRect().width,
    parentContentWidth: parent ? contentBoxWidth(parent) : null,
  };
}

// Report observed geometry only. The runner owns the placement oracle.
function measureComposerContentWidth(): number | null {
  const pane = document.getElementById("oh-pane");
  const composerCard = pane?.querySelector<HTMLElement>('[data-testid="composer-input-card"]');
  let container = composerCard?.parentElement ?? null;
  while (container && !getComputedStyle(container).containerType.includes("inline-size")) {
    container = container.parentElement;
  }
  if (!container) return null;
  const style = getComputedStyle(container);
  return (
    container.getBoundingClientRect().width -
    [style.paddingLeft, style.paddingRight, style.borderLeftWidth, style.borderRightWidth].reduce(
      (sum, value) => sum + (Number.parseFloat(value) || 0),
      0,
    )
  );
}

async function measure() {
  if (settingsMode) return measureSettings();
  const pane = document.getElementById("oh-pane");
  if (!pane) throw new Error("harness pane never mounted");
  const scrollers: Scroller[] = [];
  const ignored: string[] = [];
  const disclosureTargets: DisclosureTarget[] = [];
  let disclosures: DisclosureContract[] = [];

  try {
    const systemPrompt = Array.from(
      pane.querySelectorAll<HTMLDetailsElement>('[data-testid="system-notice-scaffold"]'),
    ).find((details) => details.querySelector(":scope > summary")?.textContent?.startsWith("System prompt"));
    if (systemPrompt)
      disclosureTargets.push({ kind: "system-prompt", details: systemPrompt, originalOpen: systemPrompt.open });

    const rawNotification = pane.querySelector<HTMLDetailsElement>('[data-testid="notification-raw-disclosure"]');
    if (rawNotification) {
      disclosureTargets.push({
        kind: "raw-notification",
        details: rawNotification,
        originalOpen: rawNotification.open,
      });
    }

    for (const target of disclosureTargets) setDisclosureTargetOpen(target, true);
    disclosures = disclosureTargets.flatMap((target) => {
      const measured = disclosureContract(target);
      return measured ? [measured] : [];
    });

    const openDuringOverflowScan =
      disclosureTargets.length === 2 && disclosureTargets.every((target) => target.details.open);
    for (const disclosure of disclosures) disclosure.openDuringOverflowScan = openDuringOverflowScan;

    for (const el of Array.from(pane.querySelectorAll<HTMLElement>("*"))) {
      const overflowPx = el.scrollWidth - el.clientWidth;
      if (overflowPx <= 1) continue;
      if (el.clientWidth <= 1) {
        ignored.push(`${el.tagName.toLowerCase()}.${el.className || ""} (1px clip box)`);
        continue;
      }
      const overflowX = getComputedStyle(el).overflowX;
      if (overflowX !== "auto" && overflowX !== "scroll") {
        ignored.push(
          `${el.tagName.toLowerCase()}.${el.className || ""} (overflow-x: ${overflowX}, clipped not scrollable)`,
        );
        continue;
      }

      const before = el.scrollLeft;
      el.scrollLeft = 0;
      const box = el.getBoundingClientRect();
      const contentRight = box.left + el.clientLeft + el.clientWidth;

      const escapees: Escapee[] = [];
      for (const child of Array.from(el.querySelectorAll<HTMLElement>("*"))) {
        const over = child.getBoundingClientRect().right - contentRight;
        if (over <= 1) continue;
        let depth = 0;
        for (let p = child.parentElement; p && p !== el; p = p.parentElement) depth++;
        escapees.push({ tag: child.tagName.toLowerCase(), cls: child.className || "", overflowPx: over, depth });
      }
      el.scrollLeft = before;

      // Deepest first: the innermost escapee is the one actually too wide;
      // everything above it is just carrying the width upward.
      escapees.sort((a, b) => b.depth - a.depth || b.overflowPx - a.overflowPx);
      scrollers.push({
        tag: el.tagName.toLowerCase(),
        cls: el.className || "",
        scrollWidth: el.scrollWidth,
        clientWidth: el.clientWidth,
        overflowPx,
        escapees: escapees.slice(0, 12),
      });
    }
  } finally {
    for (const target of disclosureTargets) setDisclosureTargetOpen(target, target.originalOpen);
    for (const disclosure of disclosures) {
      const target = disclosureTargets.find((candidate) => candidate.kind === disclosure.kind);
      disclosure.restoredOpen = target?.details.open ?? false;
    }
  }
  // The phone has no footer strip: the status facts and the compose controls
  // the probes below measure live in the composer's ENGAGED control row, so
  // focus the editor first (the same engagement a tap on the input produces)
  // and let the row carry them before anything reads them.
  // Never while a dialog or menu is visibly open: the focus steal would close
  // it and unmount the very editor these measurements exist to check. Closed
  // overlays stay in the tree (hidden), so a bare role match would never
  // engage at all - filter by the same visibility the footer probes use.
  const openOverlay = Array.from(document.querySelectorAll<HTMLElement>('[role="dialog"], [role="menu"]')).find(
    (element) => element.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true }),
  );
  if (matchMedia("(max-width: 899px)").matches && !openOverlay) {
    pane?.querySelector<HTMLElement>('[data-composer] [role="textbox"]')?.focus();
    await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    // Focusing the editor expands the resting composer through a height
    // transition; measuring the mid-transition box would read controls that
    // are still moving outside the card.
    await waitForComposerCardToSettle(pane, 30);
  }
  const status = pane.querySelector<HTMLElement>('[data-testid="status-row"]');
  const effort = pane.querySelector<HTMLElement>('[data-testid="status-row-effort"]');
  const context = pane.querySelector<HTMLElement>('[data-testid="status-row-context"]');
  const queue = pane.querySelector<HTMLElement>('[data-testid="status-row-queue"]');
  const model = pane.querySelector<HTMLElement>('[data-testid="model-switch-value"]');
  const currentWork = pane.querySelector<HTMLElement>('[data-testid="current-work"]');
  const composerCard = pane.querySelector<HTMLElement>('[data-testid="composer-input-card"]');
  const composerFieldBox = composerCard?.querySelector<HTMLElement>('[role="textbox"]')?.getBoundingClientRect();
  const composerContainerWidth = measureComposerContentWidth();
  const controlTestIds = ["composer-attach", "composer-stop", "composer-submit", "composer-steer"];
  const composeControls = controlTestIds.map((testId) => ({
    testId,
    element: pane.querySelector<HTMLElement>(`[data-testid="${testId}"]`),
  }));
  const subagentCard = pane.querySelector<HTMLElement>('[data-testid="subagent-row"]');
  const subagentQuote = subagentCard?.querySelector<HTMLElement>('[data-testid="subagent-quote"]');
  const subagentStats = subagentCard?.querySelector<HTMLElement>('[data-testid="subagent-stats"]');
  const editors = measureEditors(document);
  const liveEditorElement = Array.from(
    document.querySelectorAll<HTMLElement>('section[aria-label="Transcript detail editor"]'),
  ).find((editor) => !editor.closest('[data-testid^="transcript-display-card-"]'));
  const fieldsets = liveEditorElement
    ? Array.from(liveEditorElement.querySelectorAll<HTMLElement>("fieldset")).map(geometryOf)
    : [];
  const triggerElement = findSessionMenuTrigger();
  const triggerBox = triggerElement ? geometryOf(triggerElement) : null;
  const scrollRoots = [pane, ...Array.from(document.querySelectorAll<HTMLElement>('[role="dialog"]'))];
  const scrollContainers = Array.from(new Set(scrollRoots.flatMap((root) => actualScrollContainers(root))));
  const quoteFontSize = subagentQuote ? Number.parseFloat(getComputedStyle(subagentQuote).fontSize) : 0;
  const paneBox = pane.getBoundingClientRect();
  const currentWorkBox = currentWork?.getBoundingClientRect();
  const composerCardBox = composerCard?.getBoundingClientRect();
  const containedInPane = (box: DOMRect | undefined) =>
    !!box && box.left >= paneBox.left - 1 && box.right <= paneBox.right + 1;
  const containedInCard = (box: DOMRect | undefined) =>
    !!box &&
    !!composerCardBox &&
    box.left >= composerCardBox.left - 1 &&
    box.right <= composerCardBox.right + 1 &&
    box.top >= composerCardBox.top - 1 &&
    box.bottom <= composerCardBox.bottom + 1;
  const controls = composeControls.map(({ testId, element }) => {
    const box = element?.getBoundingClientRect();
    return {
      testId,
      element,
      present: visible(element),
      containedInCard: containedInCard(box),
      containedInPane: containedInPane(box),
      box,
    };
  });
  const controlsDoNotOverlap = controls.every((control, index) =>
    controls.slice(index + 1).every((other) => {
      if (!control.present || !other.present) return true;
      if (!control.box || !other.box) return false;
      return (
        control.box.right <= other.box.left + 1 ||
        other.box.right <= control.box.left + 1 ||
        control.box.bottom <= other.box.top + 1 ||
        other.box.bottom <= control.box.top + 1
      );
    }),
  );
  function statusGeometry(element: HTMLElement | null) {
    if (element === null) return null;
    const style = getComputedStyle(element);
    return {
      ...geometryOf(element),
      clientWidth: element.clientWidth,
      scrollWidth: element.scrollWidth,
      display: style.display,
      flex: style.flex,
      minWidth: style.minWidth,
      overflow: style.overflow,
    };
  }
  const statusBox = statusGeometry(status);
  return {
    width,
    measure: document.body.dataset.transcriptMeasure ?? null,
    scrollers,
    ignored,
    disclosures,
    editors,
    canvases: [],
    fieldsets,
    trigger: triggerBox
      ? { left: triggerBox.left, right: triggerBox.right, top: triggerBox.top, bottom: triggerBox.bottom }
      : null,
    scrollContainers: scrollContainers.map((element) => ({
      testId: element.dataset.testid ?? (element.className || element.tagName.toLowerCase()),
      scrollWidth: element.scrollWidth,
      clientWidth: element.clientWidth,
      scrollHeight: element.scrollHeight,
      clientHeight: element.clientHeight,
    })),
    visibility: visibilityProbe(),
    subagentCard: {
      found: subagentCard !== null,
      contained: !!subagentCard && subagentCard.scrollWidth <= subagentCard.clientWidth + 1,
      quoteWrapped: !!subagentQuote && subagentQuote.getBoundingClientRect().height > quoteFontSize * 1.5,
      statsContained: !!subagentStats && subagentStats.scrollWidth <= subagentStats.clientWidth + 1,
    },
    footer: {
      effortVisible: visible(effort),
      contextVisible: visible(context),
      queueVisible: visible(queue),
      queueLabel: queue?.getAttribute("aria-label") ?? null,
      statusClientWidth: status?.clientWidth ?? 0,
      statusScrollWidth: status?.scrollWidth ?? 0,
      modelClientWidth: model?.clientWidth ?? 0,
      geometry: {
        status: statusBox,
        identity: statusGeometry(pane.querySelector<HTMLElement>('[data-testid="status-row-identity"]')),
        modelTrigger: statusGeometry(pane.querySelector<HTMLElement>('[data-testid="model-switch-trigger"]')),
        model: statusGeometry(model),
        effort: statusGeometry(effort),
        context: statusGeometry(context),
        queue: statusGeometry(queue),
      },
    },
    currentWork: {
      found: visible(currentWork),
      composerCardFound: visible(composerCard),
      controlsFound:
        controls.some((control) => control.testId === "composer-attach" && control.present) &&
        controls.some((control) => control.testId !== "composer-attach" && control.present),
      controlsContained: controls.every(
        (control) => !control.present || (control.containedInCard && control.containedInPane),
      ),
      controlsDoNotOverlap,
      controls: controls.map(({ box: _box, element: _element, ...control }) => control),
      controlGeometry: Object.fromEntries(
        controls.flatMap((control) => {
          if (!control.present || !control.element) return [];
          return [[control.testId, geometryOf(control.element)]];
        }),
      ),
      // Observed primary and secondary controls beside the status row.
      verbCluster: (() => {
        const verbs = controls.filter(
          (control) => control.testId !== "composer-attach" && control.present && control.box,
        );
        return {
          controls: verbs.length,
          top: verbs.length > 0 ? Math.min(...verbs.map((control) => (control.box as DOMRect).top)) : null,
          fieldRight: composerFieldBox?.right ?? null,
          fieldBottom: composerFieldBox?.bottom ?? null,
          statusRowBottom: statusBox?.bottom ?? null,
          containerWidth: composerContainerWidth,
        };
      })(),
      composerFitsPane:
        !!composerCard && composerCard.scrollWidth <= composerCard.clientWidth + 1 && containedInPane(composerCardBox),
      currentWorkFitsPane:
        !!currentWork && currentWork.scrollWidth <= currentWork.clientWidth + 1 && containedInPane(currentWorkBox),
      orderedAboveComposer: !!currentWorkBox && !!composerCardBox && currentWorkBox.bottom <= composerCardBox.top + 1,
    },
  };
}

// Direct-children geometry for one selector: which flex line each item landed
// on, how wide it is, and the computed properties that decide whether it can
// shrink. This is what tells a "the row is too wide" report apart from a
// "one item refuses to shrink" one.
function dump(selector: string) {
  const el = document.querySelector<HTMLElement>(selector);
  if (!el) return { error: `no element matches ${selector}` };
  const box = el.getBoundingClientRect();
  return {
    host: { cls: el.className, clientWidth: el.clientWidth, scrollWidth: el.scrollWidth, left: box.left },
    style: (({ display, flexWrap, gap, padding, boxSizing }) => ({ display, flexWrap, gap, padding, boxSizing }))(
      getComputedStyle(el),
    ),
    children: Array.from(el.children).map((c) => {
      const r = c.getBoundingClientRect();
      const cs = getComputedStyle(c);
      return {
        tag: c.tagName.toLowerCase(),
        cls: c.className,
        text: (c.textContent ?? "").slice(0, 40),
        left: +(r.left - box.left).toFixed(1),
        right: +(r.right - box.left).toFixed(1),
        width: +r.width.toFixed(1),
        top: +(r.top - box.top).toFixed(1),
        flex: cs.flex,
        minWidth: cs.minWidth,
        display: cs.display,
        transform: cs.transform,
        marginLeft: cs.marginLeft,
      };
    }),
  };
}

// The tree is not done assembling at load: delegate cards update from layout
// effects, and the virtualizer replaces its estimated row heights with
// measured ones a frame later. A driver that
// measured on `load` would measure a tree mid-assembly, which is how a guard
// starts reporting numbers nobody can reproduce by hand. Resolving after two
// painted frames plus a macrotask is the settle point, and it is awaited
// rather than slept on.
const settled = new Promise<true>((resolve) => {
  requestAnimationFrame(() =>
    requestAnimationFrame(() =>
      setTimeout(() => {
        if (askMode) {
          askDockStore.reconcile(REF, [
            {
              key: "guard:0",
              callId: "call_guard",
              header: "Guard check",
              question: "Clear the pending ask to continue?",
              options: [{ label: "Yes, continue", detail: "" }],
              multiSelect: false,
            },
          ]);
        }
        // NotificationCard renders its body (and with it the raw-notification
        // overflow fixture) only when expanded. Expand it the way a user would
        // - through React's synthetic click - so the guard's two disclosure
        // fixtures exist by the time measure() runs.
        document.querySelector<HTMLElement>('[data-testid="notification-card"] summary')?.click();
        requestAnimationFrame(() =>
          setTimeout(() => {
            // Boot-time expansions start CSS transitions, and a square chevron
            // caught MID-rotation paints wider than its layout box (14px at
            // 22° bounds ~18px) - a transient escape measure() would flag as
            // real (it did, at 390px, 2026-07-28). Wait out every finite
            // animation so the guard always measures a UI at rest. Infinite
            // animations (live cadence pulses) are excluded - they never
            // finish, and they are not the thing being measured.
            const finite = document
              .getAnimations()
              .filter((a) => a.effect?.getTiming().iterations !== Number.POSITIVE_INFINITY);
            Promise.all(finite.map((a) => a.finished.catch(() => undefined))).then(() => resolve(true));
          }, 0),
        );
      }, 0),
    ),
  );
});

function pagingAnchorRows(): HTMLElement[] {
  return Array.from(document.querySelectorAll<HTMLElement>("[data-view-anchor-id]"));
}

// The virtual list's scroll port (its root), found from a rendered row so the
// probe never depends on a class name.
function pagingScrollPort(row: HTMLElement): HTMLElement {
  let element: HTMLElement | null = row;
  while (element !== null) {
    if (element.scrollHeight > element.clientHeight + 1 && /auto|scroll/.test(getComputedStyle(element).overflowY)) {
      return element;
    }
    element = element.parentElement;
  }
  throw new Error("paging harness has no scroll port");
}

// The row at the top of the reader's viewport: the position an older page
// arriving above it must leave untouched.
function pagingReadingRow(port: HTMLElement): HTMLElement {
  const bounds = port.getBoundingClientRect();
  const visible = pagingAnchorRows()
    .filter((row) => {
      const top = row.getBoundingClientRect().top;
      return top >= bounds.top - 1 && top < bounds.bottom;
    })
    .sort((a, b) => a.getBoundingClientRect().top - b.getBoundingClientRect().top);
  const reading = visible[0];
  if (!reading) throw new Error("paging harness has no reading row in the viewport");
  return reading;
}

function pagingToolRows(pane: HTMLElement): HTMLElement[] {
  return Array.from(pane.querySelectorAll<HTMLElement>('[data-testid="tool-call-item"]'));
}

// The virtualizer's committed layout, read back from the DOM: every mounted
// row occupies exactly the offset its own translateY assigns, and the sizer
// closes the last row. While an estimate is still being replaced by that row's
// measurement the two disagree, and an anchor read then is a mid-transition
// number.
function pagingLayoutCommitted(port: HTMLElement): boolean {
  const sizer = port.firstElementChild as HTMLElement | null;
  if (sizer === null) return false;
  const total = Number.parseFloat(sizer.style.height);
  const rows = Array.from(sizer.querySelectorAll<HTMLElement>(":scope > [data-index]"));
  if (!Number.isFinite(total) || rows.length === 0) return false;
  const offsetOf = (row: HTMLElement) =>
    Number.parseFloat(row.style.transform.match(/^translateY\(([-\d.]+)px\)$/)?.[1] ?? "NaN");
  return rows.every((row, position) => {
    const start = offsetOf(row);
    const nextRow = position + 1 < rows.length ? rows[position + 1] : undefined;
    const next = nextRow === undefined ? total : offsetOf(nextRow);
    return Number.isFinite(start) && Math.abs(next - (start + row.getBoundingClientRect().height)) <= 1.5;
  });
}

async function verifyItemPaging(): Promise<{
  duplicateItemIds: string[];
  missingItemIds: string[];
  toolRows: number;
  anchorDelta: number;
  oldestLoadedItemId: string | null;
}> {
  if (!pagingMode) throw new Error("verifyItemPaging requires ?paging=1");
  const pane = document.getElementById("oh-pane");
  if (!pane) throw new Error("paging harness pane never mounted");
  const first = pagingAnchorRows()[0];
  if (!first) throw new Error("paging harness has no visible transcript anchor");
  // Page the way a reader pages: scroll up into the lookahead band from a
  // reading position. A probe that asks for the older page while pinned to
  // the end measures the wrong invariant - the end stays pinned by design, so
  // every row above it moves - and the folded tool row is legitimately
  // unmounted up there.
  const port = pagingScrollPort(first);
  // The pane is still running the mount's own scrollToIndex(end) reconcile for
  // a frame or two after it paints, and that loop recomputes its target from
  // the item set on every frame. A prepend driven inside that window is
  // retargeted at the NEW end: measured on a cold page, the reader's anchor
  // moved -202px and the page's tool row left the window, while the prepend on
  // its own compensates exactly. Let the pane stop moving itself first.
  const ready = createPagingReadyTracker();
  for (let frame = 0; frame < 120; frame += 1) {
    const geometry = { scrollTop: port.scrollTop, scrollHeight: port.scrollHeight, clientHeight: port.clientHeight };
    if (ready.observe(geometry)) break;
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    if (frame === 119) throw new Error("paging transcript never stopped moving before paging");
  }
  port.scrollTop = 500;
  port.dispatchEvent(new Event("scroll", { bubbles: true }));
  // Captured synchronously: the request the scroll just issued cannot have
  // answered yet, so every measured shift is the prepend's own.
  const reading = pagingReadingRow(port);
  const readingID = reading.dataset.viewAnchorId ?? "";
  const readingTop = reading.getBoundingClientRect().top;
  const prependTarget = "paging-item-0";
  await threadsStore.getState().loadOlderTurns(PAGING_REF);
  // The wait observes the state the assertion is about, not a signature that
  // omits it: the store's loaded page boundary, the row the page carries, the
  // virtualizer's committed layout, and then the anchors standing still.
  const settle = createPagingPrependSettleTracker();
  for (let frame = 0; frame < 120; frame += 1) {
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    const model = threadsStore.getState().threads.get(PAGING_REF);
    const loaded = new Set(model?.turns.flatMap((turn) => turn.items.map((item) => item.id)) ?? []);
    const signature = pagingAnchorRows()
      .map((element) => `${element.dataset.viewAnchorId}:${element.getBoundingClientRect().top.toFixed(3)}`)
      .join("|");
    const settled = settle.observe({
      loadedPage: loaded.has(prependTarget),
      toolRows: pagingToolRows(pane).length,
      layoutCommitted: pagingLayoutCommitted(port),
      signature,
    });
    if (settled) break;
    if (frame === 119) throw new Error("paging virtualizer did not settle");
  }
  const rows = pagingAnchorRows();
  const ids = rows.map((element) => element.dataset.viewAnchorId ?? "");
  const counts = new Map<string, number>();
  for (const id of ids) counts.set(id, (counts.get(id) ?? 0) + 1);
  const duplicateItemIds = [...counts.entries()]
    .filter(([, count]) => count > 1)
    .map(([id]) => id)
    .sort();
  const model = threadsStore.getState().threads.get(PAGING_REF);
  const loaded = new Set(model?.turns.flatMap((turn) => turn.items.map((item) => item.id)) ?? []);
  const toolRows = pagingToolRows(pane);
  const settledTool = model?.turns
    .flatMap((turn) => turn.items)
    .find((item) => item.id === "item_tool_paging" && item.callId === "paging-call" && item.output === "paging result");
  const foldedResultObserved =
    settledTool !== undefined && toolRows.length === 1 && toolRows[0]?.dataset.toolName === "paging_tool";
  // A folded result has no separate DOM/store ID by design. Account for that
  // fixture ID only when the observed settled model and the observed rendered
  // tool row prove the result was represented; never infer it from a call's
  // mere presence or output field alone.
  const missingItemIds = PAGING_EXPECTED_IDS.filter(
    (id) => !loaded.has(id) && !(id === "item_tool_result_paging" && foldedResultObserved),
  );
  const current = rows.find((element) => element.dataset.viewAnchorId === readingID);
  return {
    duplicateItemIds,
    missingItemIds,
    toolRows: toolRows.length,
    anchorDelta: current ? current.getBoundingClientRect().top - readingTop : Number.POSITIVE_INFINITY,
    oldestLoadedItemId: PAGING_EXPECTED_IDS.find((id) => loaded.has(id)) ?? null,
  };
}

// The narrow layout's relocated verbs, read through the real menu. The popup
// portals to document.body, so pane-scoped queries cannot see it, and React
// lands the open on the NEXT animation frame, not in the click's own
// dispatch: measured live, zero menuitems exist synchronously after the
// trigger's click() and all of them exist on the first frame after it. So
// this probe awaits twoPaintedFrames - the file's one settle point - rather
// than reading in place, opens the menu, and reads Stop/Steer presence. It
// leaves the menu open; the runner closes it with trusted Escape before
// changing the draft for its next placement measurement.
async function measureMenuVerbs(): Promise<{ open: boolean; stop: boolean; steer: boolean }> {
  const pane = document.getElementById("oh-pane");
  if (!pane) return { open: false, stop: false, steer: false };
  const trigger = findSessionMenuTrigger(pane);
  if (!trigger) return { open: false, stop: false, steer: false };
  trigger.click();
  await twoPaintedFrames();
  const items = [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')];
  // open is read from the items, not assumed: a menu that failed to open
  // must fail the guard as "could not be opened", not as missing verbs.
  return {
    open: items.length > 0,
    // Trimmed so whitespace or an icon's stray text node cannot hide a verb
    // the unit tests' accessible-name queries still find.
    stop: items.some((item) => item.textContent?.trim() === "Stop"),
    steer: items.some((item) => item.textContent?.trim() === "Steer"),
  };
}

function duoBox(element: Element | null | undefined) {
  if (!element) return null;
  return geometryOf(element);
}

function duoControlPositions(pane: HTMLElement) {
  return {
    attach: duoBox(pane.querySelector('[data-testid="composer-attach"]')),
    menu: duoBox(findSessionMenuTrigger()),
    primary: duoBox(pane.querySelector('[data-testid="composer-stop"], [data-testid="composer-submit"]')),
  };
}

async function waitForComposerCardToSettle(pane: HTMLElement, maxFrames = 60): Promise<void> {
  for (
    let frame = 0;
    frame < maxFrames && pane.querySelector('[data-testid="composer-input-card"][data-animating]');
    frame += 1
  ) {
    await new Promise((resolve) => requestAnimationFrame(resolve));
  }
}

function duoComposerChromeVisibility(pane: HTMLElement | null) {
  return {
    modelVisible: visible(pane?.querySelector<HTMLElement>('[data-testid="model-switch-trigger"]') ?? null),
    effortVisible: visible(pane?.querySelector<HTMLElement>('[data-testid="status-row-effort"]') ?? null),
  };
}

function measureDuoDraftState() {
  const pane = document.getElementById("oh-pane");
  const footer = pane?.querySelector('[data-testid="pane-footer"]');
  const edge = pane?.querySelector('[data-testid="pane-edge-footer"]');
  const footerBox = duoBox(footer);
  const edgeBox = duoBox(edge);
  return {
    state: "draft",
    totalFooterHeight: (footerBox?.height ?? 0) + (edgeBox?.height ?? 0),
    editorMinLines: pane?.querySelector<HTMLElement>('[data-composer] [role="textbox"]')?.style.minHeight ?? null,
    editing: pane?.querySelector("[data-composer]")?.hasAttribute("data-composer-editing") ?? false,
    ...duoComposerChromeVisibility(pane),
    controlPositions: pane ? duoControlPositions(pane) : null,
    attachment: null,
    counters: Array.from(pane?.querySelectorAll<HTMLElement>("[data-activity-tab]") ?? []).map((counter) => ({
      ...duoBox(counter),
      tab: counter.getAttribute("data-activity-tab"),
      accessibleName: counter.getAttribute("aria-label"),
    })),
    controls: [],
    horizontalOverflow: pane ? pane.scrollWidth - pane.clientWidth : 0,
  };
}

async function measureDuoCompactStates(phase: "focus" | "rest") {
  const pane = document.getElementById("oh-pane");
  const editor = pane?.querySelector<HTMLElement>('[data-composer] [role="textbox"]');
  if (!pane || !editor) throw new Error("Duo measurement requires the real Session composer");
  const results: Record<string, unknown>[] = [];
  const snapshot = (state: string) => {
    const footer = pane.querySelector('[data-testid="pane-footer"]');
    const edge = pane.querySelector('[data-testid="pane-edge-footer"]');
    const question = pane.querySelector("[data-ask-question]");
    const approval = pane.querySelector('[role="group"][aria-label="Sandbox approval"]');
    const footerBox = duoBox(footer);
    const edgeBox = duoBox(edge);
    const card = pane.querySelector('[data-testid="composer-input-card"]');
    results.push({
      state,
      totalFooterHeight: (footerBox?.height ?? 0) + (edgeBox?.height ?? 0),
      cardGap: card ? getComputedStyle(card).rowGap : null,
      cardPaddingBlock: card ? `${getComputedStyle(card).paddingTop} ${getComputedStyle(card).paddingBottom}` : null,
      footerPaddingBottom: footer ? getComputedStyle(footer).paddingBottom : null,
      editorMinLines: editor.style.minHeight,
      editing: editor.closest("[data-composer]")?.hasAttribute("data-composer-editing") ?? false,
      ...duoComposerChromeVisibility(pane),
      controlPositions: duoControlPositions(pane),
      cardHidden: card instanceof HTMLElement && card.hidden,
      question: duoBox(question),
      questionInTranscript: question?.closest('[data-testid="transcript-virtual-list"]') !== null,
      approval: duoBox(approval),
      attachment: duoBox(pane.querySelector('[data-testid="attachment-tile"]')),
      attachmentControls: Array.from(pane.querySelectorAll<HTMLElement>('[data-testid="attachment-tile"] button')).map(
        (control) => duoBox(control),
      ),
      counters: Array.from(pane.querySelectorAll<HTMLElement>("[data-activity-tab]")).map((counter) => ({
        ...duoBox(counter),
        tab: counter.getAttribute("data-activity-tab"),
        accessibleName: counter.getAttribute("aria-label"),
      })),
      controls: Array.from(
        pane.querySelectorAll<HTMLElement>(
          '[data-testid="composer-attach"], [data-testid="composer-stop"], [data-testid="composer-submit"], [data-sandbox-escalation-allow], [data-ask-question] input',
        ),
      ).map((control) => ({
        ...duoBox(
          control instanceof HTMLInputElement && (control.type === "radio" || control.type === "checkbox")
            ? control.closest("label")
            : control,
        ),
        touchTarget: !(
          control instanceof HTMLInputElement &&
          (control.type === "text" || control.getAttribute("aria-label") === "Something else…")
        ),
        testId: control.getAttribute("data-testid"),
        name: control.getAttribute("aria-label") ?? control.getAttribute("data-testid") ?? control.getAttribute("type"),
      })),
      horizontalOverflow: pane.scrollWidth - pane.clientWidth,
    });
  };
  const settle = async () => {
    await twoPaintedFrames();
    await document.fonts.ready;
    await waitForComposerCardToSettle(pane);
    await twoPaintedFrames();
  };
  // The typed Duo draft lives in this profile's storage and would rehydrate on
  // every later harness page in the same guard run, so later resting-row
  // measurements would read an expanded, draft-carrying composer. Every exit
  // clears it through the composer's own blank-write cleanup.
  const finish = (approvalResolved: boolean) => {
    writeComposerDraft(REF, { text: "", skillNames: [] });
    return { states: results, approvalResolved };
  };
  if (phase === "focus") {
    snapshot("empty");
    editor.focus();
    await settle();
    snapshot("focused");
    return finish(false);
  }
  if (editor.textContent === "") throw new Error("trusted browser input did not enter a draft");
  await settle();
  editor.blur();
  await settle();
  if (!pane.querySelector('[data-testid="attachment-tile"]'))
    throw new Error("real file upload did not stage an attachment");
  await settle();
  snapshot("attachment");
  const questionSnapshot = structuredClone(activeSnapshot);
  questionSnapshot.thread.evener.askPending = true;
  questionSnapshot.thread.turns = [
    {
      id: "duo-question-turn",
      status: "completed",
      itemsView: "full",
      items: [
        {
          type: "userMessage",
          id: "duo-question-user",
          turnId: "duo-question-turn",
          text: "Which changes should ship?",
        },
        {
          type: "commandExecution",
          id: "duo-question-item",
          turnId: "duo-question-turn",
          toolName: "ask_user",
          callId: "duo-question-call",
          status: "completed",
          argumentsJson: JSON.stringify({
            questions: [
              {
                header: "Release scope",
                question: "Which changes should ship?",
                options: [
                  { label: "Verified fixes", detail: "Only the checked changes.", recommended: true },
                  { label: "Everything", detail: "Include the remaining work." },
                ],
              },
            ],
          }),
        },
      ],
    },
  ];
  putThreadModel(activeRef, hydrateThread(questionSnapshot, activeRef, Date.now()));
  await settle();
  snapshot("question");
  fake.emitNotification({
    method: "evener/sandbox/escalation/requested",
    params: {
      ref: activeRef,
      threadId: activeSnapshot.thread.id,
      escalationId: "duo-approval",
      mode: "workspace-write",
      tool: "shell",
      kind: "shell",
      deniedPath: "/etc/hosts",
    },
  });
  await settle();
  snapshot("approval");
  const allow = pane.querySelector<HTMLButtonElement>("[data-sandbox-escalation-allow]");
  if (!allow) return finish(false);
  allow.click();
  await settle();
  return finish(!pane.querySelector('[role="group"][aria-label="Sandbox approval"]'));
}

declare global {
  interface Window {
    composerRequests: typeof composerRequests;
    measure: typeof measure;
    measureComposerContentWidth: typeof measureComposerContentWidth;
    dump: typeof dump;
    inspectDetail: typeof inspectDetail;
    inspectChatFocus: typeof inspectChatFocus;
    inspectIntentColumn: typeof inspectIntentColumn;
    inspectHeldSteerColumn: typeof inspectHeldSteerColumn;
    inspectColdStartSkeleton: typeof inspectColdStartSkeleton;
    measureMenuVerbs: typeof measureMenuVerbs;
    measureDuoCompactStates: typeof measureDuoCompactStates;
    measureDuoDraftState: typeof measureDuoDraftState;
    settled: Promise<true>;
    verifyItemPaging: typeof verifyItemPaging;
  }
}
window.measure = measure;
window.measureComposerContentWidth = measureComposerContentWidth;
window.dump = dump;
window.inspectDetail = inspectDetail;
window.inspectChatFocus = inspectChatFocus;
window.inspectIntentColumn = inspectIntentColumn;
window.inspectHeldSteerColumn = inspectHeldSteerColumn;
window.inspectColdStartSkeleton = inspectColdStartSkeleton;
window.measureMenuVerbs = measureMenuVerbs;
window.measureDuoCompactStates = measureDuoCompactStates;
window.measureDuoDraftState = measureDuoDraftState;
window.settled = settled;
window.verifyItemPaging = verifyItemPaging;

window.composerRequests = composerRequests;
