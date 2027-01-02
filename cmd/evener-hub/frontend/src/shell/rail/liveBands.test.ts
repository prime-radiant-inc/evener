import type { Source } from "@evener/appwire-client";
import { describe, expect, test } from "vitest";
import {
  holdLiveBands,
  liveBandFoldOf,
  liveBandId,
  liveBandNodes,
  liveBandRefs,
  liveCycleRefs,
  RAIL_BAND_ORDER,
  railLiveBands,
} from "./liveBands";
import type { BandRailNode, RailNode, RailSession, SessionRailNode } from "./railNodes";

function row(ref: string, overrides: Partial<RailSession> = {}): RailSession {
  const [host = "local", id = ref] = ref.split(":");
  return {
    ref,
    row_id: `navigation:${ref}`,
    host_id: host,
    session_id: id,
    title: ref,
    project: "Proj",
    state: "idle",
    kind: "session",
    live: true,
    children: [],
    ...overrides,
  };
}
const at = (minute: number) => new Date(Date.UTC(2026, 1, 1, 12, minute)).toISOString();
const refsOf = (rows: readonly { session: { ref: string } }[]) => rows.map((item) => item.session.ref);
const open = (_id: string, defaultExpanded: boolean) => defaultExpanded;
// The nodes a band builder returned that are bands: the union also carries the
// Needs-you band's own overflow row when the tier outgrew its loaded pages.
const bandsOf = (nodes: RailNode[]) => nodes.filter((node): node is BandRailNode => node.kind === "band");
const sessionsOf = (node: BandRailNode) =>
  node.children.filter((child): child is SessionRailNode => child.kind === "session");
const sources: Source[] = [
  { id: "local", label: "this host", kind: "local", online: true },
  { id: "devbox", label: "devbox", kind: "appwire", online: true },
  { id: "buildbox", label: "buildbox", kind: "appwire", online: false },
];

describe("railLiveBands", () => {
  test("orders each band by the default newest-created order, keeping untimestamped Working order", () => {
    const live = [
      row("local:warn", { state: "warning", updated_at: at(1) }),
      row("local:ask-new", { state: "awaiting", ask_pending: true, updated_at: at(9) }),
      row("local:ask-old", { state: "awaiting", ask_pending: true, updated_at: at(2) }),
      row("local:failed", { state: "errored", updated_at: at(8) }),
      row("local:work-b", { state: "active" }),
      row("local:work-a", { state: "active" }),
      row("local:idle-old", { created_at: at(3) }),
      row("local:idle-new", { created_at: at(7) }),
    ];
    const bands = railLiveBands(live, []);
    expect(refsOf(bands.needsYou)).toEqual(["local:ask-new", "local:failed", "local:ask-old", "local:warn"]);
    expect(refsOf(bands.working)).toEqual(["local:work-b", "local:work-a"]);
    expect(refsOf(bands.idle)).toEqual(["local:idle-new", "local:idle-old"]);
    expect(liveBandRefs(bands)).toEqual([
      ...refsOf(bands.needsYou),
      ...refsOf(bands.working),
      ...refsOf(bands.waiting),
      ...refsOf(bands.idle),
    ]);
  });

  test("orders each band by the chosen session order", () => {
    const olderCreatedRecentActivity = row("local:a", {
      state: "active",
      created_at: at(1),
      updated_at: at(9),
    });
    const newerCreatedOlderActivity = row("local:b", {
      state: "active",
      created_at: at(8),
      updated_at: at(2),
    });
    const live = [olderCreatedRecentActivity, newerCreatedOlderActivity];
    expect(refsOf(railLiveBands(live, [], undefined, "createdAt").working)).toEqual(["local:b", "local:a"]);
    expect(refsOf(railLiveBands(live, [], undefined, "lastActivity").working)).toEqual(["local:a", "local:b"]);
  });

  test.each(["createdAt", "lastActivity"] as const)(
    "a live Project Manager leads every band ahead of newer rows under %s order",
    (order) => {
      const pm = (ref: string, overrides: Partial<RailSession> = {}) =>
        row(ref, {
          manager: true,
          project_manager: true,
          live: true,
          created_at: at(1),
          updated_at: at(1),
          ...overrides,
        });
      const bands = railLiveBands(
        [
          pm("local:pm-needs", { state: "awaiting", ask_pending: true }),
          row("local:worker-needs", { state: "awaiting", ask_pending: true, created_at: at(9), updated_at: at(9) }),
          pm("local:pm-working", { state: "active" }),
          row("local:worker-working", { state: "active", created_at: at(9), updated_at: at(9) }),
          pm("local:pm-waiting", { state: "idle", wake_pending: true }),
          row("local:worker-waiting", { state: "idle", wake_pending: true, created_at: at(9), updated_at: at(9) }),
          pm("local:pm-idle"),
          row("local:worker-idle", { created_at: at(9), updated_at: at(9) }),
        ],
        [],
        undefined,
        order,
      );
      expect(refsOf(bands.needsYou)).toEqual(["local:pm-needs", "local:worker-needs"]);
      expect(refsOf(bands.working)).toEqual(["local:pm-working", "local:worker-working"]);
      expect(refsOf(bands.waiting)).toEqual(["local:pm-waiting", "local:worker-waiting"]);
      expect(refsOf(bands.idle)).toEqual(["local:pm-idle", "local:worker-idle"]);
    },
  );

  test("both session orders still order multiple live Project Managers and cycling", () => {
    const pm = (ref: string, created: number, updated: number) =>
      row(ref, {
        manager: true,
        project_manager: true,
        live: true,
        created_at: at(created),
        updated_at: at(updated),
      });
    const activityFirst = pm("local:pm-activity", 1, 9);
    const createdFirst = pm("local:pm-created", 8, 2);
    const worker = row("local:worker", { created_at: at(9), updated_at: at(9) });
    const live = [worker, activityFirst, createdFirst];
    expect(refsOf(railLiveBands(live, [], undefined, "createdAt").idle)).toEqual([
      "local:pm-created",
      "local:pm-activity",
      "local:worker",
    ]);
    expect(refsOf(railLiveBands(live, [], undefined, "lastActivity").idle)).toEqual([
      "local:pm-activity",
      "local:pm-created",
      "local:worker",
    ]);
    expect(liveCycleRefs(live, [], false, "createdAt")).toEqual([
      "local:pm-created",
      "local:pm-activity",
      "local:worker",
    ]);
    expect(liveCycleRefs(live, [], false, "lastActivity")).toEqual([
      "local:pm-activity",
      "local:pm-created",
      "local:worker",
    ]);
  });

  test.each(["createdAt", "lastActivity"] as const)(
    "past, ended and global Managers keep ordinary order under %s",
    (order) => {
      const live = [
        row("local:pm", {
          manager: true,
          project_manager: true,
          live: true,
          created_at: at(1),
          updated_at: at(1),
        }),
        row("local:ended", {
          manager: true,
          project_manager: true,
          live: false,
          state: "ended",
          created_at: at(8),
          updated_at: at(8),
        }),
        row("local:past", {
          manager: true,
          project_manager: true,
          live: false,
          created_at: at(7),
          updated_at: at(7),
        }),
        row("local:global", { manager: true, live: true, created_at: at(6), updated_at: at(6) }),
        row("local:worker", { created_at: at(9), updated_at: at(9) }),
      ];
      expect(refsOf(railLiveBands(live, [], undefined, order).idle)).toEqual([
        "local:pm",
        "local:worker",
        "local:ended",
        "local:past",
        "local:global",
      ]);
    },
  );

  test("breaks equal title and timestamp ties by session ref for display and cycling", () => {
    const first = row("local:a", {
      title: "Shared",
      created_at: at(1),
      row_id: "navigation:zeta:local:a",
    });
    const second = row("local:b", {
      title: "Shared",
      created_at: at(1),
      row_id: "navigation:alpha:local:b",
    });
    const live = [second, first];
    expect(refsOf(railLiveBands(live, []).idle)).toEqual(["local:a", "local:b"]);
    expect(liveCycleRefs(live, [], false)).toEqual(["local:a", "local:b"]);
  });

  test("a needs-you row beyond Live's loaded pages still shows, once", () => {
    const shared = row("local:both", { state: "awaiting", ask_pending: true });
    const bands = railLiveBands([shared, row("local:idle")], [shared, row("local:far", { state: "errored" })]);
    expect(refsOf(bands.needsYou)).toEqual(["local:far", "local:both"]);
    expect(liveBandRefs(bands)).toHaveLength(3);
  });

  test("waiting rests form their own band between working and idle", () => {
    const bands = railLiveBands(
      [
        row("local:turn", { state: "active" }),
        row("local:watch", { state: "idle", wake_pending: true }),
        row("local:dead", { state: "idle" }),
      ],
      [],
    );
    expect(RAIL_BAND_ORDER).toEqual(["needsYou", "working", "waiting", "idle"]);
    expect(bands.working.map((row) => row.session.ref)).toEqual(["local:turn"]);
    expect(bands.waiting.map((row) => row.session.ref)).toEqual(["local:watch"]);
    expect(bands.idle.map((row) => row.session.ref)).toEqual(["local:dead"]);
  });

  test("liveBandRefs walks Working, then Waiting, then Idle", () => {
    const bands = railLiveBands(
      [
        row("local:turn", { state: "active" }),
        row("local:watch", { state: "idle", wake_pending: true }),
        row("local:dead", { state: "idle" }),
      ],
      [],
    );
    expect(liveBandRefs(bands)).toEqual(["local:turn", "local:watch", "local:dead"]);
  });

  test("liveCycleRefs follows the chosen Live session order", () => {
    const olderCreatedRecentActivity = row("local:a", {
      state: "active",
      created_at: at(1),
      updated_at: at(9),
    });
    const newerCreatedOlderActivity = row("local:b", {
      state: "active",
      created_at: at(8),
      updated_at: at(2),
    });
    const live = [olderCreatedRecentActivity, newerCreatedOlderActivity];
    expect(liveCycleRefs(live, [], false, "createdAt")).toEqual(["local:b", "local:a"]);
    expect(liveCycleRefs(live, [], false, "lastActivity")).toEqual(["local:a", "local:b"]);
  });

  test("a resting session with a job still running waits in Waiting, after the running turns", () => {
    const bands = railLiveBands(
      [
        row("local:job", { state: "idle", running_job_count: 1, turn_ended_at: at(2) }),
        row("local:turn", { state: "active" }),
        row("local:dead", { state: "idle", turn_ended_at: at(9) }),
      ],
      [],
    );
    expect(bands.working.map((item) => [item.session.ref, item.state])).toEqual([["local:turn", "working"]]);
    expect(bands.waiting.map((item) => [item.session.ref, item.state])).toEqual([["local:job", "waiting"]]);
    expect(refsOf(bands.idle)).toEqual(["local:dead"]);
  });

  test("a rest waits in Waiting whatever wake source it owns, keeping its waiting class", () => {
    const bands = railLiveBands(
      [
        row("local:agents", { state: "awaiting", subagents: { running: 1, failed: 0, done: 0 } }),
        row("local:watched", { state: "idle", armed_watch_count: 1 }),
        row("local:flagged", { state: "idle", wake_pending: true }),
      ],
      [],
    );
    expect(refsOf(bands.working)).toEqual([]);
    expect(bands.idle).toEqual([]);
    expect(bands.waiting.map((item) => [item.session.ref, item.state])).toEqual([
      ["local:agents", "waiting"],
      ["local:flagged", "waiting"],
      ["local:watched", "waiting"],
    ]);
  });

  test("a warning that blocks nothing yields to a job still running, and a blocking one does not", () => {
    const bands = railLiveBands(
      [
        row("local:warn-job", { state: "warning", running_job_count: 1 }),
        row("local:warn-ask-job", { state: "warning", ask_pending: true, running_job_count: 1 }),
        row("local:failed-job", { state: "errored", running_job_count: 1 }),
        row("local:warn", { state: "warning" }),
      ],
      [],
    );
    expect(refsOf(bands.working)).toEqual(["local:warn-job"]);
    expect(refsOf(bands.needsYou)).toEqual(["local:failed-job", "local:warn-ask-job", "local:warn"]);
  });

  // Plan Review Focus #4: an awaited answer outranks running work, so a
  // background job or subagent never demotes the row out of Needs you.
  test("an awaited answer stays in Needs you while background work runs", () => {
    const bands = railLiveBands(
      [
        row("local:answer-job", {
          state: "awaiting",
          awaiting_answer: true,
          running_job_count: 1,
          updated_at: at(1),
        }),
        row("local:answer-agent", {
          state: "awaiting",
          awaiting_answer: true,
          subagents: { running: 1, failed: 0, done: 0 },
          updated_at: at(2),
        }),
      ],
      [],
    );
    expect(refsOf(bands.needsYou)).toEqual(["local:answer-agent", "local:answer-job"]);
    expect(bands.needsYou.map((item) => item.state)).toEqual(["awaitingAnswer", "awaitingAnswer"]);
    expect(bands.working).toEqual([]);
  });

  test("an approval only the needs-you section reports stays in Needs you over a Live copy that reads as working", () => {
    const live = row("local:esc", { state: "active" });
    const queued = { ...live, row_id: "navigation:needs_you:local:esc" };
    const bands = railLiveBands([live], [queued]);
    expect(refsOf(bands.needsYou)).toEqual(["local:esc"]);
    expect(bands.needsYou[0]?.state).toBe("approval");
    expect(bands.working).toEqual([]);
  });

  test("the needs-you section's copy of a session decides its band, whatever Live's copy says", () => {
    const asking = row("local:a", { state: "awaiting", ask_pending: true, updated_at: at(5) });
    for (const live of [
      row("local:a", { state: "active", updated_at: at(1) }),
      row("local:a", { state: "active", updated_at: at(9) }),
    ]) {
      const bands = railLiveBands([live, row("local:b")], [asking]);
      expect(refsOf(bands.needsYou)).toEqual(["local:a"]);
      expect(bands.needsYou[0]?.state).toBe("question");
      expect(bands.working).toEqual([]);
    }
    // A failure the attention read reports with the timestamp Live's copy
    // already had (the daemon died without another save) still shows.
    const crashed = row("local:c", { state: "errored", updated_at: at(3) });
    const retained = row("local:c", { state: "active", updated_at: at(3) });
    expect(railLiveBands([retained], [crashed]).needsYou[0]?.state).toBe("failed");
    // Once the section no longer lists it, Live's copy speaks again.
    expect(refsOf(railLiveBands([retained], []).working)).toEqual(["local:c"]);
  });

  test("a needs-you session the rail files as archived still shows: the hub's tier never decays", () => {
    const stale = row("local:stale", { state: "awaiting", ask_pending: true, archived: true });
    const bands = railLiveBands([row("local:idle")], [stale]);
    expect(refsOf(bands.needsYou)).toEqual(["local:stale"]);
  });

  test("while held, a row keeps the band and place it had, with its fresh facts; new rows join their band", () => {
    const before = railLiveBands([row("local:a", { state: "active" }), row("local:b"), row("local:gone")], []);
    const after = railLiveBands(
      [row("local:a", { state: "awaiting", ask_pending: true }), row("local:b"), row("local:new", { state: "active" })],
      [],
    );
    const hovered = holdLiveBands(before, after, "order");
    expect(refsOf(hovered.needsYou)).toEqual(["local:a"]);
    expect(refsOf(hovered.working)).toEqual(["local:new"]);
    expect(refsOf(hovered.idle)).toEqual(["local:b"]);
    const held = holdLiveBands(before, after);
    expect(refsOf(held.needsYou)).toEqual([]);
    expect(refsOf(held.working)).toEqual(["local:a", "local:new"]);
    expect(held.working[0]?.state).toBe("question");
    // A row the sections no longer supply stays, as it last was: the open
    // dialog may be its own.
    expect(refsOf(held.idle)).toEqual(["local:b", "local:gone"]);
    // Releasing the hold drops it.
    expect(liveBandRefs(after)).not.toContain("local:gone");
  });

  test("while held, a waiting row keeps its band, with its fresh facts", () => {
    const before = railLiveBands([row("local:watch", { state: "idle", wake_pending: true })], []);
    const after = railLiveBands(
      [row("local:watch", { state: "idle", wake_pending: true, running_job_command: "make test" })],
      [],
    );
    const held = holdLiveBands(before, after);
    expect(refsOf(held.waiting)).toEqual(["local:watch"]);
    expect(held.waiting[0]?.state).toBe("waiting");
    expect(held.waiting[0]?.session.running_job_command).toBe("make test");
  });

  test("a live row the shared model bands nowhere rests at the end of Idle instead of leaving Live", () => {
    const live = [
      row("buildbox:gone", { host_id: "buildbox", state: "active", offline: true }),
      row("local:unloaded", { state: "notLoaded" }),
      row("local:idle"),
    ];
    const bands = railLiveBands(live, []);
    expect(refsOf(bands.idle)).toEqual(["local:idle", "buildbox:gone", "local:unloaded"]);
    expect(liveBandRefs(bands).sort()).toEqual(live.map((item) => item.ref).sort());
  });

  test("names the fold that holds a ref, and none for a ref Live does not show", () => {
    const bands = railLiveBands([row("local:work", { state: "active" }), row("local:idle")], []);
    expect(liveBandFoldOf(bands, "local:work")).toBe(liveBandId("working"));
    expect(liveBandFoldOf(bands, "local:idle")).toBe(liveBandId("idle"));
    expect(liveBandFoldOf(bands, "local:missing")).toBeUndefined();
  });
});

describe("liveBandNodes", () => {
  test("renders a branch only for a band with rows, in band order, carrying each row's class", () => {
    const bands = railLiveBands([row("local:idle"), row("local:ask", { state: "awaiting", ask_pending: true })], []);
    const nodes = bandsOf(liveBandNodes(bands, sources, open));
    expect(nodes.map((node) => node.band)).toEqual(["needsYou", "idle"]);
    expect(nodes.map((node) => node.id)).toEqual([liveBandId("needsYou"), liveBandId("idle")]);
    const [needsYou] = nodes;
    expect(needsYou && sessionsOf(needsYou).map((child) => child.live)).toEqual(["question"]);
    expect(nodes.every((node) => node.expanded === true)).toBe(true);
  });

  test("a fold the reader closed stays closed", () => {
    const bands = railLiveBands([row("local:idle")], []);
    const [idle] = bandsOf(
      liveBandNodes(bands, sources, (id, fallback) => (id === liveBandId("idle") ? false : fallback)),
    );
    expect(idle?.expanded).toBe(false);
    expect(idle?.children).toHaveLength(1);
  });

  test("waiting rows draw their own band between Working and Idle", () => {
    const bands = railLiveBands(
      [
        row("local:turn", { state: "active" }),
        row("local:watch", { state: "idle", wake_pending: true }),
        row("local:dead", { state: "idle" }),
      ],
      [],
    );
    const nodes = bandsOf(liveBandNodes(bands, sources, open));
    expect(nodes.map((node) => node.band)).toEqual(["working", "waiting", "idle"]);
    const [, waiting, idle] = nodes;
    expect(waiting && sessionsOf(waiting).map((child) => child.session.ref)).toEqual(["local:watch"]);
    expect(idle && sessionsOf(idle).map((child) => child.session.ref)).toEqual(["local:dead"]);
  });

  test("names no host while Live sits on one host", () => {
    const bands = railLiveBands([row("devbox:a"), row("devbox:b")], []);
    const hosts = bandsOf(liveBandNodes(bands, sources, open)).flatMap((node) =>
      sessionsOf(node).map((child) => child.liveHost),
    );
    expect(hosts).toEqual([undefined, undefined]);
  });

  test("once Live spans hosts, only the rows away from this hub name theirs", () => {
    const bands = railLiveBands([row("local:a"), row("devbox:b"), row("devbox:c")], []);
    const named = new Map(
      bandsOf(liveBandNodes(bands, sources, open)).flatMap((node) =>
        sessionsOf(node).map((child) => [child.session.ref, child.liveHost?.label] as const),
      ),
    );
    expect(named.get("local:a")).toBeUndefined();
    expect(named.get("devbox:b")).toBe("devbox");
    expect(named.get("devbox:c")).toBe("devbox");
  });

  test("a row on an offline host says so even when it is the only host in Live", () => {
    const bands = railLiveBands([row("buildbox:a")], []);
    const [node] = bandsOf(liveBandNodes(bands, sources, open)).flatMap((band) => sessionsOf(band));
    expect(node?.liveHost).toEqual({ label: "buildbox", online: false });
  });

  test("a row keeps one identity whichever section supplied it, so it never remounts when Live's copy arrives", () => {
    const fromQueue = row("local:ask", {
      state: "awaiting",
      ask_pending: true,
      row_id: "navigation:needs_you:local:ask",
    });
    const fromLive = { ...fromQueue, row_id: "navigation:live:local:ask" };
    const idOf = (bands: ReturnType<typeof railLiveBands<RailSession>>) =>
      bandsOf(liveBandNodes(bands, sources, open))[0]?.children[0]?.id;
    expect(idOf(railLiveBands([], [fromQueue]))).toBe(idOf(railLiveBands([fromLive], [fromQueue])));
  });

  test("unchanged rows keep their nodes, so a rebuild re-renders nothing", () => {
    const live = [row("local:idle"), row("local:work", { state: "active" })];
    const first = liveBandNodes(railLiveBands(live, []), sources, open);
    const second = liveBandNodes(railLiveBands(live, []), sources, open);
    expect(second.map((node, index) => node === first[index])).toEqual([true, true]);
  });

  test("a row that changes class gets a fresh node in its new band", () => {
    const working = row("local:a", { state: "active" });
    const before = bandsOf(liveBandNodes(railLiveBands([working], []), sources, open))[0]?.children[0];
    const asking = { ...working, state: "awaiting", ask_pending: true };
    const after = bandsOf(liveBandNodes(railLiveBands([asking], []), sources, open));
    expect(after.map((node) => node.band)).toEqual(["needsYou"]);
    expect(after[0]?.children[0]).not.toBe(before);
  });

  test("the needs-you tier's own overflow rides last inside its band", () => {
    const nodes = liveBandNodes(
      railLiveBands([], [row("local:ask", { state: "awaiting", ask_pending: true })]),
      sources,
      open,
      { remaining: 12, offset: 1, limit: 50 },
    );
    const [needsYou] = bandsOf(nodes);
    expect(needsYou && nodes.length).toBe(1);
    const children = needsYou?.children ?? [];
    expect(children.map((child) => child.kind)).toEqual(["session", "overflow"]);
    expect(children.at(-1)).toMatchObject({ count: 12, pages: [{ section: "needs_you", offset: 1, limit: 50 }] });
    // The fold above this row already says which list it speaks for, so the
    // row stays compact and names no band.
    expect(children.at(-1)).not.toHaveProperty("scope");
  });

  test("a settled needs-you tier leaves no overflow row, and no other band grows one", () => {
    const live = [row("local:ask", { state: "awaiting", ask_pending: true }), row("local:idle")];
    const settled = liveBandNodes(railLiveBands(live, []), sources, open, { remaining: 0, offset: 2, limit: 50 });
    expect(settled.flatMap((node) => (node.kind === "band" ? node.children : [])).map((child) => child.kind)).toEqual([
      "session",
      "session",
    ]);
    const paged = liveBandNodes(railLiveBands(live, []), sources, open, { remaining: 5, offset: 2, limit: 50 });
    expect(bandsOf(paged).map((node) => [node.band, node.children.map((child) => child.kind)])).toEqual([
      ["needsYou", ["session", "overflow"]],
      ["idle", ["session"]],
    ]);
  });

  test("a needs-you tier with no row drawing its band still offers the rest", () => {
    // The tier's one loaded row is a warning whose background job still runs,
    // so the rail presents it as working and no Needs-you band renders.
    const busy = row("local:busy", { state: "warning", running_job_count: 1 });
    const nodes = liveBandNodes(railLiveBands([], [busy]), sources, open, { remaining: 3, offset: 1, limit: 50 });
    expect(bandsOf(nodes).map((node) => node.band)).toEqual(["working"]);
    expect(nodes.map((node) => node.kind)).toEqual(["band", "overflow"]);
    // This row renders with no band above it and can end up beside Live's own
    // page row: it names the tier it pages. The copy inside a band does not -
    // the band's fold already says which rows it speaks for.
    expect(nodes.at(-1)).toMatchObject({ scope: "needsYou" });
  });
});

describe("live unread", () => {
  test("carries the shared unseen mark without moving a row out of its band", () => {
    const live = [
      row("local:done", { turn_ended_at: at(3), unseen: true }),
      // Read (the person already saw the reply) yet still needs them.
      row("local:ask", { state: "awaiting", ask_pending: true, turn_ended_at: at(4) }),
    ];
    const read = new Set(["local:ask"]);
    const bands = railLiveBands(live, [], (item) => read.has(item.ref));

    expect(bands.idle.map((item) => [item.session.ref, item.unseen])).toEqual([["local:done", true]]);
    expect(bands.needsYou.map((item) => [item.session.ref, item.unseen])).toEqual([["local:ask", false]]);
  });

  test("a Live row's node carries the mark, and a mark change earns a fresh node", () => {
    const unread = row("local:a", { turn_ended_at: at(3) });
    const bands = railLiveBands([unread], [], () => false);
    const first = bandsOf(liveBandNodes(bands, sources, open))[0];
    expect(first && sessionsOf(first)[0]?.unseen).toBe(true);

    const read = railLiveBands([unread], [], () => true);
    const second = bandsOf(liveBandNodes(read, sources, open))[0];
    // Absent reads as seen; the cached node must not keep the old mark.
    expect(second).not.toBe(first);
    expect(second && sessionsOf(second)[0]?.unseen).toBeUndefined();
  });
});

describe("liveCycleRefs", () => {
  test("is the order on screen once Live has loaded", () => {
    const live = [row("local:idle"), row("local:work", { state: "active" })];
    expect(liveCycleRefs(live, [], false)).toEqual(["local:work", "local:idle"]);
  });

  test("is empty while Live itself has not loaded, even if needs-you rows already show", () => {
    const asking = row("local:ask", { state: "awaiting", ask_pending: true });
    expect(liveCycleRefs([], [asking], true)).toEqual([]);
    expect(liveCycleRefs([], [asking], false)).toEqual(["local:ask"]);
  });
});
