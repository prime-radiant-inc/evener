import { APPWIRE_PROTOCOL_VERSION } from "@evener/appwire-client";
// Browser-verification harness for the desktop shell's page height.
//
// The bug it exists to find: the rail (sidebar) tree's FULL expanded height
// sets the document's height, so a tree taller than the viewport grows the
// whole page and leaves dead space below the shell - even though the rail's
// own .body is supposed to be the scroll container. jsdom cannot see this
// (it evaluates no cascade and reports zero for every box - kata tzqz), so
// the only honest reproduction is a real browser measuring real boxes.
//
// Renders the REAL AppShell (rail + DockRegion + chrome) against a FakeClient
// advertising a navigation capability, with AppWire navigation reads scripted
// to a tree far taller than any viewport. window.measureShell() returns the
// document's scroll size beside the viewport, the rail body scroll metrics,
// and the boxes (if any) whose bottoms escape the viewport - which is the
// answer the fix has to be aimed at.

import type { NavigationReadBase, NavigationReadParams, NavigationReadResponse, Task } from "@evener/appwire-client";
import { buildWatchRows, hydrateThread } from "@evener/appwire-client";
import {
  navigationOwnedContainerKey,
  navigationRootContainerKey,
  navigationViewScope,
  type ResourceKey,
} from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { navigationInvalidatedNotification } from "@evener/appwire-client/testing/notifications";
import { createRoot } from "react-dom/client";
import { TasksPanelBody } from "../panes/session/chrome/TasksPanel";
import { RepoLocation } from "../panes/session/composer/RepoLocation";
import activityStyles from "../shell/activitybar/activitybar.module.css";
import { AgentRow, JobRow, WatchRow } from "../shell/activitybar/activityRows";
import { activitySidebarStore } from "../shell/activitybar/activitySidebarStore";
import { ClientProvider } from "../shell/clientContext";
import railStyles from "../shell/rail/Rail.module.css";
import railRowStyles from "../shell/rail/RailRow.module.css";
import { RailRenderObserver } from "../shell/rail/railRenderObserver";
import { StatusBar } from "../shell/statusbar/StatusBar";
import { workspaceStore } from "../shell/workspace";
import { type FontSizePref, prefsStore, type SessionListStylePref, type ThemePref } from "../stores/prefs";
import {
  activityContext,
  activityDelegate,
  activityDetailsThread,
  activityJob,
  activitySummary,
  activityThread,
  activityWatch,
} from "../stores/sessionActivityTestUtils";
import buttonStyles from "../widgets/button/button.module.css";
import { PaneScaffold } from "../widgets/panescaffold";
import { harnessRoot, mountHarness } from "./mountHarness";

window.addEventListener("error", (event) => {
  const target = window as typeof window & { __shellGuardErrors?: string[] };
  target.__shellGuardErrors = [...(target.__shellGuardErrors ?? []), event.error?.stack ?? event.message];
});
window.addEventListener("unhandledrejection", (event) => {
  const target = window as typeof window & { __shellGuardErrors?: string[] };
  target.__shellGuardErrors = [...(target.__shellGuardErrors ?? []), event.reason?.stack ?? String(event.reason)];
});

// 12 projects x 10 sessions, every project expanded by default: ~130 tree
// rows, several times taller than the 900px viewport the guard measures at.
const PROJECT_COUNT = 12;
const SESSION_COUNT = 10;
const projectSummaries = Array.from({ length: PROJECT_COUNT }, (_, p) => {
  const key = `p${p}`;
  const name = `project-${p}`;
  return {
    key,
    name,
    working_dir: `/home/user/${name}`,
    default_expanded: true,
    session_count: SESSION_COUNT,
  };
});
const NAVIGATION_MANIFEST = {
  generation_id: "shellguard-generation",
  revision: 1,
  sources: [],
  attentionSummary: { needsYou: 0, error: 0, working: 0 },
  sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
  catalogs: { projects: { count: PROJECT_COUNT }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
};
const PANE_FOOTER_FIXTURES = [
  {
    key: "one",
    ref: "local:p0-s0",
    cwd: "/home/user/project-one/worktrees/feature-one",
  },
  {
    key: "two",
    ref: "local:p1-s0",
    cwd: "/home/user/project-two/worktrees/feature-two",
  },
];
const EXPECTED_PANE_ACTIVITY_TABS = ["agents", "jobs", "watches", "tasks"] as const;
const EXPECTED_PANE_ACTIVITY_CONTROLS = EXPECTED_PANE_ACTIVITY_TABS.length;
const CROWDED_ACTIVITY_COUNTS = { known: true, total: 100, active: 100, failed: 0, completed: 0 };
const OVERVIEW_CHILD = "local:overview-child";
const ROW_PADDING_REF = "local:row-padding";
const ROW_TIME_NOW = Date.parse("2026-10-05T00:00:00Z");

function overviewActivityContext(ref: string) {
  return {
    ...activityContext(ref),
    ...(ref === OVERVIEW_CHILD
      ? { rootRef: "local:p0-s0", ancestors: [{ ref: "local:p0-s0", sessionId: "p0-s0", title: "Overview parent" }] }
      : {}),
  };
}

let changedTitle = "project-0 session 0";
let mutationRevision = 1;
const renderCounts = new Map<string, number>();
let shellClient: FakeClient | null = null;
let visibleRowIDs: string[] = [];
let changedObserverRowID: string | null = null;

function sessionValue(projectKey: string, projectName: string, index: number) {
  if (projectKey === "p0" && index === 2) {
    return {
      ref: `local:${projectKey}-s${index}`,
      host_id: "local",
      session_id: `${projectKey}-s${index}`,
      title:
        "Investigate landscape phone hover card layout so long saved session titles stay completely readable on hold",
      project: projectName,
      state: "active",
      kind: "session",
      live: true,
      branch: "feature/dense-short-viewport",
      updated_at: new Date().toISOString(),
      running_job_count: 1,
      running_job_intent: "横向きスマートフォンの狭い表示領域で背景ジョブとコンテキスト使用量の集計確認中。".repeat(5),
      watch_count: 2,
      armed_watch_count: 1,
      subagents: { running: 5, failed: 3, done: 113 },
      tasks: {
        total: 7,
        done: 3,
        current_id: 4,
        current: "Verify short viewport hover card bounds on dense hydrated sessions",
      },
      children: [],
    };
  }
  // An unread title below the fold exercises the scroll boundary with its
  // screen-reader label mounted, even before anyone scrolls the rail.
  const unread = projectKey === "p5" && index === 0;
  return {
    ref: `local:${projectKey}-s${index}`,
    host_id: "local",
    session_id: `${projectKey}-s${index}`,
    title: projectKey === "p0" && index === 0 ? changedTitle : `${projectName} session ${index}`,
    project: projectName,
    state: "idle",
    kind: "session",
    live: unread,
    ...(unread && { unseen: true, turn_ended_at: "2026-10-04T23:55:00Z" }),
    tasks: { total: 100, done: 100 },
    children: [],
  };
}

function snapshot(metadata: unknown, entities: unknown[], containers: unknown[]) {
  return { metadata, entities, containers };
}

async function navigationEntityKey(key: ResourceKey, kind: string, logicalIdentity: string): Promise<string> {
  const source = new TextEncoder().encode(`${kind}\0${logicalIdentity}`);
  const digest = await crypto.subtle.digest("SHA-256", source);
  const hex = [...new Uint8Array(digest)].map((byte) => byte.toString(16).padStart(2, "0")).join("");
  return `${navigationViewScope(key)}/entity/${hex}`;
}

function effectiveLimit(key: ResourceKey): number {
  if (!("limit" in key)) return 0;
  const maximum = key.kind === "pin_catalog" || key.kind === "catalog" ? 100 : 50;
  return key.limit === 0 || key.limit > maximum ? maximum : key.limit;
}

function resourceKey(params: NavigationReadParams): ResourceKey {
  const offset = params.offset ?? 0;
  const limit = params.limit ?? 0;
  switch (params.resource) {
    case "manifest":
      return { kind: "manifest" };
    case "section":
      if (params.section !== "live" && params.section !== "needs_you")
        throw new Error("section navigation read requires section");
      return { kind: "section", section: params.section, offset, limit };
    case "pin_catalog":
      return { kind: "pin_catalog", offset, limit };
    case "pin_section":
      if (!params.sectionId) throw new Error("pin-section navigation read requires sectionId");
      return { kind: "pin_section", sectionId: params.sectionId, offset, limit };
    case "catalog":
      if (params.catalog !== "projects" && params.catalog !== "archived_projects" && params.catalog !== "test_runs")
        throw new Error("catalog navigation read requires catalog");
      return { kind: "catalog", catalog: params.catalog, offset, limit };
    case "project":
      if (!params.projectKey) throw new Error("project navigation read requires projectKey");
      return { kind: "project", projectKey: params.projectKey };
    case "project_page":
      if (!params.projectKey || (params.tier !== "current" && params.tier !== "recent" && params.tier !== "archived"))
        throw new Error("project-page navigation read requires projectKey and tier");
      return { kind: "project_page", projectKey: params.projectKey, tier: params.tier, offset, limit };
    case "location":
      if (!params.ref) throw new Error("location navigation read requires ref");
      return { kind: "location", ref: params.ref };
    default:
      throw new Error(`unsupported navigation resource: ${params.resource}`);
  }
}

async function sessionSnapshot(key: Extract<ResourceKey, { kind: "project" }>, projectName: string) {
  const projectEntityKey = await navigationEntityKey(key, "project", key.projectKey);
  const entities = await Promise.all(
    Array.from({ length: SESSION_COUNT }, async (_, index) => ({
      key: await navigationEntityKey(key, "session", `local:${key.projectKey}-s${index}`),
      kind: "session",
      value: sessionValue(key.projectKey, projectName, index),
    })),
  );
  return snapshot(
    {
      generation_id: "shellguard-generation",
      revision: mutationRevision,
      key: key.projectKey,
      current_remaining: 0,
      recent_remaining: 0,
      archived_remaining: 0,
      truncated: false,
    },
    [{ key: projectEntityKey, kind: "project", value: { key: key.projectKey } }, ...entities],
    [
      {
        key: navigationOwnedContainerKey(projectEntityKey, "current"),
        owner: { kind: "entity", entityKey: projectEntityKey, slot: "current" },
        children: entities.map((entity) => entity.key),
      },
      {
        key: navigationOwnedContainerKey(projectEntityKey, "recent"),
        owner: { kind: "entity", entityKey: projectEntityKey, slot: "recent" },
        children: [],
      },
      {
        key: navigationOwnedContainerKey(projectEntityKey, "archived"),
        owner: { kind: "entity", entityKey: projectEntityKey, slot: "archived" },
        children: [],
      },
      ...entities.map((entity) => ({
        key: navigationOwnedContainerKey(entity.key, "children"),
        owner: { kind: "entity", entityKey: entity.key, slot: "children" },
        children: [],
      })),
    ],
  );
}

async function catalogSnapshot(key: Extract<ResourceKey, { kind: "catalog" }>) {
  const projects = key.catalog === "projects" ? projectSummaries : [];
  const entities = await Promise.all(
    projects.map(async (project) => ({
      key: await navigationEntityKey(key, "project", project.key),
      kind: "project",
      value: project,
    })),
  );
  return snapshot(
    {
      generation_id: "shellguard-generation",
      revision: mutationRevision,
      offset: key.offset,
      limit: effectiveLimit(key),
      remaining: 0,
    },
    entities,
    [
      {
        key: navigationRootContainerKey(key, "projects"),
        owner: { kind: "resource_root", slot: "projects" },
        children: entities.map((entity) => entity.key),
      },
    ],
  );
}

function emptySnapshot(key: ResourceKey) {
  let metadata: Record<string, unknown>;
  let slot: string;
  switch (key.kind) {
    case "section":
    case "pin_section":
      metadata = {
        generation_id: "shellguard-generation",
        revision: mutationRevision,
        offset: key.offset,
        limit: effectiveLimit(key),
        remaining: 0,
        truncated: false,
      };
      slot = "sessions";
      break;
    case "pin_catalog":
      metadata = {
        generation_id: "shellguard-generation",
        revision: mutationRevision,
        offset: key.offset,
        limit: effectiveLimit(key),
        remaining: 0,
      };
      slot = "pin_sections";
      break;
    case "project_page":
      metadata = {
        generation_id: "shellguard-generation",
        revision: mutationRevision,
        key: key.projectKey,
        tier: key.tier,
        offset: key.offset,
        limit: effectiveLimit(key),
        remaining: 0,
        truncated: false,
      };
      slot = "sessions";
      break;
    case "location":
      // The overview child is a real nested session in the world this guard
      // walks; every other ref stands alone as before.
      metadata = {
        generation_id: "shellguard-generation",
        revision: mutationRevision,
        ref: key.ref,
        top_level_ref: key.ref === OVERVIEW_CHILD ? "local:p0-s0" : key.ref,
        top_level: key.ref !== OVERVIEW_CHILD,
      };
      slot = "session";
      break;
    default:
      throw new Error(`shellguard has no empty snapshot for ${key.kind}`);
  }
  return snapshot(
    metadata,
    [],
    [
      {
        key: navigationRootContainerKey(key, slot),
        owner: { kind: "resource_root", slot },
        children: [],
      },
    ],
  );
}

async function projectDelta(key: Extract<ResourceKey, { kind: "project" }>) {
  return {
    metadata: {
      generation_id: "shellguard-generation",
      revision: mutationRevision,
      key: key.projectKey,
      current_remaining: 0,
      recent_remaining: 0,
      archived_remaining: 0,
      truncated: false,
    },
    upsertedEntities: [
      {
        key: await navigationEntityKey(key, "session", "local:p0-s0"),
        kind: "session",
        value: sessionValue("p0", "project-0", 0),
      },
    ],
    removedEntityKeys: [],
    upsertedContainers: [],
    removedContainerKeys: [],
  };
}
async function navigationRead(params: NavigationReadParams): Promise<NavigationReadResponse> {
  if (params.representationVersion !== 3) throw new Error("shellguard expected v3 navigation reads");
  const key = resourceKey(params);
  const wireResponse = (
    data: unknown,
    representation: "snapshot" | "delta" = "snapshot",
    base?: NavigationReadBase,
  ): NavigationReadResponse => ({
    status: "ok",
    representation,
    generationId: "shellguard-generation",
    revision: mutationRevision,
    etag: `"shellguard-${mutationRevision}"`,
    data,
    ...(representation === "delta" ? { base } : {}),
  });
  switch (key.kind) {
    case "manifest":
      return wireResponse(
        snapshot(
          { ...NAVIGATION_MANIFEST, revision: mutationRevision },
          [],
          [
            {
              key: navigationRootContainerKey(key, "manifest"),
              owner: { kind: "resource_root", slot: "manifest" },
              children: [],
            },
          ],
        ),
      );
    case "section":
      return wireResponse(emptySnapshot(key));
    case "pin_catalog":
      return wireResponse(emptySnapshot(key));
    case "pin_section":
      return wireResponse(emptySnapshot(key));
    case "catalog":
      return wireResponse(await catalogSnapshot(key));
    case "project": {
      if (mutationRevision > 1 && params.base?.revision === 1 && key.projectKey === "p0")
        return wireResponse(await projectDelta(key), "delta", params.base);
      const summary = projectSummaries.find((project) => project.key === key.projectKey);
      return wireResponse(await sessionSnapshot(key, summary?.name ?? key.projectKey));
    }
    case "project_page":
      return wireResponse(emptySnapshot(key));
    case "location":
      return wireResponse(emptySnapshot(key));
  }
}

// The guard's own URL (/shellguard.html) resolves to no pane, which would
// render NotFound and no rail. Stand on the welcome route instead - no
// navigation, just the pathname AppShell's router reads at first render.
window.history.replaceState({}, "", "/");

function buildShellGuardThreadResponse(ref: string | undefined, includeTurns: boolean | undefined) {
  const dense = ref === "local:p0-s2";
  const turns =
    includeTurns && ref === "local:p0-s1"
      ? Array.from({ length: 24 }, (_, i) => ({
          id: `tablet-turn-${i + 1}`,
          status: "completed" as const,
          itemsView: "full" as const,
          items: [
            {
              id: `tablet-item-${i + 1}`,
              turnId: `tablet-turn-${i + 1}`,
              type: "agentMessage" as const,
              text: `Tablet reading paragraph ${i + 1}. Keep the conversation mounted and preserve its reading position while the board toggles or resizes.`,
            },
          ],
        }))
      : undefined;
  const response = activityDetailsThread(ref, {
    id: dense ? "019b7619-5ada-74af-be45-1c5ef4c3908c" : "sessionidentifier".repeat(12),
    ...(ref === "local:p0-s1" ? { name: "Tablet session" } : {}),
    modelProvider: dense ? "anthropic/claude-sonnet-4-5" : `anthropic/${"modelidentifier".repeat(12)}`,
    cwd: dense ? "/work/evener/worktrees/session-summary" : `/work/${"directorysegment".repeat(12)}/session`,
    projectPath: "/work",
    gitInfo: {
      branch: dense ? "feature/session-hover-card-about" : `feature/${"branchidentifier".repeat(12)}`,
      ...(dense ? { originUrl: "https://github.com/prime-radiant-inc/evener.git" } : {}),
    },
    ...(turns ? { turns } : {}),
  });
  return {
    ...response,
    thread: {
      ...response.thread,
      tasks: { total: 100, done: 100 },
      evener: {
        ...response.thread.evener,
        goal:
          ref === "local:p0-s0" || ref === "local:p0-s2"
            ? {
                objective:
                  "Keep the hydrated hover card inside a short viewport while keeping title, status, and primary facts visible.\nConfirm bottom rows never clip off-screen.",
                status: "active",
                iterations: 1,
              }
            : response.thread.evener.goal,
        ...(ref === "local:p0-s2"
          ? {
              failedToolCalls: 2,
              queue: { revision: 1, depth: 2 },
              workMillis: 45_000,
              reasoningEffort: "high",
              reasoningEffortLevels: ["low", "medium", "high"],
              supportsReasoning: true,
              manager: true,
              // Both previews, long enough to wrap: the short-viewport card
              // has to keep them, and the rows below them, inside the
              // viewport it already trims other details for.
              humanNote: "Keep the note preview inside the card's short viewport.\nIt clamps to one line here.",
              agentNote: "The agent's note is the second preview.\nIt clamps the same way.",
            }
          : {}),
        capabilities: {
          ...response.thread.evener.capabilities,
          sharedNotes: ref === "local:p0-s1" || ref === "local:p0-s2",
        },
        sessionUrls: [
          {
            id: "guard-web-link",
            label: "Saved review gallery",
            url: `https://artifacts.example.test/p/${"linksegment".repeat(8)}/final-suffix`,
          },
        ],
      },
    },
  };
}

async function boot(): Promise<void> {
  const { AppShell } = await import("../shell/AppShell");
  const fake = new FakeClient("ready");
  fake.on("evener/navigation/read", navigationRead);
  fake.on("thread/read", ({ ref, includeTurns }) => buildShellGuardThreadResponse(ref, includeTurns));
  fake.on("evener/thread/metadata/read", ({ ref }) => buildShellGuardThreadResponse(ref, false));
  fake.on("thread/unsubscribe", () => ({}));
  fake.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    context: overviewActivityContext(ref),
    delegates:
      ref === "local:p0-s2"
        ? { known: true, total: 121, active: 5, failed: 3, completed: 113 }
        : { ...CROWDED_ACTIVITY_COUNTS },
    jobs: { ...CROWDED_ACTIVITY_COUNTS },
    watches: { ...CROWDED_ACTIVITY_COUNTS },
  }));
  fake.on("evener/thread/delegates/list", ({ ref, scope }) => ({
    context: overviewActivityContext(ref),
    scope: scope ?? "session",
    delegates:
      ref === "local:p0-s0"
        ? [activityDelegate({ ownerRef: ref, childRef: OVERVIEW_CHILD, description: "Open Overview child" })]
        : [],
    page: { complete: true, issues: [] },
  }));
  fake.on("evener/thread/jobs/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    jobs: [],
    page: { complete: true, issues: [] },
  }));
  fake.on("evener/thread/watches/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    watches: [],
    page: { complete: true, issues: [] },
  }));
  // Overview's Tasks tab gets a list far taller than any viewport the guard
  // sweeps (40 rows, every fourth already done so the settled fold renders
  // too): the guard's page-height contract must hold with the tab body's own
  // scroll container owning a list this tall, not the document. The padding
  // fixture keeps its one-row list - it measures a single row's box.
  const tallTasksFixture = Array.from(
    { length: 40 },
    (_, i): Task => ({
      id: i + 1,
      type: "verify",
      description: `Overview task ${i + 1}: keep the page frame from scrolling when the task list is taller than the viewport`,
      prompt: "",
      status: i % 4 === 3 ? "done" : "open",
    }),
  );
  fake.on("evener/tasks/list", ({ ref }) => ({
    data:
      ref === ROW_PADDING_REF
        ? [
            {
              id: 1,
              type: "verify",
              description: "Measure a compact task title that keeps its timestamp on the same line",
              prompt: "",
              status: "open",
              updated_at: "2026-10-04T23:55:00Z",
            },
          ]
        : tallTasksFixture,
  }));
  fake.on("evener/git/head", () => ({
    head: "this-is-a-long-feature-branch",
    originUrl: "https://github.com/prime-radiant-inc/evener.git",
  }));
  shellClient = fake;
  fake.scriptHandshake({
    serverInfo: { name: "fake-evener-hub", version: "0.0.0" },
    protocolVersion: APPWIRE_PROTOCOL_VERSION,
    sourceId: "fake",
    features: {
      threadList: true,
      threadTurnsList: true,
      turnStart: true,
      turnSteer: true,
      threadClear: true,
      threadShutdown: true,
      forkFromTurn: true,
      tasks: true,
      transcriptList: true,
      modelList: true,
      directoryComplete: true,
      auth: true,
    },
    navigation: { version: 1, readVersions: [3], generationId: "shellguard-generation", sequence: 0 },
  });
  mountHarness(
    "shellguard",
    <RailRenderObserver value={(id) => renderCounts.set(id, (renderCounts.get(id) ?? 0) + 1)}>
      <AppShell client={fake} />
    </RailRenderObserver>,
  );

  // A fixed, transparent geometry fixture keeps shellguard's production
  // AppShell scenario intact while exercising the real PaneScaffold and
  // StatusBar components in two adjacent narrow pane allocations. Fixed
  // positioning keeps it out of the page-height contract this guard measures.
  if (window.matchMedia("(min-width: 900px)").matches) {
    const fixtureRoot = document.createElement("div");
    fixtureRoot.dataset.paneFooterFixtures = "";
    Object.assign(fixtureRoot.style, {
      position: "fixed",
      left: "320px",
      top: "120px",
      width: "452px",
      height: "500px",
      display: "grid",
      gridTemplateColumns: "1fr 1fr",
      gap: "12px",
      opacity: "0",
      pointerEvents: "none",
    });
    document.body.append(fixtureRoot);
    createRoot(fixtureRoot).render(
      <ClientProvider client={fake}>
        {PANE_FOOTER_FIXTURES.map((fixture) => (
          <div key={fixture.key} data-pane-footer-fixture>
            <PaneScaffold
              title={`Footer fixture ${fixture.key}`}
              footer={`Composer ${fixture.key}`}
              edgeFooter={
                <StatusBar
                  sessionRef={fixture.ref}
                  paneId={`fixture-${fixture.key}`}
                  leading={<RepoLocation cwd={fixture.cwd} local />}
                />
              }
            >
              Pane {fixture.key}
            </PaneScaffold>
          </div>
        ))}
      </ClientProvider>,
    );
  }
}

interface Box {
  left: number;
  top: number;
  right: number;
  bottom: number;
  width: number;
  height: number;
}

function rect(el: Element): Box {
  const r = el.getBoundingClientRect();
  return { left: r.left, top: r.top, right: r.right, bottom: r.bottom, width: r.width, height: r.height };
}

function describe(el: Element): string {
  const cls = typeof el.className === "string" ? el.className : "";
  return `${el.tagName.toLowerCase()}${cls ? `.${cls.trim().split(/\s+/).join(".")}` : ""}`;
}

// The boxes a page-height bug comes from: elements whose painted bottom sits
// below the viewport and that NO scroll container traps (content clipped by an
// ancestor's overflow cannot grow the document, so a rect past the viewport
// inside the rail's own .body is expected and is not a leak). Reported at the
// source: an element whose parent either stays inside the viewport or is
// itself trapped.
function trappedByScroll(el: Element): boolean {
  for (let p = el.parentElement; p; p = p.parentElement) {
    const oy = getComputedStyle(p).overflowY;
    if (oy !== "visible" && oy !== "clip") return true;
  }
  return false;
}

function leakingElements(viewportBottom: number): { selector: string; top: number; bottom: number; height: number }[] {
  const all: { selector: string; top: number; bottom: number; height: number }[] = [];
  const sources: { selector: string; top: number; bottom: number; height: number }[] = [];
  for (const el of document.querySelectorAll("body *")) {
    const r = el.getBoundingClientRect();
    if (r.bottom <= viewportBottom + 1) continue;
    if (trappedByScroll(el)) continue;
    const record = { selector: describe(el), top: r.top, bottom: r.bottom, height: r.height };
    all.push(record);
    const parent = el.parentElement;
    if (parent && parent.getBoundingClientRect().bottom > viewportBottom + 1 && !trappedByScroll(parent)) continue;
    sources.push(record);
  }
  const leaks = sources.length > 0 ? sources : all;
  leaks.sort((a, b) => b.bottom - a.bottom);
  return leaks.slice(0, 10);
}

function measureShell() {
  const de = document.documentElement;
  const shell = harnessRoot("shellguard").firstElementChild;
  // Select the rail directly, independently of header control placement.
  // Markers, not classes: composing a module class joins two class names
  // with a space, which a single-dot interpolation turns into a descendant
  // selector that matches nothing (kata: the .docked refactor).
  const rail = document.querySelector("[data-sidebar-rail]");
  const newSession = rail === null ? null : rail.querySelector<HTMLButtonElement>('[data-testid="rail-new-session"]');
  const railBody =
    rail === null ? null : ([...rail.children].find((el) => getComputedStyle(el).overflowY !== "visible") ?? null);
  // The rail's full ancestor chain up to <body>, with the computed properties
  // the height chain depends on - a page-height bug IS a broken link in this
  // chain, so this names it instead of leaving it to inference.
  const chain: { selector: string; height: number; computed: Record<string, string> }[] = [];
  for (let el = rail; el && el !== document.body; el = el.parentElement) {
    const cs = getComputedStyle(el);
    chain.push({
      selector: describe(el),
      height: el.getBoundingClientRect().height,
      computed: {
        display: cs.display,
        flexDirection: cs.flexDirection,
        height: cs.height,
        minHeight: cs.minHeight,
        flex: cs.flex,
        overflowY: cs.overflowY,
        alignItems: cs.alignItems,
        position: cs.position,
      },
    });
  }
  // Decisive experiment: which single style change collapses the document
  // back to the viewport? Each entry re-measures documentElement.scrollHeight
  // with one rule overridden, then restores it - the contributor is the one
  // whose override drops the height to ~the viewport's.
  const withStyle = (el: Element | null, prop: string, value: string): number | null => {
    if (el === null) return null;
    const htmlEl = el as HTMLElement;
    const prior = htmlEl.style.getPropertyValue(prop);
    htmlEl.style.setProperty(prop, value);
    const measured = de.scrollHeight;
    if (prior === "") htmlEl.style.removeProperty(prop);
    else htmlEl.style.setProperty(prop, prior);
    return measured;
  };
  const experiments = {
    base: de.scrollHeight,
    railDisplayNone: withStyle(rail, "display", "none"),
    railBodyDisplayNone: withStyle(railBody, "display", "none"),
    railBodyOverflowClip: withStyle(railBody, "overflow", "clip"),
    railOverflowHidden: withStyle(rail, "overflow", "hidden"),
    contentOverflowHidden: withStyle(rail?.parentElement ?? null, "overflow", "hidden"),
    shellOverflowHidden: withStyle(shell, "overflow", "hidden"),
  };
  // Every positioned element under the rail, with the box the browser used to
  // place it (offsetParent). An abspos element whose offsetParent sits at or
  // above the rail escapes the .body clip entirely - the one shape of leak
  // that neither "the chain is constrained" nor ".body scrolls" rules out.
  const positioned = rail
    ? [...rail.querySelectorAll("*")]
        .filter((el) => getComputedStyle(el).position !== "static")
        .map((el) => ({
          selector: describe(el),
          position: getComputedStyle(el).position,
          offsetParent: el instanceof HTMLElement && el.offsetParent ? describe(el.offsetParent) : null,
          box: rect(el),
        }))
        .slice(0, 20)
    : [];
  return {
    viewport: { width: window.innerWidth, height: window.innerHeight },
    document: { scrollWidth: de.scrollWidth, scrollHeight: de.scrollHeight },
    scrollingElement: document.scrollingElement?.tagName ?? null,
    htmlOverflowY: getComputedStyle(de).overflowY,
    body: {
      scrollHeight: document.body.scrollHeight,
      box: rect(document.body),
      overflowY: getComputedStyle(document.body).overflowY,
      children: [...document.body.children].map((el) => ({
        selector: describe(el),
        box: rect(el),
        position: getComputedStyle(el).position,
      })),
    },
    shell: shell === null ? null : rect(shell),
    rail: rail === null ? null : rect(rail),
    unreadTitleTop: railBody?.querySelector('[data-unread="true"]')?.getBoundingClientRect().top ?? null,
    railBody:
      railBody === null
        ? null
        : {
            box: rect(railBody),
            clientHeight: railBody.clientHeight,
            scrollHeight: railBody.scrollHeight,
            overflowY: getComputedStyle(railBody).overflowY,
          },
    treeRows: document.querySelectorAll('[role="treeitem"]').length,
    railNewSession: {
      present: newSession !== null,
      primary: newSession?.classList.contains(buttonStyles.primary ?? "") ?? false,
      secondary: newSession?.classList.contains(buttonStyles.secondary ?? "") ?? false,
    },
    // Filled primaries outside the rail's floating New-session action: the
    // list's own primary verb is rail chrome and does not count against the
    // task surface's one-primary budget.
    primaryButtons: [...document.querySelectorAll<HTMLButtonElement>("button")].filter(
      (button) =>
        button.getClientRects().length > 0 &&
        button !== newSession &&
        button.classList.contains(buttonStyles.primary ?? ""),
    ).length,
    leaks: leakingElements(window.innerHeight),
    chain,
    experiments,
    positioned,
    errors: (window as typeof window & { __shellGuardErrors?: string[] }).__shellGuardErrors ?? [],
  };
}

function paneActivityTabs(statusbar: Element | null) {
  return statusbar === null
    ? []
    : Array.from(statusbar.querySelectorAll<HTMLButtonElement>("button"), (button) => button.dataset.activityTab);
}

function hasExpectedPaneActivityTabs(statusbar: Element | null) {
  const tabs = paneActivityTabs(statusbar);
  return (
    tabs.length === EXPECTED_PANE_ACTIVITY_CONTROLS &&
    EXPECTED_PANE_ACTIVITY_TABS.every((tab, index) => tabs[index] === tab)
  );
}

function measurePaneFooters() {
  const panes = [...document.querySelectorAll("[data-pane-footer-fixture]")].map((fixture) => {
    const pane = fixture.firstElementChild;
    const edgeFooter = pane?.querySelector('[data-testid="pane-edge-footer"]') ?? null;
    const statusbar = pane?.querySelector('[data-testid="statusbar"]') ?? null;
    if (!hasExpectedPaneActivityTabs(statusbar)) {
      throw new Error(`Unexpected pane footer categories: ${JSON.stringify(paneActivityTabs(statusbar))}`);
    }
    const controls = statusbar === null ? [] : [...statusbar.querySelectorAll("button")].map(rect);
    return {
      box: pane === null ? null : rect(pane),
      edgeFooter: edgeFooter === null ? null : rect(edgeFooter),
      statusbar: statusbar === null ? null : rect(statusbar),
      statusbarClientWidth: statusbar instanceof HTMLElement ? statusbar.clientWidth : null,
      statusbarScrollWidth: statusbar instanceof HTMLElement ? statusbar.scrollWidth : null,
      activityTabs: paneActivityTabs(statusbar),
      controls,
      containsStatusbar: edgeFooter !== null && statusbar !== null && edgeFooter.contains(statusbar),
    };
  });
  return { expectedControlsPerPane: EXPECTED_PANE_ACTIVITY_CONTROLS, panes };
}

function scrollMetrics(el: Element | null) {
  if (el === null) return null;
  const htmlEl = el as HTMLElement;
  const computed = getComputedStyle(el);
  return {
    clientHeight: htmlEl.clientHeight,
    scrollHeight: htmlEl.scrollHeight,
    overflowX: computed.overflowX,
    overflowY: computed.overflowY,
    box: rect(el),
  };
}

// The mobile Sheet panel hosting the rail. Shared by both mobile
// measurements so the ancestor walk lives in exactly one place.
function mobileRailPanel(): Element | null {
  const rail = document.querySelector("[data-sidebar-rail]");
  const panelBody = rail?.parentElement ?? null;
  return panelBody?.parentElement ?? null;
}

function measureMobileSidebar() {
  const rail = document.querySelector("[data-sidebar-rail]");
  const railBody = findRailBody();
  const panelBody = rail?.parentElement ?? null;
  const panel = mobileRailPanel();
  const panelText = panel?.textContent ?? "";
  const errors = (window as typeof window & { __shellGuardErrors?: string[] }).__shellGuardErrors ?? [];

  return {
    viewport: { width: window.innerWidth, height: window.innerHeight },
    document: {
      scrollWidth: document.documentElement.scrollWidth,
      scrollHeight: document.documentElement.scrollHeight,
    },
    panel: scrollMetrics(panel),
    panelBody: scrollMetrics(panelBody),
    rail: scrollMetrics(rail),
    railBody: scrollMetrics(railBody),
    searchBox: panel?.querySelector('input[type="search"]') !== null,
    resume: panelText.includes("Jump back in"),
    hints:
      panelText.includes("command palette") ||
      panelText.includes("focus the composer") ||
      panelText.includes("next session needing you") ||
      panelText.includes("shows all shortcuts"),
    errors,
  };
}

const booted = boot();

// Interactive elements inside the MOBILE rail panel (the session list a phone
// user taps through) whose rendered box falls under the platform tap floor.
// Zero-box elements (display:none / visibility:hidden at measure time) are not
// targets and are excluded. Both dimensions are reported; a target fails when
// EITHER is under the floor - a 44px-tall row whose "⋯" button is 20px wide is
// still a miss (Apple HIG/WCAG 2.5.5's 44x44).
const TAP_TARGET_MIN = 44;

function measureTapTargets() {
  const panel = mobileRailPanel();
  const interactive = panel
    ? [...panel.querySelectorAll('button, a[href], input, [role="treeitem"], [role="button"]')]
    : [];
  const offenders = interactive
    .filter((el) => {
      const r = el.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) return false;
      return r.width < TAP_TARGET_MIN || r.height < TAP_TARGET_MIN;
    })
    .map((el) => ({ selector: describe(el), box: rect(el) }));
  return { min: TAP_TARGET_MIN, measured: interactive.length, offenders };
}

const target = window as typeof window & {
  settledShell: Promise<unknown>;
  shellGuardCalls: () => string[] | undefined;
  activityRowFixture: (open: boolean) => void;
  configureOverview: (theme: ThemePref, fontSize?: FontSizePref) => void;
  setRailStyle: (style: SessionListStylePref) => void;
  overviewGuardState: () => unknown;
  overviewPane: (action: "duplicate" | "other" | "focus" | "close", id?: string) => string | undefined;
  measureShell: typeof measureShell;
  measureMobileSidebar: typeof measureMobileSidebar;
  measureTapTargets: typeof measureTapTargets;
  measurePaneFooters: typeof measurePaneFooters;
  applyShellNavigationDelta: (title?: string) => Promise<unknown>;
  measureRailRenderCounts: () => {
    counts: Record<string, number>;
    changedRowID: string | null;
    visibleRowIDs: string[];
    document: { scrollHeight: number; viewportHeight: number };
  };
  focusScrollFixture: {
    scrollRailToEnd: () => {
      triggerRef: string | null;
      actionsRevealed: boolean;
      scrollTop: number;
      maxScrollTop: number;
      scrollHeight: number;
      clientHeight: number;
      triggerVisible: boolean;
      nearMax: boolean;
    };
    readAfter: () => {
      scrollTop: number;
      triggerFocused: boolean;
      activeElement: string;
      triggerConnected: boolean;
      triggerVisibility: string;
    };
    pushTriggerOut: () => {
      scrollTopBefore: number;
      scrollTopAfterInsertion: number;
      insertedHeight: number;
      triggerHidden: boolean;
    };
  };
};
let stopActivityRowFixture: (() => void) | null = null;
target.activityRowFixture = (open) => {
  stopActivityRowFixture?.();
  stopActivityRowFixture = null;
  if (!open) return;
  const fixture = document.createElement("div");
  fixture.dataset.activityRowFixture = "";
  fixture.className = activityStyles.body ?? "";
  Object.assign(fixture.style, {
    position: "fixed",
    left: "0",
    top: "120px",
    width: "320px",
    maxWidth: "100vw",
    maxHeight: "calc(100vh - 120px)",
    zIndex: "10000",
    background: "var(--surface-canvas)",
  });
  document.body.append(fixture);
  const fixtureRoot = createRoot(fixture);
  const activate = (kind: string) => {
    fixture.dataset.activated = kind;
  };
  fixtureRoot.render(
    <div className={activityStyles.stack}>
      <div data-row-case="agent-passive">
        <AgentRow
          now={ROW_TIME_NOW}
          sub={activityDelegate({
            terminal: true,
            outcome: "failed",
            status: "failed",
            runEndedAt: "2026-10-04T23:45:00Z",
            description: "A failed agent with a long title and a preserved outcome",
          })}
        />
      </div>
      <div data-row-case="agent-clickable">
        <AgentRow
          now={ROW_TIME_NOW}
          sub={activityDelegate({
            terminal: true,
            status: "completed",
            outcome: "completed",
            runEndedAt: "2026-10-04T23:50:00Z",
            description: "A successfully completed agent whose long title truncates beside its timestamp",
          })}
          onDrill={() => activate("agent")}
        />
      </div>
      <div data-row-case="job-passive">
        <JobRow
          now={ROW_TIME_NOW}
          job={activityJob({
            description: "A running job with a long description and recent output",
            lastOutputAt: "2026-10-04T23:55:00Z",
          })}
        />
      </div>
      <div data-row-case="job-clickable">
        <JobRow
          now={ROW_TIME_NOW}
          job={activityJob({
            terminal: true,
            outcome: "failure",
            status: "command_exited_nonzero",
            endedAt: "2026-10-04T23:40:00Z",
            description: "A failed job with a long description and a preserved outcome",
          })}
          onOpen={() => activate("job")}
        />
      </div>
      <div data-row-case="watch">
        {buildWatchRows([
          activityWatch({
            note: "A watch with a long note and a real delivery timestamp",
            deliveries: 1,
            deliveryTimes: ["2026-10-04T23:55:00Z"],
          }),
        ]).map((row) => (
          <WatchRow key={row.id} row={row} now={ROW_TIME_NOW} />
        ))}
      </div>
      <div data-row-case="task" className={activityStyles.taskList}>
        <TasksPanelBody
          sessionRef={ROW_PADDING_REF}
          model={hydrateThread(activityThread(ROW_PADDING_REF), ROW_PADDING_REF, 0)}
        />
      </div>
    </div>,
  );
  stopActivityRowFixture = () => {
    fixtureRoot.unmount();
    fixture.remove();
  };
};
target.shellGuardCalls = () => shellClient?.calls.map((call) => call.method);
target.configureOverview = (theme, fontSize = "xl") => {
  prefsStore.getState().setFontSize(fontSize);
  prefsStore.getState().setTheme(theme);
};
// The rail's row layout is the sessionListStyle.desktop pref: a guard that
// needs the Three-lines rows flips it at runtime rather than seeding storage
// before boot, where the first render would miss it.
target.setRailStyle = (style) => {
  prefsStore.getState().setSessionListStyle("desktop", style);
};
target.overviewGuardState = () => ({
  panes: workspaceStore.getState().panes,
  focusedPaneId: workspaceStore.getState().focusedPaneId,
  overview: {
    open: activitySidebarStore.getState().open,
    tab: activitySidebarStore.getState().tab,
    ref: activitySidebarStore.getState().ref,
  },
  calls: shellClient?.calls.map(({ method, params }) => ({ method, params })) ?? [],
});
target.overviewPane = (action, id) => {
  const workspace = workspaceStore.getState();
  if (action === "duplicate") {
    return workspace.openPane("session", { ref: "local:p0-s0", browserInstance: "second" });
  }
  if (action === "other") return workspace.openPane("session", { ref: "local:p0-s1" });
  if (action === "focus" && id) workspace.focusPane(id);
  if (action === "close" && id) workspace.closePane(id);
};
target.measureShell = measureShell;
target.measureMobileSidebar = measureMobileSidebar;
target.measureTapTargets = measureTapTargets;
target.measurePaneFooters = measurePaneFooters;
target.measureRailRenderCounts = () => ({
  counts: Object.fromEntries(renderCounts),
  changedRowID: changedObserverRowID,
  visibleRowIDs,
  document: { scrollHeight: document.documentElement.scrollHeight, viewportHeight: window.innerHeight },
});

// --- focus-scroll fixture (issue #6838) -----------------------------------
//
// A rail row's menu dismisses itself when a live insertion above the trigger
// pushes the trigger out of the rail body's client area, and that dismissal
// hands focus back to the trigger. With `preventScroll` the rail keeps the
// offset the reader was reading at; without it the browser scrolls the rail
// to reveal a trigger nobody could see. No other guard suite measures either
// fact, so this fixture supplies the journey:
//
//   scrollRailToEnd -> (the runner's trusted click opens the menu) ->
//   pushTriggerOut -> the layout dismissal settles.
//
// It touches only fixture state: the row's reveal (the real hover-quiet
// styling), the scroll offset, and one inserted block. The block
// opts this scroller out of Chrome's scroll anchoring because anchoring would
// raise scrollTop by the inserted height to keep the visible rows still -
// exactly the movement the guard has to attribute to the dismissal's focus()
// alone.
// RailRow.module.css's .actions holds a row's menu trigger quiet: visibility
// hidden until the row is hovered, its treeitem is focused, or its own menu is
// open. A live insertion that pushes the trigger out of the rail dismisses the
// menu, and that ends all three at once - the trigger stays in the document,
// the fade raises it to visibility: hidden a moment later, and Chrome blurs a
// focused element it can no longer show. The dismissal's own focus restore
// lands (the trigger is the active element at the aria-expanded flip), but the
// reveal would take it away again, so the guard would measure the hover-quiet
// styling instead of the dismissal. Hold this one row's reveal for the length
// of the measurement: the trigger is visible at the dismissal, as it is for
// the reader who just opened it, and the assertion can observe where focus
// went and whether the rail moved.
function revealFocusScrollActions(trigger: HTMLElement | null): boolean {
  const actions = trigger?.closest<HTMLElement>(`.${railRowStyles.actions}`) ?? null;
  if (actions === null) return false;
  actions.style.visibility = "visible";
  actions.style.opacity = "1";
  return true;
}

// The rail's own scroll container, by class: shared by the mobile Sheet
// measurement and the focus-scroll fixture so the lookup lives in one place.
function findRailBody(): HTMLElement | null {
  const body = document.querySelector("[data-sidebar-rail]")?.querySelector(`.${railStyles.body}`) ?? null;
  return body instanceof HTMLElement ? body : null;
}

function focusScrollBody(): HTMLElement {
  const body = findRailBody();
  if (!(body instanceof HTMLElement)) throw new Error("focus-scroll fixture: the rail's scroll body is missing");
  return body;
}

// The row's menu trigger, by the marker scrollRailToEnd left: the fixture owns
// the lookup, and the runner only names the journey.
function focusScrollTrigger(): HTMLButtonElement {
  const trigger = document.querySelector("[data-focus-scroll-trigger]")?.closest<HTMLButtonElement>("button") ?? null;
  if (trigger === null) throw new Error("focus-scroll fixture: run scrollRailToEnd first");
  return trigger;
}

// The client area of a scroll container, in viewport coordinates: the box
// minus its border, exactly the region the menu's own hidden test intersects.
function clientArea(el: HTMLElement): { top: number; bottom: number } {
  const box = el.getBoundingClientRect();
  const top = box.top + el.clientTop;
  return { top, bottom: top + el.clientHeight };
}

target.focusScrollFixture = {
  scrollRailToEnd() {
    const body = focusScrollBody();
    body.scrollTop = body.scrollHeight;
    const markers = [...body.querySelectorAll<HTMLElement>("[data-session-actions-ref]")];
    const marker = markers[markers.length - 1] ?? null;
    if (marker === null) throw new Error("focus-scroll fixture: the rail has no session menu trigger");
    marker.dataset.focusScrollTrigger = "";
    const trigger = marker.closest<HTMLButtonElement>("button");
    const actionsRevealed = revealFocusScrollActions(trigger);
    const area = clientArea(body);
    const triggerBox = trigger?.getBoundingClientRect() ?? null;
    const maxScrollTop = body.scrollHeight - body.clientHeight;
    return {
      triggerRef: marker.dataset.sessionActionsRef ?? null,
      actionsRevealed,
      scrollTop: body.scrollTop,
      maxScrollTop,
      scrollHeight: body.scrollHeight,
      clientHeight: body.clientHeight,
      triggerVisible: triggerBox !== null && triggerBox.top >= area.top && triggerBox.bottom <= area.bottom,
      nearMax: body.scrollTop >= maxScrollTop - 1,
    };
  },
  readAfter() {
    const trigger = focusScrollTrigger();
    const body = focusScrollBody();
    const active = document.activeElement;
    let activeElement = "null";
    if (active === document.body) {
      activeElement = "body";
    } else if (active !== null) {
      const label = active.getAttribute("aria-label");
      const tag = active.tagName.toLowerCase();
      activeElement = label === null ? tag : `${tag}[${JSON.stringify(label)}]`;
    }
    return {
      scrollTop: body.scrollTop,
      triggerFocused: active === trigger,
      activeElement,
      triggerConnected: trigger.isConnected,
      triggerVisibility: getComputedStyle(trigger).visibility,
    };
  },
  pushTriggerOut() {
    const body = focusScrollBody();
    const trigger = focusScrollTrigger();
    const before = body.scrollTop;
    body.style.overflowAnchor = "none";
    const spacer = document.createElement("div");
    spacer.dataset.focusScrollSpacer = "";
    spacer.setAttribute("aria-hidden", "true");
    // Taller than the scrollport, so the trigger leaves through the BOTTOM
    // however near the top of the client area it started.
    // flex: none keeps the spacer's height authoritative inside the column
    // flex rail body so it cannot shrink toward zero.
    spacer.style.height = `${Math.ceil(body.clientHeight + 40)}px`;
    spacer.style.flex = "none";
    body.prepend(spacer);
    const after = clientArea(body);
    return {
      scrollTopBefore: before,
      scrollTopAfterInsertion: body.scrollTop,
      insertedHeight: spacer.offsetHeight,
      triggerHidden: trigger.getBoundingClientRect().top >= after.bottom,
    };
  },
};

target.applyShellNavigationDelta = async (title = "project-0 session 0 changed") => {
  if (!shellClient) throw new Error("shellguard client is not ready");
  visibleRowIDs = [...renderCounts.keys()];
  const expectedChangedRowID = await navigationEntityKey(
    { kind: "project", projectKey: "p0" },
    "session",
    "local:p0-s0",
  );
  changedObserverRowID = visibleRowIDs.find((id) => id === expectedChangedRowID) ?? null;
  if (changedObserverRowID === null) {
    throw new Error(`shellguard changed row was not observed before delta: ${expectedChangedRowID}`);
  }
  changedTitle = title;
  mutationRevision = 2;
  // Preserve the visible observer IDs above; clear only invocation counts and
  // do it immediately before publishing the one-entity delta.
  renderCounts.clear();
  shellClient.emitNotification(
    navigationInvalidatedNotification({
      generationId: "shellguard-generation",
      sequence: 1,
      targets: [{ kind: "project", projectKey: "p0", revision: 2 }],
    }),
  );
  const deadline = performance.now() + 15_000;
  for (;;) {
    if (document.body.textContent?.includes(changedTitle)) return true;
    if (performance.now() > deadline) throw new Error("shellguard delta did not converge");
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
};
target.settledShell = (async () => {
  await booted;
  const deadline = performance.now() + 15_000;
  const expectedRows = PROJECT_COUNT * (1 + SESSION_COUNT); // every project row plus every expanded session row
  for (;;) {
    // Every project row plus every session row is in the accessibility tree
    // only once the rail has rendered the full expanded tree.
    const treeRowCount = document.querySelectorAll('[role="treeitem"]').length;
    const edgeFooterCount = document.querySelectorAll(
      "[data-pane-footer-fixture] [data-testid='pane-edge-footer']",
    ).length;
    const activityControlCount = document.querySelectorAll(
      "[data-pane-footer-fixture] [data-testid='statusbar'] button",
    ).length;
    const repositoryLinkCount = document.querySelectorAll(
      "[data-pane-footer-fixture] [data-testid='composer-repo-link']",
    ).length;
    const expectedActivityControlCount = PANE_FOOTER_FIXTURES.length * EXPECTED_PANE_ACTIVITY_CONTROLS;
    const paneFooterFixturesReady =
      !window.matchMedia("(min-width: 900px)").matches ||
      (edgeFooterCount === PANE_FOOTER_FIXTURES.length &&
        activityControlCount === expectedActivityControlCount &&
        [...document.querySelectorAll("[data-pane-footer-fixture] [data-testid='statusbar']")].every(
          hasExpectedPaneActivityTabs,
        ) &&
        repositoryLinkCount === PANE_FOOTER_FIXTURES.length);
    if (treeRowCount >= expectedRows && paneFooterFixturesReady) return true;
    const errors = (window as typeof window & { __shellGuardErrors?: string[] }).__shellGuardErrors;
    if (errors && errors.length > 0) throw new Error(`shell harness page errors: ${errors.join("\n")}`);
    if (performance.now() > deadline) {
      throw new Error(
        `shell harness: expected at least ${expectedRows} tree rows, found ${treeRowCount} ` +
          `(rail settings button: ${document.querySelector("[data-testid='rail-settings']") !== null}, ` +
          `pane edge footers: ${edgeFooterCount}, ` +
          `pane activity controls: ${activityControlCount}, ` +
          `pane repository links: ${repositoryLinkCount}, ` +
          `body children: ${[...document.body.children].map((el) => el.tagName).join(",")}, ` +
          `root children: ${harnessRoot("shellguard").children.length}, pathname: ${window.location.pathname})`,
      );
    }
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
})();
