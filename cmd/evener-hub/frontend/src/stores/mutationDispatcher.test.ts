import type { MutationReceipt, ThreadClearResponse, TurnQueueResponse } from "@evener/appwire-client";
import { RequestTimeoutError, WireError } from "@evener/appwire-client";
import {
  effectiveWireId,
  HydrationError,
  MutationDispatcher,
  reconcilePendingEntries,
} from "@evener/appwire-client/state/mutation";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { IDBFactory } from "fake-indexeddb";
import { describe, expect, test, vi } from "vitest";
import type { MutationIntent, MutationOutboxRecord, MutationRecord } from "./mutationOutbox";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";

function receipt(clientMutationId: string, disposition = "applied", projectionState = "reflected"): MutationReceipt {
  return {
    clientMutationId,
    disposition,
    threadId: "thread-a",
    projectionState,
  };
}

function queueIntent(targetRef = "ref-a", text = "hello"): MutationIntent {
  const input = [{ type: "text", text }];
  return {
    targetRef,
    threadId: "thread-a",
    method: "turn/queue",
    payload: {
      ref: targetRef,
      expectedTurnId: "turn-a",
      input,
    },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input },
  };
}

function queueIntentWithInput(input: Record<string, unknown>[], targetRef = "ref-a"): MutationIntent {
  return {
    targetRef,
    threadId: "thread-a",
    method: "turn/queue",
    payload: { ref: targetRef, expectedTurnId: "turn-a", input },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input },
  };
}

function clearIntent(targetRef = "ref-a"): MutationIntent {
  return {
    targetRef,
    threadId: "thread-a",
    method: "thread/clear",
    payload: { ref: targetRef, expectedInstanceId: "instance-a" },
    attachments: [],
    optimisticDisplay: { method: "thread/clear" },
  };
}

function drainIntent(targetRef = "ref-a", text = "steer this"): MutationIntent {
  const input = [{ type: "text", text }];
  return {
    targetRef,
    threadId: "thread-a",
    method: "turn/drainAsSteer",
    payload: {
      ref: targetRef,
      expectedQueueRevision: 2,
      input,
    },
    attachments: [],
    optimisticDisplay: { method: "turn/drainAsSteer", input },
  };
}

function queueControlIntent(
  method: "turn/cancelQueued" | "turn/promoteQueuedAsSteer",
  targetRef = "ref-a",
): MutationIntent {
  return {
    targetRef,
    threadId: "thread-a",
    method,
    payload: { ref: targetRef, index: 0, expectedEntryId: "entry-a" },
    attachments: [],
    optimisticDisplay: null,
  };
}

function storage(indexedDB: IDBFactory, databaseName: string, mutationIds: string[]): MutationOutboxIndexedDB {
  let nextId = 0;
  return new MutationOutboxIndexedDB({
    indexedDB,
    databaseName,
    createMutationId: () => mutationIds[nextId++] ?? `mutation-${nextId}`,
    now: () => 100,
  });
}

function queueCalls(client: FakeClient): MutationOutboxRecord["payload"][] {
  return client.calls
    .filter((call) => call.method === "turn/queue")
    .map((call) => call.params as Record<string, unknown>);
}

describe("MutationDispatcher", () => {
  test.each(["receipt", "snapshot"])(
    "%s note settlement retires only older same-session note recovery",
    async (mode) => {
      const outbox = storage(new IDBFactory(), `notes-supersession-${mode}`, [
        "old-note",
        "chat",
        "other-note",
        "accepted-note",
        "newer-note",
      ]);
      const noteIntent = (targetRef: string): MutationIntent => ({
        targetRef,
        method: "notes/human/set",
        payload: { ref: targetRef, note: "sentinel" },
        attachments: [],
        optimisticDisplay: null,
      });
      const old = await outbox.enqueueIntent(noteIntent("ref-a"));
      const chat = await outbox.enqueueIntent(queueIntent());
      const other = await outbox.enqueueIntent(noteIntent("ref-b"));
      const accepted = await outbox.enqueueIntent(noteIntent("ref-a"));
      const newer = await outbox.enqueueIntent(noteIntent("ref-a"));
      for (const record of [old, chat, other, newer])
        await outbox.transferToRecovery(record.clientMutationId, "rejected");
      if (mode === "receipt") await outbox.settleReceipt(accepted.clientMutationId, "notProjected");
      else await outbox.settleApplied(accepted.clientMutationId);
      expect((await outbox.listRecovery()).map((record) => record.clientMutationId).sort()).toEqual([
        "chat",
        "newer-note",
        "other-note",
      ]);
      outbox.close();
    },
  );

  test("notes retry the persisted raw intent and acknowledge only a matching typed receipt", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "notes-retry", ["note-id"]);
    const raw = " \talpha\n\u00a0e\u0301🙂  ";
    const record = await outbox.enqueueIntent({
      targetRef: "ref-a",
      method: "notes/human/set",
      payload: { ref: "ref-a", expectedInstanceId: "instance-a", note: raw },
      attachments: [],
      optimisticDisplay: null,
    });
    const client = new FakeClient();
    const onHumanNoteResponse = vi.fn();
    client.on("notes/human/set", () => {
      throw new Error("connection lost");
    });
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => client,
      prepareHumanNoteResponse: (record) => (response) => onHumanNoteResponse(record, response),
    });
    await dispatcher.dispatchTargets(["ref-a"]);
    const independent = storage(indexedDB, "notes-retry", []);
    expect((await independent.getOutbox(record.clientMutationId))?.payload).toEqual(record.payload);
    expect(await independent.listOptimistic()).toEqual([]);
    client.on("notes/human/set", () => ({ note: raw, receipt: receipt("wrong-id") }));
    await dispatcher.dispatchTargets(["ref-a"]);
    expect(onHumanNoteResponse).not.toHaveBeenCalled();
    expect(await independent.getOutbox(record.clientMutationId)).toBeDefined();
    client.on("notes/human/set", () => ({ note: raw, receipt: receipt(record.clientMutationId, "replayed") }));
    await dispatcher.dispatchTargets(["ref-a"]);
    expect(client.calls.map((call) => call.params)).toEqual([record.payload, record.payload, record.payload]);
    expect(onHumanNoteResponse).toHaveBeenCalledWith(expect.objectContaining({ clientMutationId: "note-id" }), {
      note: raw,
      receipt: receipt("note-id", "replayed"),
    });
    expect(await independent.getOutbox("note-id")).toBeUndefined();
    await independent.close();
    await outbox.close();
  });

  test("snapshot identities notify notes before removing their durable identity", async () => {
    const outbox = storage(new IDBFactory(), "notes-rejoin", ["note-id"]);
    const record = await outbox.enqueueIntent({
      targetRef: "ref-a",
      method: "notes/human/set",
      payload: { ref: "ref-a", note: "raw draft" },
      attachments: [],
      optimisticDisplay: null,
    });
    const onHumanNoteReconciled = vi.fn();
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => null, onHumanNoteReconciled });
    await dispatcher.reconcileIdentities([record.clientMutationId]);
    expect(onHumanNoteReconciled).toHaveBeenCalledWith(
      expect.objectContaining({ clientMutationId: record.clientMutationId, method: "notes/human/set" }),
    );
    expect(await outbox.listOutbox()).toEqual([]);
    expect(await outbox.listOptimistic()).toEqual([]);
    await outbox.close();
  });

  // RoboRev round-2 M4 corner: the id an authoritative feed names may be a
  // WIRE identity whose own durable row is already gone - the replacement
  // minted from it carries that id inside its payload under a fresh storage
  // key, and after a pending receipt only its retained accepted copy remains.
  // The note reconciliation must resolve the wire id to the carrying
  // replacement, or the save's acknowledgement never fires and the draft it
  // belongs to strands submitting forever.
  test("reconcileIdentities resolves a gone wire id to its carrying replacement before the note callback", async () => {
    const outbox = storage(new IDBFactory(), "wire-rejoin", ["note-original", "note-fresh"]);
    const original = await outbox.enqueueIntent({
      targetRef: "ref-a",
      method: "notes/human/set",
      payload: { ref: "ref-a", note: "raw draft" },
      attachments: [],
      optimisticDisplay: null,
    });
    await outbox.markAttempted(original.clientMutationId);
    await outbox.markUnknown(original.clientMutationId, "blockedUnknown");
    const capture = await outbox.getOutboxWithStopEpoch(original.clientMutationId);
    const fresh = await outbox.mintRetryFromRow(original.clientMutationId, capture);
    if (!fresh) throw new Error("mint refused");
    expect(fresh.payload.clientMutationId).toBe(original.clientMutationId);
    // The replacement earns an accepted-but-pending receipt: its retained
    // accepted copy survives, and the wire-pair settlement retires the
    // superseded predecessor - only the carrying replacement remains.
    expect(await outbox.settleReceipt(fresh.clientMutationId, "pending")).toBe(true);
    expect(await outbox.getOutbox(original.clientMutationId)).toBeUndefined();
    const onHumanNoteReconciled = vi.fn();
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => null, onHumanNoteReconciled });
    await dispatcher.reconcileIdentities([original.clientMutationId]);
    expect(onHumanNoteReconciled).toHaveBeenCalledWith(
      expect.objectContaining({ clientMutationId: fresh.clientMutationId, method: "notes/human/set" }),
    );
    expect(await outbox.getOptimistic(fresh.clientMutationId)).toBeUndefined();
    await outbox.close();
  });

  // RoboRev round-11 M1 corner: two requeues of a note save leave the wire's
  // ORIGINAL storage key retired by the mint's retention bound - the newest
  // superseded row is the wire's one retained evidence row, and the live
  // successor carries the wire id only inside its payload. An authoritative
  // read that names the original wire id (a lost response, no RPC receipt)
  // must still reconcile through the surviving carriers: the note
  // acknowledgement fires with the record the settlement resolved, and the
  // family retires - instead of the settlement deleting the family with no
  // callback and the note draft stranding submitting forever.
  test("a reconcile naming an original wire id pruned by the retention bound still acknowledges the note", async () => {
    const outbox = storage(new IDBFactory(), "wire-pruned-rejoin", ["note-original", "note-fresh-1", "note-fresh-2"]);
    const original = await outbox.enqueueIntent({
      targetRef: "ref-a",
      method: "notes/human/set",
      payload: { ref: "ref-a", note: "raw draft" },
      attachments: [],
      optimisticDisplay: null,
    });
    await outbox.markAttempted(original.clientMutationId);
    await outbox.markUnknown(original.clientMutationId, "blockedUnknown");
    const firstCapture = await outbox.getOutboxWithStopEpoch(original.clientMutationId);
    const first = await outbox.mintRetryFromRow(original.clientMutationId, firstCapture);
    if (!first) throw new Error("mint refused");
    expect(first.payload.clientMutationId).toBe(original.clientMutationId);
    await outbox.markAttempted(first.clientMutationId);
    await outbox.markUnknown(first.clientMutationId, "blockedUnknown");
    const secondCapture = await outbox.getOutboxWithStopEpoch(first.clientMutationId);
    const second = await outbox.mintRetryFromRow(first.clientMutationId, secondCapture);
    if (!second) throw new Error("mint refused");
    expect(second.payload.clientMutationId).toBe(original.clientMutationId);
    // The retention bound has pruned the wire's original storage key: the
    // newest superseded row is the one retained evidence row beside the live
    // successor.
    expect(await outbox.getOutbox(original.clientMutationId)).toBeUndefined();
    expect(await outbox.getOutbox(first.clientMutationId)).toBeDefined();
    expect(await outbox.getOutbox(second.clientMutationId)).toBeDefined();
    const onHumanNoteReconciled = vi.fn();
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => null, onHumanNoteReconciled });
    await dispatcher.reconcileIdentities([original.clientMutationId]);
    expect(onHumanNoteReconciled).toHaveBeenCalledWith(
      expect.objectContaining({ method: "notes/human/set", targetRef: "ref-a" }),
    );
    expect(await outbox.listOutbox()).toEqual([]);
    await outbox.close();
  });

  test("dispatches thread/clear with its instance fence and publishes the replacement response", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "clear-response", ["mutation-a"]);
    const record = await outbox.enqueueIntent(clearIntent());
    const client = new FakeClient();
    const onClearResponse = vi.fn();
    client.on(
      "thread/clear",
      (params) =>
        ({
          thread: { id: "thread-new", evener: { ref: "ref-a" } },
          ref: "ref-a",
          receipt: receipt(params.clientMutationId, "applied"),
        }) as unknown as ThreadClearResponse,
    );
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client, onClearResponse });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(client.calls[0]).toMatchObject({
      method: "thread/clear",
      params: {
        ref: "ref-a",
        expectedInstanceId: "instance-a",
        clientMutationId: record.clientMutationId,
      },
    });
    expect(onClearResponse).toHaveBeenCalledWith(
      "ref-a",
      expect.objectContaining({ ref: "ref-a" }),
      expect.objectContaining({ clientMutationId: record.clientMutationId }),
    );
    expect(await outbox.getOutbox(record.clientMutationId)).toBeUndefined();
  });

  test("does not dispatch a persisted method outside the retry-safe mutation set", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "method-boundary", ["mutation-a"]);
    const record = await outbox.enqueueIntent({
      ...queueIntent(),
      method: "thread/read",
    });
    const client = new FakeClient();
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(client.calls).toEqual([]);
    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({ state: "submitting" });
  });

  // The wire-id rule of the #5182 mint, at the dispatch seam: a row minted
  // from a blockedUnknown predecessor re-submits under the PREDECESSOR'S
  // clientMutationId, because the daemon journals client mutations by id and
  // renders a re-submission from the existing record with disposition
  // "replayed" (agent/session_client_mutation.go: the replayed lookup and
  // replayClientMutation) - never a second application. The dispatcher must
  // therefore judge and settle the minted row by the wire id its payload
  // carries, while every storage settle stays keyed on the row's own fresh
  // storage key.
  test("a minted row settles from the journal's replay of its inherited wire id, not a double application", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "mint-replay", ["mutation-a", "mutation-b"]);
    const predecessor = await outbox.enqueueIntent(queueIntent());
    // The attempt's outcome goes unknown - the daemon may already have
    // applied the mutation - and a Stop crosses the row.
    await outbox.markAttempted(predecessor.clientMutationId);
    await outbox.markUnknown(predecessor.clientMutationId, "blockedUnknown");
    await outbox.cancelUnattempted("ref-a");
    // The user's explicit Retry mints the fresh row: a fresh storage key,
    // the predecessor's wire id inherited inside the payload.
    const capture = await outbox.getOutboxWithStopEpoch(predecessor.clientMutationId);
    const minted = await outbox.mintRetryFromRow(predecessor.clientMutationId, capture);
    expect(minted?.clientMutationId).not.toBe(predecessor.clientMutationId);
    expect(minted?.payload.clientMutationId).toBe(predecessor.clientMutationId);

    // The daemon answers the re-submission from its journal: disposition
    // "replayed", naming the record's own id - the inherited wire id.
    let submissions = 0;
    const client = new FakeClient();
    client.on("turn/queue", () => {
      submissions += 1;
      return { receipt: receipt(predecessor.clientMutationId, "replayed") };
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    // Exactly one submission, under the inherited wire id, settled by the
    // replayed receipt: the minted row leaves the outbox keyed on its own
    // fresh id, and the receipt settles the WHOLE wire pair - the completed
    // predecessor retires with it (RoboRev round-1 M3), never lingering
    // retained and pinned once the composition's outcome is proven.
    expect(submissions).toBe(1);
    expect(queueCalls(client)).toEqual([{ ...minted!.payload }]);
    expect(await outbox.getOutbox(minted!.clientMutationId)).toBeUndefined();
    expect(await outbox.getOutbox(predecessor.clientMutationId)).toBeUndefined();
    outbox.close();
  });

  test("lost responses retain submitting and reconnect retries the same clientMutationId", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "lost-response", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    let client = new FakeClient();
    client.on("turn/queue", () => {
      throw new RequestTimeoutError("response lost");
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({ state: "submitting" });
    expect(queueCalls(client)).toEqual([{ ...record.payload, clientMutationId: record.clientMutationId }]);

    const reconnected = new FakeClient();
    reconnected.on("turn/queue", (params) => ({
      receipt: receipt(params.clientMutationId, "replayed"),
    }));
    client = reconnected;
    await dispatcher.dispatchTargets(["ref-a"]);

    expect(queueCalls(reconnected)[0]?.clientMutationId).toBe(record.clientMutationId);
    expect(await outbox.getOutbox(record.clientMutationId)).toBeUndefined();
  });

  test("an applied pending receipt settles transport while preserving durable optimistic display", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "pending-receipt", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({
      receipt: receipt(params.clientMutationId, "applied", "pending"),
    }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toBeUndefined();
    expect(await outbox.getOptimistic(record.clientMutationId)).toMatchObject({
      clientMutationId: record.clientMutationId,
      state: "accepted",
    });
    expect(queueCalls(client)).toHaveLength(1);
  });

  test("an authoritative identity removes accepted optimistic display and reports its target", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "optimistic-identity", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    await outbox.settleReceipt(record.clientMutationId, "pending");
    const onStorageChange = vi.fn();
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => null,
      onStorageChange,
    });

    await dispatcher.reconcileIdentities([record.clientMutationId]);

    expect(await outbox.getOptimistic(record.clientMutationId)).toBeUndefined();
    expect(onStorageChange).toHaveBeenCalledWith(["ref-a"]);
  });

  test("serializes one target by durable intent sequence even when the first network response is delayed", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "ordered", ["mutation-a", "mutation-b"]);
    const first = await outbox.enqueueIntent(queueIntent("ref-a", "first"));
    const second = await outbox.enqueueIntent(queueIntent("ref-a", "second"));
    const firstResponse = deferred<TurnQueueResponse>();
    const firstCalled = deferred<void>();
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      if (params.clientMutationId === first.clientMutationId) {
        firstCalled.resolve();
        return firstResponse.promise;
      }
      return { receipt: receipt(params.clientMutationId) };
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    const left = dispatcher.dispatchTargets(["ref-a"]);
    const right = dispatcher.dispatchTargets(["ref-a"]);
    await firstCalled.promise;
    expect(queueCalls(client).map((params) => params.clientMutationId)).toEqual([first.clientMutationId]);

    firstResponse.resolve({ receipt: receipt(first.clientMutationId) });
    await Promise.all([left, right]);

    expect(queueCalls(client).map((params) => params.clientMutationId)).toEqual([
      first.clientMutationId,
      second.clientMutationId,
    ]);
    expect(await outbox.listOutbox("ref-a")).toEqual([]);
  });

  test.each(["before completion", "after completion"])(
    "a readiness wake %s of a fenced drain is not lost",
    async (timing) => {
      const outbox = storage(new IDBFactory(), `retiring-gate-${timing}`, ["mutation-a"]);
      const record = await outbox.enqueueIntent(queueIntent());
      const client = new FakeClient();
      client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId) }));
      let gateOpen = false;
      const getClient = vi.fn(() => (gateOpen ? client : null));
      const dispatcher = new MutationDispatcher(outbox, { getClient });
      const blocked = dispatcher.dispatchTargets(["ref-a"]);
      expect(getClient).toHaveBeenCalledTimes(1);
      expect(client.calls).toEqual([]);

      // The first call synchronously observes the closed owner gate. A wake
      // can arrive before the drain's await resumes, or in the next microtask
      // after runTarget returns but before a separate promise.finally cleanup.
      if (timing === "after completion") await Promise.resolve();
      gateOpen = true;
      const ready = dispatcher.dispatchTargets(["ref-a"]);
      const coalesced = dispatcher.dispatchTargets(["ref-a"]);
      await Promise.all([blocked, ready, coalesced]);

      expect(queueCalls(client).map((params) => params.clientMutationId)).toEqual([record.clientMutationId]);
      expect(await outbox.listOutbox("ref-a")).toEqual([]);
      await outbox.close();
    },
  );

  test.each([1, 2])("a readiness wake at method recheck %s is retained", async (blockedCheck) => {
    const outbox = storage(new IDBFactory(), `method-gate-${blockedCheck}`, ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId) }));
    const blocked = deferred<void>();
    let methodChecks = 0;
    let released = false;
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: (_ref, method) => {
        if (method !== undefined && !released && ++methodChecks === blockedCheck) {
          blocked.resolve();
          return null;
        }
        return client;
      },
    });
    const first = dispatcher.dispatchTargets(["ref-a"]);
    await blocked.promise;
    expect(client.calls).toEqual([]);
    released = true;
    await Promise.all([first, dispatcher.dispatchTargets(["ref-a"])]);
    expect(queueCalls(client).map((params) => params.clientMutationId)).toEqual([record.clientMutationId]);
    expect(await outbox.listOutbox("ref-a")).toEqual([]);
    await outbox.close();
  });

  test("coalesced wakes do not spin while readiness stays closed", async () => {
    const outbox = storage(new IDBFactory(), "still-fenced", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const getClient = vi.fn(() => null);
    const dispatcher = new MutationDispatcher(outbox, { getClient });
    await Promise.all([dispatcher.dispatchTargets(["ref-a"]), dispatcher.dispatchTargets(["ref-a"])]);
    expect(getClient).toHaveBeenCalledTimes(2);
    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({ attempted: false, state: "submitting" });
    await outbox.close();
  });

  test.each(["transient", "timeout", "blockedUnknown", "invalidReceipt"])(
    "%s attempt outcome stops despite coalesced dispatch requests",
    async (outcome) => {
      const outbox = storage(new IDBFactory(), `stop-coalesced-${outcome}`, ["mutation-a"]);
      const record = await outbox.enqueueIntent(queueIntent());
      const client = new FakeClient();
      const entered = deferred<void>();
      const response = deferred<TurnQueueResponse>();
      client.on("turn/queue", () => {
        entered.resolve();
        return response.promise;
      });
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });
      const first = dispatcher.dispatchTargets(["ref-a"]);
      await entered.promise;
      const joined = dispatcher.dispatchTargets(["ref-a"]);
      if (outcome === "invalidReceipt") response.resolve({ receipt: receipt("wrong-id") });
      else if (outcome === "timeout") response.reject(new RequestTimeoutError("response lost"));
      else
        response.reject(
          new WireError("refused", -32014, {
            clientMutationId: record.clientMutationId,
            mutationOutcome: outcome === "transient" ? "notAccepted" : "unknown",
            retryDisposition: outcome === "transient" ? "automatic" : "blocked",
            cause: outcome === "transient" ? "connectionBackpressure" : "persistenceUnavailable",
          }),
        );
      await Promise.all([first, joined]);
      expect(queueCalls(client)).toHaveLength(1);
      expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({
        state: outcome === "blockedUnknown" ? "blockedUnknown" : "submitting",
        attempted: outcome !== "transient",
      });
      await outbox.close();
    },
  );

  test("rechecks the target gate after the extant-record read and before sending", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "gate-race", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    let gateOpen = true;
    const getOutbox = outbox.getOutbox.bind(outbox);
    vi.spyOn(outbox, "getOutbox").mockImplementation(async (clientMutationId) => {
      const current = await getOutbox(clientMutationId);
      gateOpen = false;
      return current;
    });
    const client = new FakeClient();
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => (gateOpen ? client : null) });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(client.calls).toEqual([]);
    expect(await getOutbox(record.clientMutationId)).toBeDefined();
  });

  test("allows duplicate multi-tab dispatch and converges after applied and late unknown responses", async () => {
    const indexedDB = new IDBFactory();
    const firstTabStorage = storage(indexedDB, "multi-tab", ["mutation-a"]);
    const secondTabStorage = storage(indexedDB, "multi-tab", ["unused"]);
    const record = await firstTabStorage.enqueueIntent(queueIntent());
    const applied = deferred<TurnQueueResponse>();
    const lateUnknown = deferred<TurnQueueResponse>();
    const firstCalled = deferred<void>();
    const secondCalled = deferred<void>();
    const firstClient = new FakeClient();
    const secondClient = new FakeClient();
    firstClient.on("turn/queue", () => {
      firstCalled.resolve();
      return applied.promise;
    });
    secondClient.on("turn/queue", () => {
      secondCalled.resolve();
      return lateUnknown.promise;
    });
    const firstDispatcher = new MutationDispatcher(firstTabStorage, { getClient: () => firstClient });
    const secondDispatcher = new MutationDispatcher(secondTabStorage, { getClient: () => secondClient });

    const firstDispatch = firstDispatcher.dispatchTargets(["ref-a"]);
    const secondDispatch = secondDispatcher.dispatchTargets(["ref-a"]);
    await Promise.all([firstCalled.promise, secondCalled.promise]);
    expect(queueCalls(firstClient)[0]?.clientMutationId).toBe(record.clientMutationId);
    expect(queueCalls(secondClient)[0]?.clientMutationId).toBe(record.clientMutationId);

    applied.resolve({ receipt: receipt(record.clientMutationId) });
    await firstDispatch;
    lateUnknown.reject(
      new WireError("journal unavailable", -32014, {
        evenerErrorInfo: "mutationOutcomeUnknown",
        clientMutationId: record.clientMutationId,
        mutationOutcome: "unknown",
        retryDisposition: "blocked",
        cause: "persistenceUnavailable",
      }),
    );
    await secondDispatch;

    expect(await firstTabStorage.getOutbox(record.clientMutationId)).toBeUndefined();
    expect(await firstTabStorage.getRecovery(record.clientMutationId)).toBeUndefined();
  });

  test("a persistenceUnavailable outcome blocks later sequence numbers without a retry storm", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "blocked", ["mutation-a", "mutation-b"]);
    const first = await outbox.enqueueIntent(queueIntent("ref-a", "first"));
    const second = await outbox.enqueueIntent(queueIntent("ref-a", "second"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("journal unavailable", -32014, {
        evenerErrorInfo: "mutationOutcomeUnknown",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "unknown",
        retryDisposition: "blocked",
        cause: "persistenceUnavailable",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);
    await dispatcher.dispatchTargets(["ref-a"]);

    expect(queueCalls(client).map((params) => params.clientMutationId)).toEqual([first.clientMutationId]);
    expect(await outbox.getOutbox(first.clientMutationId)).toMatchObject({ state: "blockedUnknown" });
    expect(await outbox.getOutbox(second.clientMutationId)).toMatchObject({ state: "submitting" });
  });

  // The hub validates request shape BEFORE forwarding, and its rejection
  // (appwire.InvalidParams) carries no clientMutationId — attribution comes
  // from the request call itself. An invalid-params/invalid-request code means
  // the server refused the payload without executing it, so an identical retry
  // can never succeed: retaining "submitting" turns one malformed intent at
  // the FIFO head into a permanently parked thread (kata wr3s, the live
  // "Draining chip never sends" incident). Terminal path: recovery, text
  // preserved, FIFO advances.
  test("an unattributable invalid-params rejection is terminal: head to recovery, FIFO advances", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "deterministic-invalid", ["mutation-a", "mutation-b"]);
    const first = await outbox.enqueueIntent(queueIntent("ref-a", "poison drain"));
    const second = await outbox.enqueueIntent(queueIntent("ref-a", "parked behind it"));
    const changes: string[][] = [];
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      if (params.clientMutationId === first.clientMutationId) {
        throw new WireError("expectedTurnId is required", -32602, { evenerErrorInfo: "invalidParams" });
      }
      return { receipt: receipt(params.clientMutationId) };
    });
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => client,
      onStorageChange: (refs) => changes.push(refs),
    });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(first.clientMutationId)).toBeUndefined();
    expect(await outbox.getRecovery(first.clientMutationId)).toMatchObject({ recoveryKind: "rejected" });
    expect(await outbox.getOutbox(second.clientMutationId)).toBeUndefined();
    expect(changes.flat()).toContain("ref-a");
  });

  // A hub that names neither the mutation nor its outcome refuses a Clear the
  // session does not offer now. What keeps the Clear out, such as a question to
  // the person, can need the work queued behind it.
  test("a clear the session does not offer goes to recovery and the FIFO advances", async () => {
    const outbox = storage(new IDBFactory(), "clear-unavailable", ["clear-a", "answer-a"]);
    const clear = await outbox.enqueueIntent(clearIntent());
    const answer = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient();
    client.on("thread/clear", () => {
      throw new WireError("refused", -32014, { evenerErrorInfo: "actionUnavailable" });
    });
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId) }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(clear.clientMutationId)).toBeUndefined();
    expect(await outbox.getRecovery(clear.clientMutationId)).toMatchObject({ recoveryKind: "rejected" });
    expect(queueCalls(client).map((params) => params.clientMutationId)).toEqual([answer.clientMutationId]);
  });

  // A daemon on its way out does not know what became of the clear, and a note
  // is withheld from a closing session that the next offer resumes.
  test.each([
    { name: "clear", intent: clearIntent, data: { mutationOutcome: "unknown", retryDisposition: "automatic" } },
    { name: "message", intent: queueIntent, data: {} },
  ])("an unavailable $name whose outcome is open stays at the head", async ({ name, intent, data }) => {
    const outbox = storage(new IDBFactory(), `unavailable-open-${name}`, ["mutation-a"]);
    const record = await outbox.enqueueIntent(intent());
    const client = new FakeClient();
    const refuse = () => {
      throw new WireError("refused", -32014, { evenerErrorInfo: "actionUnavailable", ...data });
    };
    client.on("thread/clear", refuse);
    client.on("turn/queue", refuse);
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({ state: "submitting" });
  });

  // Round-5 review H1 (classification half): the pre-daemon refusal - the hub
  // refused the request's shape without executing any of it, so the daemon
  // journaled nothing for the wire - leaves the wire delivery-uncertain, and
  // the recovery it creates must carry that uncertainty so the resend can
  // inherit the wire identity (the journal then replays an outstanding
  // sibling instead of applying the composition twice).
  test("a pre-daemon refusal marks its recovery's wire delivery-uncertain", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "pre-daemon-uncertain", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "shape refused"));
    const client = new FakeClient();
    client.on("turn/queue", () => {
      throw new WireError("expectedTurnId is required", -32602, { evenerErrorInfo: "invalidParams" });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recovery = await outbox.getRecovery(record.clientMutationId);
    expect(recovery).toMatchObject({ wireDeliveryUncertain: true });
  });

  // Round-6 review H (dispatcher): a NAMED notAccepted refusal that never
  // reached the daemon's journal - the server's admission refusals (stale
  // instance, a clear in progress) - leaves the wire delivery-uncertain, the
  // same as the unattributable pre-daemon arm: an outstanding attempt of the
  // same wire can still apply, and a fresh-id resend would double-deliver.
  test("a server-admission named refusal preserves the wire's uncertainty", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "admission-uncertain", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "stale instance"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("thread instance is stale", -32011, {
        evenerErrorInfo: "conflict",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "none",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recovery = await outbox.getRecovery(record.clientMutationId);
    expect(recovery).toMatchObject({ wireDeliveryUncertain: true });
  });

  // The complementary pin: an in-band rejection the daemon JOURNALED (naming
  // this mutation, mutationOutcome notAccepted) is authoritative for the wire
  // - it will never be applied - so the recovery keeps a CERTAIN wire identity
  // and its resend takes a fresh id. Green before and after.
  test("a journaled in-band rejection keeps its recovery's wire identity certain", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "journaled-certain", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "refused in band"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("refused", -32010, {
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "blocked",
        cause: "journaledRejection",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recovery = await outbox.getRecovery(record.clientMutationId);
    expect(recovery).toMatchObject({ recoveryKind: "rejected" });
    expect((recovery as { wireDeliveryUncertain?: boolean })?.wireDeliveryUncertain).toBeFalsy();
  });

  test.each([
    { name: "its only attempt", reported: true, meanwhile: async () => {} },
    {
      name: "one of two attempts",
      reported: false,
      meanwhile: async (outbox: MutationOutboxIndexedDB, id: string) => void (await outbox.markAttempted(id)),
    },
    {
      name: "a row whose replacement still goes out",
      reported: false,
      meanwhile: async (outbox: MutationOutboxIndexedDB, id: string) => {
        await outbox.markUnknown(id, "blockedUnknown");
        await outbox.restoreProvenAbsent("ref-a", new Set());
      },
    },
  ])("an unjournaled refusal of $name is reported as final: $reported", async ({ reported, meanwhile }) => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "refused-final", ["mutation-a", "mutation-b"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "refused"));
    const client = new FakeClient();
    let answers = 0;
    client.on("turn/queue", async (params) => {
      if (++answers > 1) throw new Error("connection lost");
      await meanwhile(outbox, record.clientMutationId);
      throw new WireError("refused", -32011, {
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "none",
      });
    });
    const refused: string[] = [];
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => client,
      onRefused: ({ clientMutationId }) => refused.push(clientMutationId),
    });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getRecovery(record.clientMutationId)).toBeDefined();
    expect(refused).toEqual(reported ? [record.clientMutationId] : []);
  });

  // The journaled twin pin: a rejection the daemon journaled carries no
  // pre-journaling cause, and its recovery keeps a CERTAIN wire identity -
  // the journal's verdict is authoritative and the resend takes a fresh id.
  test("a journaled named rejection keeps its recovery's wire identity certain", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "journaled-certain-cause", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "journal rejected"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("turn interrupt is pending", -32011, {
        evenerErrorInfo: "conflict",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "none",
        cause: "journaledRejection",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recovery = await outbox.getRecovery(record.clientMutationId);
    expect((recovery as { wireDeliveryUncertain?: boolean })?.wireDeliveryUncertain).toBeFalsy();
  });

  // Round-14 (the R13 interleaving, closed by the polarity flip): every
  // outbox verb's daemon-down entry refusal - the generic localForwardMutation
  // path AND the direct arms - marks the refusal notAccepted with NO cause:
  // the daemon's journal never saw the wire, so nothing can vouch for it.
  // The old default classified these CERTAIN (a fresh-id resend could
  // double-deliver while an outstanding attempt of the same wire applied);
  // the flip makes absence mean UNCERTAIN - the recovery carries the wire's
  // uncertainty identity, so an unchanged resend replays under the inherited
  // id (the inheritance and replay halves are the pinned contract of the
  // round-5 test below). RED on the pre-flip tree: the entry refusal
  // classified certain.
  test("a daemon-down entry refusal leaves the wire delivery-uncertain (the generic localForwardMutation path)", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "entry-uncertain-generic", ["mutation-a"]);
    const record = await outbox.enqueueIntent({
      targetRef: "ref-a",
      method: "notes/human/set",
      payload: { ref: "ref-a", note: "daemon down" },
      attachments: [],
      optimisticDisplay: null,
    });
    const client = new FakeClient();
    client.on("notes/human/set", (params) => {
      throw new WireError("session is unavailable", -32014, {
        evenerErrorInfo: "sessionUnavailable",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "none",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recovery = await outbox.getRecovery(record.clientMutationId);
    expect((recovery as { wireDeliveryUncertain?: boolean })?.wireDeliveryUncertain).toBe(true);
    expect((recovery as { originalWirePayload?: unknown })?.originalWirePayload).toMatchObject({
      ref: "ref-a",
    });
  });

  test("a daemon-down entry refusal leaves the wire delivery-uncertain (a direct steer arm)", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "entry-uncertain-steer", ["mutation-a"]);
    const record = await outbox.enqueueIntent({
      targetRef: "ref-a",
      method: "turn/steer",
      payload: { ref: "ref-a", input: [{ type: "text", text: "steer this" }] },
      attachments: [],
      optimisticDisplay: null,
    });
    const client = new FakeClient();
    client.on("turn/steer", (params) => {
      throw new WireError("session is unavailable", -32014, {
        evenerErrorInfo: "sessionUnavailable",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "none",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recovery = await outbox.getRecovery(record.clientMutationId);
    expect((recovery as { wireDeliveryUncertain?: boolean })?.wireDeliveryUncertain).toBe(true);
  });

  type RefusalWireCertaintyCase = {
    name: string;
    method: "turn/queue" | "notes/human/set" | "turn/steer";
    intent: MutationIntent;
    error: (params: { clientMutationId: string }) => WireError;
    wireDeliveryUncertain: boolean;
    expectedRecovery: {
      recoveryKind: "rejected";
      wireDeliveryUncertain?: boolean;
      originalWirePayload?: { ref: string };
    };
  };
  test.each<RefusalWireCertaintyCase>([
    {
      // Round-5 review H1 (classification half): the pre-daemon refusal - the hub
      // refused the request's shape without executing any of it, so the daemon
      // journaled nothing for the wire - leaves the wire delivery-uncertain, and
      // the recovery it creates must carry that uncertainty so the resend can
      // inherit the wire identity (the journal then replays an outstanding
      // sibling instead of applying the composition twice).
      name: "a pre-daemon refusal marks its recovery's wire delivery-uncertain",
      method: "turn/queue",
      intent: queueIntent("ref-a", "shape refused"),
      error: () => new WireError("expectedTurnId is required", -32602, { evenerErrorInfo: "invalidParams" }),
      wireDeliveryUncertain: true,
      expectedRecovery: {
        recoveryKind: "rejected",
        wireDeliveryUncertain: true,
        originalWirePayload: { ref: "ref-a" },
      },
    },
    {
      // Round-6 review H (dispatcher): a NAMED notAccepted refusal that never
      // reached the daemon's journal - the server's admission refusals (stale
      // instance, a clear in progress) - leaves the wire delivery-uncertain, the
      // same as the unattributable pre-daemon arm: an outstanding attempt of the
      // same wire can still apply, and a fresh-id resend would double-deliver.
      name: "a server-admission named refusal preserves the wire's uncertainty",
      method: "turn/queue",
      intent: queueIntent("ref-a", "stale instance"),
      error: (params) =>
        new WireError("thread instance is stale", -32011, {
          evenerErrorInfo: "conflict",
          clientMutationId: params.clientMutationId,
          mutationOutcome: "notAccepted",
          retryDisposition: "none",
        }),
      wireDeliveryUncertain: true,
      expectedRecovery: {
        recoveryKind: "rejected",
        wireDeliveryUncertain: true,
        originalWirePayload: { ref: "ref-a" },
      },
    },
    {
      // The complementary pin: an in-band rejection the daemon JOURNALED (naming
      // this mutation, mutationOutcome notAccepted) is authoritative for the wire
      // - it will never be applied - so the recovery keeps a CERTAIN wire identity
      // and its resend takes a fresh id. Green before and after.
      name: "a journaled in-band rejection keeps its recovery's wire identity certain",
      method: "turn/queue",
      intent: queueIntent("ref-a", "refused in band"),
      error: (params) =>
        new WireError("refused", -32010, {
          clientMutationId: params.clientMutationId,
          mutationOutcome: "notAccepted",
          retryDisposition: "blocked",
          cause: "journaledRejection",
        }),
      wireDeliveryUncertain: false,
      expectedRecovery: { recoveryKind: "rejected" },
    },
    {
      // The journaled twin pin: a rejection the daemon journaled carries no
      // pre-journaling cause, and its recovery keeps a CERTAIN wire identity -
      // the journal's verdict is authoritative and the resend takes a fresh id.
      name: "a journaled named rejection keeps its recovery's wire identity certain",
      method: "turn/queue",
      intent: queueIntent("ref-a", "journal rejected"),
      error: (params) =>
        new WireError("turn interrupt is pending", -32011, {
          evenerErrorInfo: "conflict",
          clientMutationId: params.clientMutationId,
          mutationOutcome: "notAccepted",
          retryDisposition: "none",
          cause: "journaledRejection",
        }),
      wireDeliveryUncertain: false,
      expectedRecovery: { recoveryKind: "rejected" },
    },
    {
      // Round-14 (the R13 interleaving, closed by the polarity flip): every
      // outbox verb's daemon-down entry refusal - the generic localForwardMutation
      // path AND the direct arms - marks the refusal notAccepted with NO cause:
      // the daemon's journal never saw the wire, so nothing can vouch for it.
      // The old default classified these CERTAIN (a fresh-id resend could
      // double-deliver while an outstanding attempt of the same wire applied);
      // the flip makes absence mean UNCERTAIN - the recovery carries the wire's
      // uncertainty identity, so an unchanged resend replays under the inherited
      // id (the inheritance and replay halves are the pinned contract of the
      // round-5 test below). RED on the pre-flip tree: the entry refusal
      // classified certain.
      name: "a daemon-down entry refusal leaves the wire delivery-uncertain (the generic localForwardMutation path)",
      method: "notes/human/set",
      intent: {
        targetRef: "ref-a",
        method: "notes/human/set",
        payload: { ref: "ref-a", note: "daemon down" },
        attachments: [],
        optimisticDisplay: null,
      },
      error: (params) =>
        new WireError("session is unavailable", -32014, {
          evenerErrorInfo: "sessionUnavailable",
          clientMutationId: params.clientMutationId,
          mutationOutcome: "notAccepted",
          retryDisposition: "none",
        }),
      wireDeliveryUncertain: true,
      expectedRecovery: {
        recoveryKind: "rejected",
        wireDeliveryUncertain: true,
        originalWirePayload: { ref: "ref-a" },
      },
    },
    {
      name: "a daemon-down entry refusal leaves the wire delivery-uncertain (a direct steer arm)",
      method: "turn/steer",
      intent: {
        targetRef: "ref-a",
        method: "turn/steer",
        payload: { ref: "ref-a", input: [{ type: "text", text: "steer this" }] },
        attachments: [],
        optimisticDisplay: null,
      },
      error: (params) =>
        new WireError("session is unavailable", -32014, {
          evenerErrorInfo: "sessionUnavailable",
          clientMutationId: params.clientMutationId,
          mutationOutcome: "notAccepted",
          retryDisposition: "none",
        }),
      wireDeliveryUncertain: true,
      expectedRecovery: {
        recoveryKind: "rejected",
        wireDeliveryUncertain: true,
        originalWirePayload: { ref: "ref-a" },
      },
    },
  ])("$name", async ({ method, intent, error, wireDeliveryUncertain, expectedRecovery }) => {
    const outbox = storage(new IDBFactory(), "refusal-wire-certainty", ["mutation-a"]);
    const record = await outbox.enqueueIntent(intent);
    const client = new FakeClient();
    client.on(method, (params) => {
      throw error(params);
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recovery = await outbox.getRecovery(record.clientMutationId);
    expect(recovery).toMatchObject(expectedRecovery);
    expect(Boolean((recovery as { wireDeliveryUncertain?: boolean } | undefined)?.wireDeliveryUncertain)).toBe(
      wireDeliveryUncertain,
    );
  });

  // Round-14 asymmetric-safety pin: the uncertainty classification is
  // conservative, not a fact - a row can be classified uncertain while the
  // journal actually holds a REJECTED record for the wire. The unchanged
  // resend replays that record, and the replay carries the journaledRejection
  // stamp (the choke point wrote it into the record): the dispatcher then
  // classifies the replayed refusal CERTAIN - the journal's verdict is now
  // known - and the row settles as rejected. No loop (the row leaves the
  // outbox once), no double-apply (the journal never applied the wire).
  // Green before and after: the stamp made the certain classification, and
  // the flip keeps it.
  test("an unchanged resend replays the journal's rejected record and settles as rejected", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "replay-rejected-record", ["mutation-a", "mutation-b"]);
    const a = await outbox.enqueueIntent(queueIntent("ref-a", "maybe rejected"));
    await outbox.markAttempted(a.clientMutationId);
    await outbox.markUnknown(a.clientMutationId, "blockedUnknown");
    const recovery = await outbox.transferToRecovery(a.clientMutationId, "rejected", "invalid params", {
      wireDeliveryUncertain: true,
    });
    if (!recovery) throw new Error("failed to seed recovery");
    const sent = await outbox.resendRecoveryResult(a.clientMutationId, queueIntent("ref-a", "maybe rejected"));
    if (sent.status !== "sent") throw new Error(`resend did not send: ${sent.status}`);
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("turn interrupt is pending", -32011, {
        evenerErrorInfo: "conflict",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "none",
        cause: "journaledRejection",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(sent.record.clientMutationId)).toBeUndefined();
    const settled = await outbox.getRecovery(sent.record.clientMutationId);
    expect(settled).toMatchObject({ recoveryKind: "rejected" });
    expect((settled as { wireDeliveryUncertain?: boolean })?.wireDeliveryUncertain).toBeFalsy();
  });

  // Round-5 review H1 (replay half): the resent row under an inherited wire id
  // settles from a REPLAYED receipt naming that wire id, exactly like a minted
  // replacement - the journal's dedupe is what keeps the outstanding
  // sibling from double-applying.
  test("a resent delivery-uncertain recovery settles as a replay under its inherited wire id", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "resend-replay", ["mutation-a", "mutation-b"]);
    const a = await outbox.enqueueIntent(queueIntent("ref-a", "uncertain save"));
    await outbox.markAttempted(a.clientMutationId);
    await outbox.markUnknown(a.clientMutationId, "blockedUnknown");
    const recovery = await outbox.transferToRecovery(a.clientMutationId, "rejected", "invalid params", {
      wireDeliveryUncertain: true,
    });
    if (!recovery) throw new Error("failed to seed recovery");
    // The replay is byte-identical to the wire's original composition: the
    // daemon journals an id with its method and payload hash, so the resent
    // row must carry the ORIGINAL text to inherit the wire id (the round-6
    // refinement - a different payload is new work under a fresh id).
    const sent = await outbox.resendRecoveryResult(a.clientMutationId, queueIntent("ref-a", "uncertain save"));
    if (sent.status !== "sent") throw new Error(`resend did not send: ${sent.status}`);
    // The inherited wire id is the dedupe contract: the daemon journals this
    // composition under it, whatever storage key the row carries.
    expect(sent.record.payload.clientMutationId).toBe(a.clientMutationId);
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "replayed") }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(sent.record.clientMutationId)).toBeUndefined();
    expect(await outbox.getRecovery(sent.record.clientMutationId)).toBeUndefined();
  });

  test("an unattributable rejection with a non-deterministic code still retains submitting", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "ambiguous-error", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "ambiguous"));
    const client = new FakeClient();
    client.on("turn/queue", () => {
      throw new WireError("relay hiccup", -32011, { evenerErrorInfo: "unavailable" });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({ state: "submitting" });
    expect(await outbox.getRecovery(record.clientMutationId)).toBeUndefined();
  });

  // #4342 (round-5 review): the transient refusal's rollback can move the
  // row - back to submitting, or to canceled when a Stop interrupted the
  // attempt - and hosts whose projections refresh through storage
  // notifications have no other observer for those transitions, so the
  // branch publishes like every other outcome.
  test("a transient backpressure refusal publishes its storage change", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "transient-notify", ["mutation-a"]);
    await outbox.enqueueIntent(queueIntent("ref-a", "transiently refused"));
    const changes: string[][] = [];
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("the hub's inbound queue is busy", -32014, {
        evenerErrorInfo: "connectionBackpressure",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "automatic",
        cause: "queueSaturated",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => client,
      onStorageChange: (refs) => changes.push(refs),
      onTransientRefusal: () => {},
    });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(changes.flat()).toContain("ref-a");
  });

  // #4342 (round-12 review): `unmarkAttempted` resolves true for a
  // blockedUnknown reopen exactly as it does for an unchanged clean
  // rollback, but the reopen moves the row where every projection renders
  // it (blockedUnknown back to submitting). The dispatcher must report the
  // shapes apart, or a host that skips unchanged-shape refreshes leaves the
  // reopen unrendered - the UI stuck on delivery uncertainty and
  // projection-readiness gates closed until some later refresh.
  test("a refusal that reopens a parked row reports the projection shape changed", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "refusal-reopen", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "parked mid-attempt"));
    const client = new FakeClient();
    const inFlight = deferred<TurnQueueResponse>();
    let reachedWire!: () => void;
    const reached = new Promise<void>((resolve) => {
      reachedWire = resolve;
    });
    client.on("turn/queue", () => {
      reachedWire();
      return inFlight.promise;
    });
    const causes: Array<{ kind: string; projectedShapeUnchanged: boolean } | undefined> = [];
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => client,
      onStorageChange: (_refs, cause) => {
        causes.push(cause);
      },
    });

    const dispatch = dispatcher.dispatchTargets(["ref-a"]);
    // The dispatch's own mark commits before the request reaches the wire,
    // so the park below lands on the attempted row exactly as the reconcile
    // would find it.
    await reached;
    // The reconnect reconcile's park while the request is pending, exactly
    // as it would find the attempted row.
    await expect(outbox.markUnknown(record.clientMutationId, "blockedUnknown")).resolves.toBeTruthy();
    inFlight.reject(
      new WireError("the hub's inbound queue is busy", -32014, {
        evenerErrorInfo: "connectionBackpressure",
        clientMutationId: record.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "automatic",
        cause: "queueSaturated",
      }),
    );
    await dispatch;

    // The refusal proves the attempt never landed, so the parked row
    // reopens - and the reported cause must say the projection changed.
    await expect(outbox.getOutbox(record.clientMutationId)).resolves.toMatchObject({
      state: "submitting",
      attempted: false,
    });
    expect(causes.at(-1)).toEqual({ kind: "transientRefusal", projectedShapeUnchanged: false });
  });

  // Live reconciliation never re-enables a parked row: an innocent blocked
  // head settles terminal "superseded" (its id and attempt evidence kept for
  // the receipt a real in-flight attempt can still bring) and the work is
  // re-queued as a FRESH row in the predecessor's place, under its wire id. The daemon's durable journal and original instance fence own replay
  // safety; omission from the snapshot does not prove non-delivery.
  test("restoreProvenAbsent re-queues a blocked head as a fresh row in its place and the next dispatch drains the ref", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "restore-absent", ["mutation-a", "mutation-b", "mutation-c"]);
    const first = await outbox.enqueueIntent(queueIntent("ref-a", "first"));
    const second = await outbox.enqueueIntent(queueIntent("ref-a", "second"));
    const changes: string[][] = [];
    let failFirstAttempt = true;
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      if (failFirstAttempt) {
        failFirstAttempt = false;
        throw new WireError("journal unavailable", -32014, {
          evenerErrorInfo: "mutationOutcomeUnknown",
          clientMutationId: params.clientMutationId,
          mutationOutcome: "unknown",
          retryDisposition: "blocked",
          cause: "persistenceUnavailable",
        });
      }
      return { receipt: receipt(params.clientMutationId) };
    });
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => client,
      onStorageChange: (refs) => changes.push(refs),
    });

    await dispatcher.dispatchTargets(["ref-a"]);
    expect(await outbox.getOutbox(first.clientMutationId)).toMatchObject({ state: "blockedUnknown" });

    await dispatcher.restoreProvenAbsent("ref-a", new Set());
    expect(changes).toContainEqual(["ref-a"]);
    // The old row settles terminal; the fresh row is submitting in its place,
    // re-submitting under the predecessor's wire id.
    expect(await outbox.getOutbox(first.clientMutationId)).toMatchObject({
      state: "superseded",
      attempted: true,
    });
    const rows = await outbox.listOutbox("ref-a");
    const fresh = rows.find(
      (row) => row.clientMutationId !== first.clientMutationId && row.clientMutationId !== second.clientMutationId,
    );
    expect(fresh).toMatchObject({ state: "submitting", attempted: false });
    expect(fresh?.payload.clientMutationId).toBe(first.clientMutationId);
    expect(fresh?.intentSequence).toBeLessThan(second.intentSequence);

    await dispatcher.dispatchTargets(["ref-a"]);
    // The fresh row dispatches first, under the inherited wire id, and the
    // second row stays behind it. The superseded row is never dispatched again.
    expect(queueCalls(client).map((params) => params.clientMutationId)).toEqual([
      first.clientMutationId,
      first.clientMutationId,
      second.clientMutationId,
    ]);
    // The fresh row's settlement retires the completed predecessor with it
    // (RoboRev round-1 M3): the ref drains to empty, nothing lingers pinned.
    expect(await outbox.getOutbox(first.clientMutationId)).toBeUndefined();
    expect(await outbox.getOutbox(fresh?.clientMutationId ?? "")).toBeUndefined();
    expect(await outbox.getOutbox(second.clientMutationId)).toBeUndefined();
  });

  // A daemon that cannot journal refuses every send with an unknown outcome,
  // and each history read then reopens what the refusals parked.
  describe("automatic reopening keeps the order the messages were written in", () => {
    function journalOutage(outbox: MutationOutboxIndexedDB) {
      const state = { failing: true, accepted: [] as string[] };
      const client = new FakeClient();
      client.on("turn/queue", (params) => {
        if (state.failing) {
          throw new WireError("journal unavailable", -32014, {
            evenerErrorInfo: "mutationOutcomeUnknown",
            clientMutationId: params.clientMutationId,
            mutationOutcome: "unknown",
            retryDisposition: "blocked",
            cause: "persistenceUnavailable",
          });
        }
        state.accepted.push(params.clientMutationId);
        return { receipt: receipt(params.clientMutationId) };
      });
      return { state, dispatcher: new MutationDispatcher(outbox, { getClient: () => client }) };
    }

    function tickingStorage(databaseName: string, mutationIds: string[]): MutationOutboxIndexedDB {
      let nextId = 0;
      let now = 100;
      return new MutationOutboxIndexedDB({
        indexedDB: new IDBFactory(),
        databaseName,
        createMutationId: () => mutationIds[nextId++] ?? `fresh-${nextId}`,
        now: () => now++,
      });
    }

    async function pendingWireIds(outbox: MutationOutboxIndexedDB): Promise<string[]> {
      const rows = await outbox.listOutbox("ref-a");
      return reconcilePendingEntries("ref-a", rows, undefined, new Map(), () => true).map((entry) =>
        effectiveWireId(rows.find((row) => row.clientMutationId === entry.id) as MutationOutboxRecord),
      );
    }

    // The keys sort against the order of writing, so key order cannot pass for it.
    const written = ["m-c", "m-b", "m-a"];

    // One failed round leaves the later rows never attempted.
    test.each([1, 2, 4])("after %i failed rounds each message is accepted once, in order", async (rounds) => {
      const outbox = tickingStorage(`reopen-rounds-${rounds}`, written);
      for (const text of ["first", "second", "third"]) await outbox.enqueueIntent(queueIntent("ref-a", text));
      const { state, dispatcher } = journalOutage(outbox);

      const shown: string[][] = [];
      for (let round = 0; round < rounds; round += 1) {
        await dispatcher.dispatchTargets(["ref-a"]);
        await dispatcher.restoreProvenAbsent("ref-a", new Set());
        shown.push(await pendingWireIds(outbox));
      }
      state.failing = false;
      await dispatcher.dispatchTargets(["ref-a"]);

      expect(state.accepted).toEqual(written);
      expect(shown).toEqual(Array.from({ length: rounds }, () => written));
      expect(await outbox.listOutbox("ref-a")).toEqual([]);
      outbox.close();
    });

    // Another tab's attempts, or a saved snapshot, can park several rows of
    // one ref while a later row was never attempted.
    test.each([
      { reopened: "together", rounds: [[]] },
      { reopened: "the later one first", rounds: [["m-c"], []] },
    ])("several parked rows reopened $reopened keep their places", async ({ reopened, rounds }) => {
      const outbox = tickingStorage(`reopen-parked-${reopened}`, written);
      for (const text of ["first", "second", "third"]) await outbox.enqueueIntent(queueIntent("ref-a", text));
      for (const id of ["m-c", "m-b"]) {
        await outbox.markAttempted(id);
        await outbox.markUnknown(id, "blockedUnknown");
      }
      const { state, dispatcher } = journalOutage(outbox);
      state.failing = false;

      for (const excluded of rounds) {
        // A row still parked ahead keeps every row behind it waiting.
        await dispatcher.dispatchTargets(["ref-a"]);
        expect(state.accepted).toEqual([]);
        await dispatcher.restoreProvenAbsent("ref-a", new Set(excluded));
      }
      await dispatcher.dispatchTargets(["ref-a"]);

      expect(state.accepted).toEqual(written);
      expect(await outbox.listOutbox("ref-a")).toEqual([]);
      outbox.close();
    });
  });

  test("restoreProvenAbsent leaves records the authority knows for receipt reconciliation", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "restore-known", ["mutation-a", "mutation-other"]);
    const known = await outbox.enqueueIntent(queueIntent("ref-a", "known"));
    const otherRef = await outbox.enqueueIntent(queueIntent("ref-b", "other"));
    await outbox.markUnknown(known.clientMutationId, "blockedUnknown");
    await outbox.markUnknown(otherRef.clientMutationId, "blockedUnknown");
    const changes: string[][] = [];
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => new FakeClient(),
      onStorageChange: (refs) => changes.push(refs),
    });

    await dispatcher.restoreProvenAbsent("ref-a", new Set([known.clientMutationId]));

    // The authority reports this id, so its receipt path (reconcileIdentities /
    // a replayed dispatch) owns settlement; restore must not race it. The
    // other ref's record is outside this reconcile entirely.
    expect(await outbox.getOutbox(known.clientMutationId)).toMatchObject({ state: "blockedUnknown" });
    expect(await outbox.getOutbox(otherRef.clientMutationId)).toMatchObject({ state: "blockedUnknown" });
    expect(changes).toEqual([]);
  });

  test("terminal rejection advances only after atomically moving the rejected intent to recovery", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "rejected", ["mutation-a", "mutation-b"]);
    const first = await outbox.enqueueIntent(queueIntent("ref-a", "first"));
    const second = await outbox.enqueueIntent(queueIntent("ref-a", "second"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      if (params.clientMutationId === first.clientMutationId) {
        throw new WireError("turn changed", -32013, {
          evenerErrorInfo: "conflict",
          clientMutationId: params.clientMutationId,
          mutationOutcome: "notAccepted",
          retryDisposition: "none",
        });
      }
      return { receipt: receipt(params.clientMutationId) };
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getRecovery(first.clientMutationId)).toMatchObject({ recoveryKind: "rejected" });
    expect(await outbox.getOutbox(second.clientMutationId)).toBeUndefined();
  });

  // #4342: the hub's high-water backpressure refusal answers a mutation in
  // band with notAccepted plus retryDisposition "automatic" — a transient
  // refusal, not a terminal one. The terminal branch would move the row to
  // recovery as "rejected" and stop retrying, exactly wrong for backpressure:
  // the row stays queued in the outbox FIFO with its pre-transport attempted
  // marker rolled back (so each host's reconnect reconcile
  // onlyAttempted-guarded park skips it), and the busy state surfaces through
  // onTransientRefusal for the host to pace. One attempt only: the dispatcher
  // never spins on a refusal; a later event starts the next attempt.
  test("a backpressure refusal keeps the record queued, unmarks the attempt, and surfaces the transient", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "backpressure", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "held message"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("the hub's inbound queue is busy and did not accept this message", -32014, {
        evenerErrorInfo: "connectionBackpressure",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "automatic",
        cause: "queueSaturated",
      });
    });
    const transientRefusals: MutationOutboxRecord[] = [];
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => client,
      onTransientRefusal: (refused) => transientRefusals.push(refused),
    });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({
      state: "submitting",
      attempted: false,
    });
    expect(await outbox.getRecovery(record.clientMutationId)).toBeUndefined();
    expect(transientRefusals.map((refused) => refused.clientMutationId)).toEqual([record.clientMutationId]);
    expect(client.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
  });

  // #4342 (review): a refusal rolls back only its own attempt's evidence.
  // When an earlier attempt is still unresolved (a transport failure left
  // the row attempted, or another tab holds one in flight), the rollback
  // resolves without the never-attempted shape, so the row keeps its
  // uncertain treatment — attempted stays true, the reconcile park keeps
  // guarding it — and no busy surface or paced retry arms for it.
  test("a backpressure refusal with residual attempt evidence surfaces no busy state", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "backpressure-evidence", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "earlier attempt unresolved"));
    // An earlier attempt whose response was lost: evidence retained.
    await outbox.markAttempted(record.clientMutationId);
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("the hub's inbound queue is busy and did not accept this message", -32014, {
        evenerErrorInfo: "connectionBackpressure",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "automatic",
        cause: "queueSaturated",
      });
    });
    const transientRefusals: MutationOutboxRecord[] = [];
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => client,
      onTransientRefusal: (refused) => transientRefusals.push(refused),
    });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({
      state: "submitting",
      attempted: true,
      unresolvedAttempts: 1,
    });
    expect(transientRefusals).toEqual([]);
    expect(client.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
  });

  // Kata 2f41. The daemon sends BOTH a category (evenerErrorInfo: "conflict") and
  // its own sentence ("turn is not active"). Showing the category tells the
  // user the class of failure instead of the failure, so the message wins.
  test("a rejection records the daemon's message, not its error category", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "reason", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "steer that lost its turn"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("turn is not active", -32013, {
        evenerErrorInfo: "conflict",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
      });
    });

    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });
    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getRecovery(record.clientMutationId)).toMatchObject({
      recoveryKind: "rejected",
      recoveryReason: "turn is not active",
    });
  });

  type RejectionReasonCase = {
    name: string;
    intent: MutationIntent;
    error: (params: { clientMutationId: string }) => WireError;
    reason: string;
  };
  test.each<RejectionReasonCase>([
    {
      // Kata 2f41. The daemon sends BOTH a category (evenerErrorInfo: "conflict") and
      // its own sentence ("turn is not active"). Showing the category tells the
      // user the class of failure instead of the failure, so the message wins.
      name: "a rejection records the daemon's message, not its error category",
      intent: queueIntent("ref-a", "steer that lost its turn"),
      error: (params) =>
        new WireError("turn is not active", -32013, {
          evenerErrorInfo: "conflict",
          clientMutationId: params.clientMutationId,
          mutationOutcome: "notAccepted",
        }),
      reason: "turn is not active",
    },
    {
      name: "rejection with invalid-request and no clientMutationId transfers to recovery",
      intent: queueIntent(),
      error: () => new WireError("Invalid request", -32600, {}),
      reason: "Invalid request",
    },
    {
      name: "rejection with WireError and empty message falls back to evenerErrorInfo",
      intent: queueIntent(),
      error: () =>
        new WireError("", -32013, {
          evenerErrorInfo: "sessionUnavailable",
          clientMutationId: "mutation-a",
          mutationOutcome: "notAccepted",
        }),
      reason: "sessionUnavailable",
    },
    {
      // rejectionReason falls back to data?.mutationOutcome when WireError
      // has empty message and no evenerErrorInfo but has mutationOutcome in data
      name: "rejection with WireError empty message and no evenerErrorInfo falls back to mutationOutcome",
      intent: queueIntent(),
      error: (params) =>
        new WireError("", -32013, {
          clientMutationId: params.clientMutationId,
          mutationOutcome: "notAccepted",
        }),
      reason: "notAccepted",
    },
  ])("$name", async ({ intent, error, reason }) => {
    const outbox = storage(new IDBFactory(), "rejected-reason", ["mutation-a"]);
    const record = await outbox.enqueueIntent(intent);
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw error(params);
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toBeUndefined();
    expect(await outbox.getRecovery(record.clientMutationId)).toMatchObject({
      recoveryKind: "rejected",
      recoveryReason: reason,
    });
  });

  test("does not settle from a malformed outcome that omits the matching clientMutationId", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "unidentified-error", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient();
    client.on("turn/queue", () => {
      throw new WireError("turn changed", -32013, {
        evenerErrorInfo: "conflict",
        mutationOutcome: "notAccepted",
        retryDisposition: "none",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({ state: "submitting" });
    expect(await outbox.getRecovery(record.clientMutationId)).toBeUndefined();
  });

  test("targetDeleted moves the unresolved intent to orphaned recovery", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "deleted", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient();
    client.on("turn/queue", (params) => {
      throw new WireError("target deleted", -32004, {
        clientMutationId: params.clientMutationId,
        mutationOutcome: "targetDeleted",
        retryDisposition: "none",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toBeUndefined();
    expect(await outbox.getRecovery(record.clientMutationId)).toMatchObject({ recoveryKind: "orphaned" });
  });

  test("a reflected receipt settles an old-window mutation without requiring transcript identity", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "old-window", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({
      receipt: receipt(params.clientMutationId, "replayed", "reflected"),
    }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toBeUndefined();
  });

  // A drain's own receipt names the queue intents it consumed
  // (consumedClientMutationIds, issue #1704), durable across a replay, so the
  // dispatcher settles them from the receipt itself through the same
  // settle-by-id path a live push uses (reconcileIdentities) -- no push
  // required.
  test("a drain's receipt settles the queue intents it named as consumed", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "drain-receipt-consumed", ["queue-a", "drain-a"]);
    const queued = await outbox.enqueueIntent(queueIntent("ref-a", "queued"));
    const drain = await outbox.enqueueIntent(drainIntent("ref-a"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "applied", "pending") }));
    client.on("turn/drainAsSteer", (params) => ({
      receipt: {
        ...receipt(params.clientMutationId, "applied", "pending"),
        consumedClientMutationIds: [queued.clientMutationId],
      },
    }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.listOutbox("ref-a")).toEqual([]);
    const optimistic = await outbox.listOptimistic("ref-a");
    expect(optimistic.map((record) => record.clientMutationId)).toEqual([drain.clientMutationId]);
    outbox.close();
  });

  test.each(["turn/cancelQueued", "turn/promoteQueuedAsSteer"] as const)(
    "%s receipt settles the queue intent it named as consumed",
    async (method) => {
      const indexedDB = new IDBFactory();
      const outbox = storage(indexedDB, `control-receipt-${method}`, ["queue-a", "control-a"]);
      const queued = await outbox.enqueueIntent(queueIntent("ref-a", "queued"));
      const control = await outbox.enqueueIntent(queueControlIntent(method));
      const client = new FakeClient();
      client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "applied", "pending") }));
      client.on(method, (params) => ({
        receipt: {
          ...receipt(params.clientMutationId, "applied", "pending"),
          consumedClientMutationIds: [queued.clientMutationId],
        },
      }));
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

      await dispatcher.dispatchTargets(["ref-a"]);

      expect(await outbox.listOutbox("ref-a")).toEqual([]);
      expect(await outbox.getOptimistic(queued.clientMutationId)).toBeUndefined();
      expect(await outbox.getOptimistic(control.clientMutationId)).toBeUndefined();
      outbox.close();
    },
  );

  test("a terminal replay retires an accepted copy another client cancelled", async () => {
    const outbox = storage(new IDBFactory(), "accepted-terminal-replay", ["accepted-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "queued"));
    await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
    expect(await outbox.getOptimistic(record.clientMutationId)).toBeDefined();
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({
      receipt: receipt(params.clientMutationId, "replayed", "removed"),
    }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.reconcileAcceptedCopies("ref-a", new Set());

    expect(await outbox.getOptimistic(record.clientMutationId)).toBeUndefined();
    outbox.close();
  });

  test("a replay that could not ask about a copy reports it unresolved", async () => {
    const outbox = storage(new IDBFactory(), "accepted-unasked-replay", ["accepted-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "queued"));
    await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => null });

    await expect(dispatcher.reconcileAcceptedCopies("ref-a", new Set())).rejects.toThrow();

    expect(await outbox.getOptimistic(record.clientMutationId)).toBeDefined();
    outbox.close();
  });

  test("a pending replay keeps an accepted copy the snapshot did not name", async () => {
    const outbox = storage(new IDBFactory(), "accepted-pending-replay", ["accepted-a"]);
    const record = await outbox.enqueueIntent(queueIntent("ref-a", "queued"));
    await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({
      receipt: receipt(params.clientMutationId, "replayed", "pending"),
    }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.reconcileAcceptedCopies("ref-a", new Set());

    expect(await outbox.getOptimistic(record.clientMutationId)).toBeDefined();
    outbox.close();
  });

  describe("pre-attempt hydration", () => {
    test("a permanent hydration failure on a fresh row rejects it and advances the FIFO", async () => {
      const outbox = storage(new IDBFactory(), "hydrate-permanent-fresh", ["first", "second"]);
      const first = await outbox.enqueueIntent(queueIntent("ref-a", "first"));
      const second = await outbox.enqueueIntent(queueIntent("ref-a", "second"));
      const events: string[] = [];
      const originalMark = outbox.markAttempted.bind(outbox);
      const markAttempted = vi.spyOn(outbox, "markAttempted");
      const transferToRecovery = vi.spyOn(outbox, "transferToRecovery");
      const client = new FakeClient();
      client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId) }));
      const dispatcher = new MutationDispatcher(outbox, {
        getClient: () => client,
        hydratePayload: async (record) => {
          events.push(`hydrate:${record.clientMutationId}`);
          if (record.clientMutationId === first.clientMutationId) {
            throw new HydrationError("permanent", "attachment bytes missing");
          }
          return record.payload;
        },
      });
      markAttempted.mockImplementation(async (id) => {
        events.push(`mark:${id}`);
        return originalMark(id);
      });

      await dispatcher.dispatchTargets(["ref-a"]);

      // Hydration is the first thing that touches the row: the permanent
      // failure is judged before any attempt evidence is written, and the
      // second record still dispatches (the FIFO never deadlocks).
      expect(events[0]).toBe(`hydrate:${first.clientMutationId}`);
      expect(markAttempted.mock.calls.map(([id]) => id)).toEqual([second.clientMutationId]);
      expect(transferToRecovery).toHaveBeenCalledWith(first.clientMutationId, "rejected", "attachment bytes missing", {
        wireDeliveryUncertain: false,
      });
      expect(await outbox.getOutbox(first.clientMutationId)).toBeUndefined();
      expect(await outbox.getRecovery(first.clientMutationId)).toMatchObject({
        recoveryKind: "rejected",
        recoveryReason: "attachment bytes missing",
      });
      expect(queueCalls(client).map((params) => params.clientMutationId)).toEqual([second.clientMutationId]);
      outbox.close();
    });

    test("a permanent hydration failure on an already-attempted row leaves the wire uncertain", async () => {
      const outbox = storage(new IDBFactory(), "hydrate-permanent-attempted", ["attempted"]);
      const record = await outbox.enqueueIntent(queueIntent());
      await outbox.markAttempted(record.clientMutationId);
      const client = new FakeClient();
      const dispatcher = new MutationDispatcher(outbox, {
        getClient: () => client,
        hydratePayload: async () => {
          throw new HydrationError("permanent", "attachment bytes missing");
        },
      });

      await dispatcher.dispatchTargets(["ref-a"]);

      expect(client.calls).toEqual([]);
      const recovery = await outbox.getRecovery(record.clientMutationId);
      expect(recovery).toMatchObject({ recoveryKind: "rejected" });
      expect((recovery as { wireDeliveryUncertain?: boolean })?.wireDeliveryUncertain).toBe(true);
      outbox.close();
    });

    test("a permanent hydration failure on a wire-inherited row leaves the wire uncertain", async () => {
      const outbox = storage(new IDBFactory(), "hydrate-permanent-inherited", ["original", "fresh"]);
      const original = await outbox.enqueueIntent(queueIntent());
      await outbox.markAttempted(original.clientMutationId);
      await outbox.markUnknown(original.clientMutationId, "blockedUnknown");
      const capture = await outbox.getOutboxWithStopEpoch(original.clientMutationId);
      const minted = await outbox.mintRetryFromRow(original.clientMutationId, capture);
      if (!minted) throw new Error("mint refused");
      expect(minted.attempted).toBe(false);
      expect(minted.payload.clientMutationId).toBe(original.clientMutationId);
      const client = new FakeClient();
      const dispatcher = new MutationDispatcher(outbox, {
        getClient: () => client,
        hydratePayload: async () => {
          throw new HydrationError("permanent", "attachment bytes missing");
        },
      });

      await dispatcher.dispatchTargets(["ref-a"]);

      expect(client.calls).toEqual([]);
      const recovery = await outbox.getRecovery(minted.clientMutationId);
      expect((recovery as { wireDeliveryUncertain?: boolean })?.wireDeliveryUncertain).toBe(true);
      outbox.close();
    });

    test("a transient hydration failure marks no attempt and stops the FIFO", async () => {
      const outbox = storage(new IDBFactory(), "hydrate-transient", ["first", "second"]);
      const first = await outbox.enqueueIntent(queueIntent("ref-a", "first"));
      const second = await outbox.enqueueIntent(queueIntent("ref-a", "second"));
      const markAttempted = vi.spyOn(outbox, "markAttempted");
      const client = new FakeClient();
      client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId) }));
      const dispatcher = new MutationDispatcher(outbox, {
        getClient: () => client,
        hydratePayload: async () => {
          throw new HydrationError("transient", "blob storage unavailable");
        },
      });

      await dispatcher.dispatchTargets(["ref-a"]);

      expect(markAttempted).not.toHaveBeenCalled();
      expect(client.calls).toEqual([]);
      expect(await outbox.getRecovery(first.clientMutationId)).toBeUndefined();
      expect(await outbox.getOutbox(first.clientMutationId)).toMatchObject({ state: "submitting", attempted: false });
      expect(await outbox.getOutbox(second.clientMutationId)).toMatchObject({ attempted: false });
      outbox.close();
    });
  });

  describe("evener/mutation/status reconnect settlement", () => {
    function withMutationStatus(client: FakeClient): FakeClient {
      const initialize = client.initializeResult;
      if (!initialize) throw new Error("FakeClient has no initialize result");
      client.scriptHandshake({ ...initialize, features: { ...initialize.features, mutationStatusV1: true } });
      return client;
    }

    function acceptedImageRecord(): MutationIntent {
      return queueIntentWithInput([
        { type: "image", mediaType: "image/png", name: "shot.png", data: "AAAA", metadata: { marker: "1" } },
      ]);
    }

    test("settles accepted copies by id when mutationStatusV1 is advertised", async () => {
      const outbox = storage(new IDBFactory(), "status-ids", ["removed", "reflected", "pending"]);
      const removed = await outbox.enqueueIntent(acceptedImageRecord());
      const reflected = await outbox.enqueueIntent(acceptedImageRecord());
      const pendingCopy = await outbox.enqueueIntent(acceptedImageRecord());
      for (const record of [removed, reflected, pendingCopy]) {
        await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
      }
      const client = withMutationStatus(new FakeClient());
      client.on("evener/mutation/status", (params) => ({
        receipts: params.clientMutationIds.map((id) => ({
          ...receipt(id, "replayed"),
          projectionState:
            id === removed.clientMutationId ? "removed" : id === reflected.clientMutationId ? "reflected" : "pending",
        })),
      }));
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

      await dispatcher.reconcileAcceptedCopies("ref-a", new Set());

      expect(await outbox.getOptimistic(removed.clientMutationId)).toBeUndefined();
      expect(await outbox.getOptimistic(reflected.clientMutationId)).toBeUndefined();
      expect(await outbox.getOptimistic(pendingCopy.clientMutationId)).toBeDefined();
      const statusCalls = client.calls.filter((call) => call.method === "evener/mutation/status");
      expect(statusCalls).toHaveLength(1);
      expect(statusCalls[0]?.params).toEqual({
        ref: "ref-a",
        threadId: "thread-a",
        clientMutationIds: [removed.clientMutationId, reflected.clientMutationId, pendingCopy.clientMutationId],
      });
      // No attachment bytes ride the status question, and no legacy replay
      // ever reaches the turn verb.
      expect(JSON.stringify(statusCalls[0]?.params)).not.toContain("AAAA");
      expect(client.calls.filter((call) => call.method === "turn/queue")).toEqual([]);
      outbox.close();
    });

    test("asks each session's journal, not the session the ref still names", async () => {
      const outbox = storage(new IDBFactory(), "status-replacement", ["pre-clear", "replacement"]);
      const beforeClear = await outbox.enqueueIntent({
        ...queueIntentWithInput([{ type: "text", text: "before" }]),
        threadId: "session-before-clear",
      });
      const replacement = await outbox.enqueueIntent({
        ...queueIntentWithInput([{ type: "text", text: "after" }]),
        threadId: "session-after-clear",
      });
      for (const record of [beforeClear, replacement]) {
        await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
      }
      const client = withMutationStatus(new FakeClient());
      client.on("evener/mutation/status", (params) => ({
        receipts: params.clientMutationIds.map((id) => ({ ...receipt(id, "replayed"), projectionState: "pending" })),
      }));
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

      await dispatcher.reconcileAcceptedCopies("ref-a", new Set());

      // Clear keeps the client's ref while the replacement session gets a new
      // ID, so a ref-only query names the pre-Clear session. Each call names
      // the session whose journal holds the receipt it asks about.
      const statusCalls = client.calls.filter((call) => call.method === "evener/mutation/status");
      expect(statusCalls.map((call) => call.params)).toEqual([
        { ref: "ref-a", threadId: "session-before-clear", clientMutationIds: [beforeClear.clientMutationId] },
        { ref: "ref-a", threadId: "session-after-clear", clientMutationIds: [replacement.clientMutationId] },
      ]);
      outbox.close();
    });

    test("batches status ids in chunks of at most 64", async () => {
      const ids = Array.from({ length: 65 }, (_, index) => `m-${index}`);
      const outbox = storage(new IDBFactory(), "status-chunks", ids);
      for (const id of ids) {
        const record = await outbox.enqueueIntent(queueIntentWithInput([{ type: "text", text: id }]));
        expect(record.clientMutationId).toBe(id);
        await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
      }
      const client = withMutationStatus(new FakeClient());
      client.on("evener/mutation/status", (params) => ({
        receipts: params.clientMutationIds.map((id) => ({ ...receipt(id, "replayed"), projectionState: "pending" })),
      }));
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

      await dispatcher.reconcileAcceptedCopies("ref-a", new Set());

      const sizes = client.calls
        .filter((call) => call.method === "evener/mutation/status")
        .map((call) => (call.params as { clientMutationIds: string[] }).clientMutationIds.length);
      expect(sizes).toEqual([64, 1]);
      outbox.close();
    });

    test("without mutationStatusV1 it skips file records and hydrates image records before replay", async () => {
      const outbox = storage(new IDBFactory(), "status-legacy", ["file", "image"]);
      const fileRecord = await outbox.enqueueIntent(
        queueIntentWithInput([
          { type: "text", text: "send report" },
          { type: "file", name: "report.pdf", mediaType: "application/pdf", metadata: { marker: "1" } },
        ]),
      );
      const imageRecord = await outbox.enqueueIntent(
        queueIntentWithInput([{ type: "image", mediaType: "image/png", name: "shot.png", metadata: { marker: "2" } }]),
      );
      for (const record of [fileRecord, imageRecord]) {
        await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
      }
      const hydrated = {
        ref: "ref-a",
        expectedTurnId: "turn-a",
        clientMutationId: imageRecord.clientMutationId,
        input: [{ type: "image", mediaType: "image/png", name: "shot.png", data: "AAAA", metadata: { marker: "2" } }],
      };
      const hydratePayload = vi.fn(async (_record: MutationRecord) => hydrated);
      const client = new FakeClient();
      client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "replayed") }));
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client, hydratePayload });

      await dispatcher.reconcileAcceptedCopies("ref-a", new Set());

      expect(client.calls.filter((call) => call.method === "evener/mutation/status")).toEqual([]);
      expect(hydratePayload).toHaveBeenCalledTimes(1);
      expect(hydratePayload.mock.calls[0]?.[0]).toMatchObject({ clientMutationId: imageRecord.clientMutationId });
      const replay = queueCalls(client);
      expect(replay).toEqual([hydrated]);
      expect(await outbox.getOptimistic(fileRecord.clientMutationId)).toBeDefined();
      expect(await outbox.getOptimistic(imageRecord.clientMutationId)).toBeUndefined();
      outbox.close();
    });

    test("a method-not-found status reply falls back to legacy hydration and replay", async () => {
      const outbox = storage(new IDBFactory(), "status-method-not-found", ["image"]);
      const imageRecord = await outbox.enqueueIntent(
        queueIntentWithInput([{ type: "image", mediaType: "image/png", name: "shot.png", metadata: { marker: "2" } }]),
      );
      await outbox.settleApplied(imageRecord.clientMutationId, { retainDisplayCopy: true });
      const hydrated = {
        ref: "ref-a",
        expectedTurnId: "turn-a",
        clientMutationId: imageRecord.clientMutationId,
        input: [{ type: "image", mediaType: "image/png", name: "shot.png", data: "AAAA", metadata: { marker: "2" } }],
      };
      const hydratePayload = vi.fn(async (_record: MutationRecord) => hydrated);
      const client = withMutationStatus(new FakeClient());
      client.on("evener/mutation/status", () => {
        throw new WireError("method not found", -32601, { evenerErrorInfo: "methodNotFound" });
      });
      client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "replayed", "removed") }));
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client, hydratePayload });

      await dispatcher.reconcileAcceptedCopies("ref-a", new Set());

      expect(client.calls.filter((call) => call.method === "evener/mutation/status")).toHaveLength(1);
      expect(hydratePayload).toHaveBeenCalledTimes(1);
      expect(queueCalls(client)).toEqual([hydrated]);
      expect(await outbox.getOptimistic(imageRecord.clientMutationId)).toBeUndefined();
      outbox.close();
    });

    test("statusOnly keeps a copy a hub without the status verb cannot answer for", async () => {
      const outbox = storage(new IDBFactory(), "status-only-legacy", ["queue"]);
      const record = await outbox.enqueueIntent(queueIntent("ref-a", "queue"));
      await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
      const client = new FakeClient();
      client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "replayed") }));
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

      // The copy is unresolved, so the caller keeps its claim to another ask.
      await expect(dispatcher.reconcileAcceptedCopies("ref-a", new Set(), { statusOnly: true })).rejects.toThrow();

      expect(client.calls).toEqual([]);
      expect(await outbox.getOptimistic(record.clientMutationId)).toBeDefined();
      outbox.close();
    });

    test("statusOnly keeps a copy whose status reply is method-not-found", async () => {
      const outbox = storage(new IDBFactory(), "status-only-not-found", ["queue"]);
      const record = await outbox.enqueueIntent(queueIntent("ref-a", "queue"));
      await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
      const client = withMutationStatus(new FakeClient());
      client.on("evener/mutation/status", () => {
        throw new WireError("method not found", -32601, { evenerErrorInfo: "methodNotFound" });
      });
      client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "replayed") }));
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

      // The copy is unresolved, so the caller keeps its claim to another ask.
      await expect(dispatcher.reconcileAcceptedCopies("ref-a", new Set(), { statusOnly: true })).rejects.toThrow();

      expect(queueCalls(client)).toEqual([]);
      expect(await outbox.getOptimistic(record.clientMutationId)).toBeDefined();
      outbox.close();
    });

    test("a later chunk's method-not-found keeps the earlier chunk's failure", async () => {
      const ids = Array.from({ length: 65 }, (_, index) => `m-${index}`);
      const outbox = storage(new IDBFactory(), "status-late-method-not-found", ids);
      for (const id of ids) {
        const record = await outbox.enqueueIntent(queueIntentWithInput([{ type: "text", text: id }]));
        await outbox.settleApplied(record.clientMutationId, { retainDisplayCopy: true });
      }
      let calls = 0;
      const client = withMutationStatus(new FakeClient());
      client.on("evener/mutation/status", () => {
        calls += 1;
        if (calls === 1) throw new WireError("journal unavailable", -32603);
        throw new WireError("method not found", -32601, { evenerErrorInfo: "methodNotFound" });
      });
      const hydratePayload = vi.fn(async (_record: MutationRecord) => ({ ref: "ref-a", input: [] }));
      const dispatcher = new MutationDispatcher(outbox, { getClient: () => client, hydratePayload });

      await expect(dispatcher.reconcileAcceptedCopies("ref-a", new Set())).rejects.toThrow(
        "accepted-copy replay failed",
      );

      // The failed first chunk must not fall back to the legacy replay path.
      expect(hydratePayload).not.toHaveBeenCalled();
      expect(queueCalls(client)).toEqual([]);
      outbox.close();
    });
  });

  // A queue intent submitted WHILE the drain is in flight lands on the
  // emptied queue as fresh work: the drain's own receipt names only the id it
  // actually consumed, never this late arrival, so it must survive settlement
  // and still dispatch on its own.
  test("a queue intent enqueued while the drain is in flight survives and dispatches after settlement", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "drain-keeps-later-queue", ["drain-a", "late-queue-a"]);
    await outbox.enqueueIntent(drainIntent("ref-a"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "applied", "pending") }));
    client.on("turn/drainAsSteer", async (params) => {
      // A fresh queue lands while the drain is in flight: it is dispatched
      // after the drain (FIFO) and must survive the drain's receipt.
      await outbox.enqueueIntent(queueIntent("ref-a", "queued after the drain"));
      return { receipt: receipt(params.clientMutationId, "applied", "pending") };
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.listOutbox("ref-a")).toEqual([]);
    const optimistic = await outbox.listOptimistic("ref-a");
    expect(optimistic.map((record) => record.clientMutationId).sort()).toEqual(["drain-a", "late-queue-a"]);
    expect(queueCalls(client).map((params) => params.clientMutationId)).toContain("late-queue-a");
    outbox.close();
  });

  // The receipt's settle-by-id path and a live push's (threads.ts's own
  // reconcileIdentities call) can both name the same consumed id; the second
  // arrival must not throw or double-retire.
  test("settling the same consumed id from both the receipt and a later push is idempotent", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "drain-receipt-and-push", ["queue-a", "drain-a"]);
    const queued = await outbox.enqueueIntent(queueIntent("ref-a", "queued"));
    await outbox.enqueueIntent(drainIntent("ref-a"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "applied", "pending") }));
    client.on("turn/drainAsSteer", (params) => ({
      receipt: {
        ...receipt(params.clientMutationId, "applied", "pending"),
        consumedClientMutationIds: [queued.clientMutationId],
      },
    }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);
    expect(await outbox.getOptimistic(queued.clientMutationId)).toBeUndefined();

    await expect(dispatcher.reconcileIdentities([queued.clientMutationId])).resolves.not.toThrow();
    expect(await outbox.getOptimistic(queued.clientMutationId)).toBeUndefined();
    outbox.close();
  });

  // Reconciling the consumed ids happens BEFORE the drain's own receipt is
  // settled: a failure reconciling them (a transient IndexedDB error, say)
  // must leave the drain's own record dispatchable, or a retry has nothing
  // left to resend and the consumed ids are never retried.
  test("a reconcile failure leaves the drain dispatchable, and a retry settles the consumed ids", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "drain-reconcile-retry", ["queue-a", "drain-a"]);
    const queued = await outbox.enqueueIntent(queueIntent("ref-a", "queued"));
    const drain = await outbox.enqueueIntent(drainIntent("ref-a"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "applied", "pending") }));
    client.on("turn/drainAsSteer", (params) => ({
      receipt: {
        ...receipt(params.clientMutationId, "applied", "pending"),
        consumedClientMutationIds: [queued.clientMutationId],
      },
    }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    // The only call reconcileIdentities makes to settleApplied in this test
    // is the drain's own reconciliation of "queue-a"; fail exactly that one
    // call, standing in for a transient IndexedDB error.
    const settleApplied = outbox.settleApplied.bind(outbox);
    let failNext = true;
    vi.spyOn(outbox, "settleApplied").mockImplementation(async (clientMutationId) => {
      if (failNext) {
        failNext = false;
        throw new Error("reconcile commit failed");
      }
      return settleApplied(clientMutationId);
    });

    await dispatcher.dispatchTargets(["ref-a"]);
    // The failed reconcile stops this attempt without settling the drain's
    // own receipt: it stays dispatchable, and the consumed id is untouched.
    expect((await outbox.getOutbox(drain.clientMutationId))?.state).toBe("submitting");
    expect(await outbox.getOptimistic(queued.clientMutationId)).toBeDefined();

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(drain.clientMutationId)).toBeUndefined();
    expect(await outbox.getOptimistic(queued.clientMutationId)).toBeUndefined();
    expect(client.calls.filter((call) => call.method === "turn/drainAsSteer")).toHaveLength(2);
    outbox.close();
  });

  // A malformed consumedClientMutationIds (anything that is not an array of
  // non-empty strings) must be ignored outright: a string is itself iterable
  // character-by-character, and an unguarded spread would settle records
  // named by coincidence rather than by the daemon.
  test("a malformed consumedClientMutationIds on a drain receipt is ignored, not iterated", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "drain-malformed-consumed", ["drain-a"]);
    const drain = await outbox.enqueueIntent(drainIntent("ref-a"));
    const client = new FakeClient();
    client.on("turn/drainAsSteer", (params) => ({
      receipt: {
        ...receipt(params.clientMutationId, "applied", "pending"),
        // Malformed: a string, not an array. A naive `[...value]` spread
        // would silently produce one "id" per character.
        consumedClientMutationIds: "not-an-array" as unknown as string[],
      },
    }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });
    const reconcileSpy = vi.spyOn(dispatcher, "reconcileIdentities");

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(reconcileSpy).not.toHaveBeenCalled();
    // The drain's own receipt still settles normally; only the malformed
    // field's (non-)contribution is under test.
    expect(await outbox.getOutbox(drain.clientMutationId)).toBeUndefined();
    outbox.close();
  });

  // consumedClientMutationIds means "consumed by THIS drain" -- never
  // "consumed by whatever mutation this receipt happens to answer." A
  // well-formed array riding a non-drain receipt must settle nothing.
  test("a well-formed consumedClientMutationIds on a non-drain receipt settles nothing", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "non-drain-consumed", ["bystander", "queue-a"]);
    const bystander = await outbox.enqueueIntent(queueIntent("ref-a", "bystander"));
    await outbox.enqueueIntent(queueIntent("ref-a", "queued"));
    const client = new FakeClient();
    client.on("turn/queue", (params) => ({
      receipt: {
        ...receipt(params.clientMutationId, "applied", "pending"),
        // Well-formed, but this receipt answers turn/queue, not a drain.
        consumedClientMutationIds: [bystander.clientMutationId],
      },
    }));
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });
    const reconcileSpy = vi.spyOn(dispatcher, "reconcileIdentities");

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(reconcileSpy).not.toHaveBeenCalled();
    outbox.close();
  });
});

test("attempt evidence is visible to another tab before transport and survives an unknown outcome", async () => {
  const indexedDB = new IDBFactory();
  const writer = storage(indexedDB, "attempt-evidence", ["attempted", "unsent"]);
  const inspector = new MutationOutboxIndexedDB({ indexedDB, databaseName: "attempt-evidence" });
  const record = await writer.enqueueIntent(queueIntent());
  const fake = new FakeClient("ready");
  fake.on("turn/queue", async () => {
    expect((await inspector.getOutbox(record.clientMutationId))?.attempted).toBe(true);
    throw new Error("reply lost");
  });
  const dispatcher = new MutationDispatcher(writer, { getClient: () => fake });
  await dispatcher.dispatchTargets([record.targetRef]);
  writer.close();
  const fresh = await inspector.enqueueIntent(queueIntent());
  await inspector.markUnknown(record.clientMutationId, "blockedUnknown", { onlyAttempted: true });
  await inspector.markUnknown(fresh.clientMutationId, "blockedUnknown", { onlyAttempted: true });
  expect((await inspector.getOutbox(record.clientMutationId))?.state).toBe("blockedUnknown");
  expect((await inspector.getOutbox(fresh.clientMutationId))?.state).toBe("submitting");
  inspector.close();
});

test("failed attempt commit prevents transport", async () => {
  const store = new MutationOutboxIndexedDB({
    indexedDB: new IDBFactory(),
    databaseName: "attempt-commit-failure",
    beforeCommit: (operation) => {
      if (operation === "markAttempted") throw new Error("attempt commit failed");
    },
  });
  const record = await store.enqueueIntent(queueIntent());
  const fake = new FakeClient("ready");
  const dispatcher = new MutationDispatcher(store, { getClient: () => fake });
  await expect(dispatcher.dispatchTargets([record.targetRef])).rejects.toThrow("attempt commit failed");
  expect(fake.calls).toHaveLength(0);
  expect((await store.getOutbox(record.clientMutationId))?.attempted).toBe(false);
  store.close();
});

test("a client replacement during attempt commit retains evidence and recovers the same mutation", async () => {
  const indexedDB = new IDBFactory();
  const retired = new FakeClient("ready");
  const replacement = new FakeClient("ready");
  let current = retired;
  const writer = new MutationOutboxIndexedDB({
    indexedDB,
    databaseName: "rewire-attempt-evidence",
    // The reconcile's re-queue mints a fresh row, so the storage needs a
    // second id beyond the original enqueue's.
    createMutationId: (() => {
      let minted = 0;
      return () => (minted++ === 0 ? "mutation-a" : "mutation-b");
    })(),
    beforeCommit: (operation) => {
      if (operation === "markAttempted") current = replacement;
    },
  });
  const inspector = new MutationOutboxIndexedDB({ indexedDB, databaseName: "rewire-attempt-evidence" });
  const record = await writer.enqueueIntent(queueIntent());
  const dispatcher = new MutationDispatcher(writer, { getClient: () => current });

  await dispatcher.dispatchTargets([record.targetRef]);

  expect(retired.calls).toHaveLength(0);
  expect(replacement.calls).toHaveLength(0);
  expect(await inspector.getOutbox(record.clientMutationId)).toMatchObject({
    attempted: true,
    payload: record.payload,
  });
  // A saved read cannot distinguish this interrupted attempt from delivery
  // by another tab, so it retains the shared write-ahead evidence.
  await inspector.markUnknown(record.clientMutationId, "blockedUnknown", { onlyAttempted: true });
  await dispatcher.dispatchTargets([record.targetRef]);
  expect(replacement.calls).toHaveLength(0);

  replacement.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId, "replayed") }));
  await dispatcher.restoreProvenAbsent(record.targetRef, new Set());
  await dispatcher.dispatchTargets([record.targetRef]);

  expect(replacement.calls).toEqual([{ method: "turn/queue", params: record.payload }]);
  // The replayed receipt settles the FRESH row and retires the completed
  // predecessor with it (RoboRev round-1 M3) - the one journal entry proves
  // the whole wire pair, so nothing of the composition lingers pinned.
  expect(await inspector.getOutbox(record.clientMutationId)).toBeUndefined();
  expect(await inspector.listOutbox(record.targetRef)).toHaveLength(0);
  inspector.close();
  writer.close();
});

// docs/design/stop-cancellation-outbox.md §4's honest boundary, §9.6: the
// cancel lands durably at click time; the dispatcher's own re-read protocol is
// what keeps a canceled row off the wire. The spies below only interleave a
// REAL cancel write at the race point - dispatcher and storage stay real.
describe("Stop cancellation races", () => {
  test("a row canceled between the dispatchable listing and the pre-transport re-read is never sent", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "cancel-before-reread", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient("ready");
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId) }));
    // The Stop lands in the gap between the drain's list read and its
    // extant-state re-read of the same record.
    const realNext = outbox.nextDispatchable.bind(outbox);
    let clicked = false;
    vi.spyOn(outbox, "nextDispatchable").mockImplementation(async (targetRef) => {
      const loaded = await realNext(targetRef);
      if (loaded && !clicked) {
        clicked = true;
        await outbox.cancelUnattempted(targetRef);
      }
      return loaded;
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(client.calls).toEqual([]);
    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({ state: "canceled", attempted: false });
    outbox.close();
  });

  test("a row canceled between the re-read and markAttempted is never attempted or sent", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "cancel-before-attempt", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient("ready");
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId) }));
    // The Stop lands after the re-read judged the record submitting but before
    // the attempt evidence commits: markAttempted must refuse the canceled row.
    const realGet = outbox.getOutbox.bind(outbox);
    let clicked = false;
    vi.spyOn(outbox, "getOutbox").mockImplementation(async (clientMutationId) => {
      const record = await realGet(clientMutationId);
      if (record?.state === "submitting" && !clicked) {
        clicked = true;
        await outbox.cancelUnattempted(record.targetRef);
      }
      return record;
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(client.calls).toEqual([]);
    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({ state: "canceled", attempted: false });
    outbox.close();
  });

  test("a row attempted before the click stays in flight and settles; the queued row behind it is canceled and never sent", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "cancel-mid-flight", ["mutation-a", "mutation-b"]);
    const inFlight = await outbox.enqueueIntent(queueIntent("ref-a", "already sending"));
    const queued = await outbox.enqueueIntent(queueIntent("ref-a", "still queued"));
    const client = new FakeClient("ready");
    client.on("turn/queue", (params) => ({ receipt: receipt(params.clientMutationId) }));
    // The click lands with mutation-a's attempt evidence already committed:
    // cancellation cannot unsend it, and must not claim to.
    const realMark = outbox.markAttempted.bind(outbox);
    let clicked = false;
    vi.spyOn(outbox, "markAttempted").mockImplementation(async (clientMutationId) => {
      const marked = await realMark(clientMutationId);
      if (marked && !clicked) {
        clicked = true;
        await outbox.cancelUnattempted("ref-a");
      }
      return marked;
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(queueCalls(client)).toEqual([expect.objectContaining({ clientMutationId: inFlight.clientMutationId })]);
    // The in-flight row settled on its own receipt; the queued row is
    // durably canceled and was never attempted.
    expect(await outbox.getOutbox(inFlight.clientMutationId)).toBeUndefined();
    expect(await outbox.getOutbox(queued.clientMutationId)).toMatchObject({ state: "canceled", attempted: false });
    outbox.close();
  });

  test("an attempted row that meets an uncertain outcome after the click lands blockedUnknown, not canceled", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "cancel-then-uncertain", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient("ready");
    client.on("turn/queue", (params) => {
      throw new WireError("outcome unknown", -32004, {
        clientMutationId: params.clientMutationId,
        mutationOutcome: "unknown",
        retryDisposition: "blocked",
      });
    });
    const realMark = outbox.markAttempted.bind(outbox);
    let clicked = false;
    vi.spyOn(outbox, "markAttempted").mockImplementation(async (clientMutationId) => {
      const marked = await realMark(clientMutationId);
      if (marked && !clicked) {
        clicked = true;
        await outbox.cancelUnattempted("ref-a");
      }
      return marked;
    });
    const blocked: string[] = [];
    const dispatcher = new MutationDispatcher(outbox, {
      getClient: () => client,
      onBlockedMutation: (targetRef) => blocked.push(targetRef),
    });

    await dispatcher.dispatchTargets(["ref-a"]);

    // In-flight/uncertain is the honest report for an attempted row: the
    // cancellation skipped it (attempt evidence was committed first) and the
    // uncertain outcome classifies it exactly as if no Stop had happened.
    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({
      state: "blockedUnknown",
      attempted: true,
    });
    expect(blocked).toEqual(["ref-a"]);
    outbox.close();
  });
});

describe("MutationDispatcher edge cases", () => {
  test.each<[string, (clientMutationId: string) => unknown]>([
    ["a stale receipt", (id) => ({ receipt: receipt(id, "stale") })],
    ["no receipt", () => ({ notReceipt: true })],
    ["a receipt that is not an object", () => ({ receipt: "not-an-object" })],
    [
      "a receipt without its thread or projection state",
      (id) => ({ receipt: { clientMutationId: id, disposition: "applied" } }),
    ],
    [
      "a plain Error",
      () => {
        throw new Error("transport failed");
      },
    ],
  ])("%s leaves the sent mutation unsettled", async (name, answer) => {
    const outbox = storage(new IDBFactory(), `unsettled-${name}`, ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient("ready");
    client.on("turn/queue", (params) => answer(params.clientMutationId) as TurnQueueResponse);
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(queueCalls(client)).toHaveLength(1);
    expect(await outbox.getOutbox(record.clientMutationId)).toMatchObject({ state: "submitting", attempted: true });
    expect(await outbox.getRecovery(record.clientMutationId)).toBeUndefined();
  });

  test("rejection with invalid-params and no clientMutationId transfers to recovery", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "invalid-params", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient("ready");
    client.on("turn/queue", () => {
      // WireError with invalid-params code, no clientMutationId in data
      throw new WireError("Invalid params", -32602, { some: "data" });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const outboxRecord = await outbox.getOutbox(record.clientMutationId);
    expect(outboxRecord).toBeUndefined();
    const recoveryRecord = await outbox.getRecovery(record.clientMutationId);
    expect(recoveryRecord).toBeTruthy();
    expect(recoveryRecord?.recoveryKind).toBe("rejected");
  });

  test("rejection with invalid-request and no clientMutationId transfers to recovery", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "invalid-request", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient("ready");
    client.on("turn/queue", () => {
      throw new WireError("Invalid request", -32600, {});
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    expect(await outbox.getOutbox(record.clientMutationId)).toBeUndefined();
    const recoveryRecord = await outbox.getRecovery(record.clientMutationId);
    expect(recoveryRecord?.recoveryKind).toBe("rejected");
    expect(recoveryRecord?.recoveryReason).toBe("Invalid request");
  });

  test("rejection with WireError message uses that message as rejection reason", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "wire-error-msg", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient("ready");
    client.on("turn/queue", () => {
      throw new WireError("turn is not active", -32013, {
        evenerErrorInfo: "conflict",
        clientMutationId: "mutation-a",
        mutationOutcome: "notAccepted",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recoveryRecord = await outbox.getRecovery(record.clientMutationId);
    expect(recoveryRecord).toBeTruthy();
    expect(recoveryRecord?.recoveryKind).toBe("rejected");
    expect(recoveryRecord?.recoveryReason).toBe("turn is not active");
  });

  test("rejection with WireError and empty message falls back to evenerErrorInfo", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "wire-error-empty", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient("ready");
    client.on("turn/queue", () => {
      throw new WireError("", -32013, {
        evenerErrorInfo: "sessionUnavailable",
        clientMutationId: "mutation-a",
        mutationOutcome: "notAccepted",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recoveryRecord = await outbox.getRecovery(record.clientMutationId);
    expect(recoveryRecord).toBeTruthy();
    expect(recoveryRecord?.recoveryReason).toBe("sessionUnavailable");
  });

  // rejectionReason falls back to data?.mutationOutcome when WireError
  // has empty message and no evenerErrorInfo but has mutationOutcome in data
  test("rejection with WireError empty message and no evenerErrorInfo falls back to mutationOutcome", async () => {
    const indexedDB = new IDBFactory();
    const outbox = storage(indexedDB, "wire-error-mutationoutcome", ["mutation-a"]);
    const record = await outbox.enqueueIntent(queueIntent());
    const client = new FakeClient("ready");
    client.on("turn/queue", (params) => {
      // WireError with empty message, no evenerErrorInfo, but mutationOutcome set
      throw new WireError("", -32013, {
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
      });
    });
    const dispatcher = new MutationDispatcher(outbox, { getClient: () => client });

    await dispatcher.dispatchTargets(["ref-a"]);

    const recoveryRecord = await outbox.getRecovery(record.clientMutationId);
    expect(recoveryRecord).toBeTruthy();
    expect(recoveryRecord?.recoveryKind).toBe("rejected");
    // Falls back to mutationOutcome since message and evenerErrorInfo are both empty
    expect(recoveryRecord?.recoveryReason).toBe("notAccepted");
  });
});
