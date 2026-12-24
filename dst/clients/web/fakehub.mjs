// A small in-memory hub for the selftest and the benchmark: one session and what comes of it (forks of it and one
// helper), spoken to over AppWire with the frame shapes in docs/appwire-protocol.md. It keeps the hub's promise about
// identity: one clientMutationId, one effect.

import { createHash } from "node:crypto";

// A session of the hub's own has an id of this length.
const idOf = (n) => `s${String(n).padStart(21, "0")}`;
export const REF = `local:${idOf(1)}`;
const CWD = "/work/demo";
const PROJECT = "work-demo";
const GENERATION = "gen1";
const CAPS = Object.fromEntries(
  "askFence voicePresentationContextV1 send steer interrupt compact clear forkFromTurn shutdown changeModel changeVisionModel queue goal sharedNotes rename skillInput commandInput fileInput stopSubagent pageBefore windowRead"
    .split(" ")
    .map((k) => [k, true]),
);
const LADDER = { reasoningEffortLevels: ["low", "medium", "high"], supportsReasoning: true, defaultReasoningEffort: "medium" };
const MODELS = ["sim-1", "sim-2"].map((model, i) => ({ provider: "sim", model, displayName: `Sim ${i + 1}`, contextWindow: 200000, supportsTools: true, ...LADDER }));
const DISPLAY = { revision: 0, config: { version: 1, content: { kind: "preset", level: "tools" }, advanced: { roundTimings: false, tokenCounts: false, estimatedCost: false, systemEvents: false, promptEvents: false, hookExits: "none" } } };

const LISTED = [{ kind: "manifest" }, { kind: "project", projectKey: PROJECT }, { kind: "section", section: "live" }];

export class FakeHub {
  // A hub holds its first session itself. `of` makes a further session of that hub, not yet listed.
  constructor(now, of) {
    this.now = this.createdAt = now;
    this.root = of ?? this;
    this.root.made = (of?.made ?? 0) + 1;
    this.id = idOf(this.root.made);
    this.ref = `local:${this.id}`;
    // Every mutation request the hub received, in order, for the caller's assertions.
    for (const name of ["received", "applied"]) this[name] = of?.[name] ?? [];
    // Methods it never answers.
    this.silent = of?.silent ?? new Set();
    this.receipts = of?.receipts ?? new Map();
    // The bytes of each picture it was sent, by address.
    this.pictures = of?.pictures ?? new Map();
    this.sessions = of?.sessions ?? [this];
    this.kind = "session";
    this.turns = [];
    this.entries = 1;
    this.length = 1000;
    this.revision = 1;
    this.active = null;
    this.ended = false;
    this.title = "hello world";
    this.humanNote = "";
    this.model = "sim-1";
    this.effort = "";
    this.goal = null;
    // What waits for a person's permission, and what a person decided, by id.
    this.escalations = [];
    this.permissions = [];
    this.decided = {};
    this.compactions = 0;
    this.helpers = [];
    if (of !== undefined) return;
    this.listRevision = 1;
    // How a person ordered the list: sections of pinned sessions, and whether the project is one of the favorites.
    this.sections = [];
    this.favorite = false;
    this.addTurn("hello world", "seed-mutation");
    this.finishTurn("first answer");
  }
  // Lists `session` and answers with the frames about it.
  list(session) {
    this.sessions.push(session);
    return this.relisted();
  }
  // The places of the list that show this session.
  listed() {
    const pin = this.section();
    return pin === undefined ? LISTED : [...LISTED, { kind: "pin_section", sectionId: pin.id }];
  }
  relisted(targets = this.listed()) {
    const revision = ++this.root.listRevision;
    return { method: "evener/navigation/invalidated", params: { generationId: GENERATION, sequence: revision, targets: targets.map((target) => ({ ...target, revision })) } };
  }
  // The change to the list as the answer to the request that made it, once it is announced.
  organized(targets, after) {
    after.push(this.relisted(targets));
    return { generation_id: GENERATION, targets: after.at(-1).params.targets };
  }
  // Starts a helper of this session, with a conversation of its own.
  help(description) {
    const helper = new FakeHub(this.now, this.root);
    Object.assign(helper, { kind: "subagent", title: description });
    helper.addTurn(description, `task-${helper.id}`);
    const at = new Date(this.now).toISOString();
    this.sessions.push(helper);
    this.helpers.push({ runGeneration: 1, projectionRevision: 1, delegateId: `d_${helper.id}`, ownerRef: this.ref, rootRef: this.ref, childRef: helper.ref, description, task: description, type: "general", lifecycle: "one-shot", phase: "running", status: "running", terminal: false, resumable: false, runStartedAt: at, latestActivityAt: at });
    return this.note("evener/thread/activity/changed", { sessionId: this.id, resources: ["summary", "delegates"] });
  }
  addTurn(text, clientMutationId, pictures = []) {
    const turn = { id: `turn_m${this.turns.length + 1}`, status: "inProgress", startedAt: this.now, version: ++this.revision, items: [] };
    this.turns.push(turn);
    this.active = turn;
    this.item(turn, { type: "userMessage", actor: { kind: "human" }, authorship: { author: { kind: "human" }, inherited: false }, text, clientMutationId, ...(pictures.length === 0 ? {} : { images: pictures.map((p) => this.keep(p)) }) });
    return turn;
  }
  keep({ name, mediaType, data }) {
    const sha = createHash("sha256").update(Buffer.from(data, "base64")).digest("hex");
    const url = `/s/${this.id}/images/${sha}`;
    this.pictures.set(url, { status: 200, headers: { "content-type": mediaType, "cache-control": "public, max-age=86400, immutable" }, body: data });
    return { type: "image", name, mediaType, url, metadata: { sha } };
  }
  http({ url }) {
    return this.pictures.get(new URL(url).pathname);
  }
  item(turn, fields) {
    const entry = ++this.entries;
    const item = { id: `item_${entry}`, transcriptKey: `apptranscript-item-v2:${turn.id}:${entry - 1}:0`, position: { entry, item: 0 }, turnId: turn.id, transcriptEntryIndex: entry, status: "completed", startedAt: this.now, version: ++this.revision, ...fields };
    turn.items.push(item);
    turn.version = this.revision;
    this.length += 100;
    return item;
  }
  // Ends the turn without an answer, and answers with the item that says why.
  failTurn(message) {
    const turn = this.active;
    Object.assign(turn, { status: "failed", error: { message }, completedAt: this.now, version: ++this.revision });
    this.active = null;
    return turn;
  }
  finishTurn(text) {
    const turn = this.active;
    const item = this.item(turn, { type: "agentMessage", authorship: { author: { kind: "agent", sessionRef: this.ref }, inherited: false }, text, roundId: `r_${turn.id}` });
    turn.status = "completed";
    turn.completedAt = this.now;
    this.active = null;
    return item;
  }
  header(turn, items) {
    const { id, status, version, startedAt, completedAt, error } = turn;
    return { id, status, version, startedAt, ...(error === undefined ? {} : { error }), ...(completedAt === undefined ? {} : { completedAt, durationMs: completedAt - startedAt }), itemsView: items === undefined ? "full" : "fragment", ...(items === undefined ? {} : { items }) };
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
      ...(this.active !== null ? { activeTurnId: this.active.id } : this.turns.length === 0 ? {} : { endedTurnId: this.turns.at(-1).id }),
      askPending: false,
      awaitingAnswer: false,
      capabilities: this.capabilities(),
      failedToolCalls: 0,
      status: this.state(),
    });
  }
  state() {
    return { type: this.ended ? "notLoaded" : this.active === null ? "idle" : "active" };
  }
  // Renames the session and answers with the frames every client gets about it.
  rename(title) {
    this.title = title;
    return [this.note("evener/thread/name/changed", { name: title, source: "user" }), this.relisted()];
  }
  escalate(id, deniedPath) {
    this.escalations.push({ threadId: this.id, ref: this.ref, escalationId: id, mode: "workspace-write", tool: "write_file", kind: "path", deniedPath });
    return this.note("evener/sandbox/escalation/requested", this.escalations.at(-1));
  }
  ask(requestId, title) {
    this.permissions.push({ requestId, title, options: [["yes", "allow_once"], ["always", "allow_always"], ["no", "reject_once"]].map(([name, kind]) => ({ optionId: `opt-${name}`, name, kind })) });
    return this.note("evener/acp/permissions/changed", { permissions: this.permissions });
  }
  capabilities() {
    // A helper takes no message while it runs.
    return { ...CAPS, shutdown: !this.ended, send: this.active === null, clear: this.active === null, queue: this.active === null || this.kind === "session" };
  }
  note(method, params) {
    return { method, params: { threadId: this.id, ref: this.ref, ...params } };
  }
  delta(text) {
    const key = `stream:r_${this.active.id}/1:agentMessage`;
    if (this.streaming !== key) {
      this.streaming = key;
      const roundId = `r_${this.active.id}`;
      return this.note("overlay/upserted", {
        bootGeneration: "1",
        item: { key, kind: "stream", turnId: this.active.id, roundId, streamId: `${roundId}/1`, item: { authorship: { author: { kind: "agent", sessionRef: this.ref }, inherited: false }, type: "agentMessage", id: key, turnId: this.active.id, text, status: "inProgress", roundId } },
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
    const ref = params?.ref ?? params?.sessionRef;
    const at = ref === undefined || method === "evener/navigation/read" ? this : this.sessions.find((session) => session.ref === ref);
    if (at === undefined) return [{ id, error: { code: -32004, message: `thread not found: ${ref.slice(6)}`, data: { evenerErrorInfo: "sessionUnavailable" } } }];
    const after = [];
    at.now = this.now;
    const result = handler.call(at, params ?? {}, after);
    return [result?.error === undefined ? { id, result } : { id, error: result.error }, ...after];
  }
  // A part of the list. `scope` says which: the ref, the section, the project and the tier it is about.
  nav(name, metadata, entities, rootSlot, scope = [], own = () => []) {
    const about = [0, 1, 2, 3].map((i) => Buffer.from(scope[i] ?? "").toString("base64url")).join("/");
    const prefix = `nav3/${name}/${about}/${metadata.offset ?? 0}/${metadata.limit ?? 0}`;
    const keyed = entities.map(({ kind, value }) => ({ key: `${prefix}/entity/${createHash("sha256").update(value.ref ?? value.key ?? value.id).digest("hex")}`, kind, value }));
    return {
      status: "ok",
      representation: "snapshot",
      generationId: GENERATION,
      revision: this.root.listRevision,
      etag: `W/"nav-${name}-${this.root.listRevision}"`,
      data: {
        metadata: { generation_id: GENERATION, revision: this.root.listRevision, ...metadata },
        entities: keyed,
        containers: [
          ...keyed.filter((e) => e.kind === "session").map((e) => ({ key: `${e.key}/children`, owner: { kind: "entity", slot: "children", entityKey: e.key }, children: [] })),
          ...own(keyed),
          ...(rootSlot === null ? [] : [{ key: `${prefix}/root/${rootSlot}`, owner: { kind: "resource_root", slot: rootSlot }, children: keyed.map((e) => e.key) }]),
        ],
      },
    };
  }
  rows() {
    return this.sessions.filter((session) => session.kind === "session").map((session) => session.row());
  }
  row() {
    const at = new Date(this.createdAt).toISOString();
    return { kind: "session", value: { ref: this.ref, host_id: "local", session_id: this.id, title: this.title, project: "demo", state: this.ended ? "notLoaded" : "idle", kind: "session", rename: true, live: !this.ended, last_message: "first answer", model_name: "Sim 1", updated_at: at, created_at: at, turn_ended_at: at, seen_through: at, children: [] } };
  }
  thread() {
    const inputs = [...this.receipts.keys()].map((id) => `client:${id}`);
    return {
      id: this.id,
      sessionId: this.id,
      projectId: PROJECT,
      projectPath: CWD,
      preview: "hello world",
      ephemeral: false,
      modelProvider: this.model,
      createdAt: Math.floor(this.createdAt / 1000),
      updatedAt: Math.floor(this.now / 1000),
      status: this.state(),
      path: "demo",
      cwd: CWD,
      cliVersion: "",
      source: "local",
      name: this.title,
      turns: this.turns.map((t) => this.header(t, t.items)),
      evener: {
        conversationProvenance: { version: 1, authoritative: true, revision: this.revision, instanceId: this.id, admittedInputs: inputs, retiredInputs: [], frontiers: [] },
        pendingAsk: { version: 1, instanceId: this.id, revision: 0, calls: [], bootGeneration: "1" },
        latestExecutionTurnId: this.turns.at(-1)?.id,
        ...(this.active === null ? {} : { activeTurnId: this.active.id }),
        ref: this.ref,
        instanceId: this.id,
        kind: this.kind,
        turnCount: this.turns.length,
        capabilities: this.capabilities(),
        queue: { revision: 0 },
        mutationStateAuthoritative: true,
        tasks: { total: 0, done: 0 },
        humanNote: this.humanNote,
        profile: "sim",
        ...LADDER,
        reasoningEffort: this.effort,
        ...(this.goal === null ? {} : { goal: this.goal }),
        pendingEscalations: this.escalations,
        pendingAcpPermissions: this.permissions,
        access: { sandbox: "off", network: true },
      },
    };
  }
  section() {
    return this.root.sections.find((section) => section.refs.includes(this.ref));
  }
  // Takes the session out of its section, and answers with what that changes in the list.
  unpin() {
    const section = this.section();
    if (section === undefined) return [];
    section.refs = section.refs.filter((ref) => ref !== this.ref);
    return [{ kind: "manifest" }, { kind: "pin_catalog" }, { kind: "pin_section", sectionId: section.id }];
  }
  context(scope) {
    return { context: { ref: this.ref, sessionId: this.id, rootRef: this.ref, ancestors: [], ancestryKnown: true, epoch: "e1", availability: "live", reportPreview: true }, scope };
  }
  mutate(method, params, after, apply) {
    const { clientMutationId } = params;
    this.received.push({ method, clientMutationId, text: params.input?.find((i) => i.type === "text")?.text });
    const settled = this.receipts.get(clientMutationId);
    if (settled !== undefined) return { ...settled, receipt: { ...settled.receipt, disposition: "replayed" } };
    this.applied.push(clientMutationId);
    const result = apply({ clientMutationId, disposition: "applied", threadId: this.id, instanceId: this.id, projectionState: "pending" });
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
      navigation: { version: 1, generationId: GENERATION, sequence: this.root.listRevision, readVersions: [3] },
    };
  },
  ping: () => ({}),
  "evener/command/list": () => ({ commands: null }),
  "evener/settings/transcriptDisplay/get": () => ({ desktop: DISPLAY, mobile: DISPLAY }),
  "evener/settings/keybindings/get": () => ({ version: 1, revision: 0, rules: [] }),
  "evener/instance/list": () => ({ instances: [] }),
  "evener/git/head": () => ({ head: "" }),
  "evener/navigation/read"(params) {
    const p = { limit: /catalog$/.test(params.resource) ? 100 : 50, ...params };
    const project = { kind: "project", value: { key: PROJECT, name: "demo", working_dir: CWD, rollup_state: "idle", session_count: this.root.rows().length, ...(this.root.favorite ? { favorite: true } : {}) } };
    const { sections } = this.root;
    const live = this.root.rows().filter((row) => row.value.live);
    const pinned = (id) => this.root.rows().filter((row) => sections.find((s) => s.id === id)?.refs.includes(row.value.ref));
    switch (p.resource) {
      case "manifest": {
        const sources = [{ id: "local", label: "sim (hub)", kind: "local", online: true, threadStartIdempotency: true }];
        const counts = { live: { count: live.length }, needs_you: { count: 0 }, pin_sections: { count: sections.length } };
        const catalogs = { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } };
        return this.nav("manifest", { sources, attentionSummary: { needsYou: 0, error: 0, working: 0 }, sections: counts, catalogs }, [], "manifest");
      }
      case "section":
        return this.nav(p.section, { offset: 0, limit: p.limit, remaining: 0, truncated: false }, p.section === "live" ? live : [], "sessions");
      case "pin_catalog":
        return this.nav("pin_catalog", { offset: 0, limit: p.limit, remaining: 0 }, sections.map(({ id, name, refs }) => ({ kind: "pin_section", value: { id, name, count: refs.length } })), "pin_sections");
      case "pin_section":
        return this.nav("pin_section", { offset: 0, limit: p.limit, remaining: 0, truncated: false }, pinned(p.sectionId), "sessions", ["", p.sectionId]);
      case "catalog":
        return this.nav(p.catalog, { offset: 0, limit: p.limit, remaining: 0 }, p.catalog === "projects" ? [project] : [], p.catalog);
      case "project": {
        const tiers = ([{ key }, ...sessions]) => ["current", "recent", "archived"].map((slot) => ({ key: `${key}/${slot}`, owner: { kind: "entity", slot, entityKey: key }, children: slot === "current" ? sessions.map((e) => e.key) : [] }));
        return this.nav("project", { key: PROJECT, current_remaining: 0, recent_remaining: 0, archived_remaining: 0, truncated: false }, [{ kind: "project", value: { key: PROJECT } }, ...this.root.rows()], null, ["", "", PROJECT], tiers);
      }
      case "project_page":
        return this.nav("project_page", { key: PROJECT, tier: p.tier, offset: 0, limit: p.limit, remaining: 0, truncated: false }, p.tier === "current" ? this.root.rows() : [], "sessions", ["", "", PROJECT, p.tier]);
      case "location": {
        const session = this.sessions.find(({ ref }) => ref === p.ref);
        const version = { generationId: GENERATION, revision: this.root.listRevision, etag: `W/"nav-location-${this.root.listRevision}"` };
        if (session === undefined) return { status: "gone", ...version };
        const pin = session.section();
        return this.nav("location", { ref: p.ref, top_level_ref: p.ref, catalog: "projects", project_key: PROJECT, top_level: true, tier: "current", ...(pin === undefined ? {} : { pin_section_id: pin.id }) }, [session.row()], "session", [p.ref]);
      }
      default:
        return { error: { code: -32602, message: `no resource ${p.resource}` } };
    }
  },
  "evener/activity/read": () => ({ sessions: [] }),
  "evener/host/list": () => ({ hosts: [] }),
  "evener/thread/activity/read"(p) {
    const none = { known: true, total: 0, active: 0, failed: 0, completed: 0 };
    const [total, active] = [this.helpers.length, this.helpers.filter((h) => !h.terminal).length];
    return { ...this.context(p.scope), delegates: { ...none, total, active, completed: total - active }, jobs: none, watches: none, activeDelegatePrefix: 0 };
  },
  "evener/thread/jobs/list": function (p) {
    return { ...this.context(p.scope), page: { complete: true, issues: [] }, jobs: [] };
  },
  "evener/thread/delegates/list": function (p) {
    return { ...this.context(p.scope), page: { complete: true, issues: [] }, delegates: this.helpers };
  },
  "evener/session/seen/set": () => ({ ok: true, changed: false }),
  "evener/thread/history/read"(params) {
    return {
      thread: this.thread(),
      targetSessionToolsSupported: true,
      ...(params.requestGeneration === undefined ? {} : { requestGeneration: params.requestGeneration }),
      latestExecutionTurnId: this.turns.at(-1)?.id,
      bootGeneration: "1",
      snapshot: this.snapshot(),
      overlay: [],
      authoritative: true,
      servedFrom: "live-daemon",
      asOf: new Date(this.now).toISOString(),
      instanceId: this.id,
    };
  },
  "turn/start"(params, after) {
    return this.mutate("turn/start", params, after, (receipt) => {
      const turn = this.addTurn(params.input.find((i) => i.type === "text")?.text ?? "", params.clientMutationId, params.input.filter((i) => i.type === "image"));
      after.push(this.status(), this.updated(turn, turn.items));
      return { turn: { id: turn.id, itemsView: "", status: "inProgress" }, receipt: { ...receipt, turnId: turn.id } };
    });
  },
  // The idle session's queue starts what it is given. A second turn is not scripted.
  "turn/queue"(params, after) {
    const { turn, ...answer } = METHODS["turn/start"].call(this, params, after);
    return answer;
  },
  "notes/human/set"(params, after) {
    return this.mutate("notes/human/set", params, after, (receipt) => {
      this.humanNote = params.note ?? "";
      after.push(this.note("evener/notes/updated", { humanNote: this.humanNote }));
      return { note: this.humanNote, receipt };
    });
  },
  // A copy of the session up to the message, which becomes the copy's draft.
  "thread/fork"({ sourceItemKey }, after) {
    const entry = Number(sourceItemKey.split(":").at(-2)) + 1;
    const at = this.turns.findIndex((turn) => turn.items.some((item) => item.transcriptEntryIndex === entry));
    if (at < 0) return { error: { code: -32602, message: "no such message" } };
    const child = new FakeHub(this.now, this.root);
    Object.assign(child, { turns: this.turns.slice(0, at), entries: entry - 1, title: `${this.title} (fork)` });
    after.push(this.list(child));
    return { thread: child.thread(), originalInput: this.turns[at].items.find((item) => item.transcriptEntryIndex === entry).text };
  },
  "thread/read"() {
    return { thread: this.thread() };
  },
  "thread/shutdown"(_, after) {
    Object.assign(this, { ended: true, active: null });
    after.push(this.note("thread/closed", {}), this.status(), this.relisted());
    return {};
  },
  "evener/session/delete"(_, after) {
    if (!this.ended) return { deleted: [], skipped: [{ id: this.id, reason: "it runs", kind: "live" }], navigation: this.organized([], after) };
    const targets = [...LISTED, ...this.unpin()];
    this.sessions.splice(this.sessions.indexOf(this), 1);
    return { deleted: [this.id], skipped: [], navigation: this.organized(targets, after) };
  },
  "evener/session-pin/assign"({ sectionId, sectionName }, after) {
    const targets = this.unpin();
    const { sections } = this.root;
    let section = sections.find((s) => s.id === sectionId || s.name === sectionName);
    if (section === undefined) sections.push((section = { id: `pin${sections.length + 1}`, name: sectionName, refs: [] }));
    section.refs.push(this.ref);
    targets.push({ kind: "manifest" }, { kind: "pin_catalog" }, { kind: "pin_section", sectionId: section.id });
    return { ok: true, changed: true, assignment: { sessionRef: this.ref, section: { id: section.id, name: section.name, memberCount: section.refs.length } }, navigation: this.organized(targets, after) };
  },
  "evener/session-pin/unpin"(_, after) {
    return { ok: true, changed: true, assignment: { sessionRef: this.ref }, navigation: this.organized(this.unpin(), after) };
  },
  "evener/favorite/set"({ favorited }, after) {
    this.root.favorite = favorited;
    return { ok: true, navigation: this.organized([{ kind: "catalog", catalog: "projects" }, { kind: "project", projectKey: PROJECT }], after) };
  },
  "evener/delegate/stop"({ delegateId }, after) {
    const helper = this.helpers.find((h) => h.delegateId === delegateId);
    if (helper === undefined || helper.terminal) return { outcome: "notRunning" };
    Object.assign(helper, { phase: "idle", status: "stopped", outcome: "stopped", terminal: true, runEndedAt: new Date(this.now).toISOString(), projectionRevision: helper.projectionRevision + 1 });
    after.push(this.note("evener/thread/activity/changed", { sessionId: this.id, resources: ["summary", "delegates"] }));
    return { outcome: "stopping" };
  },
  "model/list": () => ({ data: MODELS }),
  "thread/model/set"({ modelProvider, model }, after) {
    this.model = model;
    after.push(this.note("thread/model/changed", { modelProvider, model, ...LADDER }));
    return {};
  },
  "thread/reasoning-effort/set"({ reasoningEffort }, after) {
    this.effort = reasoningEffort;
    after.push(this.note("thread/reasoning-effort/changed", { reasoningEffort }));
    return {};
  },
  "evener/thread/name/set"({ name }, after) {
    after.push(...this.rename(name));
    return {};
  },
  "thread/compact/start"() {
    this.compactions++;
    return {};
  },
  "goal/set"({ objective = "" }, after) {
    this.goal = objective === "" ? null : { objective, status: "active", iterations: 0 };
    after.push(this.note("evener/goal/updated", { goal: this.goal }));
    return { started: false };
  },
  "evener/sandbox/escalation/resolve"({ escalationId, approve }, after) {
    this.escalations = this.escalations.filter((e) => e.escalationId !== escalationId);
    this.decided[escalationId] = approve;
    after.push(this.note("evener/sandbox/escalation/resolved", { escalationId }));
    return {};
  },
  "evener/acp/permission/resolve"({ requestId, optionId }, after) {
    this.permissions = this.permissions.filter((p) => p.requestId !== requestId);
    this.decided[requestId] = optionId;
    after.push(this.note("evener/acp/permissions/changed", { permissions: this.permissions }));
    return {};
  },
  "evener/mutation/status"(params) {
    return {
      receipts: params.clientMutationIds.flatMap((id) => this.receipts.get(id)?.receipt ?? []),
    };
  },
};
