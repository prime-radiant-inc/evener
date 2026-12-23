// Per-delta derivation cost for the live transcript: a streamed delta must
// reuse every unchanged turn's projection, rows and anchor entries instead of
// re-deriving the whole transcript. The assertions count ELEMENTS (projected
// turns, rows, anchor entries) built per frame, measured by object identity,
// because that is the work the pane pays per streamed delta - not wall-clock
// time, which is not a gate-safe oracle.
import type { AnyNotification, ItemModel, ThreadModel, TranscriptProjection } from "@evener/appwire-client";
import {
  applyNotification,
  createTranscriptProjector,
  entryDisplayKey,
  hydrateThread,
  makeTranscriptDisplayConfig,
  projectThread,
} from "@evener/appwire-client";
import { describe, expect, test } from "vitest";

const CONFIG = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
const LIVE_TURN_ID = "turn-live";

function wireMessage(turnId: string, index: number, entry: number) {
  return {
    id: `item-${turnId}-${index}`,
    turnId,
    type: index % 3 === 2 ? "commandExecution" : "agentMessage",
    text: `body ${turnId} ${index}`,
    description: index % 3 === 2 ? `did thing ${turnId} ${index}` : undefined,
    status: "completed",
    position: { entry, item: index },
  };
}

function hydratedTranscript(turnCount: number): ThreadModel {
  const turns = Array.from({ length: turnCount }, (_, t) => ({
    id: `turn-${t}`,
    status: "completed",
    version: 1,
    itemsView: "full",
    items: Array.from({ length: 3 }, (_, i) => wireMessage(`turn-${t}`, i, t)),
  }));
  return hydrateThread(
    {
      thread: {
        id: "thr_incremental",
        sessionId: "sess_incremental",
        preview: "incremental",
        ephemeral: false,
        modelProvider: "test",
        createdAt: 1,
        updatedAt: 1,
        status: { type: "active" },
        cwd: "/tmp/project",
        cliVersion: "1.0.0",
        source: "evener",
        evener: { ref: "ref_incremental", capabilities: {}, queue: { revision: 0 } },
        turns,
      },
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc", length: turnCount },
    } as never,
    "ref_incremental",
    1000,
  );
}

function openStream(model: ThreadModel): ThreadModel {
  return applyNotification(
    model,
    {
      method: "overlay/upserted",
      params: {
        threadId: "thr_incremental",
        ref: "ref_incremental",
        item: {
          key: "stream:r1/0:agentMessage",
          kind: "stream",
          turnId: LIVE_TURN_ID,
          roundId: "r1",
          streamId: "r1/0",
          item: {
            type: "agentMessage",
            id: "stream:r1/0:agentMessage",
            turnId: LIVE_TURN_ID,
            roundId: "r1",
            status: "inProgress",
          },
        },
      },
    } as AnyNotification,
    1001,
  );
}

function delta(model: ThreadModel, text: string, now: number, field = "text", key = "stream:r1/0:agentMessage") {
  return applyNotification(
    model,
    {
      method: "overlay/delta",
      params: { threadId: "thr_incremental", ref: "ref_incremental", key, field, delta: text },
    } as AnyNotification,
    now,
  );
}

function historyUpdate(model: ThreadModel, now: number, items: object[], turns: object[] = []) {
  return applyNotification(
    model,
    {
      method: "history/updated",
      params: {
        threadId: "thr_incremental",
        ref: "ref_incremental",
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: "inc", length: (model.history?.length ?? 0) + 1 },
        turns,
        items,
      },
    } as AnyNotification,
    now,
  );
}

function rebuilt<T>(previous: readonly T[], next: readonly T[]): number {
  const held = new Set(previous);
  return next.filter((entry) => !held.has(entry)).length;
}

describe("per-delta projection work", () => {
  test.each([0, 8])(
    "streaming and recording a reply leave the long active turn's prefix alone after %i turns",
    (older) => {
      const model = historyUpdate(
        hydratedTranscript(older),
        1001,
        Array.from({ length: 750 }, (_, i) => wireMessage(LIVE_TURN_ID, i, older)),
      );
      const prefix = model.turns[older]?.items;
      if (prefix?.length !== 750) throw new Error("Expected a long turn");
      const reads = { type: 0, position: 0, transcriptKey: 0 };
      // The boundary item can be revisited: a tail thought can lose its live status.
      for (const item of prefix.slice(0, -1)) {
        for (const field of ["type", "position", "transcriptKey"] as const) {
          const value = item[field];
          Object.defineProperty(item, field, {
            get() {
              reads[field] += 1;
              return value;
            },
          });
        }
      }
      const appended = openStream(model);
      const streamed = delta(appended, "DELTA_77", 1002);
      const reply = { ...wireMessage(LIVE_TURN_ID, 750, older + 1), roundId: "r1" };
      const recorded = historyUpdate(streamed, 1003, [reply]);
      expect(appended.turns[older]?.items.at(-1)?.position).toBeUndefined();
      expect(streamed.turns[older]?.items.at(-1)?.text).toBe("DELTA_77");
      expect(recorded.turns[older]?.items.at(-1)?.id).toBe(reply.id);

      const projector = createTranscriptProjector();
      let previous = projector.project(model, CONFIG);
      for (const frame of [appended, streamed, recorded]) {
        const full = projectThread(frame, CONFIG);
        reads.type = 0;
        reads.position = 0;
        reads.transcriptKey = 0;
        const next = projector.project(frame, CONFIG);
        expect.soft(reads).toEqual({ type: 0, position: 0, transcriptKey: 0 });
        expect
          .soft(rebuilt(previous.turns[older]?.entries ?? [], next.turns[older]?.entries ?? []))
          .toBeLessThanOrEqual(2);
        expect.soft(rebuilt(previous.anchors, next.anchors)).toBeLessThanOrEqual(2);
        expect(next).toEqual(full);
        previous = next;
      }
    },
  );

  test("a persistent early notice tracks the current item while a later reply opens and records", () => {
    const history = historyUpdate(
      hydratedTranscript(0),
      1001,
      Array.from({ length: 10 }, (_, i) => wireMessage(LIVE_TURN_ID, i, i)),
    );
    const key = "notice:1";
    const notice = {
      key,
      kind: "notice",
      turnId: LIVE_TURN_ID,
      anchor: { entry: 1, item: 1 << 30, sub: 1 },
      item: { type: "systemMessage", id: key, turnId: LIVE_TURN_ID, status: "completed", text: "NOTICE_1" },
    };
    const model = applyNotification(
      history,
      {
        method: "overlay/upserted",
        params: { threadId: history.threadId, ref: history.ref, item: notice },
      } as AnyNotification,
      1002,
    );
    const appended = openStream(model);
    const recorded = historyUpdate(appended, 1003, [{ ...wireMessage(LIVE_TURN_ID, 10, 10), roundId: "r1" }]);
    const projector = createTranscriptProjector();
    for (const frame of [model, appended, recorded]) {
      const next = projector.project(frame, CONFIG);
      expect(frame.turns[0]?.items[2]?.id).toBe(key);
      expect(next.turns[0]?.entries[2]?.item).toBe(frame.turns[0]?.items[2]);
      expect(next).toEqual(projectThread(frame, CONFIG));
    }
  });

  test("an active turn's changing tail keeps current thought, disclosure and round ownership", () => {
    const projector = createTranscriptProjector();
    const base = hydratedTranscript(0);
    const check = (items: ItemModel[], status = "inProgress", config = CONFIG) => {
      const model = { ...base, turns: [{ id: LIVE_TURN_ID, status, items }] };
      const next = projector.project(model, config);
      expect(next).toEqual(projectThread(model, config));
    };
    const hidden = { ...wireMessage(LIVE_TURN_ID, 0, 0), type: "systemMessage", eventKind: "system_prompt" };
    const message = { ...wireMessage(LIVE_TURN_ID, 1, 0), roundId: "r1" };
    const tool = wireMessage(LIVE_TURN_ID, 2, 0);
    const thought = { ...wireMessage(LIVE_TURN_ID, 3, 0), type: "reasoning", status: "inProgress", roundId: "r1" };
    const reply = { ...wireMessage(LIVE_TURN_ID, 4, 0), roundId: "r1" };
    const prefix = [hidden, message, tool, thought];
    check(prefix);
    check([...prefix, reply]);
    check(prefix);
    check([hidden, message, { ...tool, toolName: "ask_user" }, thought]);
    check([hidden, message, tool, { ...thought, status: "failed" }]);
    check(prefix, "failed");
    check(prefix, "inProgress", makeTranscriptDisplayConfig({ kind: "preset", level: "full" }));
    check([hidden]);
    check([hidden], "failed");
  });

  test("a single turn falls back on collisions, reorder and backfill without poisoning later ranks", () => {
    const projector = createTranscriptProjector();
    const base = hydratedTranscript(0);
    const first = wireMessage(LIVE_TURN_ID, 0, 1);
    const second = wireMessage(LIVE_TURN_ID, 1, 2);
    const third = wireMessage(LIVE_TURN_ID, 2, 3);
    const duplicate = { ...third, transcriptKey: first.id };
    const backfill = { ...third, position: { entry: 0, item: 0 } };
    for (const items of [
      [first, second],
      [first, second, duplicate],
      [first, second],
      [first, second, third, { ...third, id: "fresh", transcriptKey: third.id }],
      [first, second, third],
      [first, third, second],
      [first, second, third],
      [first, second, backfill],
      [first, second, third],
      [first, second, third, third],
      [first, second, third],
    ]) {
      const model = { ...base, turns: [{ id: LIVE_TURN_ID, status: "inProgress", items }] };
      expect(projector.project(model, CONFIG)).toEqual(projectThread(model, CONFIG));
    }
  });

  test("a streamed delta rebuilds only the streaming turn's projection", () => {
    const projector = createTranscriptProjector();
    let model = openStream(hydratedTranscript(40));
    projector.project(model, CONFIG);
    const projection = projector.project(model, CONFIG);
    let previous: TranscriptProjection = projection;
    const turnCount = projection.turns.length;
    expect(turnCount).toBe(41);

    for (let step = 0; step < 5; step += 1) {
      model = delta(model, `chunk${step} `, 1002 + step);
      const next = projector.project(model, CONFIG);
      // The projection keeps every unchanged turn's ProjectedTurn object.
      expect(rebuilt(previous.turns, next.turns)).toBe(1);
      // and the anchor list keeps every anchor entry for those turns.
      expect(rebuilt(previous.anchors, next.anchors)).toBeLessThanOrEqual(1);
      // The eligible-disclosure inventory is spliced, not rebuilt.
      expect(next.eligibleDisclosureIds).toEqual(previous.eligibleDisclosureIds);
      previous = next;
    }
  });

  test("the incremental projection equals a full projection of the same model, frame by frame", () => {
    const projector = createTranscriptProjector();
    let model = openStream(hydratedTranscript(12));
    let now = 1002;
    projector.project(model, CONFIG);
    for (let step = 0; step < 4; step += 1) {
      now += 1;
      model = delta(model, `token${step} `, now);
      expect(projector.project(model, CONFIG)).toEqual(projectThread(model, CONFIG));
    }
  });

  test("a tail append and its later edit retain the settled prefix", () => {
    const projector = createTranscriptProjector();
    let model = hydratedTranscript(3);
    const before = projector.project(model, CONFIG);
    model = historyUpdate(
      model,
      1002,
      [wireMessage("turn-appended", 0, 3)],
      [{ id: "turn-appended", status: "completed", version: 1, itemsView: "" }],
    );
    const appended = projector.project(model, CONFIG);
    expect(appended.turns[0]).toBe(before.turns[0]);
    expect(appended.turns.slice(0, 3).every((turn, index) => turn === before.turns[index])).toBe(true);
    expect(appended).toEqual(projectThread(model, CONFIG));
    expect(appended.anchors.at(-1)?.sourceIndex).toBe(9);

    model = historyUpdate(model, 1003, [wireMessage("turn-appended", 1, 4)]);
    const edited = projector.project(model, CONFIG);
    expect(edited.turns[0]).toBe(appended.turns[0]);
    expect(edited.turns.slice(0, 3).every((turn, index) => turn === appended.turns[index])).toBe(true);
    expect(edited).toEqual(projectThread(model, CONFIG));
    expect(edited.anchors.at(-1)?.sourceIndex).toBe(10);
  });

  test("an out-of-order item insert falls back to a full projection with the right rank order", () => {
    const projector = createTranscriptProjector();
    let model = openStream(hydratedTranscript(5));
    projector.project(model, CONFIG);
    model = delta(model, "x", 1002);
    projector.project(model, CONFIG);
    // An older entry arriving late: its position sorts before everything held,
    // so every later item's source index shifts.
    model = applyNotification(
      model,
      {
        method: "history/updated",
        params: {
          threadId: "thr_incremental",
          ref: "ref_incremental",
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: "inc", length: 6 },
          turns: [{ id: "turn-inserted", status: "completed", version: 1, itemsView: "" }],
          items: [
            {
              type: "agentMessage",
              id: "item-inserted",
              turnId: "turn-inserted",
              text: "older",
              status: "completed",
              position: { entry: -1, item: 0 },
            },
          ],
        },
      } as AnyNotification,
      1003,
    );
    const incremental = projector.project(model, CONFIG);
    expect(incremental).toEqual(projectThread(model, CONFIG));
    // The inserted turn sorts first, ahead of everything from the hydrate.
    expect(incremental.anchors[0]?.sourceIndex).toBe(0);
    expect(incremental.turns[0]?.id).toBe("turn-inserted");
  });

  test("a tool row that starts empty and fills in through deltas keeps updating", () => {
    const projector = createTranscriptProjector();
    let model = hydratedTranscript(3);
    model = applyNotification(
      model,
      {
        method: "overlay/upserted",
        params: {
          threadId: "thr_incremental",
          ref: "ref_incremental",
          item: {
            key: "preview:call-1",
            kind: "tool",
            turnId: "turn-0",
            historyKey: "call-1",
            item: { type: "commandExecution", id: "call-1", turnId: "turn-0", callId: "call-1", status: "inProgress" },
          },
        },
      } as AnyNotification,
      1002,
    );
    const settled = model.turns[0]?.items[0];
    if (!settled?.position) throw new Error("Expected a recorded item before the tool");
    const position = settled.position;
    let reads = 0;
    Object.defineProperty(settled, "position", {
      get() {
        reads += 1;
        return position;
      },
    });
    projector.project(model, CONFIG);
    for (const chunk of ["Ran ", "npm ", "test"]) {
      model = delta(model, chunk, 1003, "output", "preview:call-1");
      expect(model.turns[0]?.items[0]).toBe(settled);
      reads = 0;
      const projected = projector.project(model, CONFIG);
      expect(reads).toBe(0);
      expect(projected).toEqual(projectThread(model, CONFIG));
    }
    const live = projector.project(model, CONFIG);
    const streamed = live.turns.flatMap((turn) => turn.entries).find((entry) => entry.item.callId === "call-1");
    expect(streamed?.item.output).toBe("Ran npm test");
  });

  test("settling a stream keeps the settled turns' projections and still matches a full projection", () => {
    const projector = createTranscriptProjector();
    let model = openStream(hydratedTranscript(6));
    projector.project(model, CONFIG);
    model = delta(model, "done", 1002);
    const streamed = projector.project(model, CONFIG);
    model = applyNotification(
      model,
      {
        method: "overlay/end",
        params: { threadId: "thr_incremental", ref: "ref_incremental", roundId: "r1" },
      } as AnyNotification,
      1003,
    );
    model = applyNotification(
      model,
      {
        method: "history/updated",
        params: {
          threadId: "thr_incremental",
          ref: "ref_incremental",
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: "inc", length: 7 },
          turns: [{ id: LIVE_TURN_ID, status: "completed", version: 1, itemsView: "" }],
          items: [
            {
              type: "agentMessage",
              id: "item-live",
              turnId: LIVE_TURN_ID,
              roundId: "r1",
              text: "done",
              status: "completed",
              position: { entry: 7, item: 0 },
            },
          ],
        },
      } as AnyNotification,
      1004,
    );
    const settled = projector.project(model, CONFIG);
    // Settling replaces the streamed item's identity, so the live turn is
    // re-projected. The settled prefix's ranks and projected turns stand.
    expect(settled.turns[0]).toBe(streamed.turns[0]);
    expect(settled).toEqual(projectThread(model, CONFIG));
    expect(settled.turns.map((turn) => turn.id)).toEqual(streamed.turns.map((turn) => turn.id));
    const settledLive = settled.turns.at(-1)?.entries.at(-1);
    expect(settledLive?.item.text).toBe("done");
  });

  test("a later turn's interleaved item shifts an earlier turn's rank", () => {
    const projector = createTranscriptProjector();
    let model = hydratedTranscript(2);
    // Move turn-0's last item after turn-1 so the rank order interleaves.
    model = historyUpdate(model, 1002, [
      { ...wireMessage("turn-0", 2, 0), version: 2, position: { entry: 3, item: 0 } },
    ]);
    const interleaved = projector.project(model, CONFIG);
    expect(interleaved.anchors.find((anchor) => anchor.id === "item-turn-0-2")?.sourceIndex).toBe(5);
    // Move turn-1's first item behind turn-0's last item; turn-0's rank shifts.
    model = historyUpdate(model, 1003, [
      { ...wireMessage("turn-1", 0, 1), version: 2, position: { entry: 4, item: 0 } },
    ]);
    const next = projector.project(model, CONFIG);
    expect(next).toEqual(projectThread(model, CONFIG));
    expect(next.anchors.map((anchor) => [anchor.id, anchor.sourceIndex])).toEqual([
      ["item-turn-0-0", 0],
      ["item-turn-0-1", 1],
      ["item-turn-0-2", 4],
      ["item-turn-1-0", 5],
      ["item-turn-1-1", 2],
      ["item-turn-1-2", 3],
    ]);
  });

  test("recording a stream before an earlier turn's last item moves that item's anchor", () => {
    const projector = createTranscriptProjector();
    let model = historyUpdate(hydratedTranscript(1), 1001, [
      wireMessage("turn-0", 3, 4),
      wireMessage(LIVE_TURN_ID, 0, 1),
      wireMessage(LIVE_TURN_ID, 1, 2),
    ]);
    model = openStream(model);
    const earlierRank = (p: TranscriptProjection) =>
      p.anchors.find((anchor) => anchor.id === "item-turn-0-3")?.sourceIndex;
    expect(earlierRank(projector.project(model, CONFIG))).toBe(5);
    model = historyUpdate(model, 1003, [{ ...wireMessage(LIVE_TURN_ID, 2, 3), roundId: "r1" }]);
    const recorded = projector.project(model, CONFIG);
    expect(earlierRank(recorded)).toBe(6);
    expect(recorded).toEqual(projectThread(model, CONFIG));
  });

  test("duplicate item identities keep later projections correct", () => {
    const projector = createTranscriptProjector();
    let model = hydratedTranscript(2);
    const before = projector.project(model, CONFIG);
    model = historyUpdate(
      model,
      1002,
      [{ ...wireMessage("turn-collide", 0, 2), id: "item-collide", transcriptKey: "item-turn-0-0" }],
      [{ id: "turn-collide", status: "completed", version: 1, itemsView: "" }],
    );
    const collided = projector.project(model, CONFIG);
    expect(collided.turns[0]).not.toBe(before.turns[0]);
    expect(collided).toEqual(projectThread(model, CONFIG));
    // A payload edit to the earlier item still gives it its own rank.
    model = historyUpdate(model, 1003, [{ ...wireMessage("turn-0", 0, 0), version: 2, text: "updated prefix" }]);
    const updated = projector.project(model, CONFIG);
    expect(updated).toEqual(projectThread(model, CONFIG));
    expect(updated.anchors[0]).toMatchObject({ id: "item-turn-0-0", sourceIndex: 0 });
  });

  test("a rebuilt turn that changes which round key it claims does not leave a later reused turn stale", () => {
    // displayKeyFor hands a round's key to the first projected item that claims
    // it. When an earlier turn starts claiming a key that a later turn used to
    // own, that later turn must lose it - and if the later turn is reused, it
    // keeps the old key. Two rows then share a display key, and a renderer
    // keying by it reconciles the wrong rows.
    const twoTurns = (roundInFirst: boolean): ThreadModel => {
      const items = (turnId: string, entry: number, items: object[]) => ({
        id: turnId,
        status: "completed",
        version: 1,
        itemsView: "",
        items: items.map((item) => ({ turnId, status: "completed", position: { entry, item: 0 }, ...item })),
      });
      return hydrateThread(
        {
          thread: {
            id: "thr_roundkey",
            sessionId: "sess_roundkey",
            preview: "roundkey",
            ephemeral: false,
            modelProvider: "test",
            createdAt: 1,
            updatedAt: 1,
            status: { type: "active" },
            cwd: "/tmp/project",
            cliVersion: "1.0.0",
            source: "evener",
            evener: { ref: "ref_roundkey", capabilities: {}, queue: { revision: 0 } },
            turns: [
              items("turn-a", 1, [
                roundInFirst
                  ? { id: "a-1", type: "agentMessage", roundId: "r1", text: "reply from a" }
                  : { id: "a-1", type: "commandExecution", description: "ran" },
              ]),
              items("turn-b", 2, [{ id: "b-1", type: "agentMessage", roundId: "r1", text: "reply from b" }]),
            ],
          },
          items: [],
        } as never,
        "ref_roundkey",
        1000,
      );
    };

    const first = twoTurns(false);
    const projector = createTranscriptProjector();
    const before = projector.project(first, CONFIG);
    const keys = (projection: TranscriptProjection) =>
      projection.turns.map((turn) => turn.entries.map((entry) => `${entry.id}:${entryDisplayKey(entry)}`).join(","));
    expect(keys(before).at(-1)).toContain("b-1:round:r1:agentMessage");

    // Only turn a changed, so turn b is the object that must be reused.
    const updated = twoTurns(true);
    const firstTurn = first.turns.at(0);
    const secondTurn = first.turns.at(1);
    const updatedTurn = updated.turns.at(0);
    if (firstTurn === undefined || secondTurn === undefined || updatedTurn === undefined) throw new Error("no turns");
    const next: ThreadModel = { ...first, turns: [updatedTurn, secondTurn] };
    const reused = projector.project(next, CONFIG);
    const full = projectThread(next, CONFIG);

    // The whole contract: same display key on every entry as a full projection.
    expect(keys(reused)).toEqual(keys(full));
    // And the round key moved to the earlier turn, as a full projection gives it.
    expect(keys(reused).at(-1)).toContain("b-1:b-1");
  });

  test("an earlier turn whose entry count changes re-projects every later turn at its new index", () => {
    // The start-index check: a turn can keep its (identity, position) rank
    // signature while the number of entries it projects changes. Here turn-a's
    // only item is a hook exit the tools preset hides at exit 0 and shows as a
    // critical row when non-zero. The position-sorted document does not move,
    // so only the running projected index can tell turn-b's anchors to shift -
    // and scroll restoration keys on those anchor indexes.
    const twoTurns = (hookExitCode: number): ThreadModel => {
      const items = (turnId: string, entry: number, items: object[]) => ({
        id: turnId,
        status: "completed",
        version: 1,
        itemsView: "",
        items: items.map((item) => ({ turnId, status: "completed", position: { entry, item: 0 }, ...item })),
      });
      return hydrateThread(
        {
          thread: {
            id: "thr_startindex",
            sessionId: "sess_startindex",
            preview: "startindex",
            ephemeral: false,
            modelProvider: "test",
            createdAt: 1,
            updatedAt: 1,
            status: { type: "active" },
            cwd: "/tmp/project",
            cliVersion: "1.0.0",
            source: "evener",
            evener: { ref: "ref_startindex", capabilities: {}, queue: { revision: 0 } },
            turns: [
              items("turn-a", 1, [
                { id: "a-hook", type: "systemMessage", eventKind: "hook_completed", exitCode: hookExitCode, text: "" },
              ]),
              items("turn-b", 2, [{ id: "b-1", type: "agentMessage", text: "reply from b" }]),
            ],
          },
          items: [],
        } as never,
        "ref_startindex",
        1000,
      );
    };

    const first = twoTurns(0);
    const projector = createTranscriptProjector();
    const before = projector.project(first, CONFIG);
    // The exit-0 hook is hidden at tools, so turn-b's only anchor starts at 0.
    expect(before.anchors.map((anchor) => [anchor.id, anchor.index])).toEqual([["b-1", 0]]);

    // Only turn a changed, and turn b is the same object, so the projector must
    // still re-project turn b: its start index moved from 0 to 1.
    const updated = twoTurns(7);
    const firstTurn = first.turns.at(0);
    const secondTurn = first.turns.at(1);
    const updatedTurn = updated.turns.at(0);
    if (firstTurn === undefined || secondTurn === undefined || updatedTurn === undefined) throw new Error("no turns");
    const next: ThreadModel = { ...first, turns: [updatedTurn, secondTurn] };
    const reused = projector.project(next, CONFIG);
    const full = projectThread(next, CONFIG);

    // The whole contract: the incremental answer is the full answer, anchors included.
    expect(reused).toEqual(full);
    expect(reused.anchors.map((anchor) => [anchor.id, anchor.index])).toEqual([
      ["a-hook", 0],
      ["b-1", 1],
    ]);
  });
});
