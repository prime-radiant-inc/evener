// A small in-memory hub for the selftest and the benchmark: one session, spoken to over AppWire with the frame
// shapes in docs/appwire-protocol.md. It keeps the hub's promise about identity: one clientMutationId, one effect.

import { createHash } from "node:crypto";

export const REF = "local:s1";
const ID = "s1";
const CWD = "/work/demo";
const PROJECT = "work-demo";
const GENERATION = "gen1";
const CAPS = Object.fromEntries(
  "askFence voicePresentationContextV1 send steer interrupt compact clear forkFromTurn shutdown changeModel changeVisionModel queue goal sharedNotes rename skillInput commandInput fileInput stopSubagent pageBefore windowRead"
    .split(" ")
    .map((k) => [k, true]),
);
const DISPLAY = { revision: 0, config: { version: 1, content: { kind: "preset", level: "tools" }, advanced: { roundTimings: false, tokenCounts: false, estimatedCost: false, systemEvents: false, promptEvents: false, hookExits: "none" } } };

export class FakeHub {
  constructor(now) {
    this.now = now;
    this.turns = [];
    this.entries = 1;
    this.length = 1000;
    this.revision = 1;
    this.receipts = new Map();
    // Every mutation request the hub received, in order, for the caller's assertions.
    this.received = [];
    this.applied = [];
    this.active = null;
    this.title = "hello world";
    // Methods it never answers.
    this.silent = new Set();
    this.listRevision = 1;
    this.addTurn("hello world", "seed-mutation");
    this.finishTurn("first answer");
  }
  addTurn(text, clientMutationId) {
    const turn = { id: `turn_m${this.turns.length + 1}`, status: "inProgress", startedAt: this.now, version: ++this.revision, items: [] };
    this.turns.push(turn);
    this.active = turn;
    this.item(turn, { type: "userMessage", actor: { kind: "human" }, authorship: { author: { kind: "human" }, inherited: false }, text, clientMutationId });
    return turn;
  }
  item(turn, fields) {
    const entry = ++this.entries;
    const item = { id: `item_${entry}`, transcriptKey: `apptranscript-item-v2:${turn.id}:${entry}:0`, position: { entry, item: 0 }, turnId: turn.id, transcriptEntryIndex: entry, status: "completed", startedAt: this.now, version: ++this.revision, ...fields };
    turn.items.push(item);
    turn.version = this.revision;
    this.length += 100;
    return item;
  }
  finishTurn(text) {
    const turn = this.active;
    const item = this.item(turn, { type: "agentMessage", authorship: { author: { kind: "agent", sessionRef: REF }, inherited: false }, text, roundId: `r_${turn.id}` });
    turn.status = "completed";
    turn.completedAt = this.now;
    this.active = null;
    return item;
  }
  header(turn, items) {
    const { id, status, version, startedAt, completedAt } = turn;
    return { id, status, version, startedAt, ...(completedAt === undefined ? {} : { completedAt, durationMs: completedAt - startedAt }), itemsView: items === undefined ? "full" : "fragment", ...(items === undefined ? {} : { items }) };
  }
  snapshot() {
    return { incarnation: "inc1", length: this.length };
  }
  // The frames a live turn publishes about `item`.
  updated(turn, items) {
    return this.note("history/updated", { bootGeneration: "1", epoch: 0, snapshot: this.snapshot(), turns: [this.header(turn)], ...(items === undefined ? {} : { items }) });
  }
  status() {
    return this.note("thread/status/changed", {
      ...(this.active === null ? { endedTurnId: this.turns.at(-1).id } : { activeTurnId: this.active.id }),
      askPending: false,
      awaitingAnswer: false,
      capabilities: this.capabilities(),
      failedToolCalls: 0,
      status: { type: this.active === null ? "idle" : "active" },
    });
  }
  // Renames the session and answers with the frames every client gets about it.
  rename(title) {
    this.title = title;
    const revision = ++this.listRevision;
    return [
      this.note("evener/thread/name/changed", { name: title, source: "user" }),
      { method: "evener/navigation/invalidated", params: { generationId: GENERATION, sequence: revision, targets: [{ kind: "project", projectKey: PROJECT, revision }, { kind: "section", section: "live", revision }] } },
    ];
  }
  capabilities() {
    return { ...CAPS, send: this.active === null, clear: this.active === null };
  }
  note(method, params) {
    return { method, params: { threadId: ID, ref: REF, ...params } };
  }
  delta(text) {
    const key = `stream:r_${this.active.id}/1:agentMessage`;
    if (this.streaming !== key) {
      this.streaming = key;
      const roundId = `r_${this.active.id}`;
      return this.note("overlay/upserted", {
        bootGeneration: "1",
        item: { key, kind: "stream", turnId: this.active.id, roundId, streamId: `${roundId}/1`, item: { authorship: { author: { kind: "agent", sessionRef: REF }, inherited: false }, type: "agentMessage", id: key, turnId: this.active.id, text, status: "inProgress", roundId } },
      });
    }
    return this.note("overlay/delta", { key, field: "text", delta: text });
  }

  // Answers one client frame with the frames the hub sends back, in order.
  receive(frame) {
    const { id, method, params } = JSON.parse(frame);
    if (id === undefined || this.silent.has(method)) return [];
    const handler = METHODS[method];
    if (handler === undefined) return [{ id, error: { code: -32601, message: `method not found: ${method}` } }];
    const after = [];
    const result = handler.call(this, params ?? {}, after);
    return [result?.error === undefined ? { id, result } : { id, error: result.error }, ...after];
  }
  nav(name, metadata, entities, rootSlot, id = "", own = () => []) {
    const key = Buffer.from(id).toString("base64url");
    const prefix = `nav3/${name}/${name === "project" ? `//${key}/` : `${key}///`}/${metadata.offset ?? 0}/${metadata.limit ?? 0}`;
    const keyed = entities.map(({ kind, value }) => ({ key: `${prefix}/entity/${createHash("sha256").update(value.ref ?? value.key).digest("hex")}`, kind, value }));
    return {
      status: "ok",
      representation: "snapshot",
      generationId: GENERATION,
      revision: this.listRevision,
      etag: `W/"nav-${name}-${this.listRevision}"`,
      data: {
        metadata: { generation_id: GENERATION, revision: this.listRevision, ...metadata },
        entities: keyed,
        containers: [
          ...keyed.filter((e) => e.kind === "session").map((e) => ({ key: `${e.key}/children`, owner: { kind: "entity", slot: "children", entityKey: e.key }, children: [] })),
          ...own(keyed),
          ...(rootSlot === null ? [] : [{ key: `${prefix}/root/${rootSlot}`, owner: { kind: "resource_root", slot: rootSlot }, children: keyed.map((e) => e.key) }]),
        ],
      },
    };
  }
  row() {
    const at = new Date(this.turns[0].startedAt).toISOString();
    return { kind: "session", value: { ref: REF, host_id: "local", session_id: ID, title: this.title, project: "demo", state: "idle", kind: "session", rename: true, live: true, last_message: "first answer", model_name: "Sim 1", updated_at: at, created_at: at, turn_ended_at: at, seen_through: at, children: [] } };
  }
  context(scope) {
    return { context: { ref: REF, sessionId: ID, rootRef: REF, ancestors: [], ancestryKnown: true, epoch: "e1", availability: "live", reportPreview: true }, scope };
  }
  mutate(method, params, after, apply) {
    const { clientMutationId } = params;
    this.received.push({ method, clientMutationId, text: params.input?.find((i) => i.type === "text")?.text });
    const settled = this.receipts.get(clientMutationId);
    if (settled !== undefined) return { ...settled, receipt: { ...settled.receipt, disposition: "replayed" } };
    this.applied.push(clientMutationId);
    const result = apply({ clientMutationId, disposition: "applied", threadId: ID, instanceId: ID, projectionState: "pending" });
    this.receipts.set(clientMutationId, result);
    return result;
  }
}

const METHODS = {
  initialize() {
    return {
      serverInfo: { name: "evener-hub", version: "0.1.0", buildVersion: "dev", os: "linux", arch: "amd64", hubName: "sim" },
      protocolVersion: "evener-appwire-v7",
      sourceId: "local",
      features: Object.fromEntries("sessionTools threadList threadTurnsList turnStart turnSteer threadClear threadShutdown forkFromTurn tasks transcriptList modelList directoryComplete auth transcriptDisplaySettings keybindingsSettings threadStartIdempotency fileInput mutationStatusV1 historyOutlineV1 navigationProjectSort".split(" ").map((k) => [k, true])),
      navigation: { version: 1, generationId: GENERATION, sequence: this.listRevision, readVersions: [3] },
    };
  },
  ping: () => ({}),
  "evener/command/list": () => ({ commands: null }),
  "evener/settings/transcriptDisplay/get": () => ({ desktop: DISPLAY, mobile: DISPLAY }),
  "evener/settings/keybindings/get": () => ({ version: 1, revision: 0, rules: [] }),
  "evener/instance/list": () => ({ instances: [] }),
  "evener/git/head": () => ({ head: "" }),
  "evener/navigation/read"(p) {
    const project = { kind: "project", value: { key: PROJECT, name: "demo", working_dir: CWD, rollup_state: "idle", session_count: 1 } };
    switch (p.resource) {
      case "manifest": {
        const sources = [{ id: "local", label: "sim (hub)", kind: "local", online: true, threadStartIdempotency: true }];
        const sections = { live: { count: 1 }, needs_you: { count: 0 }, pin_sections: { count: 0 } };
        const catalogs = { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } };
        return this.nav("manifest", { sources, attentionSummary: { needsYou: 0, error: 0, working: 0 }, sections, catalogs }, [], "manifest");
      }
      case "section":
        return this.nav(p.section, { offset: 0, limit: p.limit, remaining: 0, truncated: false }, p.section === "live" ? [this.row()] : [], "sessions");
      case "catalog":
        return this.nav(p.catalog, { offset: 0, limit: p.limit, remaining: 0 }, p.catalog === "projects" ? [project] : [], p.catalog);
      case "project": {
        const tiers = ([{ key }, ...sessions]) => ["current", "recent", "archived"].map((slot) => ({ key: `${key}/${slot}`, owner: { kind: "entity", slot, entityKey: key }, children: slot === "current" ? sessions.map((e) => e.key) : [] }));
        return this.nav("project", { key: PROJECT, current_remaining: 0, recent_remaining: 0, archived_remaining: 0, truncated: false }, [{ kind: "project", value: { key: PROJECT } }, this.row()], null, PROJECT, tiers);
      }
      case "location":
        return this.nav("location", { ref: REF, top_level_ref: REF, catalog: "projects", project_key: PROJECT, top_level: true, tier: "current" }, [this.row()], "session", REF);
      default:
        return { error: { code: -32602, message: `no resource ${p.resource}` } };
    }
  },
  "evener/activity/read": () => ({ sessions: [] }),
  "evener/host/list": () => ({ hosts: [] }),
  "evener/thread/activity/read"(p) {
    const none = { known: true, total: 0, active: 0, failed: 0, completed: 0 };
    return { ...this.context(p.scope), delegates: none, jobs: none, watches: none, activeDelegatePrefix: 0 };
  },
  "evener/thread/jobs/list": function (p) {
    return { ...this.context(p.scope), page: { complete: true, issues: [] }, jobs: [] };
  },
  "evener/thread/delegates/list": function (p) {
    return { ...this.context(p.scope), page: { complete: true, issues: [] }, delegates: [] };
  },
  "evener/session/seen/set": () => ({ ok: true, changed: false }),
  "evener/thread/history/read"(params) {
    const inputs = [...this.receipts.keys()].map((id) => `client:${id}`);
    return {
      thread: {
        id: ID,
        sessionId: ID,
        projectId: PROJECT,
        projectPath: CWD,
        preview: "hello world",
        ephemeral: false,
        modelProvider: "sim-1",
        createdAt: Math.floor(this.turns[0].startedAt / 1000),
        updatedAt: Math.floor(this.now / 1000),
        status: { type: this.active === null ? "idle" : "active" },
        path: "demo",
        cwd: CWD,
        cliVersion: "",
        source: "local",
        name: this.title,
        turns: this.turns.map((t) => this.header(t, t.items)),
        evener: {
          conversationProvenance: { version: 1, authoritative: true, revision: this.revision, instanceId: ID, admittedInputs: inputs, retiredInputs: [], frontiers: [] },
          pendingAsk: { version: 1, instanceId: ID, revision: 0, calls: [], bootGeneration: "1" },
          latestExecutionTurnId: this.turns.at(-1).id,
          ...(this.active === null ? {} : { activeTurnId: this.active.id }),
          ref: REF,
          instanceId: ID,
          kind: "session",
          turnCount: this.turns.length,
          capabilities: this.capabilities(),
          queue: { revision: 0 },
          mutationStateAuthoritative: true,
          tasks: { total: 0, done: 0 },
          access: { sandbox: "off", network: true },
        },
      },
      targetSessionToolsSupported: true,
      ...(params.requestGeneration === undefined ? {} : { requestGeneration: params.requestGeneration }),
      latestExecutionTurnId: this.turns.at(-1).id,
      bootGeneration: "1",
      snapshot: this.snapshot(),
      overlay: [],
      authoritative: true,
      servedFrom: "live-daemon",
      asOf: new Date(this.now).toISOString(),
      instanceId: ID,
    };
  },
  "turn/start"(params, after) {
    return this.mutate("turn/start", params, after, (receipt) => {
      const turn = this.addTurn(params.input.find((i) => i.type === "text")?.text ?? "", params.clientMutationId);
      after.push(this.status(), this.updated(turn, turn.items));
      return { turn: { id: turn.id, itemsView: "", status: "inProgress" }, receipt: { ...receipt, turnId: turn.id } };
    });
  },
  // The idle session's queue starts what it is given. A second turn is not scripted.
  "turn/queue"(params, after) {
    const { turn, ...answer } = METHODS["turn/start"].call(this, params, after);
    return answer;
  },
  "evener/mutation/status"(params) {
    return {
      receipts: params.clientMutationIds.flatMap((id) => this.receipts.get(id)?.receipt ?? []),
    };
  },
};
