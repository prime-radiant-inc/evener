// An in-memory hub for running the real AppShell without a server: it answers
// every RPC the mounted panes issue from one FixtureWorld and pushes the same
// notifications a live hub would. The editorial preview and the website's demo
// are both worlds on top of it.
import type {
  GitHeadResponse,
  InputItem,
  MethodTypes,
  MutationReceipt,
  SessionActivity,
  SessionActivityContext,
  SessionDelegate,
  Source,
  TaskListResponse,
  Thread,
  ThreadItem,
  ThreadReadResponse,
  Turn,
  TurnStartParams,
} from "@evener/appwire-client";
import { APPWIRE_PROTOCOL_VERSION, METHOD_NAMES, sameJsonValue } from "@evener/appwire-client";
import { FakeClient, failing } from "@evener/appwire-client/testing/fakeClient";
import { wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { navigationInvalidatedNotification } from "@evener/appwire-client/testing/notifications";

export interface FixtureSummary {
  ref: string;
  title: string;
  kind: string;
  state: string;
  live: boolean;
  children: never[];
  host_id?: string;
  project?: string;
  model_name?: string;
  ask_pending?: boolean;
  approval_pending?: boolean;
  question?: { text: string; options?: string[]; count: number };
  subagents?: { running: number; failed: number; done: number };
  created_at?: string;
  updated_at?: string;
}

export interface FixtureProject {
  key: string;
  name: string;
  workingDir: string;
  sessionRefs: string[];
}

export interface FixtureWorld {
  serverName: string;
  version: string;
  threads: Map<string, ThreadReadResponse>;
  summaries: FixtureSummary[];
  parentRefs: Record<string, string>;
  project: FixtureProject;
  sources: Source[];
  gitHead: GitHeadResponse;
  tasks: TaskListResponse["data"];
  model: { provider: string; model: string };
  activity(ref: string): SessionActivity | undefined;
  /** The turn a sent message opens, or the running turn it joins when the world
   * returns that turn's id. A world that keeps working on it calls
   * hub.updateTurn as the work advances. */
  respond(
    hub: FixtureHub,
    sent: FixtureInput,
  ): Pick<Turn, "status" | "items"> & Partial<Pick<Turn, "id" | "startedAt">>;
  /** Stops the session's running turn; the world settles it through the hub. */
  interrupt?(hub: FixtureHub, ref: string): void;
  /** What a person reads when they reach a surface this world does not script.
   * Without it the failure names the method, for the developer. */
  unsupported?: string;
}

export interface FixtureInput {
  ref: string;
  turnId: string;
  text: string;
  clientMutationId: string;
}

export interface FixtureHub {
  client: FixtureClient;
  /** Publishes the turn and its session activity in one navigation revision. */
  updateTurn(ref: string, turn: Turn, change?: Partial<FixtureSummary>): void;
}

export class FixtureClient extends FakeClient {
  readonly rejectedRequests: string[] = [];
  override request<M extends keyof MethodTypes>(
    method: M,
    params: MethodTypes[M]["params"],
  ): Promise<MethodTypes[M]["result"]> {
    return super.request(method, params).catch((error) => {
      this.rejectedRequests.push(`${method}: ${String(error)}`);
      throw error;
    });
  }
}

function sameItemBody(held: ThreadItem, incoming: ThreadItem): boolean {
  const { version: _heldVersion, ...heldBody } = held;
  const { version: _incomingVersion, ...incomingBody } = incoming;
  return sameJsonValue(heldBody, incomingBody);
}

export function createFixtureHub(world: FixtureWorld): FixtureHub {
  const client = new FixtureClient("ready");
  const { threads, summaries, parentRefs, project, unsupported } = world;
  if (unsupported !== undefined) {
    // Registered first, so every handler below replaces its own.
    for (const method of METHOD_NAMES) client.on(method, failing(unsupported));
  }
  const projectInfo = {
    key: project.key,
    name: project.name,
    session_count: project.sessionRefs.length,
    working_dir: project.workingDir,
  };
  let revision = 1;
  const applied = new Map<string, { turn: Turn; receipt: MutationReceipt }>();
  let serial = 0;
  let historyLength = 1;
  // Reads and live frames share one history identity, so versioned updates
  // merge instead of tripping the client's replacement recovery.
  const bootGeneration = "1";
  const epoch = 1;
  const incarnation = "inc-1";
  // Recorded history is versioned, and a later turn sorts after an earlier one
  // only when both are.
  for (const { thread } of threads.values()) {
    thread.turns = thread.turns?.map((turn) => ({
      version: 1,
      ...turn,
      items: turn.items?.map((item) => ({ version: 1, ...item })),
    }));
  }
  const held = (ref?: string) => {
    const result = threads.get(ref ?? "");
    if (!result) throw new Error(`Unknown fixture thread: ${ref}`);
    return result;
  };
  const read = (ref?: string): ThreadReadResponse => ({
    ...structuredClone(held(ref)),
    bootGeneration,
    epoch,
    snapshot: { incarnation, length: historyLength },
  });
  client.scriptHandshake({
    serverInfo: { name: world.serverName, version: world.version },
    protocolVersion: APPWIRE_PROTOCOL_VERSION,
    sourceId: "fixture",
    features: {
      threadList: true,
      threadTurnsList: true,
      turnStart: true,
      turnSteer: true,
      threadClear: false,
      threadShutdown: false,
      forkFromTurn: false,
      tasks: true,
      transcriptList: true,
      modelList: true,
      directoryComplete: true,
      auth: true,
    },
    navigation: { version: 1, readVersions: [3], generationId: "generation_test", sequence: 0 },
  });
  client.on("evener/navigation/read", (params) => {
    // A wire row never carries a key with no value, and the codec rejects one.
    const wrap = (data: unknown) =>
      wireSnapshot(params, JSON.parse(JSON.stringify(data)), `"fixture-${revision}"`, revision);
    const needsYou = summaries.filter(
      (row) =>
        row.ask_pending === true ||
        row.approval_pending === true ||
        row.state === "warning" ||
        row.state === "restartRequired",
    ).length;
    switch (params.resource) {
      case "manifest":
        return wrap({
          sources: world.sources,
          attentionSummary: {
            needsYou,
            error: 0,
            working: summaries.filter((row) => row.state === "active").length,
          },
          sections: {
            live: { count: summaries.length },
            needs_you: { count: needsYou },
            pin_sections: { count: 0 },
          },
          catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
        });
      case "section":
        return wrap({
          sessions: params.section === "live" ? summaries : summaries.filter((row) => row.state === "awaiting"),
          remaining: 0,
          truncated: false,
        });
      case "pin_catalog":
        return wrap({ pin_sections: [], remaining: 0 });
      case "catalog":
        return wrap({
          projects: params.catalog === "projects" ? [projectInfo] : [],
          remaining: 0,
        });
      case "project":
        return wrap({
          key: project.key,
          current: {
            // Flat rows, like the real wire: activity hierarchy uses the typed activity API.
            sessions: summaries.filter((row) => project.sessionRefs.includes(row.ref)),
            remaining: 0,
          },
          recent: { sessions: [], remaining: 0 },
          archived: { sessions: [], remaining: 0 },
          truncated: false,
        });
      case "location": {
        const session = summaries.find((row) => row.ref === params.ref);
        if (!session) throw new Error(`Unknown fixture location: ${params.ref}`);
        let owner = session.ref;
        for (let ancestor = parentRefs[owner]; ancestor; ancestor = parentRefs[owner]) owner = ancestor;
        return wrap({
          ref: params.ref,
          top_level_ref: owner,
          top_level: params.ref === owner,
          tier: "current",
          session,
        });
      }
      default:
        throw new Error(`Unexpected fixture navigation: ${JSON.stringify(params)}`);
    }
  });
  client.on("thread/read", ({ ref }) => read(ref));
  client.on("thread/unsubscribe", ({ ref, threadId }) => {
    held(ref ?? `local:${threadId}`);
    return {};
  });
  client.on("thread/turns/list", ({ ref }) => {
    read(ref);
    return { data: [] };
  });
  // The session location line resolves the branch and origin from
  // the session's cwd; a fixture hub must answer it like every other method the
  // mounted panes request.
  client.on("evener/git/head", () => world.gitHead);
  client.on("evener/subagentPreview", ({ ref }) => ({
    ref,
    items: read(ref).thread.turns?.flatMap((turn) => turn.items ?? []) ?? [],
    truncated: false,
  }));
  const activityContext = (ref: string): SessionActivityContext => {
    const { thread } = read(ref);
    const ancestors = [];
    let parent = parentRefs[ref];
    while (parent) {
      const owner = read(parent);
      ancestors.unshift({ ref: parent, sessionId: owner.thread.sessionId, title: owner.thread.name ?? parent });
      parent = parentRefs[parent];
    }
    return {
      ref,
      sessionId: thread.sessionId,
      rootRef: ancestors[0]?.ref ?? ref,
      parentRef: parentRefs[ref],
      ancestors,
      ancestryKnown: true,
      epoch: `fixture-${revision}`,
      availability: "live",
    };
  };
  const activityDelegates = (ref: string): SessionDelegate[] =>
    (read(ref).thread.evener.diagnostics?.delegates ?? []).map((row) => ({
      ...row,
      ownerRef: ref,
      rootRef: activityContext(ref).rootRef,
      childRef: row.transcriptRef,
      description: row.task ?? "",
      task: row.task ?? "",
      phase: row.phase ?? row.status,
      lifecycle: row.lifecycle ?? row.status,
      terminal: row.terminal ?? false,
      resumable: row.resumable ?? false,
    }));
  // The rail's working rows ask for the hub-wide pulse (RailWhyLine): a
  // fixture hub answers it like every other method the mounted panes request.
  client.on("evener/activity/read", ({ refs }) => ({
    sessions: (refs ?? []).flatMap((ref) => world.activity(ref) ?? []),
  }));
  client.on("evener/thread/activity/read", ({ ref, scope }) => {
    const rows = activityDelegates(ref);
    return {
      context: activityContext(ref),
      scope: scope ?? "session",
      delegates: {
        known: true,
        total: rows.length,
        active: rows.filter((row) => !row.terminal).length,
        failed: rows.filter((row) => row.outcome === "failed").length,
        completed: rows.filter((row) => row.terminal && row.outcome !== "failed").length,
      },
      jobs: { known: true, total: 0, active: 0, failed: 0, completed: 0 },
      watches: { known: true, total: 0, active: 0, failed: 0, completed: 0 },
    };
  });
  client.on("evener/thread/delegates/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    delegates: activityDelegates(ref),
    page: { complete: true, issues: [] },
  }));
  client.on("evener/thread/jobs/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    jobs: [],
    page: { complete: true, issues: [] },
  }));
  client.on("evener/thread/watches/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    watches: [],
    page: { complete: true, issues: [] },
  }));
  client.on("evener/tasks/list", () => ({ data: world.tasks }));
  const publishNavigation = () => {
    revision++;
    client.emitNotification(
      navigationInvalidatedNotification({
        generationId: "generation_test",
        sequence: revision - 1,
        targets: [
          { kind: "manifest", revision },
          { kind: "section", section: "live", revision },
          { kind: "section", section: "needs_you", revision },
          { kind: "project", projectKey: project.key, revision },
        ],
      }),
    );
  };
  const hub: FixtureHub = {
    client,
    updateTurn(ref, turn, change) {
      const { thread } = held(ref);
      const summary = summaries.find((row) => row.ref === ref);
      if (!summary) throw new Error(`Unknown fixture session: ${ref}`);
      const updatedAt = turn.completedAt ?? Date.now();
      thread.updatedAt = updatedAt / 1000;
      summary.updated_at = new Date(updatedAt).toISOString();
      // Every frame outranks the one before it, as recorded history does.
      const version = ++historyLength;
      const turns = thread.turns ?? [];
      const heldTurn = turns.find((existing) => existing.id === turn.id);
      const heldItems = new Map((heldTurn?.items ?? []).map((item) => [item.id, item]));
      // Unchanged items keep their held versions; only changed rows are reissued.
      const changedItems: ThreadItem[] = [];
      const versionedItems = turn.items?.map((item) => {
        const previous = heldItems.get(item.id);
        if (previous && sameItemBody(previous, item)) return previous;
        const next = { ...item, version };
        changedItems.push(next);
        return next;
      });
      const versioned: Turn = {
        ...turn,
        version,
        items: versionedItems,
      };
      thread.turns = heldTurn ? turns.map((held) => (held.id === turn.id ? versioned : held)) : [...turns, versioned];
      client.emitNotification({
        method: "history/updated",
        params: {
          ref,
          threadId: thread.id,
          bootGeneration,
          epoch,
          snapshot: { incarnation, length: version },
          turns: [{ ...versioned, items: [] }],
          items: changedItems,
        },
      });
      if (change) {
        Object.assign(summary, change);
        thread.evener.askPending = summary.ask_pending === true;
        thread.status = { type: summary.state === "active" ? "active" : "idle" };
        client.emitNotification({
          method: "thread/status/changed",
          params: { ref, threadId: thread.id, status: thread.status, askPending: thread.evener.askPending },
        });
      }
      publishNavigation();
    },
  };
  const appliedReceipt = (thread: Thread, clientMutationId: string): MutationReceipt => ({
    clientMutationId,
    disposition: "applied",
    projectionState: "reflected",
    threadId: thread.id,
    instanceId: thread.evener.instanceId,
  });
  function completeInput(params: TurnStartParams): { turn: Turn; receipt: MutationReceipt } {
    const previous = applied.get(params.clientMutationId);
    if (previous) return { ...previous, receipt: { ...previous.receipt, disposition: "replayed" } };
    const ref = params.ref ?? "";
    const { thread } = read(ref);
    if (params.expectedInstanceId !== thread.evener.instanceId) throw new Error("Fixture instance mismatch");
    const text = (params.input ?? []).map((item: InputItem) => item.text ?? "").join("\n");
    const turnId = `fixture-send-${++serial}`;
    const { clientMutationId } = params;
    const turn: Turn = {
      id: turnId,
      itemsView: "full",
      startedAt: Date.now(),
      ...world.respond(hub, { ref, turnId, text, clientMutationId }),
    };
    hub.updateTurn(ref, turn, {
      state: turn.status === "inProgress" ? "active" : "idle",
      ask_pending: false,
      question: undefined,
    });
    const result = {
      turn,
      receipt: { ...appliedReceipt(thread, clientMutationId), turnId: turn.id },
    };
    applied.set(clientMutationId, result);
    return result;
  }
  client.on("turn/start", completeInput);
  client.on("turn/steer", (params) => ({ receipt: completeInput(params).receipt }));
  const { interrupt } = world;
  if (interrupt) {
    client.on("turn/interrupt", (params) => {
      const ref = params.ref ?? "";
      const { thread } = read(ref);
      interrupt(hub, ref);
      return { receipt: appliedReceipt(thread, params.clientMutationId) };
    });
  }
  client.on("evener/settings/overview", () => ({
    hub: {
      version: world.version,
      listenAddr: "Fixture only; no hub listener",
      runDir: "/fixture/run",
      daemonIdleTimeoutMillis: 3600000,
    },
    storage: { stateDir: "/fixture/state" },
    agents: [{ name: "fixture" }],
  }));
  client.on("evener/host/list", () => ({ hosts: [] }));
  client.on("evener/auth/list", () => ({ providers: [] }));
  client.on("evener/instance/list", () => ({
    instances: [
      {
        name: "fixture-provider",
        providerId: "anthropic",
        protocol: "anthropic",
        auth: "bearer",
        implicit: true,
        isDefault: true,
        activeSource: "none",
        hasStoredOAuth: false,
        credentialRequired: true,
        authModes: ["apiKey"],
      },
    ],
    availableProviders: [
      { id: "anthropic", name: "Anthropic", protocol: "anthropic", auth: "bearer", implicit: false },
    ],
  }));
  client.on("model/list", () => ({ data: [world.model] }));
  client.on("evener/harnesses/list", () => ({ data: [{ id: "evener", label: "Evener", kind: "evener" }] }));
  client.on("evener/launch/schema", () => ({ options: [] }));
  client.on("evener/projects/recent", () => ({ data: [project.workingDir] }));
  client.on("evener/paths/complete", () => ({ data: [project.workingDir] }));
  client.on("evener/path/validate", ({ path }) => ({
    path,
    valid: path === project.workingDir,
    ...(path === project.workingDir ? {} : { error: `Only ${project.workingDir} exists in this preview` }),
  }));
  client.on("evener/plugin/preview", () => ({ plugins: [] }));
  client.on("evener/spawn/slashCatalog", () => ({ commands: [], skills: [] }));
  // The hub-wide command catalog (stores/commandCatalog.ts): a ready
  // connection reads it without waiting for a palette open.
  client.on("evener/command/list", () => ({ commands: [] }));
  return hub;
}
