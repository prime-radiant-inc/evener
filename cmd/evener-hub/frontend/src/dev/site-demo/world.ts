// The sessions a visitor to evener.org finds in the demo: one fictional project
// with an agent waiting on an answer, one working on another host and two that
// have finished. Everything here is scripted; no model, shell or file is involved.
import type {
  InputItem,
  MutationReceipt,
  QueueState,
  SessionActivity,
  ThreadItem,
  ThreadReadResponse,
  Turn,
  TurnCancelQueuedResponse,
} from "@evener/appwire-client";
import {
  createFixtureHub,
  type FixtureClient,
  type FixtureHub,
  type FixtureInput,
  type FixtureSummary,
  type FixtureWorld,
} from "../fixtureHub";
import { questionItem, says, shell, tool, userSays } from "./items";

export const WAITING = "local:ferry-times";
export const CACHING = "buildbox:station-cache";
const ROUNDING = "local:printed-schedule";
const REVIEW = "local:dependency-review";

const PROJECT_DIR = "~/code/tidewatch";
const MINUTE = 60_000;

const ASSUME_PACIFIC = "Treat them as Pacific time";
const QUESTION = {
  header: "Existing rows",
  question: "The 1,204 departures already in the table have no time zone. How should I convert them?",
  options: [
    {
      label: ASSUME_PACIFIC,
      description: "Every route in the table today runs on Puget Sound.",
      recommended: true,
    },
    {
      label: "Leave them and flag for review",
      description: "New rows get UTC. Old rows stay as they are, marked unverified.",
    },
  ],
};

const waitingItems: ThreadItem[] = [
  userSays(
    "Ferry times are off by an hour for anyone outside Pacific time. Store departures in UTC and convert when we show them. Keep the existing rows correct, and don't touch the tide code.",
  ),
  tool(
    "read-model",
    "read_file",
    "Finding how departures are stored",
    { file_path: "tidewatch/models.py" },
    '14\tclass Departure(Base):\n15\t    __tablename__ = "departures"\n16\t    route = Column(String, nullable=False)\n17\t    leaves_at = Column(DateTime, nullable=False)  # naive',
  ),
  shell(
    "reproduce",
    "Reproducing the one-hour shift from another time zone",
    "TZ=America/Denver pytest tests/test_departures.py -q",
    "F...\nFAILED tests/test_departures.py::test_shown_in_route_time\n  expected 07:55, got 08:55\n1 failed, 3 passed in 0.41s\n[exit 1]",
    1,
  ),
  tool(
    "count-rows",
    "shell",
    "Checking what is already in the table",
    { command: 'sqlite3 dev.db "select count(*), min(leaves_at) from departures"' },
    "1204|2025-03-01 05:30:00\n[exit 0]",
  ),
  says(
    "Ferry times show an hour late in Denver because `leaves_at` is saved without a time zone. I can store new departures in UTC. For the ones already saved, I need to know which zone they were in.",
  ),
  questionItem(QUESTION),
];

const cachingItems: ThreadItem[] = [
  userSays("Tide lookups hit NOAA on every page load. Cache station data for a day and show me the before and after."),
  shell(
    "baseline",
    "Measuring a page load before changing anything",
    "python bench/page_load.py --runs 20",
    "station lookup   median 412 ms   20 requests to NOAA\n[exit 0]",
  ),
  tool(
    "edit-cache",
    "edit_file",
    "Keeping station data for 24 hours",
    {
      file_path: "tidewatch/stations.py",
      edits: [
        {
          old_string: "def station(id):\n    return fetch_station(id)\n",
          new_string: "@cached(ttl=timedelta(hours=24))\ndef station(id):\n    return fetch_station(id)\n",
        },
      ],
    },
    "edited tidewatch/stations.py: 1 replacement",
  ),
  tool("bench-again", "shell", "Measuring the same page load again", {
    command: "python bench/page_load.py --runs 20",
  }),
];

const roundingItems: ThreadItem[] = [
  userSays("The printed schedule says 7:59 where the site says 8:00. Find out why and fix it. Rerun the print tests."),
  shell(
    "print-before",
    "Reproducing the wrong minute",
    "pytest tests/test_print.py -q",
    "..F.\nFAILED tests/test_print.py::test_matches_site\n  expected 8:00, got 7:59\n1 failed, 3 passed in 0.28s\n[exit 1]",
    1,
  ),
  tool(
    "print-edit",
    "edit_file",
    "Rounding once, where the time is formatted",
    {
      file_path: "tidewatch/printing.py",
      edits: [
        {
          old_string: "minutes = int(seconds / 60)\n",
          new_string: "minutes = round(seconds / 60)\n",
        },
      ],
    },
    "edited tidewatch/printing.py: 1 replacement",
  ),
  shell(
    "print-after",
    "Rerunning the print tests",
    "pytest tests/test_print.py -q",
    "....\n4 passed in 0.27s\n[exit 0]",
  ),
  says(
    "Fixed. The printed schedule cut seconds off instead of rounding, so 7:59:40 printed as 7:59.\n\nOne line changed in `tidewatch/printing.py`, and all 4 print tests pass. I didn't run the rest of the suite.",
  ),
];

const reviewItems: ThreadItem[] = [
  userSays("Read the open dependency updates and tell me which ones are safe to merge. Don't merge anything."),
  shell(
    "list-updates",
    "Listing the open dependency updates",
    "gh pr list --label dependencies",
    "#88  httpx 0.27 to 0.28\n#91  sqlalchemy 2.0.35 to 2.0.36\n#93  pytest 8.3 to 8.4\n[exit 0]",
  ),
  says(
    "Two are safe and one needs you.\n\n- **#91 sqlalchemy** and **#93 pytest**: patch and test-only changes, checks pass.\n- **#88 httpx**: drops the `proxies` argument, which `noaa.py` still uses. Merging it breaks tide lookups behind a proxy.\n\nI haven't merged anything.",
  ),
];

interface DemoSession {
  summary: FixtureSummary;
  items: ThreadItem[];
  startedMinutesAgo: number;
  tookMinutes?: number;
}

/** The creation and last-activity instants a demo session's summary and thread share. */
function sessionTimes(session: DemoSession, now: number): { startedAt: number; updatedAt: number } {
  const startedAt = now - session.startedMinutesAgo * MINUTE;
  return {
    startedAt,
    updatedAt: session.summary.state === "active" ? now : startedAt + (session.tookMinutes ?? 1) * MINUTE,
  };
}

function sessions(now: number): DemoSession[] {
  const row = (ref: string, title: string, state: string, more: Partial<FixtureSummary> = {}): FixtureSummary => ({
    ref,
    title,
    state,
    kind: "session",
    live: true,
    children: [],
    host_id: ref.slice(0, ref.indexOf(":")),
    project: "tidewatch",
    ...more,
  });
  const all: DemoSession[] = [
    {
      summary: row(WAITING, "Store ferry times in UTC", "awaiting", {
        ask_pending: true,
        question: { text: QUESTION.question, options: QUESTION.options.map((o) => o.label), count: 1 },
      }),
      items: waitingItems,
      startedMinutesAgo: 6,
    },
    {
      summary: row(CACHING, "Cache tide station lookups", "active"),
      items: cachingItems,
      startedMinutesAgo: 3,
    },
    {
      summary: row(ROUNDING, "Fix rounding on the printed schedule", "idle"),
      items: roundingItems,
      startedMinutesAgo: 48,
      tookMinutes: 2,
    },
    {
      summary: row(REVIEW, "Review dependency updates", "idle"),
      items: reviewItems,
      startedMinutesAgo: 95,
      tookMinutes: 60,
    },
  ];
  for (const session of all) {
    const { startedAt, updatedAt } = sessionTimes(session, now);
    session.summary.created_at = new Date(startedAt).toISOString();
    session.summary.updated_at = new Date(updatedAt).toISOString();
  }
  return all;
}

function threadFor(session: DemoSession, now: number): ThreadReadResponse {
  const { summary, items } = session;
  const { ref } = summary;
  const id = ref.slice(ref.indexOf(":") + 1);
  const { startedAt, updatedAt } = sessionTimes(session, now);
  const turnId = `${id}-turn`;
  return {
    thread: {
      id,
      sessionId: id,
      name: summary.title,
      preview: summary.title,
      ephemeral: false,
      modelProvider: "demo/scripted",
      createdAt: startedAt / 1000,
      updatedAt: updatedAt / 1000,
      status: { type: summary.state === "active" ? "active" : "idle" },
      cwd: PROJECT_DIR,
      cliVersion: "demo",
      source: summary.host_id ?? "local",
      evener: {
        ref,
        instanceId: `instance-${id}`,
        mutationStateAuthoritative: true,
        capabilities: {
          send: true,
          steer: true,
          interrupt: true,
          compact: false,
          clear: false,
          forkFromTurn: false,
          shutdown: false,
          changeModel: false,
          changeVisionModel: false,
          queue: true,
          goal: false,
          sharedNotes: false,
          rename: false,
        },
        queue: { revision: 0, depth: 0 },
        askPending: summary.ask_pending === true,
      },
      turns: [
        {
          id: turnId,
          itemsView: "full",
          startedAt,
          completedAt: summary.state === "active" ? undefined : updatedAt,
          status: summary.state === "active" ? "inProgress" : "completed",
          items: items.map((item, index) => ({ ...item, turnId, startedAt: startedAt + index * 4_000 })),
        },
      ],
    },
  };
}

function answeredSteps(keepOldRows: boolean): ThreadItem[] {
  return [
    says(
      keepOldRows
        ? "Leaving the old rows alone. I'll mark them unverified and store new ones in UTC."
        : "Pacific it is. I'll convert the old rows on a copy first and compare before touching the real table.",
    ),
    tool(
      "write-migration",
      "write_file",
      "Writing the migration",
      {
        file_path: "migrations/0012_departures_utc.py",
        content: keepOldRows
          ? 'def upgrade():\n    add_column("departures", Column("verified", Boolean, default=True))\n    execute("update departures set verified = false")\n'
          : 'PACIFIC = ZoneInfo("America/Los_Angeles")\n\ndef upgrade():\n    for row in rows("departures"):\n        row.leaves_at = row.leaves_at.replace(tzinfo=PACIFIC).astimezone(UTC)\n',
      },
      "wrote migrations/0012_departures_utc.py",
    ),
    shell(
      "try-copy",
      "Trying the migration on a copy of the database",
      "cp dev.db /tmp/try.db && python -m migrate --db /tmp/try.db",
      `${keepOldRows ? "1204 rows marked unverified" : "1204 rows converted, 0 skipped"}\n[exit 0]`,
    ),
    shell(
      "first-run",
      "Running the departure tests from two time zones",
      "TZ=America/Denver pytest tests/test_departures.py -q",
      "...F\nFAILED tests/test_departures.py::test_clock_change_day\n  expected 02:30 PDT, got 01:30 PST\n1 failed, 3 passed in 0.44s\n[exit 1]",
      1,
    ),
    tool(
      "fix-display",
      "edit_file",
      "Converting with the route's own zone, so clock changes land correctly",
      {
        file_path: "tidewatch/display.py",
        edits: [
          {
            old_string: "return leaves_at.astimezone().strftime(FORMAT)\n",
            new_string: "return leaves_at.astimezone(route.zone).strftime(FORMAT)\n",
          },
        ],
      },
      "edited tidewatch/display.py: 1 replacement",
    ),
    shell("full-run", "Running the whole suite", "pytest -q", "42 passed in 3.9s\n[exit 0]"),
    says(
      `Done, and ready for you to look at.\n\n- Departures are saved in UTC and shown in the route's own time zone.\n- ${
        keepOldRows
          ? "The 1,204 existing rows are unchanged and marked unverified."
          : "The 1,204 existing rows convert as Pacific time. I ran that on a copy; your real table is untouched until you run the migration."
      }\n- The suite passes, including a clock-change day that failed on my first try.\n\nThe tide code is unchanged.`,
    ),
  ];
}

const STEP_MS = 1_300;

interface Playback {
  turn: Pick<Turn, "id" | "startedAt">;
  timers: ReturnType<typeof setTimeout>[];
  items: ThreadItem[];
  /** Adds an item, or replaces the one with its id. */
  show(item: ThreadItem): void;
  settle(status: "completed" | "interrupted"): void;
}

/** The turn each session is working on, so Steer can join it and Stop can end it. */
type Playing = Map<string, Playback>;

interface DemoQueueEntry {
  id: string;
  clientMutationId: string;
  text: string;
}

interface DemoQueue {
  revision: number;
  entries: DemoQueueEntry[];
}

type DemoQueues = Map<string, DemoQueue>;

function queueSnapshot(queue: DemoQueue): QueueState {
  return {
    revision: queue.revision,
    depth: queue.entries.length,
    ids: queue.entries.map((entry) => entry.id),
    clientMutationIds: queue.entries.map((entry) => entry.clientMutationId),
    texts: queue.entries.map((entry) => entry.text),
    preview: queue.entries.map((entry) => entry.text),
  };
}

function inputText(input: InputItem[] | undefined): string {
  return (input ?? []).map((item) => item.text ?? "").join("\n");
}

function startPlayback(
  hub: FixtureHub,
  playing: Playing,
  ref: string,
  turn: Playback["turn"],
  opening: ThreadItem[],
  onCompleted?: (ref: string) => void,
): Playback {
  const push = (status: Turn["status"]) =>
    hub.updateTurn(
      ref,
      {
        ...turn,
        itemsView: "full",
        status,
        ...(status === "inProgress" ? {} : { completedAt: Date.now() }),
        items: playback.items,
      },
      status === "inProgress" ? undefined : { state: "idle" },
    );
  const playback: Playback = {
    turn,
    timers: [],
    items: opening,
    show(item) {
      playback.items = playback.items.some((held) => held.id === item.id)
        ? playback.items.map((held) => (held.id === item.id ? item : held))
        : [...playback.items, item];
      push("inProgress");
    },
    settle(status) {
      for (const timer of playback.timers) clearTimeout(timer);
      playing.delete(ref);
      playback.items = playback.items.map((item) => (item.status === "inProgress" ? { ...item, status } : item));
      push(status);
      if (status === "completed") onCompleted?.(ref);
    },
  };
  playing.set(ref, playback);
  return playback;
}

/** Plays steps into a turn one at a time, each tool call running before it settles. */
function play(playback: Playback, steps: ThreadItem[]): void {
  const turnId = playback.turn.id;
  const at = (ms: number, act: () => void) => playback.timers.push(setTimeout(act, ms));
  steps.forEach((step, index) => {
    const item = { ...step, id: `${turnId}-${step.id}`, turnId };
    const isTool = item.type === "commandExecution";
    const begins = STEP_MS * (index + 0.5);
    if (isTool) {
      const { output: _output, exitCode: _exitCode, ...running } = item;
      at(begins, () => playback.show({ ...running, status: "inProgress", startedAt: Date.now() }));
    }
    at(isTool ? begins + STEP_MS * 0.8 : begins, () => {
      playback.show({ ...item, startedAt: Date.now() });
      if (index === steps.length - 1) playback.settle("completed");
    });
  });
}

const NO_MODEL =
  "This is a scripted demo, so no model read that. In your own Evener, this is where the agent would pick up your message and get to work.";

function respond(
  hub: FixtureHub,
  playing: Playing,
  input: FixtureInput,
  onCompleted: (ref: string) => void,
): ReturnType<FixtureWorld["respond"]> {
  const { ref, text, clientMutationId } = input;
  const running = playing.get(ref);
  const turnId = running?.turn.id ?? input.turnId;
  const startedAt = Date.now();
  const sent: ThreadItem = {
    id: `${input.turnId}-user`,
    type: "userMessage",
    turnId,
    text,
    clientMutationId,
    startedAt,
  };
  const reply: ThreadItem = { ...says(NO_MODEL), id: `${input.turnId}-reply`, turnId, startedAt };
  if (running) {
    running.show(sent);
    running.show(reply);
    return { ...running.turn, status: "inProgress", items: running.items };
  }
  if (ref === WAITING && QUESTION.options.some(({ label }) => text.includes(label))) {
    play(
      startPlayback(hub, playing, ref, { id: turnId, startedAt }, [sent], onCompleted),
      answeredSteps(!text.includes(ASSUME_PACIFIC)),
    );
    return { status: "inProgress", items: [sent] };
  }
  return { status: "completed", items: [sent, reply] };
}

const activity = (ref: string): SessionActivity | undefined =>
  ref === CACHING
    ? {
        ref,
        minutes: [0, 1, 3, 2, 4, 3, 2],
        runningSubagents: 0,
        latestIntent: "Measuring the same page load again",
      }
    : undefined;

export function createDemoClient(): FixtureClient {
  const now = Date.now();
  const all = sessions(now);
  const playing: Playing = new Map();
  const queues: DemoQueues = new Map();
  const appliedQueueMutations = new Map<string, MutationReceipt>();
  const appliedCancels = new Map<string, TurnCancelQueuedResponse>();
  const threads = new Map(all.map((session) => [session.summary.ref, threadFor(session, now)]));
  let queueSerial = 0;

  const queueFor = (ref: string): DemoQueue => {
    let queue = queues.get(ref);
    if (!queue) {
      queue = { revision: 0, entries: [] };
      queues.set(ref, queue);
    }
    return queue;
  };
  const requireThread = (ref: string, expectedInstanceId: string) => {
    const record = threads.get(ref);
    if (!record) throw new Error(`Unknown fixture thread: ${ref}`);
    if (expectedInstanceId !== record.thread.evener.instanceId) throw new Error("Fixture instance mismatch");
    return record.thread;
  };
  const makeReceipt = (
    ref: string,
    clientMutationId: string,
    extra: Partial<Pick<MutationReceipt, "turnId" | "queueEntryIds" | "consumedClientMutationIds">> = {},
  ): MutationReceipt => {
    const thread = threads.get(ref)?.thread;
    if (!thread) throw new Error(`Unknown fixture thread: ${ref}`);
    return {
      clientMutationId,
      disposition: "applied",
      projectionState: "reflected",
      threadId: thread.id,
      instanceId: thread.evener.instanceId,
      ...extra,
    };
  };
  const publishQueue = (ref: string, consumedClientMutationIds?: string[]) => {
    const thread = threads.get(ref)?.thread;
    if (!thread) return;
    const snapshot = queueSnapshot(queueFor(ref));
    thread.evener.queue = snapshot;
    hub.client.emitNotification({
      method: "thread/queueChanged",
      params: {
        threadId: thread.id,
        ref,
        queue: snapshot,
        ...(consumedClientMutationIds?.length ? { consumedClientMutationIds } : {}),
      },
    });
  };
  const deliverQueued = (ref: string, entries: Array<{ clientMutationId: string; text: string }>): string => {
    const running = playing.get(ref);
    const startedAt = Date.now();
    if (running) {
      for (const entry of entries) {
        const stepId = `demo-queued-step-${++queueSerial}`;
        running.show({
          id: `${stepId}-user`,
          type: "userMessage",
          turnId: running.turn.id,
          text: entry.text,
          clientMutationId: entry.clientMutationId,
          startedAt,
        });
        running.show({
          ...says(NO_MODEL),
          id: `${stepId}-reply`,
          turnId: running.turn.id,
          startedAt,
        });
      }
      return running.turn.id;
    }
    const turnId = `demo-queued-turn-${++queueSerial}`;
    const items: ThreadItem[] = entries.flatMap((entry, index) => [
      {
        id: `${turnId}-user-${index}`,
        type: "userMessage",
        turnId,
        text: entry.text,
        clientMutationId: entry.clientMutationId,
        startedAt,
      },
      { ...says(NO_MODEL), id: `${turnId}-reply-${index}`, turnId, startedAt },
    ]);
    hub.updateTurn(ref, {
      id: turnId,
      itemsView: "full",
      startedAt,
      completedAt: startedAt,
      status: "completed",
      items,
    });
    return turnId;
  };
  const drainOnComplete = (ref: string) => {
    const queue = queueFor(ref);
    if (queue.entries.length === 0) return;
    const drained = queue.entries.splice(0, queue.entries.length);
    queue.revision += 1;
    publishQueue(
      ref,
      drained.map((entry) => entry.clientMutationId),
    );
    deliverQueued(ref, drained);
  };

  const hub = createFixtureHub({
    serverName: "Evener demo",
    version: "demo",
    threads,
    summaries: all.map((session) => session.summary),
    parentRefs: {},
    project: {
      key: "tidewatch",
      name: "tidewatch",
      workingDir: PROJECT_DIR,
      sessionRefs: all.map((session) => session.summary.ref),
    },
    sources: [
      { id: "local", label: "laptop", kind: "local", online: true },
      { id: "buildbox", label: "buildbox", kind: "remote", online: true },
    ],
    gitHead: { head: "main" },
    tasks: [],
    model: { provider: "demo", model: "scripted" },
    activity,
    respond: (hub, input) => respond(hub, playing, input, drainOnComplete),
    interrupt: (_hub, ref) => playing.get(ref)?.settle("interrupted"),
    unsupported: "This part of Evener isn't in the demo.",
  });

  hub.client.on("turn/queue", (params) => {
    const previous = appliedQueueMutations.get(params.clientMutationId);
    if (previous) return { receipt: { ...previous, disposition: "replayed" } };
    requireThread(params.ref, params.expectedInstanceId);
    if ((params.input ?? []).some((item) => item.type !== "text")) {
      throw new Error("Attachments aren't supported in the demo queue.");
    }
    const text = inputText(params.input);
    const running = playing.get(params.ref);
    if (!running) {
      const turnId = deliverQueued(params.ref, [{ clientMutationId: params.clientMutationId, text }]);
      const receipt = makeReceipt(params.ref, params.clientMutationId, { turnId });
      appliedQueueMutations.set(params.clientMutationId, receipt);
      return { receipt };
    }
    const queue = queueFor(params.ref);
    const entry: DemoQueueEntry = {
      id: `demo-queue-${++queueSerial}`,
      clientMutationId: params.clientMutationId,
      text,
    };
    queue.entries.push(entry);
    queue.revision += 1;
    publishQueue(params.ref);
    if (running.timers.length === 0) {
      running.timers.push(setTimeout(() => running.settle("completed"), STEP_MS));
    }
    const receipt = makeReceipt(params.ref, params.clientMutationId, { queueEntryIds: [entry.id] });
    appliedQueueMutations.set(params.clientMutationId, receipt);
    return { receipt };
  });

  hub.client.on("turn/cancelQueued", (params) => {
    const previous = appliedCancels.get(params.clientMutationId);
    if (previous) return { ...previous, receipt: { ...previous.receipt, disposition: "replayed" } };
    requireThread(params.ref, params.expectedInstanceId);
    const queue = queueFor(params.ref);
    const entry = queue.entries[params.index];
    if (!entry || entry.id !== params.expectedEntryId) {
      throw new Error("Queued message no longer exists");
    }
    queue.entries.splice(params.index, 1);
    queue.revision += 1;
    publishQueue(params.ref);
    const response: TurnCancelQueuedResponse = {
      removedText: entry.text,
      receipt: makeReceipt(params.ref, params.clientMutationId),
    };
    appliedCancels.set(params.clientMutationId, response);
    return response;
  });

  hub.client.on("turn/promoteQueuedAsSteer", (params) => {
    const previous = appliedQueueMutations.get(params.clientMutationId);
    if (previous) return { receipt: { ...previous, disposition: "replayed" } };
    requireThread(params.ref, params.expectedInstanceId);
    const queue = queueFor(params.ref);
    const entry = queue.entries[params.index];
    if (!entry || entry.id !== params.expectedEntryId) {
      throw new Error("Queued message no longer exists");
    }
    queue.entries.splice(params.index, 1);
    queue.revision += 1;
    publishQueue(params.ref, [entry.clientMutationId]);
    const turnId = deliverQueued(params.ref, [entry]);
    const receipt = makeReceipt(params.ref, params.clientMutationId, {
      turnId,
      consumedClientMutationIds: [entry.clientMutationId],
    });
    appliedQueueMutations.set(params.clientMutationId, receipt);
    return { receipt };
  });

  hub.client.on("turn/drainAsSteer", (params) => {
    const previous = appliedQueueMutations.get(params.clientMutationId);
    if (previous) return { receipt: { ...previous, disposition: "replayed" } };
    requireThread(params.ref, params.expectedInstanceId);
    const queue = queueFor(params.ref);
    if (params.expectedQueueRevision !== queue.revision) {
      throw new Error("Queue revision mismatch");
    }
    const drained = queue.entries.splice(0, queue.entries.length);
    const extraText = inputText(params.input);
    const consumedClientMutationIds = drained.map((entry) => entry.clientMutationId);
    if (drained.length > 0) {
      queue.revision += 1;
      publishQueue(params.ref, consumedClientMutationIds);
    }
    const items = [...drained, ...(extraText ? [{ clientMutationId: params.clientMutationId, text: extraText }] : [])];
    const turnId = items.length > 0 ? deliverQueued(params.ref, items) : playing.get(params.ref)?.turn.id;
    const receipt = makeReceipt(params.ref, params.clientMutationId, {
      ...(turnId ? { turnId } : {}),
      ...(consumedClientMutationIds.length > 0 ? { consumedClientMutationIds } : {}),
    });
    appliedQueueMutations.set(params.clientMutationId, receipt);
    return { receipt };
  });

  for (const [ref, { thread }] of threads) {
    const working = thread.turns?.find((turn) => turn.status === "inProgress");
    if (working) startPlayback(hub, playing, ref, working, working.items ?? [], drainOnComplete);
  }
  return hub.client;
}
