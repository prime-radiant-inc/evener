import "fake-indexeddb/auto";
import type { AnyNotification, MutationReceipt } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ClientProvider } from "../../../../shell/clientContext";
import { MutationOutboxIndexedDB } from "../../../../stores/mutationOutboxIndexedDB";
import { resetThreadsStoreForTests, threadsStore } from "../../../../stores/threads";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { resetPendingTurnsStoreForTests } from "../../composer/queue/pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "../../composer/queue/testing/flushPendingTurnsProjection";
import { PendingRowStack } from "./PendingRowStack";
import { hydrate, readResponse, testThread } from "./testing/heldSteerTestUtils";

const REF = "ref_a";

afterEach(() => {
  cleanup();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
});

function receipt(clientMutationId: string, queueEntryIds: string[], consumed: string[] = []): MutationReceipt {
  return {
    clientMutationId,
    disposition: "applied",
    threadId: `thr_${REF}`,
    queueEntryIds,
    projectionState: "pending",
    ...(consumed.length > 0 ? { consumedClientMutationIds: consumed } : {}),
  };
}

// The ids of this browser's own accepted copies.
async function acceptedIds(): Promise<string[]> {
  const storage = new MutationOutboxIndexedDB();
  const records = await storage.listOptimistic(REF);
  storage.close();
  return records.map((record) => record.clientMutationId);
}

const bubbles = () =>
  within(screen.getByTestId("pending-row-stack"))
    .getAllByRole("listitem")
    .map((row) => row.textContent ?? "");

it("keeps a queued message on screen from the receipt of the steer that took it to the session's own word", async () => {
  const fake = connectReadyFakeClient();
  await hydrate(fake, REF);
  let queued = "";
  let steer = "";
  fake.on("turn/queue", (params) => {
    queued = params.clientMutationId ?? "";
    return { receipt: receipt(queued, ["entry-1"]) };
  });
  fake.on("turn/drainAsSteer", (params) => {
    steer = params.clientMutationId ?? "";
    return { receipt: receipt(steer, ["entry-1"], [queued]) };
  });
  render(
    <ClientProvider client={fake}>
      <PendingRowStack ref={REF} />
    </ClientProvider>,
  );
  await act(flushPendingTurnsProjectionForTests);

  await act(async () => {
    await threadsStore.getState().queue(REF, "QUEUED_TOKEN");
    await vi.waitFor(async () => expect(await acceptedIds()).toEqual([queued]));
    await flushPendingTurnsProjectionForTests();
  });
  const base = { threadId: `thr_${REF}`, ref: REF };
  act(() =>
    fake.emitNotification({
      method: "thread/queueChanged",
      params: {
        ...base,
        queue: {
          revision: 1,
          depth: 1,
          ids: ["entry-1"],
          clientMutationIds: [queued],
          texts: ["QUEUED_TOKEN"],
          preview: ["QUEUED_TOKEN"],
        },
      },
    } as AnyNotification),
  );

  // Only the receipt arrives; every frame behind it stands still.
  await act(async () => {
    await threadsStore.getState().drainAsSteer(REF, "TYPED_TOKEN");
    await vi.waitFor(async () => expect(await acceptedIds()).toEqual([steer]));
    await flushPendingTurnsProjectionForTests();
  });
  expect(bubbles()).toHaveLength(2);
  expect(bubbles()[0]).toContain("QUEUED_TOKEN");
  expect(bubbles()[1]).toContain("TYPED_TOKEN");
  expect(within(screen.getByTestId("pending-row-stack")).queryAllByRole("button")).toEqual([]);

  // The queue's frame moves again and asks for a read, which stands still.
  const read = deferred<void>();
  const evener = testThread(REF).evener;
  fake.on("thread/read", async () => {
    await read.promise;
    return readResponse(REF, {
      evener: {
        ...evener,
        queue: { revision: 2, depth: 0 },
        pendingMutations: [
          {
            clientMutationId: steer,
            method: "turn/drainAsSteer",
            input: [{ type: "text", text: "QUEUED_TOKEN\nTYPED_TOKEN" }],
            executionState: "accepted",
            queueEntryIds: ["entry-1"],
            projectionState: "pending",
          },
        ],
      },
    });
  });
  act(() =>
    fake.emitNotification({
      method: "thread/queueChanged",
      params: { ...base, queue: { revision: 2, depth: 0 }, consumedClientMutationIds: [queued] },
    } as AnyNotification),
  );
  expect(bubbles()).toHaveLength(2);
  expect(bubbles()[0]).toContain("QUEUED_TOKEN");

  // The read names the steer with every word it brings.
  await act(async () => {
    read.resolve();
    await vi.waitFor(() => expect(threadsStore.getState().threads.get(REF)?.pendingMutations).toHaveLength(1));
    await flushPendingTurnsProjectionForTests();
  });
  expect(bubbles()).toHaveLength(1);
  expect(bubbles()[0]).toContain("QUEUED_TOKEN");
});
