import type { Thread, ThreadCapabilities, ThreadModel } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, renderHook } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { lazy } from "react";
import { afterAll, afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { appliedReceipt } from "../../mutationReceiptTestUtils";
import { ALL_CAPABILITIES as CAPS } from "../../threadTestUtils";
import "../../panes/sessionPanels";
import {
  type CommandDescriptor,
  QUEUE_EMPTY,
  QUEUE_UNAVAILABLE,
  STEER_UNAVAILABLE,
  slashCommandInvocation,
  visibleCatalogCommands,
} from "@evener/appwire-client";
import { flushPendingTurnsProjectionForTests } from "../../panes/session/composer/queue/testing/flushPendingTurnsProjection";
import { resetFindRequestsForTests, useFindRequest } from "../../panes/session/find/findRequest";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { useCommandCatalog } from "../../stores/commandCatalog";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { prefsStore, resetPrefsStoreForTests } from "../../stores/prefs";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { topNotesStore } from "../../stores/topNotes";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "../activitybar/activitySidebarStore";
import { registerPaneForTests } from "../paneRegistry";
import * as railController from "../rail/railController";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { isBlocked } from "./blocked";
import {
  buildCommands,
  type Command,
  commandsInScope,
  copyToClipboard,
  filterCommands,
  type PaletteRunContext,
  rememberableId,
  sessionBuiltinCommands,
  sessionScopedHandoffMatch,
  splitModelId,
  UNAVAILABLE_REASON,
} from "./commands";
import { buildPaletteContext } from "./paletteContext";
import { RECENT_COMMANDS_KEY } from "./recentCommands";

// /project calls the rail's imperative reveal seam (PIN-A); T5 produces the
// real body, so this stream tests against a stub of the SEAM only.
//
// Re-spied in beforeEach below, not just once here: this file's own afterEach
// calls vi.restoreAllMocks(), which strips the spy and hands the real
// revealSessionInRail back, so a one-time spy at module scope would stop
// taking effect after the first test.
let revealSessionInRail = vi.spyOn(railController, "revealSessionInRail").mockImplementation(() => {});

// Minimal test-only "session" pane registration so /aside's openPane hop has
// a real registry entry - mirrors SessionActionsMenu.test.tsx's setup.
afterAll(
  registerPaneForTests({
    id: "session",
    title: () => "test session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  }),
);

beforeAll(() => {
  installLocalStorage(new MemoryStorage());
});

const NO_CAPS: ThreadCapabilities = {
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
};

function testModel(overrides: Partial<ThreadModel> = {}): ThreadModel {
  const { jobsTreeRevision = null, ...rest } = overrides;
  return {
    ref: "ref_a",
    threadId: "thr_a",
    name: "",
    status: { type: "idle" },
    modelProvider: "anthropic",
    model: "claude",
    visionModel: "",
    askPending: false,
    awaitingAnswer: false,
    pendingEscalations: [],
    turns: [],
    queue: null,
    tasks: null,
    jobsUpdatedAt: null,
    lastFrameAt: 0,
    capabilities: CAPS,
    goal: null,
    humanNote: "",
    agentNote: "",
    sessionUrls: [],
    contextUsed: 0,
    contextWindow: 0,
    contextPressure: 0,
    contextAssumed: false,
    compactionThreshold: 0,
    usage: null,
    workMillis: 0,
    reasoningEffortLevels: [],
    supportsReasoning: false,
    cwd: "/tmp/project",
    ...rest,
    jobsTreeRevision,
  };
}

function wireThread(ref: string): Thread {
  return {
    id: "thr_child",
    sessionId: "sess_child",
    preview: "",
    ephemeral: false,
    modelProvider: "anthropic",
    createdAt: 1000,
    updatedAt: 1000,
    status: { type: "idle" },
    cwd: "/tmp/p",
    cliVersion: "1.0.0",
    source: "evener",
    evener: { ref, capabilities: CAPS, queue: { revision: 0 } },
  };
}

function connectFake(): FakeClient {
  const fake = new FakeClient("ready");
  connectionStore.getState().connect(fake);
  return fake;
}

function focusSession(ref: string): void {
  workspaceStore.setState({
    panes: [{ id: "p1", type: "session", params: { ref }, slot: "main" }],
    focusedPaneId: "p1",
  });
}

function seedModel(ref: string, overrides: Partial<ThreadModel> = {}): void {
  threadsStore.setState({ threads: new Map([[ref, testModel({ ref, ...overrides })]]) });
}

const pushes: Array<{ kind: string; text: string }> = [];
function runContext(overrides: Partial<PaletteRunContext> = {}): PaletteRunContext {
  return {
    ...buildPaletteContext(),
    toasts: { push: (kind, text) => pushes.push({ kind, text }) },
    ui: { clearToSearch: vi.fn(), showHelp: vi.fn() },
    needsYou: { next: vi.fn() },
    ...overrides,
  };
}

function cmd(id: string): Command {
  const found = buildCommands().find((c) => c.id === id);
  if (!found) throw new Error(`no command "${id}"`);
  return found;
}

// Notes navigation reads saved content; gating it on write liveness would
// remove the supported ended-session read path. The capability alone gates it.
test("/notes is unavailable when the focused model lacks shared-notes capability", () => {
  focusSession("ref_a");
  seedModel("ref_a", { capabilities: { ...CAPS, sharedNotes: false } });

  const notes = sessionBuiltinCommands(buildPaletteContext()).find((command) => command.id === "notes");
  expect(notes).toBeDefined();
  expect(notes?.unavailableReason).toBe(UNAVAILABLE_REASON);
});

test("/notes cannot open when unsupported even when invoked directly", () => {
  focusSession("ref_a");
  seedModel("ref_a", { capabilities: { ...CAPS, sharedNotes: false } });

  cmd("notes").run?.(runContext());

  expect(topNotesStore.getState().isExpanded("ref_a")).toBe(false);
});

test("only /notes is unavailable before the focused session model hydrates", () => {
  focusSession("ref_a");
  const inScope = commandsInScope(buildPaletteContext());

  expect(inScope.find((command) => command.id === "notes")?.unavailableReason).toBe(UNAVAILABLE_REASON);
  expect(
    inScope.filter((command) => command.id !== "notes").every((command) => command.unavailableReason === undefined),
  ).toBe(true);
});

test("/notes refuses direct invocation before the focused model hydrates", () => {
  focusSession("ref_a");

  const result = cmd("notes").run?.(runContext());

  expect.soft(isBlocked(result)).toBe(true);
  expect(topNotesStore.getState().isExpanded("ref_a")).toBe(false);
});

test("a previously available /notes invocation rechecks the current capability", () => {
  focusSession("ref_a");
  seedModel("ref_a");
  const notes = sessionBuiltinCommands(buildPaletteContext()).find((command) => command.id === "notes");
  expect(notes?.unavailableReason).toBeUndefined();
  seedModel("ref_a", { capabilities: { ...CAPS, sharedNotes: false } });

  notes?.run?.(runContext());

  expect(topNotesStore.getState().isExpanded("ref_a")).toBe(false);
});

test.each(["idle", "active", "ended", "closed", "notLoaded"] as const)(
  "/notes keeps supported %s sessions reachable for reading",
  (status) => {
    focusSession("ref_a");
    seedModel("ref_a", { status: { type: status } });
    const notes = sessionBuiltinCommands(buildPaletteContext()).find((command) => command.id === "notes");
    expect(notes).toBeDefined();
    expect(notes?.unavailableReason).toBeUndefined();

    notes?.run?.(runContext());

    expect(topNotesStore.getState().isExpanded("ref_a")).toBe(true);
  },
);

beforeEach(() => {
  globalThis.indexedDB = new IDBFactory();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  topNotesStore.getState().resetForTests();
  useCommandCatalog.setState(useCommandCatalog.getInitialState());
  resetWorkspaceStoreForTests();
  resetPrefsStoreForTests();
  resetNavigationStoreForTests();
  navigationStore.setState({ mode: "v3" });
  localStorage.clear();
  window.history.pushState({}, "", "/");
  pushes.length = 0;
  // Keep viewport tests isolated from direct matchMedia assignments.
  // @ts-expect-error each test starts without matchMedia.
  delete window.matchMedia;
  // vi.restoreAllMocks() in this file's own afterEach strips the spy - see
  // this file's own comment on the vi.spyOn call above.
  revealSessionInRail = vi.spyOn(railController, "revealSessionInRail").mockImplementation(() => {});
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  resetActivitySidebarStoreForTests();
});

// --- scope gating (search.js:581-588) ---

test("with no focused session, only the 10 global commands are in scope", () => {
  const inScope = commandsInScope(buildPaletteContext());
  expect(inScope.every((c) => c.scope === "global")).toBe(true);
  expect(inScope).toHaveLength(10);
});

test("a live focused session exposes global + session (all 27 commands)", () => {
  focusSession("ref_a");
  seedModel("ref_a", { status: { type: "active" }, activeTurnId: "t1" });
  const inScope = commandsInScope(buildPaletteContext());
  expect(inScope).toHaveLength(27);
  expect(inScope.some((c) => c.id === "steer")).toBe(true);
  expect(inScope.some((c) => c.id === "project")).toBe(true);
});

// The kata-zshh ruling: an ended session keeps the whole registry. The hub
// advertises ChangeModel/Send/Compact/Clear/Shutdown/Goal/Rename for a cold
// exited thread (app_threadread.go's pastEntryThread) and resumes it behind
// the call, so the palette must not decide for it.
test("an ended focused session still lists every command; only the wire's own false flags disable one", () => {
  focusSession("ref_a");
  seedModel("ref_a", {
    status: { type: "ended" },
    // Exactly pastEntryThread's advertisement for a cold exited thread.
    capabilities: { ...CAPS, steer: false, interrupt: false, queue: false },
  });
  const inScope = commandsInScope(buildPaletteContext());
  expect(inScope).toHaveLength(27);
  const byId = new Map(inScope.map((c) => [c.id, c]));
  for (const id of ["model", "goal", "clear", "compact", "aside", "shutdown", "copy-id"]) {
    expect(byId.get(id)?.unavailableReason).toBeUndefined();
  }
  for (const id of ["steer", "interrupt", "queue", "drain-as-steer"]) {
    expect(byId.get(id)?.unavailableReason).toBe(UNAVAILABLE_REASON);
  }
});

// The mechanism assertion: flip ONLY the capability flag and the verdict
// flips with it, in both directions, with session liveness held constant.
// A test that merely asserted "/model appears on an ended session" would
// pass just as well against a status-based gate.
test("the wire capability flag, not session liveness, decides availability", () => {
  focusSession("ref_a");
  const reasonFor = (id: string) => commandsInScope(buildPaletteContext()).find((c) => c.id === id)?.unavailableReason;

  // Live and idle, but the wire says no: unavailable.
  seedModel("ref_a", { status: { type: "idle" }, capabilities: { ...CAPS, compact: false } });
  expect(reasonFor("compact")).toBe(UNAVAILABLE_REASON);

  // Ended, but the wire says yes: available.
  seedModel("ref_a", { status: { type: "ended" }, capabilities: { ...CAPS, compact: true } });
  expect(reasonFor("compact")).toBeUndefined();
});

test("a session command with no wire capability is never capability-gated", () => {
  focusSession("ref_a");
  // Every flag off. /reasoning-effort has no ThreadCapabilities field (the hub
  // gates it on nothing either - app_rpc.go's "No capability gate" comment),
  // so it must stay enabled while its capability-backed siblings do not.
  seedModel("ref_a", {
    status: { type: "ended" },
    capabilities: NO_CAPS,
  });
  const byId = new Map(commandsInScope(buildPaletteContext()).map((c) => [c.id, c]));
  expect(byId.get("reasoning-effort")?.unavailableReason).toBeUndefined();
  expect(byId.get("clear")?.unavailableReason).toBe(UNAVAILABLE_REASON);
});

test("an unhydrated focused session keeps every command listed and only Notes unavailable", () => {
  focusSession("ref_a");
  const inScope = commandsInScope(buildPaletteContext());
  expect(inScope).toHaveLength(27);
  expect(inScope.find((c) => c.id === "notes")?.unavailableReason).toBe(UNAVAILABLE_REASON);
  expect(inScope.filter((c) => c.id !== "notes").every((c) => c.unavailableReason === undefined)).toBe(true);
});

// 2026-08-14: filterCommands is the palette's OWN browsable list, and it is
// app-global only now - a plugin catalog entry is session-scoped
// (catalogCommands sets scope: "session"), so it never appears there, focused
// session or not. commandsInScope (the fuller resolver, still blending
// everything) is what sessionBuiltinCommands and this file's OTHER
// catalog-shaped tests below exercise; slashCommandInvocation itself is covered
// directly by slashCompletion.test.ts's mergeSlashCommands cases and
// Composer.test.tsx's own qualified-invocation test.
test("filterCommands never lists a plugin catalog entry, focused session or not", () => {
  useCommandCatalog.setState({
    commands: [{ name: "review", pluginName: "p", description: "plugin cmd", source: "plugin" }],
  });
  expect(filterCommands(buildPaletteContext(), "/rev").commands.some((c) => c.id === "review")).toBe(false);

  focusSession("ref_a");
  expect(filterCommands(buildPaletteContext(), "/rev").commands.some((c) => c.id === "review")).toBe(false);
});

test("catalog commands are absent from commandsInScope without a focused session", () => {
  useCommandCatalog.setState({
    commands: [{ name: "review", pluginName: "p", description: "plugin cmd", source: "plugin" }],
  });

  expect(commandsInScope(buildPaletteContext()).some((command) => command.id === "review")).toBe(false);
});

// --- sessionBuiltinCommands / sessionScopedHandoffMatch
// (2026-08-14, "the palette is where you go; the composer is where you act
// on this session" - decisions.md) ---

test("sessionBuiltinCommands is every session-scoped BUILT-IN, unavailableReason-resolved, never a plugin-catalog entry", () => {
  focusSession("ref_a");
  useCommandCatalog.setState({
    commands: [{ name: "review", pluginName: "p", description: "plugin cmd", source: "plugin" }],
  });
  seedModel("ref_a", { capabilities: { ...CAPS, compact: false } });

  const builtins = sessionBuiltinCommands(buildPaletteContext());
  expect(builtins.every((c) => c.scope === "session")).toBe(true);
  expect(builtins.some((c) => c.id === "review")).toBe(false); // the catalog entry never leaks in
  const ids = builtins.map((c) => c.id);
  expect(ids).toEqual(
    expect.arrayContaining([
      "compact",
      "interrupt",
      "clear",
      "aside",
      "shutdown",
      "model",
      "reasoning-effort",
      "steer",
      "queue",
      "goal",
      "drain-as-steer",
      "copy-id",
      "tasks",
      "status",
      "project",
    ]),
  );
  expect(builtins.find((c) => c.id === "compact")?.unavailableReason).toBe(UNAVAILABLE_REASON);
});

test("sessionScopedHandoffMatch matches a built-in id prefix, with or without a focused session", () => {
  expect(sessionScopedHandoffMatch("/go", [])).toBe(true); // prefixes "goal"
  expect(sessionScopedHandoffMatch("/goal fix the bug", [])).toBe(true); // args after the name still match on the first token
  expect(sessionScopedHandoffMatch("/zzz", [])).toBe(false);
  expect(sessionScopedHandoffMatch("/", [])).toBe(false); // empty first token: nothing to hand off yet
  expect(sessionScopedHandoffMatch("", [])).toBe(false);
});

test("sessionScopedHandoffMatch also matches a plugin catalog entry's name", () => {
  const catalog = [{ name: "review", description: "plugin cmd", source: "plugin" as const }];
  expect(sessionScopedHandoffMatch("/rev", catalog)).toBe(true);
  expect(sessionScopedHandoffMatch("/nomatch", catalog)).toBe(false);
});

test("sessionScopedHandoffMatch never matches an app-global command (those stay palette-native)", () => {
  expect(sessionScopedHandoffMatch("/settings", [])).toBe(false);
  expect(sessionScopedHandoffMatch("/theme", [])).toBe(false);
});

const handoffCatalog: CommandDescriptor[] = [{ name: "review", description: "plugin cmd", source: "plugin" }];
const qualifiedHandoffCatalog: CommandDescriptor[] = [
  { name: "custom-cmd", source: "plugin", pluginName: "test", description: "" },
  { name: "check", source: "plugin", pluginName: "home-tools", description: "" },
];
const handoffCases: Array<[string, string, CommandDescriptor[], boolean]> = [
  ["empty query", "", [], false],
  ["slash only", "/", [], false],
  ["whitespace only", "  ", [], false],
  ["built-in id prefix /clear", "/clear", [], true],
  ["built-in id prefix /cl", "/cl", [], true],
  ["built-in id prefix /go", "/go", [], true],
  ["built-in id with args", "/goal fix the bug", [], true],
  ["app-global /settings stays palette-native", "/settings", [], false],
  ["app-global /theme stays palette-native", "/theme", [], false],
  ["unknown command", "/zzz", [], false],
  ["plugin catalog name prefix", "/rev", handoffCatalog, true],
  ["plugin catalog unknown name", "/nomatch", handoffCatalog, false],
  ["catalog bare prefix", "/custom", qualifiedHandoffCatalog, true],
  ["catalog name prefix", "/custom-c", qualifiedHandoffCatalog, true],
  ["qualified catalog invocation", "/test:custom-cmd", qualifiedHandoffCatalog, true],
  ["qualified catalog invocation prefix", "/test:cus", qualifiedHandoffCatalog, true],
  ["qualified catalog invocation with args", "/test:custom-cmd arg1", qualifiedHandoffCatalog, true],
  ["bare path does not match a plugin namespace", "/home", qualifiedHandoffCatalog, false],
  ["unknown command with catalog", "/nonexistent", [], false],
];

test.each(handoffCases)("sessionScopedHandoffMatch %s", (_case, query, catalog, expected) => {
  expect(sessionScopedHandoffMatch(query, catalog)).toBe(expected);
});

// --- filterCommands (search.js:637-651) ---

test("filterCommands with an empty filter surfaces recents above, excluded from the main list", () => {
  localStorage.setItem(RECENT_COMMANDS_KEY, JSON.stringify(["settings"]));
  const { recent, commands } = filterCommands(buildPaletteContext(), "/");
  expect(recent.map((c) => c.id)).toEqual(["settings"]);
  expect(commands.map((c) => c.id)).not.toContain("settings");
});

test("filterCommands with a non-empty filter ranks by score and excludes non-matches", () => {
  const { recent, commands } = filterCommands(buildPaletteContext(), "/set");
  expect(recent).toEqual([]);
  expect(commands[0]?.id).toBe("settings"); // exact substring wins
  expect(commands.map((c) => c.id)).not.toContain("new"); // no subsequence match
});

// --- navigation (search.js:330-341) ---

test("/new navigates to the spawn route", () => {
  cmd("new").run?.(runContext());
  expect(window.location.pathname).toBe("/new");
});

test("/spawn navigates to /new with the URL-encoded prompt", () => {
  const c = cmd("spawn");
  if (c.args?.kind !== "free") throw new Error("expected free args");
  c.args.run(runContext(), "fix the bug");
  expect(window.location.pathname).toBe("/new");
  expect(window.location.search).toBe("?prompt=fix%20the%20bug");
});

test("/schedules navigates to the schedules route", () => {
  cmd("schedules").run?.(runContext());
  expect(window.location.pathname).toBe("/schedules");
});

// --- /theme: the hazard-#1 FIX (§4.4) ---

test("/theme applies the theme immediately via prefsStore.setTheme", () => {
  const c = cmd("theme");
  if (c.args?.kind !== "enum") throw new Error("expected enum args");
  expect(c.args.source(runContext())).toEqual([
    { id: "dark", label: "Dark" },
    { id: "light", label: "Light" },
  ]);
  c.args.run(runContext(), { id: "light", label: "Light" });
  expect(prefsStore.getState().theme).toBe("light");
  expect(document.documentElement.getAttribute("data-theme")).toBe("light");
});

// --- idle guards: blocked sentinel, no wire call (§2.5) ---

test("/steer is blocked with the floor's message and makes no wire call when there is no active turn", () => {
  const fake = connectFake();
  focusSession("ref_a");
  seedModel("ref_a", { status: { type: "idle" }, activeTurnId: undefined });
  const c = cmd("steer");
  if (c.args?.kind !== "free") throw new Error("expected free args");
  const result = c.args.run(runContext(), "go left");
  expect(isBlocked(result)).toBe(true);
  if (isBlocked(result)) expect(result.message).toBe("steer failed: no active turn");
  expect(fake.calls.some((call) => call.method === "turn/steer")).toBe(false);
});

test("/steer sends turn/steer when a turn is active", async () => {
  const fake = connectFake();
  fake.on("turn/steer", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, "thread_a"),
  }));
  focusSession("ref_a");
  seedModel("ref_a", { status: { type: "active" }, activeTurnId: "t1" });
  const c = cmd("steer");
  if (c.args?.kind !== "free") throw new Error("expected free args");
  await c.args.run(runContext(), "go left");
  await flushPendingTurnsProjectionForTests();
  const call = fake.calls.find((call) => call.method === "turn/steer");
  expect(call?.params).toMatchObject({ ref: "ref_a", input: [{ type: "text", text: "go left" }] });
});

test("/steer sends turn/steer while the session is active with no open turn row yet", async () => {
  const fake = connectFake();
  fake.on("turn/steer", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, "thread_a"),
  }));
  focusSession("ref_a");
  seedModel("ref_a", { status: { type: "active" }, activeTurnId: undefined });
  const c = cmd("steer");
  if (c.args?.kind !== "free") throw new Error("expected free args");
  await c.args.run(runContext(), "go left");
  await flushPendingTurnsProjectionForTests();
  expect(fake.calls.some((call) => call.method === "turn/steer")).toBe(true);
});

// The handler applies the same rule the menu does (Command.available, from
// submitRouting.ts sessionControls): a busy session on a harness that
// advertises no steer (or no queue) is refused here, never sent a request the
// daemon answers Unavailable.
test.each([
  ["steer", "turn/steer", { steer: false }, STEER_UNAVAILABLE],
  ["queue", "turn/queue", { queue: false }, QUEUE_UNAVAILABLE],
] as const)(
  "/%s on a busy session whose harness lacks the capability is blocked and sends nothing",
  (id, method, missing, reason) => {
    const fake = connectFake();
    focusSession("ref_a");
    seedModel("ref_a", { status: { type: "active" }, activeTurnId: "t1", capabilities: { ...CAPS, ...missing } });
    const c = cmd(id);
    if (c.args?.kind !== "free") throw new Error("expected free args");
    const result = c.args.run(runContext(), "go left");
    expect(isBlocked(result)).toBe(true);
    if (isBlocked(result)) expect(result.message).toBe(reason);
    expect(fake.calls.some((call) => call.method === method)).toBe(false);
  },
);

// /drain-as-steer carries the same per-action reason: the capability sentence
// on a busy session whose harness cannot steer, the status floor with nothing
// running and nothing parked.
test.each([
  ["active", 0, { steer: false }, STEER_UNAVAILABLE],
  ["idle", 0, {}, "drain failed: no active turn"],
  // Argless: with nothing queued there is nothing to drain, and the daemon
  // would refuse it after the fact ("queue is empty").
  ["active", 0, {}, QUEUE_EMPTY],
] as const)(
  "/drain-as-steer at %s with depth %d and %o is blocked with the shared reason",
  (statusType, depth, missing, message) => {
    const fake = connectFake();
    focusSession("ref_a");
    seedModel("ref_a", {
      status: { type: statusType },
      activeTurnId: statusType === "active" ? "t1" : undefined,
      capabilities: { ...CAPS, ...missing },
      queue: { revision: 0, depth },
    });
    const result = cmd("drain-as-steer").run?.(runContext());
    expect(isBlocked(result)).toBe(true);
    if (isBlocked(result)) expect(result.message).toBe(message);
    expect(fake.calls.some((call) => call.method === "turn/drainAsSteer")).toBe(false);
  },
);

// The hub advertises steer as harness support (it no longer folds the active
// status in), so an idle steering harness carries steer:true. The menu's
// available set must equal the handler's rule: /steer needs a running turn,
// /drain-as-steer a running turn or a queue a Stop parked (idle with depth >
// 0), the same sessionControls the composer and pending stack read.
test.each([
  ["idle", 0, UNAVAILABLE_REASON, UNAVAILABLE_REASON],
  ["idle", 1, UNAVAILABLE_REASON, undefined],
  ["active", 0, undefined, UNAVAILABLE_REASON],
  ["active", 1, undefined, undefined],
] as const)(
  "at status %s with queue depth %d the menu marks /steer %s and /drain-as-steer %s",
  (statusType, depth, steer, drain) => {
    focusSession("ref_a");
    seedModel("ref_a", {
      status: { type: statusType },
      activeTurnId: statusType === "active" ? "t1" : undefined,
      capabilities: CAPS,
      queue: { revision: 0, depth },
    });
    const byId = new Map(sessionBuiltinCommands(buildPaletteContext()).map((c) => [c.id, c]));
    expect(byId.get("steer")?.unavailableReason).toBe(steer);
    expect(byId.get("drain-as-steer")?.unavailableReason).toBe(drain);
  },
);

test("/queue and /drain-as-steer each block with their own no-active-turn message", () => {
  focusSession("ref_a");
  seedModel("ref_a", { status: { type: "idle" }, activeTurnId: undefined });
  const q = cmd("queue");
  if (q.args?.kind !== "free") throw new Error("expected free args");
  const queued = q.args.run(runContext(), "later");
  expect(isBlocked(queued)).toBe(true);
  if (isBlocked(queued)) expect(queued.message).toBe("queue failed: no active turn");
  const drained = cmd("drain-as-steer").run?.(runContext());
  expect(isBlocked(drained)).toBe(true);
  if (isBlocked(drained)) expect(drained.message).toBe("drain failed: no active turn");
});

// /interrupt carries its own rule too (available: stopAvailable, sessionControls'
// stop: an active status and the interrupt capability). It never reads
// activeTurnId: turn/interrupt names no turn (appwire v3), and the id is absent
// in states the wire really reaches -- a session holding queued work reports
// active with no turn running (kata vewa/5gdv), and the transcript clears it
// between the turn/completed and turn/started of an inline turn boundary.
test("/interrupt sends turn/interrupt for a working session whose turn has no name yet", async () => {
  const fake = connectFake();
  fake.on("turn/interrupt", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, "thread_a"),
  }));
  focusSession("ref_a");
  seedModel("ref_a", { status: { type: "active" }, activeTurnId: undefined });

  await cmd("interrupt").run?.(runContext());

  await flushPendingTurnsProjectionForTests();
  expect(fake.calls.find((call) => call.method === "turn/interrupt")?.params).toMatchObject({ ref: "ref_a" });
});

// --- /model: no client-side turn guess + provider/model split + toast ---

// The palette used to answer "is a turn in flight" itself and refuse. Only the
// daemon knows: it answers Conflict for a genuine mid-turn switch
// (server/appwire_thread_settings.go's handleAppThreadModelSet) and resumes a cold
// session for everyone else (app_model.go's setThreadModelWithResume).
test("/model sends thread/model/set even while a turn is in progress, letting the daemon rule", async () => {
  const fake = connectFake();
  fake.on("thread/model/set", () => ({}));
  focusSession("ref_a");
  seedModel("ref_a", { status: { type: "active" }, activeTurnId: "t1" });
  const c = cmd("model");
  if (c.args?.kind !== "enum") throw new Error("expected enum args");
  const result = c.args.run(runContext(), { id: "openai/gpt-5.5", label: "gpt-5.5" });
  expect(isBlocked(result)).toBe(false);
  await result;
  expect(fake.calls.some((call) => call.method === "thread/model/set")).toBe(true);
});

test("/model source lists models and run sets the split provider/model with a success toast", async () => {
  const fake = connectFake();
  fake.on("model/list", () => ({ data: [{ provider: "openai", model: "gpt-5.5" }] }));
  fake.on("thread/model/set", () => ({}));
  focusSession("ref_a");
  seedModel("ref_a", { status: { type: "idle" } });
  const c = cmd("model");
  if (c.args?.kind !== "enum") throw new Error("expected enum args");
  expect(await c.args.source(runContext())).toEqual([{ id: "openai/gpt-5.5", label: "gpt-5.5", hint: "openai" }]);
  await c.args.run(runContext(), { id: "openai/gpt-5.5", label: "gpt-5.5" });
  const call = fake.calls.find((call) => call.method === "thread/model/set");
  expect(call?.params).toMatchObject({ ref: "ref_a", modelProvider: "openai", model: "gpt-5.5" });
  expect(pushes).toContainEqual({ kind: "success", text: "Model: openai/gpt-5.5" });
});

// The palette and the mid-session picker consume the same rich model/list
// response, so a model with a human display name shows it here too.
test("/model source uses the model/list display names", async () => {
  const fake = connectFake();
  fake.on("model/list", () => ({ data: [{ provider: "openai", model: "gpt-5.5", displayName: "GPT-5.5" }] }));
  focusSession("ref_a");
  seedModel("ref_a", { status: { type: "idle" } });
  const c = cmd("model");
  if (c.args?.kind !== "enum") throw new Error("expected enum args");

  expect(await c.args.source(runContext())).toEqual([{ id: "openai/gpt-5.5", label: "GPT-5.5", hint: "openai" }]);

  fake.on("evener/host/request", ({ host, method }) => {
    if (host !== "studio" || method !== "model/list") throw new Error("Unexpected host request");
    return { data: [{ provider: "studio-only", model: "gpt-5.5", displayName: "Studio GPT" }] };
  });
  focusSession("studio:ref_a");
  seedModel("studio:ref_a", { status: { type: "idle" } });
  expect(await c.args.source(runContext())).toEqual([
    { id: "studio-only/gpt-5.5", label: "Studio GPT", hint: "studio-only" },
  ]);
});

test("splitModelId splits on the first slash so a model id with slashes survives", () => {
  expect(splitModelId("openai/gpt-5.5")).toEqual({ provider: "openai", model: "gpt-5.5" });
  expect(splitModelId("anthropic/claude-sonnet-4-5")).toEqual({ provider: "anthropic", model: "claude-sonnet-4-5" });
});

// --- /reasoning-effort: snapshot source + set + toast ---

test("/reasoning-effort source prefixes (default) and offers a ladder-listed 'none' as an explicit off; run sets the effort", async () => {
  const fake = connectFake();
  fake.on("thread/reasoning-effort/set", () => ({}));
  focusSession("ref_a");
  seedModel("ref_a", { supportsReasoning: true, reasoningEffortLevels: ["none", "low", "high"] });
  const c = cmd("reasoning-effort");
  if (c.args?.kind !== "enum") throw new Error("expected enum args");
  expect(c.args.source(runContext())).toEqual([
    { id: "", label: "(default)" },
    { id: "none", label: "none (off)" },
    { id: "low", label: "low" },
    { id: "high", label: "high" },
  ]);

  seedModel("ref_a", { supportsReasoning: true, reasoningEffortLevels: [] });
  const fallbackChoice = (await c.args.source(runContext())).find((item) => item.id === "high");
  if (!fallbackChoice) throw new Error("the session command did not offer high from the fallback ladder");
  await c.args.run(runContext(), fallbackChoice);
  expect(fake.calls.find((call) => call.method === "thread/reasoning-effort/set")?.params).toMatchObject({
    ref: "ref_a",
    reasoningEffort: "high",
  });
  expect(pushes).toContainEqual({ kind: "success", text: "Effort: high" });
});

test("/reasoning-effort offers zero options for a non-reasoning model", () => {
  focusSession("ref_a");
  const c = cmd("reasoning-effort");
  if (c.args?.kind !== "enum") throw new Error("expected enum args");
  expect(c.args.source(runContext())).toEqual([]);
  seedModel("ref_a", { supportsReasoning: false, reasoningEffortLevels: ["high"] });
  expect(c.args.source(runContext())).toEqual([]);
});

// --- fire-and-report session actions ---

test("/goal sets the trimmed objective through the threads store commit", async () => {
  const fake = connectFake();
  fake.on("goal/set", () => ({ started: true }));
  focusSession("ref_a");
  seedModel("ref_a");
  const c = cmd("goal");
  if (c.args?.kind !== "free") throw new Error("expected free args");
  await c.args.run(runContext(), "  ship it  ");
  expect(fake.calls.find((call) => call.method === "goal/set")?.params).toMatchObject({
    ref: "ref_a",
    objective: "ship it",
  });
  expect(threadsStore.getState().threads.get("ref_a")?.goal).toEqual({
    objective: "ship it",
    status: "active",
    iterations: 0,
  });
});

test("/shutdown shuts the session down and toasts success", async () => {
  const fake = connectFake();
  fake.on("thread/shutdown", () => ({}));
  focusSession("ref_a");
  seedModel("ref_a");
  await cmd("shutdown").run?.(runContext());
  expect(fake.calls.some((call) => call.method === "thread/shutdown")).toBe(true);
  expect(pushes).toContainEqual({ kind: "success", text: "Session shut down" });
});

test("/aside forks the session and opens the child as a new pane", async () => {
  const fake = connectFake();
  fake.on("thread/fork", (params) => {
    expect(params).toMatchObject({ ref: "ref_a", aside: true });
    return { thread: wireThread("local:child") };
  });
  focusSession("ref_a");
  seedModel("ref_a");
  await cmd("aside").run?.(runContext());
  expect(
    workspaceStore
      .getState()
      .panes.find((p) => p.type === "session" && JSON.stringify(p.params) === JSON.stringify({ ref: "local:child" })),
  ).toBeTruthy();
});

// --- /upgrade ---

test("/upgrade calls evener/upgrade and toasts success + restart message", async () => {
  const fake = connectFake();
  fake.on("evener/upgrade", () => ({
    release: "1.2.3",
    channel: "stable",
    url: "",
    archive: "",
    prefix: "",
    binDir: "",
    shareBinDir: "",
    installed: [],
    restartMessage: "restart your shell",
  }));
  await cmd("upgrade").run?.(runContext());
  expect(fake.calls.some((call) => call.method === "evener/upgrade")).toBe(true);
  expect(pushes).toContainEqual({ kind: "success", text: "Evener upgraded to stable" });
  expect(pushes).toContainEqual({ kind: "info", text: "restart your shell" });
});

// --- Go to next session needing you (UX fix) ------------------------------

test("next-needs-you is a global command", () => {
  expect(cmd("next-needs-you").scope).toBe("global");
});

test("next-needs-you delegates to the shell's one needs-you action", () => {
  const next = vi.fn();

  cmd("next-needs-you").run?.(runContext({ needsYou: { next } }));

  expect(next).toHaveBeenCalledTimes(1);
});

// --- /project, /copy-id, /tasks, /status ---

test("/project reveals the focused session in the rail via the seam", () => {
  focusSession("ref_a");
  seedModel("ref_a");
  cmd("project").run?.(runContext());
  expect(vi.mocked(revealSessionInRail)).toHaveBeenCalledWith("ref_a");
});

test("/find asks the focused session's conversation to open Find", () => {
  focusSession("ref_a");
  // The request is addressed to the focused session's own pane.
  const asked = renderHook(() => useFindRequest("ref_a", "p1"));
  const other = renderHook(() => useFindRequest("ref_a", "another-pane"));
  expect(asked.result.current).toBeUndefined();
  act(() => {
    cmd("find").run?.(runContext());
  });
  expect(asked.result.current).toBeDefined();
  expect(other.result.current).toBeUndefined();
  // Nothing is typed for the reader: the bar opens on whatever it held.
  expect(asked.result.current?.query).toBeUndefined();
  act(() => resetFindRequestsForTests());
});

test("/find from a companion pane brings up the session's conversation to show Find in", () => {
  // Only the tasks pane is open: no conversation is mounted to take the ask.
  workspaceStore.setState({
    panes: [{ id: "tasks", type: "sessionTasks", params: { ref: "ref_a" }, slot: "main" }],
    focusedPaneId: "tasks",
  });
  act(() => {
    cmd("find").run?.(runContext());
  });
  const conversation = workspaceStore.getState().panes.find((pane) => pane.type === "session");
  expect(conversation).toBeDefined();
  expect(workspaceStore.getState().focusedPaneId).toBe(conversation?.id);
  const asked = renderHook(() => useFindRequest("ref_a", conversation?.id ?? ""));
  expect(asked.result.current).toBeDefined();
  // The ask is for the pane just opened: another view of the same session
  // (a cascade column) must not take it first.
  const elsewhere = renderHook(() => useFindRequest("ref_a", "cascade-column"));
  expect(elsewhere.result.current).toBeUndefined();
  act(() => resetFindRequestsForTests());
});

test("/copy-id copies the session ref to the clipboard", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
  focusSession("ref_a");
  seedModel("ref_a");
  cmd("copy-id").run?.(runContext());
  await Promise.resolve();
  expect(writeText).toHaveBeenCalledWith("ref_a");
});

test("copyToClipboard prefers the async Clipboard API", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
  await copyToClipboard("hello");
  expect(writeText).toHaveBeenCalledWith("hello");
});

test("/tasks toggles its pane and /status opens About for the focused session", () => {
  focusSession("ref_a");
  seedModel("ref_a");

  cmd("tasks").run?.(runContext());
  cmd("status").run?.(runContext());
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "sessionTasks", params: { ref: "ref_a" } })]),
  );
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "about", ref: "ref_a" });
  expect(workspaceStore.getState().panes.some((p) => p.type === "sessionDetails")).toBe(false);
});

test("/tasks toggle-closes while repeated /status preserves About and a saved Details pane", () => {
  focusSession("ref_a");
  seedModel("ref_a");
  workspaceStore.getState().openPane("sessionTasks", { ref: "ref_a" });
  workspaceStore.getState().openPane("sessionDetails", { ref: "ref_a" });

  cmd("tasks").run?.(runContext());
  cmd("status").run?.(runContext());
  cmd("status").run?.(runContext());
  expect(workspaceStore.getState().panes.some((p) => p.type === "sessionTasks")).toBe(false);
  expect(workspaceStore.getState().panes.some((p) => p.type === "sessionDetails")).toBe(true);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "about", ref: "ref_a" });
});

test("/status is a session command findable by details and info", () => {
  expect(cmd("status").keywords).toEqual(["details", "info"]);
  expect(cmd("status").scope).toBe("session");
});

test("/status from an embedded cascade column keeps the cascade focused beside an ordinary pane", () => {
  // The composer inside an embedded column names its hosting pane, exactly
  // like the session menu's own Overview action: openFor's zoom branch must
  // keep the cascade focused instead of jumping to the ordinary pane for
  // the same conversation.
  workspaceStore.setState({
    panes: [
      {
        id: "zoom",
        type: "sessionZoom",
        params: { ref: "remote:leaf", source: { type: "session", params: { ref: "remote:root" } }, edges: [] },
        slot: "main",
      },
      { id: "pane-leaf", type: "session", params: { ref: "remote:leaf" }, slot: "secondary" },
    ],
    focusedPaneId: "zoom",
  });
  cmd("status").run?.(runContext({ sessionRef: "remote:leaf", sessionPaneId: "zoom", onPage: "session" }));
  expect(workspaceStore.getState().focusedPaneId).toBe("zoom");
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "about", ref: "remote:leaf" });
  expect(activitySidebarStore.getState().explicitScopeRef).toBeNull();
});

test("/notes toggles the top notes panel and requests focus", () => {
  focusSession("ref_a");
  seedModel("ref_a");

  cmd("notes").run?.(runContext());
  expect(topNotesStore.getState().isExpanded("ref_a")).toBe(true);
  expect(topNotesStore.getState().hasPendingFocus("ref_a")).toBe(true);

  cmd("notes").run?.(runContext());
  expect(topNotesStore.getState().isExpanded("ref_a")).toBe(false);
});

test("/notes focuses or opens the session pane, not just the notes state", () => {
  // Only a details pane is mounted: the session pane itself is not open, so
  // a notes-state change alone would look like a no-op.
  workspaceStore.setState({
    panes: [{ id: "pd1", type: "sessionDetails", params: { ref: "ref_a" }, slot: "main" }],
    focusedPaneId: "pd1",
  });
  seedModel("ref_a");

  cmd("notes").run?.(runContext());

  const session = workspaceStore
    .getState()
    .panes.find((p) => p.type === "session" && (p.params as { ref?: string }).ref === "ref_a");
  expect(session).toBeDefined();
  expect(workspaceStore.getState().focusedPaneId).toBe(session?.id);
  expect(topNotesStore.getState().isExpanded("ref_a")).toBe(true);
});

test("/notes expands in an addressed cascade column without opening another pane", () => {
  // A focused cascade column already hosts the conversation, so its notes bar
  // is already on screen: expanding notes there must not open (or focus) a
  // second pane for the same conversation, which would pull the user off the
  // inspector they were working in.
  workspaceStore.setState({
    panes: [{ id: "zoom", type: "sessionZoom", params: { ref: "ref_a" }, slot: "main" }],
    focusedPaneId: "zoom",
  });
  seedModel("ref_a");

  cmd("notes").run?.(runContext());

  expect(topNotesStore.getState().isExpanded("ref_a")).toBe(true);
  expect(topNotesStore.getState().hasPendingFocus("ref_a")).toBe(true);
  // Addressed to the column the command ran from, so an ordinary pane showing
  // the same conversation cannot serve it first.
  expect(topNotesStore.getState().pendingFocus.get("ref_a")?.paneId).toBe("zoom");
  expect(workspaceStore.getState().focusedPaneId).toBe("zoom");
  expect(workspaceStore.getState().panes).toHaveLength(1);
});

test("/notes closing from a companion pane leaves the session pane unfocused", () => {
  focusSession("ref_a");
  seedModel("ref_a");
  cmd("notes").run?.(runContext()); // opens

  // Move focus to a details pane for the same session; notes stay expanded.
  workspaceStore.setState({
    panes: [
      { id: "p1", type: "session", params: { ref: "ref_a" }, slot: "main" },
      { id: "pd1", type: "sessionDetails", params: { ref: "ref_a" }, slot: "secondary" },
    ],
    focusedPaneId: "pd1",
  });

  cmd("notes").run?.(runContext()); // closes

  expect(topNotesStore.getState().isExpanded("ref_a")).toBe(false);
  // Closing must not yank focus to the session pane the user already left.
  expect(workspaceStore.getState().focusedPaneId).toBe("pd1");
});

// FIX 2 (real-user report): a user hunting for the keyboard shortcut legend
// tried "?" and searched "shortcut" in the palette and never found it - the
// "help" command's own keywords didn't cover "hotkey", one of the terms a
// user reasonably reaches for.
test('the keyboard-shortcuts command is findable by keyword "hotkey"', () => {
  expect(cmd("help").keywords).toContain("hotkey");
});

test("mobile /tasks toggles its pane and /status opens About", () => {
  window.matchMedia = vi.fn(() => ({
    matches: true,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
  })) as unknown as typeof window.matchMedia;
  focusSession("ref_a");
  seedModel("ref_a");

  cmd("tasks").run?.(runContext());
  cmd("status").run?.(runContext());
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "sessionTasks", params: { ref: "ref_a" } })]),
  );
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "about", ref: "ref_a" });
  expect(workspaceStore.getState().panes.some((p) => p.type === "sessionDetails")).toBe(false);
});

// --- copyToClipboard ---

test("copyToClipboard uses navigator.clipboard.writeText when available", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal("navigator", { clipboard: { writeText } });
  await copyToClipboard("test text");
  expect(writeText).toHaveBeenCalledExactlyOnceWith("test text");
  expect(document.querySelector("textarea")).toBeNull();
});

test("copyToClipboard falls back to execCommand when clipboard API rejects", async () => {
  const writeText = vi.fn().mockRejectedValue(new Error("not allowed"));
  const execCommand = vi.fn().mockImplementation(() => {
    expect(document.querySelector("textarea")?.value).toBe("fallback text");
    return true;
  });
  // jsdom already has document.execCommand, but we need to control it
  vi.stubGlobal("navigator", { clipboard: { writeText } });
  const originalExecCommand = document.execCommand;
  document.execCommand = execCommand;
  try {
    await copyToClipboard("fallback text");
    expect(writeText).toHaveBeenCalledExactlyOnceWith("fallback text");
    expect(execCommand).toHaveBeenCalledExactlyOnceWith("copy");
    expect(document.querySelector("textarea")).toBeNull();
  } finally {
    document.execCommand = originalExecCommand;
  }
});

test("copyToClipboard uses execCommand fallback when clipboard API is unavailable", async () => {
  const execCommand = vi.fn().mockImplementation(() => {
    expect(document.querySelector("textarea")?.value).toBe("fallback text");
    return true;
  });
  vi.stubGlobal("navigator", {});
  const originalExecCommand = document.execCommand;
  document.execCommand = execCommand;
  try {
    await copyToClipboard("fallback text");
    expect(execCommand).toHaveBeenCalledExactlyOnceWith("copy");
    expect(document.querySelector("textarea")).toBeNull();
  } finally {
    document.execCommand = originalExecCommand;
  }
});

test("copyToClipboard rejects when execCommand returns false", async () => {
  const execCommand = vi.fn().mockReturnValue(false);
  vi.stubGlobal("navigator", {});
  const originalExecCommand = document.execCommand;
  document.execCommand = execCommand;
  try {
    await expect(copyToClipboard("text")).rejects.toThrow("execCommand copy returned false");
    expect(document.querySelector("textarea")).toBeNull();
  } finally {
    document.execCommand = originalExecCommand;
  }
});

// --- rememberableId ---

test("rememberableId returns empty string for stayOpen command", () => {
  const cmd: Command = { id: "search", title: "Search", scope: "global", stayOpen: true, hint: "", keywords: [] };
  expect(rememberableId(cmd)).toBe("");
});

test("rememberableId returns the id for non-stayOpen command", () => {
  const cmd: Command = { id: "upgrade", title: "Upgrade", scope: "global", hint: "", keywords: [] };
  expect(rememberableId(cmd)).toBe("upgrade");
});

// --- slashCommandInvocation ---

test("slashCommandInvocation returns qualified path for plugin command", () => {
  const cmd: Pick<CommandDescriptor, "name" | "source" | "pluginName"> = {
    name: "test",
    source: "plugin",
    pluginName: "myplugin",
  };
  expect(slashCommandInvocation(cmd)).toBe("/myplugin:test");
});

test("slashCommandInvocation returns bare path for non-plugin command", () => {
  const cmd: Pick<CommandDescriptor, "name" | "source" | "pluginName"> = {
    name: "test",
    source: "user",
    pluginName: undefined,
  };
  expect(slashCommandInvocation(cmd)).toBe("/test");
});

test("slashCommandInvocation returns bare path for plugin command without pluginName", () => {
  const cmd: Pick<CommandDescriptor, "name" | "source" | "pluginName"> = {
    name: "test",
    source: "plugin",
    pluginName: undefined,
  };
  expect(slashCommandInvocation(cmd)).toBe("/test");
});

// --- sessionScopedHandoffMatch ---

test("sessionScopedHandoffMatch returns false for empty query", () => {
  expect(sessionScopedHandoffMatch("", [])).toBe(false);
  expect(sessionScopedHandoffMatch("/", [])).toBe(false);
  expect(sessionScopedHandoffMatch("  ", [])).toBe(false);
});

test("sessionScopedHandoffMatch returns true when first token matches a builtin command id", () => {
  // "clear" is a builtin session command
  expect(sessionScopedHandoffMatch("/clear", [])).toBe(true);
  expect(sessionScopedHandoffMatch("/cl", [])).toBe(true);
});

test("sessionScopedHandoffMatch returns true when first token matches a catalog command name or qualified /plugin:name invocation", () => {
  const catalog: CommandDescriptor[] = [
    { name: "custom-cmd", source: "plugin", pluginName: "test", description: "" },
    { name: "check", source: "plugin", pluginName: "home-tools", description: "" },
  ];
  expect(sessionScopedHandoffMatch("/custom", catalog)).toBe(true);
  expect(sessionScopedHandoffMatch("/custom-c", catalog)).toBe(true);
  expect(sessionScopedHandoffMatch("/test:custom-cmd", catalog)).toBe(true);
  expect(sessionScopedHandoffMatch("/test:cus", catalog)).toBe(true);
  expect(sessionScopedHandoffMatch("/test:custom-cmd arg1", catalog)).toBe(true);
  // A bare path without ":" does not match a plugin's namespace prefix.
  expect(sessionScopedHandoffMatch("/home", catalog)).toBe(false);
});

test("sessionScopedHandoffMatch returns false when no command matches", () => {
  expect(sessionScopedHandoffMatch("/nonexistent", [])).toBe(false);
});

// --- visibleCatalogCommands ---

const CATALOG: CommandDescriptor[] = [
  { name: "review", source: "plugin", pluginName: "enabled" },
  { name: "review", source: "plugin", pluginName: "excluded" },
  { name: "status", source: "builtin" },
  { name: "whoami", source: "user" },
];

test("visibleCatalogCommands keeps the global catalog when there is no active session", () => {
  expect(visibleCatalogCommands(CATALOG, undefined)).toEqual(CATALOG);
});

test("visibleCatalogCommands filters plugin commands to loaded names and preserves duplicates and globals", () => {
  expect(visibleCatalogCommands(CATALOG, new Set(["enabled"]))).toEqual([CATALOG[0], CATALOG[2], CATALOG[3]]);
});

test("visibleCatalogCommands fails closed for unavailable diagnostics", () => {
  expect(visibleCatalogCommands(CATALOG, null)).toEqual([CATALOG[2], CATALOG[3]]);
});

test("visibleCatalogCommands excludes plugin commands for an explicit empty inventory while keeping built-ins", () => {
  expect(visibleCatalogCommands(CATALOG, new Set())).toEqual([CATALOG[2], CATALOG[3]]);
});

test("visibleCatalogCommands does not mutate the command catalog or its command descriptors", () => {
  const input = CATALOG.map((command) => ({ ...command }));
  const before = input.map((command) => ({ ...command }));

  visibleCatalogCommands(input, new Set(["enabled"]));

  expect(input).toEqual(before);
});
