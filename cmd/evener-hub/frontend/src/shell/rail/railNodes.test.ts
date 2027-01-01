// @vitest-environment node

import type { EvenerWatchInfo, Source } from "@evener/appwire-client";
import { describe, expect, test } from "vitest";
import { countSessionNodes, createRailFilterContext, filterRailNodes } from "./railFilter";
import type {
  ArchiveDateRailNode,
  HostRailNode,
  ProjectRailNode,
  RailNode,
  RailPinSection,
  RailProject,
  RailSession,
  SessionRailNode,
} from "./railNodes";
import {
  activeWatchCount,
  archiveDateFoldId,
  archivedCount,
  archivedProjectNodes,
  archivedSessionGroups,
  cachedBandNode,
  displayState,
  effectiveSessionState,
  hostProjectNodes,
  overrideLookup,
  pinSectionDisclosureID,
  projectNodes,
  projectNodesWithHostBranches,
  projectRowId,
  revealExpansionIds,
  sessionNodes,
  watchCountLabel,
} from "./railNodes";

const noLiveFold = () => undefined;

function session(overrides: Partial<RailSession> = {}): RailSession {
  return {
    row_id: "navigation:local:a",
    ref: "local:a",
    host_id: "local",
    session_id: "a",
    title: "Session A",
    project: "Proj",
    state: "idle",
    kind: "session",
    live: true,
    children: [],
    ...overrides,
  };
}
function project(overrides: Partial<RailProject> = {}): RailProject {
  return { key: "p1", name: "Proj", sessions: [], ...overrides };
}
function watch(overrides: Partial<EvenerWatchInfo> = {}): EvenerWatchInfo {
  return {
    id: "w1",
    source: "self",
    deliveries: 0,
    createdAt: "2026-09-12T19:00:00Z",
    active: true,
    ...overrides,
  };
}
const closed = () => false;
const noneUnread = () => false;
// The archived builders' launch-host resolution needs the manifest's
// sources; the cache-and-children tests below don't care about hosts, so
// they pass the empty manifest shape.
const NO_SOURCES: readonly Source[] = [];

test("adapts resource-local session summaries into stable flat rail rows", () => {
  const rows = sessionNodes([session({ row_id: "navigation:parent", ref: "parent" })]);
  expect(rows[0]).toMatchObject({ id: "navigation:parent", kind: "session", session: { ref: "parent" } });
});

test("a summary's nested sessions, jobs, and watches build no rail rows", () => {
  // The rail's rows are flat top-level rows with gloss and chips: a session's
  // subagents live in the activity sidebar's Agents tab and its jobs and
  // watches on the row's own summary figures, so nothing nests anymore.
  const root = session({
    ref: "root",
    row_id: "root",
    state: "active",
    children: [
      session({ ref: "done", row_id: "done", kind: "fork", state: "ended" }),
      session({ ref: "working", row_id: "working", kind: "subagent", state: "active" }),
    ],
    running_job_count: 1,
    watch_count: [watch({ id: "w1" })].length + 0,
    armed_watch_count: [watch({ id: "w1" })].filter((w) => w.active).length + 0,
  });
  const [node] = sessionNodes([root]);
  expect(node?.children).toEqual([]);
});

test("session node identity tracks the session object, per tier shape", () => {
  const unchangedSibling = session({ row_id: "sibling", ref: "sibling", title: "Sibling", state: "active" });
  const parent = session({ row_id: "parent", ref: "parent", state: "active" });
  const before = sessionNodes([parent, unchangedSibling]);
  const repeated = sessionNodes([parent, unchangedSibling]);

  expect(repeated[0]).toBe(before[0]);
  expect(repeated[0]?.children).toBe(before[0]?.children);
  expect(repeated[1]).toBe(before[1]);

  const changedParent = { ...parent, title: "After" };
  const after = sessionNodes([changedParent, unchangedSibling]);

  expect(after[0]).not.toBe(before[0]);
  expect(after[0]).toMatchObject({ session: { title: "After" } });
  expect(after[1]).toBe(before[1]);
});

test("an unread flip mints a fresh session node; an unchanged verdict keeps identity", () => {
  const row = session({ ref: "local:a" });
  const read = () => false;
  const unread = (candidate: RailSession) => candidate.ref === "local:a";
  const [readNode] = sessionNodes([row], read);
  const [readAgain] = sessionNodes([row], read);
  expect(readAgain).toBe(readNode);
  expect(readNode?.unseen).toBeUndefined();

  const [unreadNode] = sessionNodes([row], unread);
  expect(unreadNode).not.toBe(readNode);
  expect(unreadNode?.unseen).toBe(true);
  const [unreadAgain] = sessionNodes([row], unread);
  expect(unreadAgain).toBe(unreadNode);

  // Back to seen reuses the first node: the cache keeps one node per verdict.
  const [backToRead] = sessionNodes([row], read);
  expect(backToRead).toBe(readNode);
});

test("a project's cached children rebuild when one of its rows flips unread", () => {
  const row = session({ ref: "root", row_id: "root" });
  const p = project({ sessions: [row] });
  const unread = (candidate: RailSession) => candidate.ref === "root";
  const childOf = (nodes: ProjectRailNode[]) =>
    nodes[0]?.children.find((child): child is SessionRailNode => child.kind === "session");
  const before = projectNodes([p], closed, undefined, noneUnread);
  const after = projectNodes([p], closed, undefined, unread);
  expect(childOf(before)?.unseen).toBeUndefined();
  expect(childOf(after)?.unseen).toBe(true);
  expect(after[0]).not.toBe(before[0]);
});

test("sessionNodes marks its rows as cross-project tier roots; projects do not", () => {
  const root = session({ ref: "root", row_id: "root" });
  const [live] = sessionNodes([root]);
  expect(live?.crossProjectTier).toBe(true);
  // A Projects-tier session always nests under its own ProjectRow, which
  // already names the project - no cross-project line there. The mark splits
  // the node cache too: one session renders as both shapes without either
  // serving the other's cached node.
  const [projectRow] = projectNodes([project({ key: "p", sessions: [root] })], closed);
  const nested = projectRow?.children.find((child): child is SessionRailNode => child.kind === "session");
  expect(nested?.crossProjectTier).toBeUndefined();
  expect(nested).not.toBe(live);
});

test("a Waiting band node carries its band and keeps identity until its rows or fold change", () => {
  const rows = sessionNodes([
    session({ row_id: "navigation:local:watch", ref: "local:watch", state: "idle", wake_pending: true }),
  ]);
  const waiting = cachedBandNode("liveband:waiting", "waiting", true, rows);
  expect(waiting).toMatchObject({ id: "liveband:waiting", kind: "band", band: "waiting", expanded: true });
  expect(waiting.children).toBe(rows);
  // The cache keys on the id: a rebuild that carries the same row nodes in a
  // fresh array still reuses the band node, so the memoized rows re-render
  // nothing.
  expect(cachedBandNode("liveband:waiting", "waiting", true, [...rows])).toBe(waiting);
  // A fold or new rows earn a fresh node; each band's id holds its own slot.
  expect(cachedBandNode("liveband:waiting", "waiting", false, rows)).not.toBe(waiting);
  const grown = [...rows, ...sessionNodes([session({ row_id: "navigation:local:agents", ref: "local:agents" })])];
  expect(cachedBandNode("liveband:waiting", "waiting", true, grown)).not.toBe(waiting);
  expect(cachedBandNode("liveband:idle", "idle", true, rows).band).toBe("idle");
});

describe("resource projection semantics", () => {
  test("preserves authoritative global/pin order and pin disclosure identity", () => {
    const section: RailPinSection = {
      id: "opaque",
      name: "Research",
      member_count: 2,
      sessions: [session({ ref: "a" }), session({ ref: "b" })],
    };
    expect(section.sessions.map((row) => row.ref)).toEqual(["a", "b"]);
    expect(pinSectionDisclosureID(section.id)).toBe("pinsection:opaque");
  });

  test("displayState passes a plain awaiting session through as needing you", () => {
    expect(displayState(session({ state: "awaiting" }))).toBe("awaiting");
  });
  // An approval blocks its turn mid-tool, so the row's wire state stays
  // "active"; approval_pending is the only thing saying a person is needed.
  test("an approval presents as needing you on any state but a failure", () => {
    expect(displayState(session({ state: "active", approval_pending: true }))).toBe("awaiting");
    expect(displayState(session({ state: "idle", approval_pending: true }))).toBe("awaiting");
    expect(displayState(session({ state: "errored", approval_pending: true }))).toBe("errored");
  });
  test("a project's session keeps its wire row when it starts waiting on an approval", () => {
    const working = session({ row_id: "working", ref: "working", state: "active" });
    const approval = session({ row_id: "approval", ref: "approval", state: "active", approval_pending: true });
    const [node] = projectNodes([project({ sessions: [working, approval] })], closed);
    expect(node?.children.map((child) => child.id)).toEqual([
      projectRowId("p1", "working"),
      projectRowId("p1", "approval"),
    ]);
  });
  test("a project session keeps the same row id across sort-scoped entity keys", () => {
    const defaultRow = session({ row_id: "navigation:project/p1:local:s1", ref: "local:s1" });
    const activityRow = session({ row_id: "navigation:project/p1/sort/lastActivity:local:s1", ref: "local:s1" });
    const [defaultProject] = projectNodes([project({ key: "p1", sessions: [defaultRow] })], closed);
    const [activityProject] = projectNodes([project({ key: "p1", sessions: [activityRow] })], closed);
    expect(defaultProject?.children[0]?.id).toBe(projectRowId("p1", "local:s1"));
    expect(activityProject?.children[0]?.id).toBe(defaultProject?.children[0]?.id);
  });
  test("projects current/recent rows and deterministic bounded overflow pages", () => {
    const rows = [
      session({ row_id: "current", ref: "current", tier: "current" }),
      session({ row_id: "recent", ref: "recent", tier: "recent" }),
    ];
    const [node] = projectNodes([project({ sessions: rows, more_current: 7, more_recent: 5 })], closed);
    const overflow = node?.children.at(-1);
    expect(node?.children.map((child) => child.id)).toEqual([
      projectRowId("p1", "current"),
      projectRowId("p1", "recent"),
      "projectnode:p1:overflow",
    ]);
    expect(overflow).toMatchObject({ kind: "overflow", count: 12 });
    expect(overflow && "pages" in overflow ? overflow.pages[0] : undefined).toMatchObject({ offset: 1, limit: 7 });
  });
  test("gives an unloaded nonempty project a branch while its root loads", () => {
    const [node] = projectNodes([project({ session_count: 2 })], closed);
    expect(node?.children).toEqual([{ id: "projectnode:p1:loading", kind: "loading" }]);
  });
  test("diverts archived sessions and preserves same-name project labels", () => {
    const a = project({
      key: "a",
      name: "frontend",
      working_dir: "/repoA/frontend",
      sessions: [session({ tier: "archived", ref: "old-a", row_id: "navigation:old-a" })],
    });
    const b = project({ key: "b", name: "frontend", working_dir: "/repoB/frontend" });
    expect(projectNodes([a, b], closed).map((row) => row.displayName)).toEqual([
      "frontend (repoA)",
      "frontend (repoB)",
    ]);
    const groupFold = archivedSessionGroups([a], closed, NO_SOURCES)[0]?.children[0];
    expect(groupFold).toMatchObject({
      id: archiveDateFoldId("archivedgroup:a", "unknown"),
      kind: "archive-date",
      bucket: "unknown",
    });
    expect(groupFold?.kind === "archive-date" ? groupFold.children[0] : undefined).toMatchObject({
      id: projectRowId("a", "old-a"),
    });
  });
  test("labels same-named projects that also share a path with their host", () => {
    const sources: Source[] = [
      { id: "local", label: "this host", kind: "local", online: true },
      { id: "devbox", label: "devbox", kind: "appwire", online: true },
    ];
    const here = project({
      key: "here",
      name: "evener",
      working_dir: "/Users/jesse/src/evener",
      sources: ["local"],
    });
    const there = project({
      key: "there",
      name: "evener",
      working_dir: "/Users/jesse/src/evener",
      sources: ["devbox"],
    });
    const elsewhere = project({
      key: "elsewhere",
      name: "evener",
      working_dir: "/tmp/evener",
      sources: ["local"],
    });
    expect(projectNodes([here, there, elsewhere], closed, sources).map((row) => row.displayName)).toEqual([
      "evener (this host)",
      "evener (devbox)",
      "evener (tmp)",
    ]);
  });
  test("keeps two directories apart when each host holds both", () => {
    const sources: Source[] = [
      { id: "local", label: "this host", kind: "local", online: true },
      { id: "devbox", label: "devbox", kind: "appwire", online: true },
    ];
    const at = (key: string, working_dir: string, host: string) =>
      project({ key, name: "frontend", working_dir, sources: [host] });
    const rows = [
      at("a-here", "/work/app-a/frontend", "local"),
      at("a-there", "/work/app-a/frontend", "devbox"),
      at("b-here", "/work/app-b/frontend", "local"),
      at("b-there", "/work/app-b/frontend", "devbox"),
    ];
    expect(projectNodes(rows, closed, sources).map((row) => row.displayName)).toEqual([
      "frontend (app-a on this host)",
      "frontend (app-a on devbox)",
      "frontend (app-b on this host)",
      "frontend (app-b on devbox)",
    ]);
  });
  test("the rail filter still finds a host-labelled project by its path", () => {
    const sources: Source[] = [
      { id: "local", label: "this host", kind: "local", online: true },
      { id: "devbox", label: "devbox", kind: "appwire", online: true },
    ];
    const here = project({
      key: "here",
      name: "evener",
      working_dir: "/Users/jesse/src/evener",
      sources: ["local"],
    });
    const there = project({
      key: "there",
      name: "evener",
      working_dir: "/Users/jesse/src/evener",
      sources: ["devbox"],
    });
    const nodes = projectNodes([here, there], closed, sources);
    const filtered = filterRailNodes(nodes, createRailFilterContext("src", sources, new Map())!);
    expect(filtered.map((row) => row.id)).toEqual(nodes.map((row) => row.id));
    const withSession = projectNodes(
      [{ ...here, sessions: [session({ title: "Refactor parser" })] }, there],
      closed,
      sources,
    );
    const byPathAndTitle = filterRailNodes(withSession, createRailFilterContext("src refactor", sources, new Map())!);
    expect(byPathAndTitle.map((row) => row.id)).toEqual(["projectnode:here"]);
    expect(byPathAndTitle[0]?.children?.map((row) => row.id)).toEqual(withSession[0]?.children?.map((row) => row.id));
  });
  test("counts archived rows plus archived remainder in active and test projects", () => {
    const active = project({ sessions: [session({ tier: "archived" })], more_archived: 4 });
    expect(archivedCount([], [active])).toBe(5);
  });
  test("keeps archived stubs visible with a loading child and hydrated roots projectable", () => {
    const stub = project({ key: "archived", is_archived: true, session_count: 3 });
    expect(archivedProjectNodes([stub], new Map(), closed, NO_SOURCES)[0]?.children[0]).toMatchObject({
      kind: "loading",
    });
    const hydrated = project({
      ...stub,
      sessions: [session({ ref: "old", row_id: "navigation:old" })],
      more_archived: 2,
    });
    const hydratedChildren = archivedProjectNodes([stub], new Map([["archived", hydrated]]), closed, NO_SOURCES)[0]
      ?.children;
    expect(hydratedChildren?.map((row) => row.id)).toEqual([
      archiveDateFoldId("projectnode:archived", "unknown"),
      "projectnode:archived:overflow",
    ]);
    expect(hydratedChildren?.[0]?.kind === "archive-date" ? hydratedChildren[0].children[0]?.id : undefined).toBe(
      projectRowId("archived", "old"),
    );
    expect(archivedCount([stub], [])).toBe(3);
    expect(archivedCount([hydrated], [])).toBe(3);
  });
  test("memoizes project and archived builders from complete child dependencies", () => {
    const active = project({
      key: "active",
      sessions: [session({ ref: "current", row_id: "current", state: "active" })],
    });
    const archivedInActive = project({
      key: "mixed",
      sessions: [session({ ref: "old", row_id: "old", tier: "archived" })],
    });
    const archivedStub = project({ key: "archived", is_archived: true, session_count: 1 });
    const archivedSibling = project({ key: "archived-sibling", is_archived: true, session_count: 1 });
    const archivedDetail = project({
      key: "archived",
      is_archived: true,
      sessions: [session({ ref: "detail", row_id: "detail", title: "Before" })],
    });
    const siblingDetail = project({
      key: "archived-sibling",
      is_archived: true,
      sessions: [session({ ref: "sibling-detail", row_id: "sibling-detail" })],
    });
    const details = new Map([
      [archivedStub.key, archivedDetail],
      [archivedSibling.key, siblingDetail],
    ]);

    const activeBefore = projectNodes([active], closed)[0];
    const activeRepeated = projectNodes([active], closed)[0];
    expect(activeRepeated).toBe(activeBefore);
    expect(activeRepeated?.children).toBe(activeBefore?.children);

    const groupBefore = archivedSessionGroups([archivedInActive], closed, NO_SOURCES)[0];
    const groupRepeated = archivedSessionGroups([archivedInActive], closed, NO_SOURCES)[0];
    expect(groupRepeated).toBe(groupBefore);
    expect(groupRepeated?.children).toBe(groupBefore?.children);

    const archivedBefore = archivedProjectNodes([archivedStub, archivedSibling], details, closed, NO_SOURCES);
    const archivedRepeated = archivedProjectNodes([archivedStub, archivedSibling], details, closed, NO_SOURCES);
    expect(archivedRepeated[0]).toBe(archivedBefore[0]);
    expect(archivedRepeated[0]?.children).toBe(archivedBefore[0]?.children);
    expect(archivedRepeated[1]).toBe(archivedBefore[1]);

    const changedDetail = {
      ...archivedDetail,
      sessions: [{ ...archivedDetail.sessions[0], title: "After" } as RailSession],
    };
    const archivedAfter = archivedProjectNodes(
      [archivedStub, archivedSibling],
      new Map([
        [archivedStub.key, changedDetail],
        [archivedSibling.key, siblingDetail],
      ]),
      closed,
      NO_SOURCES,
    );
    expect(archivedAfter[0]).not.toBe(archivedBefore[0]);
    const changedFold = archivedAfter[0]?.children[0];
    expect(changedFold).toMatchObject({ kind: "archive-date" });
    expect(changedFold?.kind === "archive-date" ? changedFold.children[0] : undefined).toMatchObject({
      session: { title: "After" },
    });
    expect(archivedAfter[1]).toBe(archivedBefore[1]);
    expect(archivedAfter[1]?.children).toBe(archivedBefore[1]?.children);
  });
  test("uses persisted overrides and flat membership for deep-link reveal", () => {
    const p = project({ key: "p1", sessions: [session({ ref: "top", row_id: "top" })] });
    expect(overrideLookup(new Map([["x", true]]))("x", false)).toBe(true);
    expect(revealExpansionIds([p], noLiveFold, "top", "flat")).toEqual(["projectnode:p1"]);
    expect(revealExpansionIds([p], noLiveFold, "missing", "flat")).toEqual([]);
  });
});

// Host grouping (the rail's organize-by setting): the pure reshaping of the
// same project/session nodes over the manifest's sources. Host-first makes
// hosts the top groups; project-first inserts host branches inside each
// project; the Live section groups under host subheaders whenever its rows
// span more than one host. No wire data beyond session host_id and each
// project's sources.
describe("host grouping (organize by)", () => {
  const sources: Source[] = [
    { id: "local", label: "this host", kind: "local", online: true },
    { id: "devbox", label: "devbox", kind: "appwire", online: true },
    { id: "render-farm", label: "render-farm", kind: "appwire", online: true },
    { id: "ci-runner", label: "ci-runner", kind: "appwire", online: false },
  ];
  const on = (host: string, ref: string, overrides: Partial<RailSession> = {}) =>
    session({
      row_id: `navigation:${host}:${ref}`,
      ref: `${host}:${ref}`,
      session_id: ref,
      host_id: host,
      ...overrides,
    });
  // The grouped-row assertions read children ids through kind guards (a
  // plain "children" in check cannot narrow the base type's optional
  // property), so the guard itself lives here once.
  const childIds = (node: RailNode | undefined): string[] =>
    (node?.kind === "project" || node?.kind === "host" ? node.children : []).map((child) => child.id);

  test("hostProjectNodes orders hosts this host first, then online alphabetically, offline last, and hides empty hosts", () => {
    const render = project({ key: "render", sources: ["render-farm"], sessions: [on("render-farm", "r1")] });
    const ci = project({ key: "ci", sources: ["ci-runner"], sessions: [on("ci-runner", "c1")] });
    const dev = project({ key: "dev", sources: ["devbox"], sessions: [on("devbox", "d1")] });
    const home = project({ key: "home", sources: ["local"], sessions: [on("local", "h1")] });
    const nodes = hostProjectNodes([render, ci, dev, home], sources, closed);
    expect(nodes.map((node) => node.id)).toEqual(["host:local", "host:devbox", "host:render-farm", "host:ci-runner"]);
  });

  test("hostProjectNodes keeps a copy's directory label, since its host heading names the host", () => {
    const here = project({
      key: "here",
      name: "evener",
      working_dir: "/Users/jesse/src/evener",
      sources: ["local"],
    });
    const there = project({
      key: "there",
      name: "evener",
      working_dir: "/Users/jesse/src/evener",
      sources: ["devbox"],
    });
    const copies = hostProjectNodes([here, there], sources, closed)
      .flatMap((node) => node.children)
      .filter((child) => child.kind === "project");
    expect(copies.map((copy) => copy.displayName)).toEqual(["evener (src)", "evener (src)"]);
  });

  test("hostProjectNodes nests a copy of each project under every owning host, holding only that host's sessions", () => {
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1"), on("devbox", "d1"), on("devbox", "d2", { state: "awaiting" })],
    });
    const nodes = hostProjectNodes([evener], sources, closed);
    const local = nodes.find((node) => node.id === "host:local");
    const devbox = nodes.find((node) => node.id === "host:devbox");
    expect(local?.kind).toBe("host");
    expect(local?.children.map((child) => child.id)).toEqual(["projectnode:evener@local"]);
    const localCopy = local?.children[0];
    expect(localCopy).toMatchObject({ kind: "project", project: { key: "evener" } });
    expect(childIds(localCopy)).toEqual([projectRowId("evener", "local:l1")]);
    // The wire order survives the per-host filter.
    expect(devbox?.children.map((child) => child.id)).toEqual(["projectnode:evener@devbox"]);
    const devboxCopy = devbox?.children[0];
    expect(childIds(devboxCopy)).toEqual([projectRowId("evener", "devbox:d1"), projectRowId("evener", "devbox:d2")]);
  });

  test("hostProjectNodes re-ids the project's overflow under the one copy that carries it", () => {
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1"), on("devbox", "d1")],
      more_current: 7,
    });
    const nodes = hostProjectNodes([evener], sources, closed);
    const localCopy = nodes.find((node) => node.id === "host:local")?.children[0];
    const devboxCopy = nodes.find((node) => node.id === "host:devbox")?.children[0];
    const localOverflow = localCopy?.kind === "project" ? localCopy.children.at(-1) : undefined;
    expect(localOverflow).toMatchObject({ id: "projectnode:evener@local:overflow", kind: "overflow", count: 7 });
    // The overflow is the project's, so exactly one copy - the first in rail
    // order - carries it; the other host's copy keeps only its own rows.
    expect(devboxCopy?.kind === "project" ? childIds(devboxCopy) : []).toEqual([projectRowId("evener", "devbox:d1")]);
  });

  test("hostProjectNodes keeps the loading placeholder on an unloaded project's copies and places projects missing sources by their sessions", () => {
    const unloaded = project({ key: "unloaded", sources: ["local", "devbox"], session_count: 2 });
    const noSources = project({ key: "bare", sessions: [on("devbox", "d1")] });
    const nodes = hostProjectNodes([unloaded, noSources], sources, closed);
    const local = nodes.find((node) => node.id === "host:local");
    const devbox = nodes.find((node) => node.id === "host:devbox");
    const unloadedUnderLocal = local?.children.find((child) => child.id === "projectnode:unloaded@local");
    expect(unloadedUnderLocal?.kind === "project" ? unloadedUnderLocal.children : []).toEqual([
      { id: "projectnode:unloaded@local:loading", kind: "loading" },
    ]);
    const unloadedUnderDevbox = devbox?.children.find((child) => child.id === "projectnode:unloaded@devbox");
    expect(unloadedUnderDevbox?.kind === "project" ? unloadedUnderDevbox.children : []).toEqual([
      { id: "projectnode:unloaded@devbox:loading", kind: "loading" },
    ]);
    // No sources field: placement falls back to the hosts its own rows name.
    expect(local?.children.some((child) => child.id === "projectnode:bare@local")).toBe(false);
    expect(devbox?.children.map((child) => child.id)).toContain("projectnode:bare@devbox");
  });

  test("projectNodesWithHostBranches inserts host branches inside a loaded project, overflow stays at the project level", () => {
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1"), on("devbox", "d1")],
      more_current: 7,
    });
    const [node] = projectNodesWithHostBranches([evener], sources, closed);
    expect(node?.children.map((child) => child.id)).toEqual([
      "projectnode:evener@host:local",
      "projectnode:evener@host:devbox",
      "projectnode:evener:overflow",
    ]);
    const localBranch = node?.children[0];
    expect(localBranch).toMatchObject({ kind: "host", host: { id: "local" } });
    expect(childIds(localBranch)).toEqual([projectRowId("evener", "local:l1")]);
  });

  test("projectNodesWithHostBranches leaves an unloaded project's loading placeholder alone", () => {
    const [node] = projectNodesWithHostBranches([project({ key: "p1", session_count: 2 })], sources, closed);
    expect(node?.children).toEqual([{ id: "projectnode:p1:loading", kind: "loading" }]);
  });

  test("project-first keeps single-host rows flat, and host-first renders the project overflow on one copy only", () => {
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1")],
      more_current: 7,
    });
    // Project-first: only one host has loaded rows, so the project keeps
    // today's flat children - a lone "this host" branch would bury every
    // session one expansion deeper for no grouping gained.
    const [branchNode] = projectNodesWithHostBranches([evener], sources, closed);
    expect(childIds(branchNode)).toEqual([projectRowId("evener", "local:l1"), "projectnode:evener:overflow"]);
    // Host-first: the overflow is the PROJECT's, so it renders once - on the
    // first copy in rail order - instead of claiming "+7" under every host.
    // The empty devbox copy stays: revealed rows land under their hosts, and
    // a deep link still expands it.
    const hosts = hostProjectNodes([evener], sources, closed);
    const localCopy = hosts.find((node) => node.id === "host:local")?.children[0];
    const devboxCopy = hosts.find((node) => node.id === "host:devbox")?.children[0];
    expect(childIds(localCopy)).toEqual([projectRowId("evener", "local:l1"), "projectnode:evener@local:overflow"]);
    expect(childIds(devboxCopy)).toEqual([]);
  });

  // A deep-link reveal has to walk the same ids the grouped builders mint,
  // or the row it targets stays hidden behind a group that never opens.
  test("revealExpansionIds walks the host-first chain: the host group, then the project's copy", () => {
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("devbox", "d1"), on("local", "l1")],
    });
    expect(revealExpansionIds([evener], noLiveFold, "devbox:d1", "host-project")).toEqual([
      "host:devbox",
      "projectnode:evener@devbox",
    ]);
    expect(revealExpansionIds([evener], noLiveFold, "devbox:d1", "flat")).toEqual(["projectnode:evener"]);
  });

  test("revealExpansionIds walks the project-first chain: the project, then its per-host branch", () => {
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1"), on("devbox", "d1")],
    });
    expect(revealExpansionIds([evener], noLiveFold, "devbox:d1", "project-host")).toEqual([
      "projectnode:evener",
      "projectnode:evener@host:devbox",
    ]);
    // Single-host rows render flat children, so the chain stops at the
    // project fold - a branch id would name a fold that does not exist.
    const solo = project({ key: "solo", sources: ["local", "devbox"], sessions: [on("devbox", "d1")] });
    expect(revealExpansionIds([solo], noLiveFold, "devbox:d1", "project-host")).toEqual(["projectnode:solo"]);
  });

  test("revealExpansionIds does not walk nested summaries: a subagent ref names no rail row", () => {
    // The rail's lists carry top-level rows only, so a ref that exists only as
    // a nested summary (a subagent, a fork original) finds nothing here. Its
    // reveal resolves through the location lookup instead, which names the
    // top-level carrier (top_level_ref) whose row renders.
    const nested = project({
      key: "evener",
      sources: ["local"],
      sessions: [session({ ref: "root", row_id: "root", host_id: "local", children: [on("devbox", "child")] })],
    });
    expect(revealExpansionIds([nested], noLiveFold, "devbox:child", "host-project")).toEqual([]);
    expect(revealExpansionIds([nested], noLiveFold, "devbox:child", "flat")).toEqual([]);
  });

  test("revealExpansionIds opens the project fold for a top-level row, adding the host branch only when rows span hosts", () => {
    const carrier = on("local", "root");
    const solo = project({ key: "evener", sources: ["local"], sessions: [carrier] });
    expect(revealExpansionIds([solo], noLiveFold, "local:root", "flat")).toEqual(["projectnode:evener"]);
    expect(revealExpansionIds([solo], noLiveFold, "local:root", "project-host")).toEqual(["projectnode:evener"]);
    // A project whose rows span hosts adds its per-host branch first.
    const spread = project({
      key: "spread",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1"), on("devbox", "d2"), carrier],
    });
    expect(revealExpansionIds([spread], noLiveFold, "local:root", "project-host")).toEqual([
      "projectnode:spread",
      "projectnode:spread@host:local",
    ]);
  });

  test("revealExpansionIds routes an archived-tier row to the archived group fold", () => {
    const archived = project({ key: "old", sessions: [on("local", "achild", { tier: "archived" })] });
    expect(revealExpansionIds([archived], noLiveFold, "local:achild", "host-project")).toEqual([
      "archivedgroup:old",
      archiveDateFoldId("archivedgroup:old", "unknown"),
    ]);
    expect(revealExpansionIds([archived], noLiveFold, "local:achild", "flat", { rowsUnderProjectNode: true })).toEqual([
      "projectnode:old",
      archiveDateFoldId("projectnode:old", "unknown"),
    ]);
  });

  test("revealExpansionIds falls back to the Live fold for a row no loaded project holds", () => {
    const liveFoldOf = (ref: string) => (ref === "devbox:d1" ? "liveband:working" : undefined);
    expect(revealExpansionIds([], liveFoldOf, "devbox:d1", "project-host")).toEqual(["liveband:working"]);
    expect(revealExpansionIds([], liveFoldOf, "devbox:d1", "flat")).toEqual(["liveband:working"]);
    expect(revealExpansionIds([], liveFoldOf, "local:l1", "project-host")).toEqual([]);
  });

  test("revealExpansionIds is empty for a ref nothing loaded holds (the location path owns it)", () => {
    expect(revealExpansionIds([], noLiveFold, "missing", "host-project")).toEqual([]);
  });

  test("host-first copies carry the host they nest under; the first speaks for the project", () => {
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1"), on("devbox", "d1")],
    });
    const hosts = hostProjectNodes([evener], sources, closed);
    const localCopy = hosts.find((node) => node.id === "host:local")?.children[0];
    const devboxCopy = hosts.find((node) => node.id === "host:devbox")?.children[0];
    // The first copy in rail order is the project's canonical copy: the
    // one that renders the project's aggregate facts (overflow, rollup)
    // instead of duplicating them under every host.
    expect(localCopy).toMatchObject({ kind: "project", spawnHost: "local", canonicalCopy: true });
    expect(devboxCopy).toMatchObject({ kind: "project", spawnHost: "devbox" });
    expect(devboxCopy).not.toHaveProperty("canonicalCopy");
    const [flat] = projectNodes([evener], closed);
    expect((flat as { spawnHost?: string } | undefined)?.spawnHost).toBeUndefined();
  });

  test("the canonical copy is the first host in rail order that has loaded rows", () => {
    // The hub sorts first in rail order but owns no loaded rows here: the
    // project's overflow must not render inside an empty host group, where
    // collapsing the group hides the project's only "+N older".
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("devbox", "d1"), on("devbox", "d2")],
    });
    const hosts = hostProjectNodes([evener], sources, closed);
    const emptyCopy = hosts.find((node) => node.id === "host:local")?.children[0];
    const rowsCopy = hosts.find((node) => node.id === "host:devbox")?.children[0];
    expect(emptyCopy).not.toHaveProperty("canonicalCopy");
    expect(rowsCopy).toMatchObject({ kind: "project", spawnHost: "devbox", canonicalCopy: true });
    // A project with no loaded rows anywhere (a stub) keeps the first host
    // in rail order, so the anchor is stable until rows land somewhere.
    const stub = project({ key: "stub", sources: ["local", "devbox"], sessions: [] });
    const stubHosts = hostProjectNodes([stub], sources, closed);
    expect(stubHosts.find((node) => node.id === "host:local")?.children[0]).toMatchObject({
      kind: "project",
      canonicalCopy: true,
    });
  });

  test("project-first rows name the host a launch targets, so a remote directory cannot fall back to this hub", () => {
    const hubbed = project({
      key: "hubbed",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1"), on("devbox", "d1")],
    });
    const remote = project({ key: "remote", sources: ["devbox"], sessions: [on("devbox", "d1")] });
    const rows = projectNodesWithHostBranches([hubbed, remote], sources, closed);
    // The hub owns the merged record, so its row launches here explicitly -
    // a remembered remote host cannot survive the click. The row stays the
    // project's ONE aggregate row, rollup and overflow included.
    expect(rows.find((node) => node.id === "projectnode:hubbed")).toMatchObject({
      spawnHost: "local",
      canonicalCopy: true,
    });
    // A remote-owned project names its host: the spawn draft prefills it
    // instead of silently launching a remote working_dir on this hub.
    expect(rows.find((node) => node.id === "projectnode:remote")).toMatchObject({ spawnHost: "devbox" });
    // The no-sources call stays hostless - the builder's contract for
    // callers with no manifest to read; the rail's flat tier passes its
    // display sources, so its rows do name a host (Rail.test.tsx pins
    // the launch URL).
    const [flat] = projectNodes([remote], closed);
    expect((flat as { spawnHost?: string } | undefined)?.spawnHost).toBeUndefined();
  });

  test("archived and test-run rows name their launch host, whatever the grouping", () => {
    const remote = project({
      key: "remote",
      sources: ["devbox"],
      sessions: [on("devbox", "a1", { tier: "archived" })],
    });
    // The Archived sessions section's group row and the whole-archived
    // project row both name the host: a remote-owned directory must not
    // fall back to this hub from an archived row either.
    expect(archivedSessionGroups([remote], closed, sources)[0]).toMatchObject({
      spawnHost: "devbox",
      canonicalCopy: true,
    });
    const whole = project({ key: "old", sources: ["devbox"], session_count: 3 });
    expect(archivedProjectNodes([whole], new Map(), closed, sources)[0]).toMatchObject({
      spawnHost: "devbox",
      canonicalCopy: true,
    });
    // Test-run project rows render flat but still name the host.
    const run = project({ key: "run", sources: ["devbox"], sessions: [on("devbox", "t1")] });
    expect(projectNodes([run], closed, sources)[0]).toMatchObject({
      spawnHost: "devbox",
      canonicalCopy: true,
    });
    // The no-sources call keeps the hostless contract even though no rail
    // tier uses it anymore: every tier passes its display sources.
    expect(projectNodes([run], closed)[0]).not.toHaveProperty("spawnHost");
  });

  test("an archived row re-renders its launch host when the project's ownership changes in place", () => {
    const owned = project({
      key: "remote",
      sources: ["devbox"],
      sessions: [on("devbox", "a1", { tier: "archived" })],
    });
    const before = archivedSessionGroups([owned], closed, sources)[0];
    expect(before).toMatchObject({ spawnHost: "devbox" });
    // Ownership flips while the global sources and the row's children stay
    // identical: the cache must not serve the old node's host - the same
    // compare cachedProjectNode does for the other tiers.
    owned.sources = ["local", "devbox"];
    const after = archivedSessionGroups([owned], closed, sources)[0];
    expect(after).toMatchObject({ spawnHost: "local" });
    expect(after).not.toBe(before);

    const stub = project({ key: "old", sources: ["devbox"], session_count: 3 });
    const stubBefore = archivedProjectNodes([stub], new Map(), closed, sources)[0];
    stub.sources = ["local", "devbox"];
    const stubAfter = archivedProjectNodes([stub], new Map(), closed, sources)[0];
    expect(stubAfter).toMatchObject({ spawnHost: "local" });
    expect(stubAfter).not.toBe(stubBefore);
  });

  test("a reveal routes an archived-tier row to the archived group fold, whatever the grouping", () => {
    const evener = project({
      key: "evener",
      sources: ["devbox"],
      sessions: [on("devbox", "a1", { tier: "archived" })],
    });
    expect(revealExpansionIds([evener], noLiveFold, "devbox:a1", "flat")).toEqual([
      "archivedgroup:evener",
      archiveDateFoldId("archivedgroup:evener", "unknown"),
    ]);
    expect(revealExpansionIds([evener], noLiveFold, "devbox:a1", "host-project")).toEqual([
      "archivedgroup:evener",
      archiveDateFoldId("archivedgroup:evener", "unknown"),
    ]);
  });

  test("a whole-archived project's rows reveal under its own node, not the archived group", () => {
    // archivedProjectNodes renders every row (whatever its tier) under the
    // project's own node, so the reveal must not route to the group fold.
    const old = project({ key: "old", sessions: [on("devbox", "a1", { tier: "archived" })] });
    expect(revealExpansionIds([old], noLiveFold, "devbox:a1", "flat", { rowsUnderProjectNode: true })).toEqual([
      "projectnode:old",
      archiveDateFoldId("projectnode:old", "unknown"),
    ]);
  });

  test("hosts order by their display labels, ties broken by id", () => {
    const labeled: Source[] = [
      { id: "local", label: "this host", kind: "local", online: true },
      { id: "zz-host", label: "Alpha box", kind: "appwire", online: true },
      { id: "mm-host", label: "Alpha box", kind: "appwire", online: true },
      { id: "aa-host", label: "Zeta farm", kind: "appwire", online: true },
    ];
    const alpha = project({ key: "alpha", sources: ["zz-host"], sessions: [on("zz-host", "z1")] });
    const twin = project({ key: "twin", sources: ["mm-host"], sessions: [on("mm-host", "m1")] });
    const zeta = project({ key: "zeta", sources: ["aa-host"], sessions: [on("aa-host", "a1")] });
    expect(hostProjectNodes([zeta, alpha, twin], labeled, closed).map((node) => node.id)).toEqual([
      "host:mm-host",
      "host:zz-host",
      "host:aa-host",
    ]);
  });

  test("a project-first host branch rebuilds when the manifest's source facts change", () => {
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1"), on("devbox", "d1")],
    });
    const devboxBranch = (nodes: readonly RailNode[]): HostRailNode | undefined =>
      nodes.find((child): child is HostRailNode => child.kind === "host" && child.host.id === "devbox");
    const local = (label: string): Source => ({ id: "local", label, kind: "local", online: true });
    const devbox = (label: string): Source => ({ id: "devbox", label, kind: "appwire", online: true });
    const before = projectNodesWithHostBranches([evener], [local("this host"), devbox("devbox")], closed);
    expect(devboxBranch(before[0]?.children ?? [])).toMatchObject({ host: { id: "devbox", label: "devbox" } });
    const after = projectNodesWithHostBranches([evener], [local("this host"), devbox("renamed box")], closed);
    expect(devboxBranch(after[0]?.children ?? [])).toMatchObject({ host: { id: "devbox", label: "renamed box" } });
  });

  test("an unchanged manifest refresh reuses the branch children it already built", () => {
    const evener = project({
      key: "evener",
      sources: ["local", "devbox"],
      sessions: [on("local", "l1"), on("devbox", "d1")],
    });
    const local = (): Source => ({ id: "local", label: "this host", kind: "local", online: true });
    const devbox = (): Source => ({ id: "devbox", label: "devbox", kind: "appwire", online: true });
    const first = projectNodesWithHostBranches([evener], [local(), devbox()], closed);
    // A revalidation hands back a NEW array carrying the SAME facts; the
    // cache must reuse the children, not mint a variant per refresh.
    const second = projectNodesWithHostBranches([evener], [local(), devbox()], closed);
    expect(second[0]?.children).toBe(first[0]?.children);
  });

  test("the overflow follows the first host in rail order when that order changes", () => {
    const evener = project({
      key: "evener",
      sources: ["devbox", "render-farm"],
      sessions: [on("devbox", "d1"), on("render-farm", "r1")],
      more_current: 7,
    });
    const online = (): Source[] => [
      { id: "devbox", label: "devbox", kind: "appwire", online: true },
      { id: "render-farm", label: "Alpha box", kind: "appwire", online: true },
    ];
    const offline = (): Source[] => [
      { id: "devbox", label: "devbox", kind: "appwire", online: true },
      { id: "render-farm", label: "Alpha box", kind: "appwire", online: false },
    ];
    // "Alpha box" sorts ahead of "devbox", so it carries the overflow.
    const first = hostProjectNodes([evener], online(), closed);
    const alphaCopy = first.find((node) => node.id === "host:render-farm")?.children[0];
    const devboxCopy = first.find((node) => node.id === "host:devbox")?.children[0];
    expect(childIds(alphaCopy)).toEqual([
      projectRowId("evener", "render-farm:r1"),
      "projectnode:evener@render-farm:overflow",
    ]);
    expect(childIds(devboxCopy)).toEqual([projectRowId("evener", "devbox:d1")]);
    // The farm drops offline and behind devbox; the overflow must move
    // with the new first host instead of duplicating or disappearing.
    const second = hostProjectNodes([evener], offline(), closed);
    const devboxAfter = second.find((node) => node.id === "host:devbox")?.children[0];
    const alphaAfter = second.find((node) => node.id === "host:render-farm")?.children[0];
    expect(childIds(devboxAfter)).toEqual([projectRowId("evener", "devbox:d1"), "projectnode:evener@devbox:overflow"]);
    expect(childIds(alphaAfter)).toEqual([projectRowId("evener", "render-farm:r1")]);
  });
});

describe("archived date folds", () => {
  // Wednesday, 16 December 2026 (local time).
  const NOW = new Date(2026, 11, 16, 12, 0, 0, 0).getTime();
  const SUNDAY_FIRST = 0;
  const localTime = (year: number, monthIndex: number, day: number, hour = 12): string =>
    new Date(year, monthIndex, day, hour, 0, 0, 0).toISOString();
  const dateFolds = (node: RailNode | undefined): ArchiveDateRailNode[] =>
    node?.kind === "project"
      ? node.children.filter((child): child is ArchiveDateRailNode => child.kind === "archive-date")
      : [];

  test("active archived groups emit non-empty buckets in fixed order with overflow as a sibling", () => {
    const rows = [
      session({ ref: "local:older", row_id: "navigation:older", tier: "archived", updated_at: localTime(2026, 9, 1) }),
      session({
        ref: "local:today",
        row_id: "navigation:today",
        tier: "archived",
        updated_at: localTime(2026, 11, 16, 9),
      }),
      session({ ref: "local:unknown", row_id: "navigation:unknown", tier: "archived" }),
      session({
        ref: "local:yesterday",
        row_id: "navigation:yesterday",
        tier: "archived",
        updated_at: localTime(2026, 11, 15, 9),
      }),
      session({
        ref: "local:thisWeek",
        row_id: "navigation:thisWeek",
        tier: "archived",
        updated_at: localTime(2026, 11, 13, 9),
      }),
      session({
        ref: "local:thisMonth",
        row_id: "navigation:thisMonth",
        tier: "archived",
        updated_at: localTime(2026, 11, 12, 9),
      }),
      session({
        ref: "local:lastMonth",
        row_id: "navigation:lastMonth",
        tier: "archived",
        updated_at: localTime(2026, 10, 1, 9),
      }),
    ];
    const node = archivedSessionGroups(
      [project({ key: "p1", sessions: rows, more_archived: 3 })],
      overrideLookup(new Map()),
      NO_SOURCES,
      NOW,
      SUNDAY_FIRST,
    )[0];
    const folds = dateFolds(node);
    expect(folds.map((fold) => fold.bucket)).toEqual([
      "today",
      "yesterday",
      "thisWeek",
      "thisMonth",
      "lastMonth",
      "older",
      "unknown",
    ]);
    expect(folds.map((fold) => fold.id)).toEqual([
      archiveDateFoldId("archivedgroup:p1", "today"),
      archiveDateFoldId("archivedgroup:p1", "yesterday"),
      archiveDateFoldId("archivedgroup:p1", "thisWeek"),
      archiveDateFoldId("archivedgroup:p1", "thisMonth"),
      archiveDateFoldId("archivedgroup:p1", "lastMonth"),
      archiveDateFoldId("archivedgroup:p1", "older"),
      archiveDateFoldId("archivedgroup:p1", "unknown"),
    ]);
    expect(folds.every((fold) => fold.expanded)).toBe(true);
    expect(folds.every((fold) => fold.children.every((child) => child.kind === "session"))).toBe(true);
    expect(folds[0]?.children.map((child) => child.id)).toEqual([projectRowId("p1", "local:today")]);
    expect(folds[1]?.children.map((child) => child.id)).toEqual([projectRowId("p1", "local:yesterday")]);
    expect(folds[2]?.children.map((child) => child.id)).toEqual([projectRowId("p1", "local:thisWeek")]);
    expect(folds[3]?.children.map((child) => child.id)).toEqual([projectRowId("p1", "local:thisMonth")]);
    expect(folds[4]?.children.map((child) => child.id)).toEqual([projectRowId("p1", "local:lastMonth")]);
    expect(folds[5]?.children.map((child) => child.id)).toEqual([projectRowId("p1", "local:older")]);
    expect(folds[6]?.children.map((child) => child.id)).toEqual([projectRowId("p1", "local:unknown")]);

    const sibling = node?.children.at(-1);
    expect(sibling).toMatchObject({ id: "archivedgroup:p1:overflow", kind: "overflow", count: 3 });
    const foldIds = folds.map((fold) => fold.id);
    const collapsed = archivedSessionGroups(
      [project({ key: "p1", sessions: rows, more_archived: 3 })],
      overrideLookup(new Map(foldIds.map((id) => [id, false]))),
      NO_SOURCES,
      NOW,
      SUNDAY_FIRST,
    )[0];
    expect(collapsed?.children.at(-1)).toMatchObject({
      id: "archivedgroup:p1:overflow",
      kind: "overflow",
      archiveFoldsCollapsed: true,
    });
    const oneOpen = archivedSessionGroups(
      [project({ key: "p1", sessions: rows, more_archived: 3 })],
      overrideLookup(new Map(foldIds.map((id, index) => [id, index === 0]))),
      NO_SOURCES,
      NOW,
      SUNDAY_FIRST,
    )[0];
    expect(oneOpen?.children.at(-1)).not.toHaveProperty("archiveFoldsCollapsed");
    expect(node?.children.map((child) => child.kind)).toEqual([
      "archive-date",
      "archive-date",
      "archive-date",
      "archive-date",
      "archive-date",
      "archive-date",
      "archive-date",
      "overflow",
    ]);
    expect(folds.flatMap((fold) => fold.children.map((child) => child.id))).not.toContain("archivedgroup:p1:overflow");
    expect(countSessionNodes(node ? [node] : [])).toBe(rows.length);
  });

  test("an explicit collapse override closes one bucket without affecting its siblings", () => {
    const p = project({
      key: "p",
      sessions: [
        session({
          ref: "local:today",
          row_id: "navigation:today",
          tier: "archived",
          updated_at: localTime(2026, 11, 16),
        }),
        session({
          ref: "local:yesterday",
          row_id: "navigation:yesterday",
          tier: "archived",
          updated_at: localTime(2026, 11, 15),
        }),
      ],
    });
    const collapsed = archiveDateFoldId("archivedgroup:p", "today");
    const folds = dateFolds(
      archivedSessionGroups([p], overrideLookup(new Map([[collapsed, false]])), NO_SOURCES, NOW, SUNDAY_FIRST)[0],
    );
    expect(folds.map((fold) => [fold.bucket, fold.expanded])).toEqual([
      ["today", false],
      ["yesterday", true],
    ]);
  });

  test("anchors buckets on updated_at and falls back to created_at", () => {
    const p = project({
      key: "p",
      sessions: [
        session({
          ref: "local:updated",
          row_id: "navigation:updated",
          tier: "archived",
          updated_at: localTime(2026, 11, 16),
          created_at: localTime(2026, 9, 1),
        }),
        session({
          ref: "local:created",
          row_id: "navigation:created",
          tier: "archived",
          created_at: localTime(2026, 11, 15),
        }),
      ],
    });
    const folds = dateFolds(archivedSessionGroups([p], closed, NO_SOURCES, NOW, SUNDAY_FIRST)[0]);
    expect(folds.map((fold) => fold.bucket)).toEqual(["today", "yesterday"]);
    expect(folds[0]?.children[0]?.id).toBe(projectRowId("p", "local:updated"));
    expect(folds[1]?.children[0]?.id).toBe(projectRowId("p", "local:created"));
  });

  test("hydrated archived projects fold detail sessions by bucket and keep forks under their rows", () => {
    const fork = session({
      ref: "local:fork",
      row_id: "navigation:fork",
      tier: "archived",
      kind: "fork",
    });
    const detailSession = session({
      ref: "local:arch",
      row_id: "navigation:arch",
      tier: "archived",
      updated_at: localTime(2026, 11, 15),
      children: [fork],
    });
    const stub = project({ key: "old", name: "Old", is_archived: true, session_count: 1 });
    const detail = project({ ...stub, sessions: [detailSession], more_archived: 2 });
    const node = archivedProjectNodes([stub], new Map([["old", detail]]), closed, NO_SOURCES, NOW, SUNDAY_FIRST)[0];
    const folds = dateFolds(node);
    expect(folds.map((fold) => fold.id)).toEqual([archiveDateFoldId("projectnode:old", "yesterday")]);
    expect(folds.map((fold) => fold.bucket)).toEqual(["yesterday"]);
    const row = folds[0]?.children[0];
    expect(row).toMatchObject({ kind: "session", id: projectRowId("old", "local:arch") });
    expect(row?.kind === "session" ? row.children : []).toMatchObject([
      { kind: "session", id: projectRowId("old", "local:fork") },
    ]);
    expect(node?.children.at(-1)).toMatchObject({ id: "projectnode:old:overflow", kind: "overflow", count: 2 });
    expect(node?.children.map((child) => child.kind)).toEqual(["archive-date", "overflow"]);
    // The nested fork original is also a session row and counts with its tree.
    expect(countSessionNodes(node ? [node] : [])).toBe(2);
  });

  test("revealExpansionIds opens the date fold for active-group and whole-archived rows, including forks", () => {
    const fork = session({
      ref: "local:fork",
      row_id: "navigation:fork",
      tier: "archived",
      kind: "fork",
    });
    const carrier = session({
      ref: "local:carrier",
      row_id: "navigation:carrier",
      tier: "archived",
      updated_at: localTime(2026, 11, 16),
      children: [fork],
    });
    const active = project({ key: "p", sessions: [carrier] });
    expect(
      revealExpansionIds([active], noLiveFold, "local:carrier", "flat", { now: NOW, weekStartsOn: SUNDAY_FIRST }),
    ).toEqual(["archivedgroup:p", archiveDateFoldId("archivedgroup:p", "today")]);
    expect(
      revealExpansionIds([active], noLiveFold, "local:fork", "flat", { now: NOW, weekStartsOn: SUNDAY_FIRST }),
    ).toEqual(["archivedgroup:p", archiveDateFoldId("archivedgroup:p", "today"), projectRowId("p", "local:carrier")]);

    const whole = project({
      key: "old",
      sessions: [
        session({
          ref: "local:away",
          row_id: "navigation:away",
          tier: "archived",
          updated_at: localTime(2026, 11, 15),
        }),
      ],
    });
    expect(
      revealExpansionIds([whole], noLiveFold, "local:away", "flat", {
        rowsUnderProjectNode: true,
        now: NOW,
        weekStartsOn: SUNDAY_FIRST,
      }),
    ).toEqual(["projectnode:old", archiveDateFoldId("projectnode:old", "yesterday")]);

    const wholeWithFork = project({ key: "old", sessions: [carrier] });
    expect(
      revealExpansionIds([wholeWithFork], noLiveFold, "local:fork", "flat", {
        rowsUnderProjectNode: true,
        now: NOW,
        weekStartsOn: SUNDAY_FIRST,
      }),
    ).toEqual(["projectnode:old", archiveDateFoldId("projectnode:old", "today"), projectRowId("old", "local:carrier")]);
  });

  test("filtering recurses through date folds and archived counts include grouped sessions", () => {
    const p = project({
      key: "p",
      name: "Proj",
      sessions: [
        session({
          ref: "local:today",
          row_id: "navigation:today",
          tier: "archived",
          title: "Recent archived task",
          updated_at: localTime(2026, 11, 16),
        }),
        session({
          ref: "local:older",
          row_id: "navigation:older",
          tier: "archived",
          title: "Ancient archived task",
          updated_at: localTime(2026, 9, 1),
        }),
      ],
    });
    const nodes = archivedSessionGroups([p], closed, NO_SOURCES, NOW, SUNDAY_FIRST);
    const filtered = filterRailNodes(nodes, createRailFilterContext("ancient", NO_SOURCES, new Map(), NOW)!);
    expect(filtered).toHaveLength(1);
    const folds = dateFolds(filtered[0]);
    expect(folds.map((fold) => fold.bucket)).toEqual(["older"]);
    expect(folds[0]?.expanded).toBe(true);
    expect(folds[0]?.children.map((child) => child.id)).toEqual([projectRowId("p", "local:older")]);
    expect(countSessionNodes(nodes)).toBe(2);
    expect(countSessionNodes(filtered)).toBe(1);

    // A project-name match exposes every bucket the project owns.
    const byProject = filterRailNodes(nodes, createRailFilterContext("Proj", NO_SOURCES, new Map(), NOW)!);
    expect(dateFolds(byProject[0]).map((fold) => fold.bucket)).toEqual(["today", "older"]);
    expect(countSessionNodes(byProject)).toBe(2);
  });
});

test("compact receiver counts include all watches without loading descendant detail", () => {
  const child = session({ ref: "child", watch_count: 40, armed_watch_count: 40 });
  const root = session({ ref: "parent", watch_count: 5, armed_watch_count: 2, children: [child] });
  expect(activeWatchCount(root)).toBe(2);
  expect(activeWatchCount(child)).toBe(40);
  expect(watchCountLabel(2, 5)).toBe("5 watches · 2 armed");
  expect(watchCountLabel(40, 40)).toBe("40 watches");
});

test("effectiveSessionState keeps warning ahead of running work when awaiting_answer is set", () => {
  const s = session({ state: "warning", awaiting_answer: true, running_job_count: 1 });
  expect(effectiveSessionState(s)).toBe("warning");
});

// The row's own jobs and subagents no longer promote a rest to "active" here:
// the wake facts the dot's call sites pass say waiting instead, so the rail
// and the shared model keep one rule.
test("effectiveSessionState leaves a rest a rest, jobs and subagents aside", () => {
  expect(effectiveSessionState(session({ state: "idle", running_job_count: 2 }))).toBe("idle");
  expect(effectiveSessionState(session({ state: "idle", subagents: { running: 1, failed: 0, done: 0 } }))).toBe("idle");
  expect(effectiveSessionState(session({ state: "awaiting", running_job_count: 1 }))).toBe("awaiting");
  expect(effectiveSessionState(session({ state: "active", running_job_count: 0 }))).toBe("active");
});
