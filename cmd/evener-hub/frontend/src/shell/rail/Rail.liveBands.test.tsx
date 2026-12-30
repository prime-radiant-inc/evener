import type {
  NavigationInvalidationTarget,
  NavigationManifest,
  NavigationProjectSummary,
  NavigationSessionSummary,
  SessionActivity,
} from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, manifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { navigationInvalidatedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactElement } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import "../../panes/session";
import { installMobileViewport } from "../../panes/session/testing/mobileViewport";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { initNavigation, navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { resetPrefsStoreForTests } from "../../stores/prefs";
import { sessionReadProgress } from "../../stores/readProgress";
import { resetThreadsStoreForTests } from "../../stores/threads";
import { resetToastStoreForTests } from "../../widgets/toast/store";
import { toastKinds } from "../../widgets/toast/toastTestUtils";
import { hoverForTooltip } from "../../widgets/tooltip/tooltipTestUtils";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "../activitybar/activitySidebarStore";
import { ClientProvider } from "../clientContext";
import { NeedsYouProvider } from "../NeedsYouProvider";
import { sessionSummary } from "../needsYouTestUtils";
import { MOBILE_QUERY, resetMobileViewportForTests, TABLET_QUERY } from "../useIsMobile";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { liveBandRefs, railLiveBands } from "./liveBands";
import { Rail, type RailProps } from "./Rail";

beforeEach(() => {
  localStorage.clear();
  sessionReadProgress.reset();
  resetNavigationStoreForTests();
  resetPrefsStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
  resetActivitySidebarStoreForTests();
  resetToastStoreForTests();
});

afterEach(() => {
  cleanup();
  resetNavigationStoreForTests();
  resetConnectionStoreForTests();
});

function session(id: string, overrides: Partial<NavigationSessionSummary> = {}): NavigationSessionSummary {
  return sessionSummary({
    ref: `local:${id}`,
    session_id: id,
    title: `Session ${id}`,
    project: "",
    ...overrides,
  });
}

// Only the hub boundary is scripted: the Live and needs-you sections it
// answers with. Decoding, the store, the band split and the rows are the
// production code. `hub` is mutable so a test can move a session and announce
// it the way the hub does.
// A needs-you section served page by page, offset -> rows and what the hub
// said was left after them. `fail` scripts that page's read to be refused by
// the hub, the way an RPC error arrives. Absent, every section answers one
// page with nothing remaining.
type NeedsYouPage = { sessions: NavigationSessionSummary[]; remaining: number; fail?: boolean };
type NeedsYouPages = ReadonlyMap<number, NeedsYouPage>;
// A project's and a pin section's rows, served from the same hub copy the
// bands read, so one session can appear under every placement at once.
type ProjectFixture = { summary: NavigationProjectSummary; sessions: NavigationSessionSummary[] };
type PinSectionFixture = { id: string; name: string; sessions: NavigationSessionSummary[] };
// Every resource kind this harness waits to settle: the manifest's sections,
// and the catalogs, projects and pin sections a placement fixture adds.
const TRACKED_RESOURCES: ReadonlySet<string> = new Set(["section", "catalog", "project", "pin_catalog", "pin_section"]);
async function mountRail(
  initial: {
    live: NavigationSessionSummary[];
    needsYou?: NavigationSessionSummary[];
    sources?: NavigationManifest["sources"];
    project?: ProjectFixture;
    pinSection?: PinSectionFixture;
    /** The hub's evener/activity/read answer for the refs its working rows
     * ask about: absent means the hub answers with no entry for any ref it
     * is asked about, the way a hub answers for a ref it no longer holds. */
    activity?: SessionActivity[];
  },
  props: RailProps = {},
  // The phone renders the rail inside the Sessions drawer, itself a modal.
  frame: (rail: ReactElement) => ReactElement = (rail) => rail,
  needsYouPages?: NeedsYouPages,
) {
  const hub = { live: initial.live, needsYou: initial.needsYou ?? [] };
  const project = initial.project;
  const pinSection = initial.pinSection;
  let revision = 1;
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    let data: unknown;
    if (params.resource === "manifest") {
      data = manifest({
        revision,
        sources: initial.sources ?? [{ id: "local", label: "This host", kind: "local", online: true }],
        sections: {
          live: { count: hub.live.length },
          needs_you: {
            count: needsYouPages
              ? [...needsYouPages.values()].reduce((total, page) => total + page.sessions.length, 0)
              : hub.needsYou.length,
          },
          pin_sections: { count: pinSection ? 1 : 0 },
        },
        catalogs: {
          projects: { count: project ? 1 : 0 },
          archived_projects: { count: 0 },
          test_runs: { count: 0 },
        },
      });
    } else if (params.resource === "section") {
      const page = params.section === "needs_you" ? needsYouPages?.get(params.offset ?? 0) : undefined;
      if (page?.fail) throw new Error("the hub refused the page");
      data = page
        ? { sessions: page.sessions, remaining: page.remaining }
        : { sessions: params.section === "live" ? hub.live : hub.needsYou, remaining: 0 };
    } else if (params.resource === "catalog") {
      data = { projects: project ? [project.summary] : [], remaining: 0 };
    } else if (params.resource === "project" && project) {
      data = {
        key: project.summary.key,
        current: { sessions: project.sessions, remaining: 0 },
        recent: { sessions: [], remaining: 0 },
        archived: { sessions: [], remaining: 0 },
        truncated: false,
      };
    } else if (params.resource === "pin_catalog") {
      data = {
        pin_sections: pinSection
          ? [{ id: pinSection.id, name: pinSection.name, count: pinSection.sessions.length }]
          : [],
        remaining: 0,
      };
    } else if (params.resource === "pin_section" && pinSection && params.sectionId === pinSection.id) {
      data = { sessions: pinSection.sessions, remaining: 0 };
    } else {
      throw new Error(`Unexpected live-bands resource: ${params.resource}`);
    }
    return wireSnapshot(params, data, `"bands-${revision}"`, revision);
  });
  await client.connect();
  // The rail's rows read the hub through the connection store, wired the
  // way the shell and the repo's own test utilities wire a client into it.
  connectionStore.getState().connect(client);
  client.on("evener/activity/read", () => ({ sessions: initial.activity ?? [] }));
  await act(async () => initNavigation(client, capability()));
  const view = render(
    <ClientProvider client={client}>
      <NeedsYouProvider>{frame(<Rail {...props} />)}</NeedsYouProvider>
    </ClientProvider>,
  );
  const settled = async () => {
    await waitFor(() => {
      const state = navigationStore.getState();
      expect(state.manifest?.loadedRevision).toBe(revision);
      // A section, catalog or project the manifest counts empty is never read
      // at all, and a paged one holds more than its first page: every loaded
      // page counts.
      for (const resource of state.resources.values()) {
        if (!TRACKED_RESOURCES.has(resource.key.kind)) continue;
        expect(resource.loadedRevision).toBe(revision);
        expect(resource.loading).toBe(false);
      }
    });
  };
  const announce = async () => {
    const targets: NavigationInvalidationTarget[] = [
      { kind: "manifest", revision },
      { kind: "section", section: "live", revision },
      { kind: "section", section: "needs_you", revision },
    ];
    if (project) {
      targets.push(
        { kind: "catalog", catalog: "projects", revision },
        { kind: "project", projectKey: project.summary.key, revision },
      );
    }
    if (pinSection) {
      targets.push({ kind: "pin_catalog", revision }, { kind: "pin_section", sectionId: pinSection.id, revision });
    }
    await act(async () => {
      revision++;
      client.emitNotification(
        navigationInvalidatedNotification({
          generationId: "generation_test",
          sequence: revision - 1,
          targets,
        }),
      );
    });
    await settled();
  };
  // A dropped socket. `whileDown` runs with the client disconnected, which is
  // where the hub can move on unseen; the reconnect that follows carries the
  // hub's newer sequence, so the store re-reads every page it already holds
  // and the rows must show what the hub says now, not what the client kept.
  const dropConnection = async (whileDown: () => void = () => {}) => {
    await act(async () => {
      client.emitStateChange("reconnecting");
    });
    whileDown();
    revision++;
    await act(async () => {
      client.emitReady({
        serverInfo: { name: "fake", version: "1" },
        protocolVersion: "evener-appwire-v6",
        sourceId: "fake",
        features: {} as never,
        // The hub's newest sequence, one behind the revision it stamps - the
        // same pair announce() emits, so a reconnect looks like any other
        // forward move of the hub's counter.
        navigation: { version: 1, generationId: "generation_test", sequence: revision - 1, readVersions: [3] },
      });
    });
    await settled();
  };
  await settled();
  return { hub, announce, dropConnection, view };
}

function band(name: "needsYou" | "working" | "waiting" | "idle"): HTMLElement | null {
  const header = document.querySelector<HTMLElement>(`[data-testid="rail-row-band"][data-band="${name}"]`);
  return header?.closest<HTMLElement>('[role="treeitem"]') ?? null;
}
// The Tree widget renders a branch's rows in a group that follows its
// treeitem, so a band's rows are the refs inside that group.
function rowsOf(name: "needsYou" | "working" | "waiting" | "idle"): string[] {
  const group = band(name)?.nextElementSibling;
  return group?.getAttribute("role") === "group" ? refsIn(group) : [];
}
function refsIn(root: ParentNode): string[] {
  return [...root.querySelectorAll<HTMLElement>("[data-session-ref]")].map((row) => row.dataset.sessionRef ?? "");
}
function rowFor(ref: string): HTMLElement {
  const row = document.querySelector<HTMLElement>(`[data-session-ref="${ref}"]`);
  if (!row) throw new Error(`${ref} has not rendered`);
  return row;
}
// One session renders in every placement the rail composes, so a ref can name
// several rows at once.
function rowsFor(ref: string): HTMLElement[] {
  return [...document.querySelectorAll<HTMLElement>(`[data-session-ref="${ref}"]`)];
}
// A row's second line and the words it reaches the reader with.
function whyFor(ref: string): HTMLElement {
  return within(rowFor(ref)).getByTestId("rail-row-why-text");
}
function whyText(ref: string): string | null {
  return whyFor(ref).textContent;
}
function bandNames(): string[] {
  return [...document.querySelectorAll<HTMLElement>('[data-testid="rail-row-band"]')].map(
    (header) => header.dataset.band ?? "",
  );
}
// The overflow row a band holds stands for rows beyond it, not for one of
// them, so it sits inside the band's own group: folding the band hides it
// with the rows it speaks for.
function overflowInBand(name: "needsYou" | "working" | "waiting" | "idle"): HTMLElement | null {
  const group = band(name)?.nextElementSibling;
  if (group?.getAttribute("role") !== "group") return null;
  return group.querySelector<HTMLElement>('[data-testid="rail-row-overflow"]');
}
function bandCount(name: "needsYou" | "working" | "waiting" | "idle"): string | null {
  const header = band(name);
  return header ? within(header).getByTestId("rail-row-band-count").textContent : null;
}

const fleet = () => ({
  live: [
    session("failed", { state: "errored" }),
    session("asking", { state: "awaiting", ask_pending: true }),
    session("working", { state: "active" }),
    session("building", { state: "active", running_job_command: "make test" }),
    session("waking", { state: "idle", wake_pending: true }),
    session("idle"),
  ],
  // The hub's needs-you section also holds a session Live's loaded page
  // does not.
  needsYou: [session("approving", { state: "active", approval_pending: true })],
});

test("Live reads top to bottom as who needs you, who is working, who is waiting, and who is resting", async () => {
  const { hub } = await mountRail(fleet());
  expect(bandNames()).toEqual(["needsYou", "working", "waiting", "idle"]);
  expect([...rowsOf("needsYou")].sort()).toEqual(["local:approving", "local:asking", "local:failed"]);
  expect(rowsOf("needsYou")[0]).toBe("local:failed");
  expect(rowsOf("working")).toEqual(["local:working", "local:building"]);
  expect(rowsOf("waiting")).toEqual(["local:waking"]);
  expect(rowsOf("idle")).toEqual(["local:idle"]);
  // The keyboard's Live order is the order on screen.
  expect(liveBandRefs(railLiveBands(hub.live, hub.needsYou))).toEqual(refsIn(document));
});

test("every Live row keeps its status second line, naming its attention or work where it has one", async () => {
  await mountRail(fleet());
  const why = (ref: string) => within(rowFor(ref)).queryByTestId("rail-row-why-text");
  // The band reads at a steady two-line rhythm: no Live row collapses to one line.
  for (const ref of refsIn(document)) {
    expect(why(ref)?.textContent).toBeTruthy();
  }
  for (const ref of ["local:asking", "local:approving", "local:working"]) {
    expect(within(rowFor(ref)).queryByTestId("rail-row-signal")).toBeNull();
  }
  expect(
    within(whyFor("local:failed").closest('[data-testid="rail-row-status"]') as HTMLElement).getByTestId(
      "rail-row-signal",
    ),
  ).toBeTruthy();
  expect(why("local:failed")?.dataset.hue).toBe("danger");
  expect(why("local:asking")?.dataset.hue).toBe("attention");
  expect(why("local:approving")?.dataset.hue).toBe("attention");
  expect(why("local:asking")?.textContent).not.toBe(why("local:approving")?.textContent);
  // Working: what it is running, when it is running something nameable.
  expect(why("local:building")?.dataset.whyKind).toBe("job");
  // A row with nothing more to say still says its state word.
  expect(why("local:working")?.dataset.whyKind).toBe("state");
  expect(why("local:idle")?.dataset.whyKind).toBe("state");
});

test("a working row's second line names the intent the hub's activity read reports", async () => {
  const intent = "Reading the board's row tests.";
  await mountRail({
    ...fleet(),
    activity: [{ ref: "local:working", minutes: [0], runningSubagents: 0, latestIntent: intent }],
  });
  await waitFor(() => expect(whyFor("local:working").dataset.whyKind).toBe("intent"));
  expect(whyText("local:working")).toBe(intent);
});

test("a rest that will wake waits in its own band after the running turn, saying what will wake it", async () => {
  await mountRail({
    live: [
      session("building", { state: "idle", running_job_count: 1, running_job_command: "make test" }),
      session("turn", { state: "active" }),
      session("agents", { state: "idle", subagents: { running: 2, failed: 0, done: 0 } }),
      session("watched", { state: "idle", armed_watch_count: 2, watch_count: 2 }),
      session("flagged", { state: "idle", wake_pending: true }),
      session("dead", { state: "idle" }),
    ],
  });
  // The mid-turn row leads Working; the waking rests follow it in their own
  // band, each with the line that says what stands ready to wake it. Idle
  // keeps only the dead rest.
  expect(rowsOf("working")).toEqual(["local:turn"]);
  expect(rowsOf("waiting")).toEqual(["local:agents", "local:building", "local:flagged", "local:watched"]);
  expect(rowsOf("idle")).toEqual(["local:dead"]);
  expect(whyFor("local:agents").dataset.whyKind).toBe("subagents");
  expect(whyFor("local:building").dataset.whyKind).toBe("job");
  expect(whyFor("local:watched").dataset.whyKind).toBe("watches");
  expect(whyFor("local:flagged").dataset.whyKind).toBe("state");
  expect(whyFor("local:dead").dataset.whyKind).toBe("state");
  expect(whyFor("local:dead").textContent).not.toBe(whyFor("local:flagged").textContent);
  // Running children are work in flight on the row's behalf: it draws the
  // working signal. A rest only a job or a watch will wake draws none.
  const signal = (ref: string) =>
    within(rowFor(ref)).queryByTestId("rail-row-signal")?.querySelector("[data-state]")?.getAttribute("data-state");
  expect(signal("local:agents")).toBe("working");
  expect(signal("local:building")).toBeUndefined();
  expect(signal("local:watched")).toBeUndefined();
});

test("a waiting rest renders in its own band between Working and Idle, counted", async () => {
  await mountRail({
    live: [
      session("turn", { state: "active" }),
      session("watch", { state: "idle", wake_pending: true }),
      session("dead", { state: "idle" }),
    ],
  });
  expect(bandNames()).toEqual(["working", "waiting", "idle"]);
  expect(rowsOf("waiting")).toEqual(["local:watch"]);
  expect(rowsOf("idle")).toEqual(["local:dead"]);
  expect(bandCount("waiting")).toBe("1");
});

test("a Live population with no waiting rows renders no Waiting band", async () => {
  await mountRail({ live: [session("turn", { state: "active" }), session("dead", { state: "idle" })] });
  expect(bandNames()).toEqual(["working", "idle"]);
});

test("a Live population with only waiting rows renders its Waiting band and count", async () => {
  await mountRail({ live: [session("watch", { state: "idle", wake_pending: true })] });
  expect(bandNames()).toEqual(["waiting"]);
  expect(rowsOf("waiting")).toEqual(["local:watch"]);
  expect(bandCount("waiting")).toBe("1");
});

// The same Live rows at either width: a question with usable words, one whose
// wire text is blank, and a pending row that carries no question at all.
const ASKED = "Cut the release from main or the stable branch?";
function questionSessions(): NavigationSessionSummary[] {
  return [
    session("asked", { state: "awaiting", ask_pending: true, question: { text: ASKED, count: 2 } }),
    session("blank", { state: "awaiting", ask_pending: true, question: { text: " \n ", count: 1 } }),
    session("unnamed", { state: "awaiting", ask_pending: true }),
  ];
}

test("a pending question's row shows the question text on phone and desktop", async () => {
  const restoreViewport = installMobileViewport();
  const phone = await mountRail({ live: questionSessions() });
  try {
    expect(whyText("local:asked")).toBe(ASKED);
    // Blank text is no usable question: both fall back to the shared word.
    expect(whyText("local:blank")).toBe(whyText("local:unnamed"));
    expect(whyText("local:blank")).not.toBe("");
    // The word names the attention; a printed question is a sentence.
    expect(whyFor("local:blank").dataset.hue).toBe("attention");
    expect(whyFor("local:asked").dataset.hue).toBeUndefined();
  } finally {
    phone.view.unmount();
    restoreViewport();
    resetMobileViewportForTests();
  }
  await mountRail({ live: questionSessions() });
  expect(whyText("local:asked")).toBe(ASKED);
  expect(whyText("local:blank")).toBe(whyText("local:unnamed"));
  expect(whyFor("local:blank").dataset.hue).toBe("attention");
  expect(whyFor("local:asked").dataset.hue).toBeUndefined();
});

test.each([
  { layout: "phone", queries: [MOBILE_QUERY], choice: null, flat: true },
  { layout: "tablet", queries: [MOBILE_QUERY, TABLET_QUERY], choice: null, flat: true },
  { layout: "desktop", queries: [TABLET_QUERY], choice: null, flat: false },
  { layout: "phone", queries: [MOBILE_QUERY], choice: "compact", flat: false },
  { layout: "desktop", queries: [TABLET_QUERY], choice: "flat", flat: true },
])("the row's reading target follows its appearance ($layout, $choice)", async ({ layout, queries, choice, flat }) => {
  const restore = installMobileViewport(queries);
  try {
    if (choice !== null) {
      localStorage.setItem(`evener.prefs.sessionListStyle.${layout}`, choice);
      resetPrefsStoreForTests();
    }
    const project = "Release engineering";
    const updated_at = new Date(Date.now() - 60_000).toISOString();
    const remote = { id: "buildbox", label: "Build box", kind: "appwire", online: true } as const;
    const asked = session("asked", {
      ref: "buildbox:asked",
      host_id: remote.id,
      state: "awaiting",
      ask_pending: true,
      question: { text: ASKED, count: 2 },
      project,
      updated_at,
    });
    const quiet = session("quiet", { updated_at });
    // A finished session outside Live: the flat drawer reserves the same
    // status line for it, so it keeps the same steady rhythm too.
    const resting = session("resting", { project: "Maintenance", live: false, updated_at });
    await mountRail({
      live: [asked, quiet],
      sources: [{ id: "local", label: "This host", kind: "local", online: true }, remote],
      project: {
        summary: { key: "maintenance", name: "Maintenance", session_count: 1, default_expanded: true },
        sessions: [resting],
      },
    });
    for (const entry of [asked, quiet, resting]) {
      const row = within(rowFor(entry.ref));
      const target = within(row.getByTestId("rail-row-title"));
      // Live rows always use the three-line reading target, even where the
      // rest of the rail is compact; only a non-Live row stays compact.
      const threeLine = flat || entry !== resting;
      expect(row.getAllByTestId("rail-row-time")).toHaveLength(1);
      expect(target.queryByTestId("rail-row-time") !== null).toBe(threeLine);
      expect(target.queryByText(project) !== null).toBe(threeLine && entry === asked);
      expect(target.queryByText(ASKED) !== null).toBe(entry === asked);
      if (threeLine) {
        const status = target.getByTestId("rail-row-status");
        const inStatus = within(status);
        // Every three-line session row keeps a status word rather than a blank line.
        expect(inStatus.getByTestId("rail-row-why-text").dataset.whyKind).toBe(entry === asked ? "reason" : "state");
        if (entry === asked) {
          // Hosts stay beside the age. Compact Live rows move their
          // project beside the intent without repeating either label.
          const host = target.getByTestId("rail-row-why-host");
          expect(host.textContent).toBe(remote.label);
          expect(inStatus.queryByTestId("rail-row-why-host")).toBeNull();
          expect(target.getAllByText(project)).toHaveLength(1);
          expect(inStatus.queryByText(project) !== null).toBe(!flat);
        }
      }
    }
  } finally {
    cleanup();
    restore();
    resetMobileViewportForTests();
  }
});

test("a working row names its running job's intent, falling back to the command", async () => {
  await mountRail({
    live: [
      session("stated", {
        state: "active",
        running_job_count: 1,
        running_job_command: "go test ./agent/...",
        running_job_intent: "Checking the rail's row tests.",
      }),
      session("unstated", { state: "active", running_job_count: 1, running_job_command: "make test" }),
    ],
  });
  const why = (ref: string) => within(rowFor(ref)).queryByTestId("rail-row-why-text");
  expect(why("local:stated")?.textContent).toBe("Checking the rail's row tests.");
  expect(why("local:stated")?.dataset.whyKind).toBe("job");
  // A job that stated no intent still names the work, so an older daemon and a
  // model that omitted the argument both keep a useful row.
  expect(why("local:unstated")?.textContent).toContain("make test");
  expect(why("local:unstated")?.dataset.whyKind).toBe("job");
});

test("a session that starts needing you moves to Needs you, and back out when it is answered", async () => {
  const { hub, announce } = await mountRail({ live: [session("a", { state: "active" }), session("b")] });
  expect(bandNames()).toEqual(["working", "idle"]);

  hub.live = [session("a", { state: "awaiting", ask_pending: true }), session("b")];
  hub.needsYou = [hub.live[0] as NavigationSessionSummary];
  await announce();
  await waitFor(() => expect(bandNames()).toEqual(["needsYou", "idle"]));
  expect(rowsOf("needsYou")).toEqual(["local:a"]);

  hub.live = [session("a", { state: "active" }), session("b")];
  hub.needsYou = [];
  await announce();
  await waitFor(() => expect(bandNames()).toEqual(["working", "idle"]));
  expect(rowsOf("working")).toEqual(["local:a"]);
});

test("folding a band hides its rows, leaves the others alone, and survives a remount", async () => {
  const { view } = await mountRail(fleet());
  const header = document.querySelector<HTMLElement>('[data-testid="rail-row-band"][data-band="idle"]');
  if (!header) throw new Error("no Idle band");
  fireEvent.click(within(header).getByTestId("rail-chevron"));
  expect(band("idle")?.getAttribute("aria-expanded")).toBe("false");
  expect(document.querySelector('[data-session-ref="local:idle"]')).toBeNull();
  expect(rowsOf("working")).toEqual(["local:working", "local:building"]);
  view.unmount();
  await mountRail(fleet());
  expect(band("idle")?.getAttribute("aria-expanded")).toBe("false");
  expect(document.querySelector('[data-session-ref="local:idle"]')).toBeNull();
});

test("revealing a session inside a folded band opens the band", async () => {
  const first = await mountRail(fleet());
  for (const name of ["idle", "waiting"] as const) {
    const header = document.querySelector<HTMLElement>(`[data-testid="rail-row-band"][data-band="${name}"]`);
    if (!header) throw new Error(`no ${name} band`);
    fireEvent.click(within(header).getByTestId("rail-chevron"));
  }
  first.view.unmount();

  const scrolled = vi.fn();
  const original = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollIntoView");
  Object.defineProperty(HTMLElement.prototype, "scrollIntoView", {
    configurable: true,
    writable: true,
    value: scrolled,
  });
  try {
    for (const [ref, name] of [
      ["local:idle", "idle"],
      ["local:waking", "waiting"],
    ] as const) {
      scrolled.mockClear();
      const consumed = vi.fn();
      const mounted = await mountRail(fleet(), { revealTarget: ref, onRevealConsumed: consumed });
      await waitFor(() => expect(consumed).toHaveBeenCalled());
      expect(band(name)?.getAttribute("aria-expanded")).toBe("true");
      expect(rowFor(ref)).toBeTruthy();
      expect(scrolled).toHaveBeenCalled();
      mounted.view.unmount();
    }
  } finally {
    if (original) Object.defineProperty(HTMLElement.prototype, "scrollIntoView", original);
    else delete (HTMLElement.prototype as { scrollIntoView?: unknown }).scrollIntoView;
  }
});

test("a rename in progress survives its session changing band, and the row moves once the dialog closes", async () => {
  const { hub, announce } = await mountRail({ live: [session("a", { state: "active", rename: true }), session("b")] });
  fireEvent.click(within(rowFor("local:a")).getByRole("button", { name: /Actions for/ }));
  fireEvent.click(screen.getByRole("menuitem", { name: "Rename" }));
  const draft = () => screen.getByRole("textbox") as HTMLInputElement;
  fireEvent.change(draft(), { target: { value: "Half-typed name" } });

  // The turn ends on a question while the dialog is open.
  hub.live = [session("a", { state: "awaiting", ask_pending: true, rename: true }), session("b")];
  hub.needsYou = [hub.live[0] as NavigationSessionSummary];
  await announce();
  await waitFor(() => expect(within(rowFor("local:a")).queryByTestId("rail-row-why-text")).toBeTruthy());
  expect(draft().value).toBe("Half-typed name");
  expect(rowsOf("working")).toEqual(["local:a"]);

  fireEvent.keyDown(draft(), { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await waitFor(() => expect(rowsOf("needsYou")).toEqual(["local:a"]));
});

test("inside the phone's Sessions drawer, itself a modal, a session that starts needing you still moves", async () => {
  const { hub, announce } = await mountRail({ live: [session("a", { state: "active" }), session("b")] }, {}, (rail) => (
    <div role="dialog" aria-modal="true" aria-label="Sessions">
      {rail}
    </div>
  ));
  hub.live = [session("a", { state: "awaiting", ask_pending: true }), session("b")];
  hub.needsYou = [hub.live[0] as NavigationSessionSummary];
  await announce();
  await waitFor(() => expect(rowsOf("needsYou")).toEqual(["local:a"]));
});

test.each([
  {
    label: "needs-you",
    band: "needsYou" as const,
    live: [] as NavigationSessionSummary[],
    needsYou: [session("only", { state: "awaiting", ask_pending: true, rename: true })],
  },
  {
    label: "waiting",
    band: "waiting" as const,
    live: [session("only", { state: "idle", wake_pending: true, rename: true })],
    needsYou: [] as NavigationSessionSummary[],
  },
])("a rename survives its only $label row leaving the sections mid-edit", async ({ band, live, needsYou }) => {
  const { hub, announce } = await mountRail({ live, needsYou });
  expect(rowsOf(band)).toEqual(["local:only"]);
  fireEvent.click(within(rowFor("local:only")).getByRole("button", { name: /Actions for/ }));
  fireEvent.click(screen.getByRole("menuitem", { name: "Rename" }));
  const draft = () => screen.getByRole("textbox") as HTMLInputElement;
  fireEvent.change(draft(), { target: { value: "Half-typed name" } });

  // Answered elsewhere: the section empties before anything else has loaded.
  hub.live = [];
  hub.needsYou = [];
  await announce();
  expect(draft().value).toBe("Half-typed name");
  expect(rowsOf(band)).toEqual(["local:only"]);
});

// The hub caps a section's page at 50 rows and reports the rest as
// `remaining` (hubcore's maxSidebarSessionsPerTier). With Live's loaded pages
// not also supplying those rows, the band's own first page is all the reader
// sees unless the band offers the rest - which it does with the same quiet
// "+N older" row every other capped list on the rail uses.
const needsYouAsking = (id: string, overrides: Partial<NavigationSessionSummary> = {}) =>
  session(id, { state: "awaiting", ask_pending: true, ...overrides });

test("Needs you offers the sessions its own first page left behind", async () => {
  await mountRail(
    { live: [] },
    {},
    (rail) => rail,
    new Map([
      [0, { sessions: [needsYouAsking("a1"), needsYouAsking("a2")], remaining: 40 }],
      [2, { sessions: [needsYouAsking("a3")], remaining: 39 }],
    ]),
  );
  expect(rowsOf("needsYou")).toEqual(["local:a1", "local:a2"]);
  // The count is the rows the band shows, and the overflow row speaks for the
  // rest without counting itself as one of them.
  expect(bandCount("needsYou")).toBe("2");
  // The row itself sits in the band's group; its count and page descriptor are
  // asserted on the node in liveBands.test.ts, not read back off this copy.
  expect(overflowInBand("needsYou")).not.toBeNull();
  // No other band gains an overflow row: this one is Needs you's own.
  expect(bandNames()).toEqual(["needsYou"]);
});

test("a needs-you row from a later page stays in the band across a refresh and a reconnect", async () => {
  const pages: Map<number, NeedsYouPage> = new Map([
    [0, { sessions: [needsYouAsking("a1"), needsYouAsking("a2")], remaining: 2 }],
    [2, { sessions: [needsYouAsking("a3"), needsYouAsking("a4")], remaining: 0 }],
  ]);
  const { announce, dropConnection } = await mountRail({ live: [] }, {}, (rail) => rail, pages);
  const pageRow = () => overflowInBand("needsYou");
  // The row the reader would activate to see the rest of the tier.
  expect(pageRow()).not.toBeNull();

  // A refused read leaves the list as it was and says so through the rail's
  // one overflow toast: the navigation store resolves with the failure on the
  // resource instead of rejecting, so the row has to check it. Tested here
  // because only the rendered row proves its own wiring.
  pages.set(2, { sessions: [], remaining: 2, fail: true });
  fireEvent.click(pageRow() as HTMLElement);
  await act(async () => undefined);
  expect(toastKinds()).toEqual(["error"]);
  expect(rowsOf("needsYou")).toEqual(["local:a1", "local:a2"]);
  // The row is still there, holding the same page: another activation retries.
  expect(pageRow()).not.toBeNull();

  // The hub recovers; activating the same row again loads page two.
  pages.set(2, { sessions: [needsYouAsking("a3"), needsYouAsking("a4")], remaining: 0 });
  fireEvent.click(pageRow() as HTMLElement);
  await act(async () => undefined);
  expect(rowsOf("needsYou")).toEqual(["local:a1", "local:a2", "local:a3", "local:a4"]);
  // Loaded to the end, the row that stood for the rest is gone.
  expect(pageRow()).toBeNull();
  expect(bandCount("needsYou")).toBe("4");

  // A page-two row changes class elsewhere: the band keeps it, now as failed,
  // which the band's own order puts first.
  pages.set(2, { sessions: [needsYouAsking("a3", { state: "errored" }), needsYouAsking("a4")], remaining: 0 });
  await announce();
  expect([...rowsOf("needsYou")].sort()).toEqual(["local:a1", "local:a2", "local:a3", "local:a4"]);
  expect(within(rowFor("local:a3")).getByTestId("rail-row-why-text").dataset.hue).toBe("danger");

  // The socket drops, and the page-two row changes again while the client is
  // away. A reconnect re-reads every page the reader had loaded, so the fresh
  // state must arrive - the row is not merely the cached copy, and it is not
  // dropped back to page one.
  await dropConnection(() => {
    pages.set(2, { sessions: [needsYouAsking("a3"), needsYouAsking("a4", { state: "errored" })], remaining: 0 });
  });
  expect([...rowsOf("needsYou")].sort()).toEqual(["local:a1", "local:a2", "local:a3", "local:a4"]);
  expect(within(rowFor("local:a4")).getByTestId("rail-row-why-text").dataset.hue).toBe("danger");
  // a3 is still a needs-you row for its own reason, but it is no longer the
  // failed one: the danger hue moved to a4 with the hub's fresh copy.
  expect(within(rowFor("local:a3")).getByTestId("rail-row-why-text").dataset.hue).not.toBe("danger");
  expect(pageRow()).toBeNull();
});

test("an unread session marks its row, and reading it clears the mark without leaving Needs you", async () => {
  const unreadTurn = "2026-11-22T04:00:00.000Z";
  const readTurn = "2026-11-22T03:00:00.000Z";
  // The same unread session reaches the reader in every placement the rail
  // composes: the Live band, a project's children and a pin section. One
  // shared rule must mark all three, or a placement has its own idea of unread.
  const newSession = session("new", {
    state: "awaiting",
    ask_pending: true,
    turn_ended_at: unreadTurn,
    unseen: true,
  });
  const readSession = session("read", { state: "awaiting", ask_pending: true, turn_ended_at: readTurn });
  const project = {
    summary: { key: "p1", name: "Pinned project", session_count: 1, default_expanded: true },
    sessions: [newSession],
  };
  const pinSection = { id: "pins", name: "Pinned", sessions: [newSession] };
  const { hub, announce } = await mountRail({ live: [newSession, readSession], project, pinSection });

  // Two sessions that need a person; only one has a reply the browser has not read.
  const titlesFor = (ref: string) => rowsFor(ref).map((row) => within(row).getByTestId("rail-row-title"));
  const unreadFlags = (ref: string) => titlesFor(ref).map((title) => title.hasAttribute("data-unread"));
  await waitFor(() => expect(rowsFor("local:new")).toHaveLength(3));
  expect(unreadFlags("local:new")).toEqual([true, true, true]);
  expect(titlesFor("local:read")[0]?.hasAttribute("data-unread")).toBe(false);

  // Opening the session records its read mark at once, before the hub's rows
  // catch up. The needs-you band does not move: reading is not answering.
  const unread = hub.live[0];
  if (unread === undefined || unread.turn_ended_at === undefined) throw new Error("fixture row lost its turn end");
  const seenThrough = Date.parse(unread.turn_ended_at);
  act(() => sessionReadProgress.markRead(unread, seenThrough));
  await waitFor(() => expect(unreadFlags("local:new")).toEqual([false, false, false]));
  expect(rowsOf("needsYou")).toContain("local:new");

  // The hub's next build carries the mark, and every placement keeps reading
  // the cleared state once the fresh copies land.
  hub.live[0] = { ...unread, unseen: false };
  project.sessions[0] = hub.live[0];
  pinSection.sessions[0] = hub.live[0];
  await announce();
  expect(rowsFor("local:new")).toHaveLength(3);
  expect(unreadFlags("local:new")).toEqual([false, false, false]);
  expect(rowsOf("needsYou")).toContain("local:new");
});

test("parent status recovers through navigation updates without losing failed-child access", async () => {
  let parent = session("parent", {
    title: "Parent work",
    subagents: { running: 1, failed: 1, done: 0 },
  });
  let revision = 1;
  const client = new FakeClient("ready");
  // Only the hub boundary is scripted. Decoding, reconciliation, selectors,
  // row projection, menus and workspace navigation are the production code.
  client.on("evener/navigation/read", (params) => {
    let data: unknown;
    if (params.resource === "manifest") {
      data = manifest({
        revision,
        sources: [{ id: "local", label: "This host", kind: "local", online: true }],
        sections: { live: { count: 1 }, needs_you: { count: parent.ask_pending ? 1 : 0 }, pin_sections: { count: 0 } },
      });
    } else if (params.resource === "section") {
      data = { sessions: params.section === "live" || parent.ask_pending ? [parent] : [], remaining: 0 };
    } else if (params.resource === "catalog") {
      data = { projects: [], remaining: 0 };
    } else if (params.resource === "pin_catalog") {
      data = { pin_sections: [], remaining: 0 };
    } else {
      throw new Error(`Unexpected status-journey resource: ${params.resource}`);
    }
    return wireSnapshot(params, data, `"status-${revision}"`, revision);
  });
  const initialize = { ...(await client.connect()), navigation: capability() };
  await act(async () => initNavigation(client, capability()));
  render(
    <ClientProvider client={client}>
      <Rail />
    </ClientProvider>,
  );

  const row = () => {
    const found = document.querySelector<HTMLElement>('[data-session-ref="local:parent"]');
    if (!found) throw new Error("Parent work has not rendered");
    return found;
  };
  const status = async (state: "question" | "idle") => {
    await waitFor(() => {
      const rendered = within(row());
      expect(row().dataset.liveState).toBe(state);
      expect(rendered.queryByTestId("rail-row-signal")).toBeNull();
      if (state === "question") expect(rendered.getByTestId("rail-row-why-text").dataset.hue).toBe("attention");
      expect(rendered.queryByRole("img", { name: "Failed" })).toBeNull();
    });
  };
  // A rest waiting on running children has work in flight on its behalf: it
  // draws the working signal, its why line naming what will wake it.
  const waitingRest = async (kind: string) => {
    await waitFor(() => {
      const rendered = within(row());
      const signal = rendered.getByTestId("rail-row-signal").querySelector("[data-state]");
      expect(signal?.getAttribute("data-state")).toBe("working");
      expect(rendered.getByTestId("rail-row-why-text").dataset.whyKind).toBe(kind);
      expect(rendered.queryByRole("img", { name: "Failed" })).toBeNull();
    });
  };
  const settled = async () => {
    await waitFor(() => {
      for (const section of ["live", "needs_you"] as const) {
        const resource = navigationStore
          .getState()
          .resources.get(keyID({ kind: "section", section, offset: 0, limit: 50 }));
        if (section === "needs_you" && !parent.ask_pending && !resource) continue;
        expect(resource?.loadedRevision).toBe(revision);
        expect(resource?.loading).toBe(false);
        expect(resource?.error).toBeNull();
      }
    });
  };
  const update = async (change: Partial<NavigationSessionSummary>) => {
    await act(async () => {
      parent = { ...parent, ...change };
      revision++;
      client.emitNotification(
        navigationInvalidatedNotification({
          generationId: "generation_test",
          sequence: revision - 1,
          targets: [
            { kind: "manifest", revision },
            { kind: "section", section: "live", revision },
            { kind: "section", section: "needs_you", revision },
          ],
        }),
      );
    });
    await settled();
  };

  await settled();
  await waitingRest("subagents");
  await update({ state: "awaiting", ask_pending: true });
  await status("question");
  await update({ state: "idle", ask_pending: false });
  await waitingRest("subagents");
  await update({ subagents: { running: 0, failed: 1, done: 1 } });
  await status("idle");

  // An explicit refresh and a reconnect preserve the settled quiet status.
  await update({});
  await status("idle");
  await act(async () => {
    client.emitStateChange("reconnecting");
    revision++;
    client.emitReady({ ...initialize, navigation: { ...capability(), sequence: revision - 1 } });
  });
  await settled();
  await status("idle");

  const panel = hoverForTooltip(within(row()).getByTestId("rail-row-title"));
  expect(within(panel).getByTestId("session-progress-subagents").textContent?.match(/\d+/g)).toEqual(["2"]);
  fireEvent.click(within(row()).getByRole("button", { name: "Actions for Parent work" }));
  fireEvent.click(screen.getByRole("menuitem", { name: "Overview" }));
  await waitFor(() => {
    expect(activitySidebarStore.getState().open).toBe(true);
    expect(activitySidebarStore.getState().ref).toBe("local:parent");
    expect(activitySidebarStore.getState().tab).toBe("about");
  });
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "session", params: { ref: "local:parent" } })]),
  );
});
