import "fake-indexeddb/auto";
import { OlderPagesHub, rows, shownRows } from "@evener/appwire-client/testing/olderPagesHub";
import { testThread } from "@evener/appwire-client/testing/reducerTestKit";
import { afterEach, beforeEach, describe, expect, test } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { ALL_CAPABILITIES } from "../threadTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { olderTranscriptPageKey } from "./entryTranscriptRoutes";
import { resetThreadsStoreForTests, threadsStore } from "./threads";

const REF = "ref_t";

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
});

afterEach(() => {
  resetThreadsStoreForTests();
});

async function openAgainst(count: number, pageBefore: boolean) {
  const thread = testThread();
  const hub = new OlderPagesHub({
    count,
    window: 10,
    pageBefore,
    thread: (turns) => ({
      ...thread,
      turns,
      evener: { ...thread.evener, ref: REF, capabilities: { ...ALL_CAPABILITIES, pageBefore } },
    }),
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", hub.read);
  fake.on("thread/turns/list", hub.list);
  await threadsStore.getState().ensureThread(REF);
  const loadOlder = () => threadsStore.getState().loadOlderTurns(REF);
  const shown = () => {
    const model = threadsStore.getState().threads.get(REF);
    if (!model) throw new Error("the thread must be tracked");
    return shownRows(model);
  };
  /** Scrolls up until nothing older is offered. */
  const toTheStart = async () => {
    for (let page = 0; olderTranscriptPageKey(REF) !== null; page += 1) {
      if (page > 50) throw new Error("older pages never end");
      const key = olderTranscriptPageKey(REF);
      await loadOlder();
      expect(olderTranscriptPageKey(REF)).not.toBe(key);
    }
  };
  return { hub, loadOlder, shown, toTheStart };
}

describe("older pages after the hub restarted", () => {
  test.each([
    ["from a position", true],
    ["by cursor alone", false],
  ])("one scroll goes on up, paging %s", async (_how, pageBefore) => {
    const { hub, loadOlder, shown, toTheStart } = await openAgainst(60, pageBefore);
    await loadOlder();
    await loadOlder();
    expect(shown()).toEqual(rows(31, 60));

    hub.restart();
    const pages = hub.pages.length;
    await loadOlder();
    // The refused page and the one that replaced it.
    expect(hub.pages).toHaveLength(pages + 2);
    expect(hub.reads).toBe(2);
    if (pageBefore) expect(shown()).toEqual(rows(21, 60));

    await toTheStart();
    expect(shown()).toEqual(rows(1, 60));
  });
});
