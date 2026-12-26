import "fake-indexeddb/auto";
import type { AnyNotification } from "@evener/appwire-client";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { afterEach, beforeEach, describe, expect, test } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { ALL_CAPABILITIES } from "../threadTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { emitAtResponseCut, markResponseCut, versionedReadResponse } from "./threadHydrationTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "./threads";

const REF = "ref_a";

interface SessionFacts {
  status: string;
  askPending?: boolean;
  awaitingAnswer?: boolean;
}

// The session as its daemon holds it: every read answers from here, so what a
// status frame leaves out reaches the page only through a read.
let session: SessionFacts;
let fake: FakeClient;

function snapshot(requestGeneration = 1) {
  const { status, ...flags } = session;
  return versionedReadResponse(
    REF,
    {
      status: { type: status },
      evener: { ref: REF, capabilities: ALL_CAPABILITIES, queue: { revision: 0 }, ...flags },
    },
    requestGeneration,
  );
}

function statusFrame(type: string, flags: { askPending?: boolean; awaitingAnswer?: boolean } = {}): AnyNotification {
  return {
    method: "thread/status/changed",
    params: { threadId: `thr_${REF}`, ref: REF, status: { type }, ...flags },
  };
}

function change(facts: SessionFacts): void {
  session = facts;
  fake.emitNotification(statusFrame(facts.status));
}

const reads = () => fake.calls.filter((call) => call.method === "thread/read").length;

// Lets every read already started answer and publish, and any read that
// publication starts in turn.
async function settle(): Promise<void> {
  for (let i = 0; i < 5; i += 1) await new Promise<void>((resolve) => setTimeout(resolve, 0));
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  fake = connectReadyFakeClient((client) => client.on("thread/unsubscribe", () => ({})));
  fake.on("thread/read", (params) => snapshot((params as { requestGeneration?: number }).requestGeneration));
});
afterEach(() => resetThreadsStoreForTests());

describe.each([
  {
    owner: "an open session",
    claim: () => threadsStore.getState().ensureThread(REF),
    model: () => threadsStore.getState().threads.get(REF),
  },
  {
    owner: "a watched session",
    claim: () => threadsStore.getState().watchThread(REF),
    model: () => threadsStore.getState().watchedThreads.get(REF),
  },
])("a status frame that leaves out what $owner waits for", ({ claim, model }) => {
  async function open(facts: SessionFacts): Promise<void> {
    session = facts;
    await claim();
    await settle();
    fake.calls.length = 0;
  }

  test.each([
    { asked: { askPending: true }, waits: { askPending: true, awaitingAnswer: false } },
    { asked: { awaitingAnswer: true }, waits: { askPending: false, awaitingAnswer: true } },
  ])("one read brings $asked", async ({ asked, waits }) => {
    await open({ status: "active" });

    change({ status: "awaiting", ...asked });
    await settle();

    expect(model()).toMatchObject({ status: { type: "awaiting" }, ...waits });
    expect(reads()).toBe(1);

    // The same status again is no change, and nothing repeats the read.
    fake.emitNotification(statusFrame("awaiting"));
    await settle();
    expect(reads()).toBe(1);
  });

  test("one read takes away a question answered elsewhere, and later turns read nothing", async () => {
    await open({ status: "awaiting", askPending: true });

    change({ status: "active" });
    await settle();
    expect(model()).toMatchObject({ status: { type: "active" }, askPending: false });
    expect(reads()).toBe(1);

    change({ status: "idle" });
    change({ status: "active" });
    await settle();
    expect(reads()).toBe(1);
  });

  test("a frame that carries the flag is the answer itself", async () => {
    await open({ status: "active" });

    fake.emitNotification(statusFrame("awaiting", { askPending: true, awaitingAnswer: false }));
    expect(model()?.askPending).toBe(true);
    fake.emitNotification(statusFrame("active", { askPending: false, awaitingAnswer: false }));
    expect(model()?.askPending).toBe(false);
    await settle();
    expect(reads()).toBe(0);
  });

  test("a change that lands between a read's snapshot and its publication gets its own read", async () => {
    session = { status: "active" };
    const cut = { reached: false };
    let answered = 0;
    fake.on("thread/read", (params) => {
      answered += 1;
      const response = snapshot((params as { requestGeneration?: number }).requestGeneration);
      return answered === 1 ? markResponseCut(response, cut) : response;
    });

    const opening = claim();
    await emitAtResponseCut(
      cut,
      REF,
      () => change({ status: "awaiting", askPending: true }),
      () => model() !== undefined,
    );
    await opening;
    await settle();

    expect(model()).toMatchObject({ status: { type: "awaiting" }, askPending: true });
    expect(answered).toBe(2);
  });
});
