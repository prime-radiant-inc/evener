// Wave-4 token-flood benchmark: correctness half (the timing/growth-curve
// profile lives in appwire-client/typescript/tokenFlood.bench.ts, `vitest
// bench` only - see that file's own header comment for why the split). The wave plan's binding
// gate (docs/superpowers/plans/2026-07-20-webui-rewrite-wave4-transcript.md):
// "recorded 10k-delta stream replayed through the store; frame budget
// documented, no dropped-chunk correctness failures." This file asserts the
// "no dropped-chunk correctness failures" half exactly; see
// docs/superpowers/plans/wave4-report.md for the measured frame-budget
// numbers this half's sibling produced.

import type { AnyNotification, Thread, ThreadReadResponse } from "@evener/appwire-client";
import { applyNotification } from "@evener/appwire-client";
import { buildFloodChunks, buildFloodStream, hydrateFloodModel } from "@evener/appwire-client/testing/tokenFlood";
import { act, cleanup, render, renderHook } from "@testing-library/react";
import { memo } from "react";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { ClientProvider } from "../../shell/clientContext";
import { resetWorkspaceStoreForTests } from "../../shell/workspace";
import { resetConnectionStoreForTests } from "../../stores/connection";
import {
  resetThreadsStoreForTests,
  settleEntryTranscriptForTests,
  threadsStore,
  useThreadsStore,
} from "../../stores/threads";
import { connectReadyFakeClient } from "../../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES, testThread } from "../../threadTestUtils";
import { flushPendingTurnsProjectionForTests } from "./composer/queue/testing/flushPendingTurnsProjection";
import { CommittedSession as Session } from "./testing/CommittedSession";
import { type ItemRenderProps, ignoringTurn, registerItemRenderer } from "./transcript/types";

const FLOOD_SIZE = 10_000;

describe("token-flood: 10k-delta correctness", () => {
  test("the live stream's text accumulates the exact concatenation of all 10,000 chunks, mid-stream, before settle", () => {
    const { notifications, expectedText, ref, itemId } = buildFloodStream(FLOOD_SIZE);
    let model = hydrateFloodModel(ref);
    let now = 1000;
    for (const n of notifications) {
      now += 1;
      // Stop right after the last overlay/delta, before overlay/end and the
      // settling history/updated (item/completed + turn/completed's
      // read-model replacement) — mid-stream, as the live wire has it.
      if (n.method === "overlay/end") break;
      model = applyNotification(model, n, now);
    }
    const item = model.turns.flatMap((turn) => turn.items).find((it) => it.id === itemId);
    expect(item?.text).toBe(expectedText);
    expect(item?.status).toBe("inProgress");
  });

  test("history/updated settles the exact wire text with no drops or reorders", () => {
    const { notifications, expectedText, ref, itemId } = buildFloodStream(FLOOD_SIZE);
    let model = hydrateFloodModel(ref);
    let now = 1000;
    for (const n of notifications) {
      now += 1;
      model = applyNotification(model, n, now);
    }
    const item = model.turns.flatMap((turn) => turn.items).find((it) => it.id === itemId);
    expect(item?.text).toBe(expectedText);
    expect(item?.text.length).toBe(expectedText.length);
    expect(item?.status).toBe("completed");
  });

  test("the settling history/updated PRESERVES the streamed item (R1 settle-preserve semantics' read-model analog) - text, count, and status all survive", () => {
    const { notifications, expectedText, ref, itemId } = buildFloodStream(FLOOD_SIZE);
    let model = hydrateFloodModel(ref);
    let now = 1000;
    for (const n of notifications) {
      now += 1;
      model = applyNotification(model, n, now);
    }
    const turn = model.turns.find((t) => t.items.some((it) => it.id === itemId));
    expect(turn?.status).toBe("completed");
    // history/updated's mergeHistory is additive by construction — it never
    // replaces a turn's item set wholesale the way a bare turn/completed
    // stamp once could (R1's regression, now structurally impossible), but
    // this still pins the observable outcome R1 protected: the streamed
    // item survives its turn's settle with its full text intact.
    expect(turn?.items).toHaveLength(1);
    expect(turn?.items[0]?.id).toBe(itemId);
    expect(turn?.items[0]?.text).toBe(expectedText);
  });

  test("sanity ceiling: folding 10,000 deltas sequentially completes well within a generous time budget (tripwire, not a perf gate - see tokenFlood.bench.ts for the actual measured profile)", () => {
    const { notifications, ref } = buildFloodStream(FLOOD_SIZE);
    let model = hydrateFloodModel(ref);
    let now = 1000;
    const start = performance.now();
    for (const n of notifications) {
      now += 1;
      model = applyNotification(model, n, now);
    }
    const elapsed = performance.now() - start;
    // Generous on purpose (observed fold time is documented in
    // wave4-report.md, far below this) - this exists only to catch a
    // catastrophic future regression (e.g. an accidental O(n^3)), never to
    // gate on absolute performance.
    expect(elapsed).toBeLessThan(5000);
    expect(model.turns[0]?.items[0]?.status).toBe("completed");
  });
});

// The same stream exercises ten independent presentations and one burst.
const SESSION_FLOOD_SIZE = 10;

function floodThread(ref: string): Thread {
  return {
    id: `thr_${ref}`,
    sessionId: `sess_${ref}`,
    preview: "flood",
    ephemeral: false,
    modelProvider: "anthropic/claude-sonnet-4-5",
    createdAt: 1000,
    updatedAt: 1000,
    status: { type: "active" },
    cwd: "/tmp/project",
    cliVersion: "1.0.0",
    source: "evener",
    // One turn holding the settled sibling (probe-instrumented, see below);
    // the live agentMessage item this test floods with deltas is not
    // recorded yet (an unrecorded item is overlay-only, never in history -
    // spec's "Live history notifications"), and arrives via overlay/upserted
    // right after mount, into the SAME turn deliberately: reducer.ts's
    // buildDisplayTurn rebuilds the whole enclosing TurnModel object on
    // every delta even though only the overlay's trailing item actually
    // changed - the exact shape TurnBlock.tsx passes straight through to
    // every item renderer as the `turn` prop (`<ItemRenderer item={item}
    // turn={turn} .../>`, T1's own locked ItemRenderProps). A settled
    // sibling in a DIFFERENT turn would trivially never re-render (its own
    // TurnModel reference never changes) - this setup is the one that
    // actually exercises "does a live delta re-render an unrelated
    // ALREADY-SETTLED ROW SHARING THE SAME TURN," which is the realistic
    // shape of a long multi-item turn (e.g. a tool call followed by the
    // model's streamed response).
    turns: [
      {
        id: "turn_flood_settled",
        status: "inProgress",
        itemsView: "full",
        items: [
          {
            id: "item_settled_sibling",
            turnId: "turn_flood_settled",
            type: "tokenflood-render-probe",
            text: "settled sibling content",
            status: "completed",
          },
        ],
      },
    ],
    evener: {
      ref,
      capabilities: CAPABILITIES,
      // A nonempty pending projection can wake the conversation independently of the model selector.
      queue: { revision: 1, depth: 1, ids: ["q1"], texts: ["Q1"], preview: ["Q1"] },
      activeTurnId: "turn_flood_settled",
    },
  };
}

function connectStream(thread: Thread) {
  const fake = connectReadyFakeClient();
  fake.on(
    "thread/read",
    () =>
      ({
        thread,
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: "inc_flood", length: 1 },
      }) as ThreadReadResponse,
  );
  return fake;
}

// jsdom performs no real layout (every element's offsetHeight is 0, no
// ResizeObserver) - VirtualList's own suite stubs this for the same reason
// (widgets/virtuallist/virtuallist.test.tsx's file comment; Session.test.tsx
// does the same): without it, @tanstack/react-virtual sees a 0px-tall
// viewport and renders no rows at all, which wouldn't mount either item.
const CONTAINER_HEIGHT = 500;
let offsetHeightDescriptor: PropertyDescriptor | undefined;

describe("token-flood: multi-delta streaming fast path through a mounted Session", () => {
  beforeEach(() => {
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "Date"] });
    offsetHeightDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
    Object.defineProperty(HTMLElement.prototype, "offsetHeight", { configurable: true, value: CONTAINER_HEIGHT });
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    resetWorkspaceStoreForTests();
    if (offsetHeightDescriptor) {
      Object.defineProperty(HTMLElement.prototype, "offsetHeight", offsetHeightDescriptor);
    }
  });

  test("a delegate watched only by its card presents a burst at the stream deadline", async () => {
    const { ref, threadId, turnId, notifications, expectedText } = buildFloodStream(2);
    const fake = connectStream(
      testThread(ref, { id: threadId, turns: [{ id: turnId, status: "inProgress", itemsView: "full", items: [] }] }),
    );
    await threadsStore.getState().watchThread(ref, { includeTurns: true });
    expect(threadsStore.getState().threads.has(ref)).toBe(false);
    const card = renderHook(() => useThreadsStore((s) => s.watchedThreads.get(ref)?.turns));
    for (const n of notifications) {
      if (n.method === "overlay/end") break;
      const previous = card.result.current;
      act(() => fake.emitNotification(n));
      if (n.method === "overlay/delta") expect(card.result.current).toBe(previous);
    }
    expect(threadsStore.getState().watchedThreads.get(ref)?.turns[0]?.items[0]?.text).toBe(expectedText);
    act(() => {
      vi.advanceTimersByTime(60);
    });
    expect(card.result.current?.[0]?.items[0]?.text).toBe(expectedText);
    card.unmount();
    threadsStore.getState().releaseWatchedThread(ref);
  });

  // The spaced control intentionally performs one React presentation per delta.
  // Its timeout is scoped here because scheduler starvation can stretch that
  // real work without changing the render-isolation contract below. The
  // 60-second ceiling is a hang tripwire, not a performance assertion.
  test("a burst shares a presentation and spaced deltas leave the settled sibling alone", async () => {
    // Established pattern for observing per-item render behavior:
    // TurnBlock.test.tsx registers a synthetic item type via
    // registerItemRenderer and asserts against ITS OWN render output/props
    // ("DummyRenderer"/"LiveEcho"/"TurnEcho") rather than instrumenting a
    // real production component. Mirrored here: a probe component counts
    // its own render-function invocations for the settled sibling; the
    // LIVE item renders through the real, unmodified AgentMessageItem
    // path (registered by SessionPane's own `import
    // "./transcript/messages"` side effect), so the flood still exercises
    // the genuine end-to-end streaming render path this test is named for.
    //
    // Wrapped with the same `memo(Component, ignoringTurn)` treatment T5c
    // gives every registered production renderer except SystemNoticeItem
    // (types.ts's own comment) - a settled sibling registered this way is
    // exactly what a real settled row (a tool call, an agent message, a
    // think block, ...) now does.
    let renderCount = 0;
    const RenderCountProbe = memo(function RenderCountProbe(_props: ItemRenderProps) {
      renderCount += 1;
      return <div data-testid="settled-probe">settled sibling content</div>;
    }, ignoringTurn);
    registerItemRenderer("tokenflood-render-probe", RenderCountProbe);

    const ref = "ref_flood_session";
    const fake = connectStream(floodThread(ref));

    await act(async () => {
      render(
        <ClientProvider client={fake}>
          <Session params={{ ref }} paneId="p1" focused={true} />
        </ClientProvider>,
      );
    });

    await act(() => settleEntryTranscriptForTests(ref));
    await flushPendingTurnsProjectionForTests();
    expect(document.querySelector('[data-testid="settled-probe"]')).toBeTruthy();
    const renderCountAfterMount = renderCount;
    expect(renderCountAfterMount).toBeGreaterThan(0);

    const chunks = buildFloodChunks(SESSION_FLOOD_SIZE, 2);
    const key = "stream:round_flood/0:agentMessage";
    // The stream mints its overlay slot once (overlay/upserted); every delta
    // after that is a plain overlay/delta append (spec's "The live overlay" -
    // item/agentMessage/delta's read-model replacement). Only the display
    // turn holding the stream is rebuilt per delta (reducer.ts's
    // applyOverlayDelta), so the settled sibling's own item reference never
    // changes.
    await act(async () => {
      fake.emitNotification({
        method: "overlay/upserted",
        params: {
          ref,
          threadId: `thr_${ref}`,
          item: {
            key,
            kind: "stream",
            turnId: "turn_flood_settled",
            roundId: "round_flood",
            streamId: "round_flood/0",
            item: {
              type: "agentMessage",
              id: "item_flood_live",
              turnId: "turn_flood_settled",
              roundId: "round_flood",
              status: "inProgress",
            },
          },
        },
      } as AnyNotification);
    });
    await flushPendingTurnsProjectionForTests();
    const visible = () => document.querySelector('[data-testid="agent-message-stream"]')?.textContent?.trim();
    const advance = (ms: number) =>
      act(() => {
        vi.advanceTimersByTime(ms);
      });
    let expected = "";
    // Deliver separate wire frames so React's own batching cannot hide a wakeup.
    const append = async (delta: string) => {
      expected += delta;
      await act(async () => {
        fake.emitNotification({
          method: "overlay/delta",
          params: { ref, threadId: `thr_${ref}`, key, field: "text", delta },
        } as AnyNotification);
        expect(threadsStore.getState().threads.get(ref)?.overlay?.[key]?.item.text).toBe(expected);
      });
      await flushPendingTurnsProjectionForTests();
    };
    for (const delta of chunks) {
      await append(delta);
      advance(65);
      expect(visible()).toBe(expected.trim());
    }
    expect(visible()).toBe(chunks.join(""));

    const beforeBurst = visible();
    for (const delta of chunks) {
      await append(delta);
      advance(4);
      expect(visible()).toBe(beforeBurst);
    }
    // The deadline belongs to the first chunk, even if no more frames arrive.
    advance(65 - 4 * chunks.length);
    expect(visible()).toBe(expected);

    await append("RESET_PENDING");
    let reads = 0;
    const fresh = renderHook(() =>
      useThreadsStore((state) => {
        reads++;
        return state.threads.get(ref)?.overlay?.[key]?.item.text;
      }),
    );
    expect(fresh.result.current).toBe(expected);
    act(() => {
      fake.emitNotification({
        method: "overlay/reset",
        params: { ref, threadId: `thr_${ref}`, streamId: "round_flood/0" },
      });
    });
    expect(visible()).toBeUndefined();
    expect(fresh.result.current).toBeUndefined();
    const resetReads = reads;
    advance(65);
    expect(reads).toBe(resetReads);
    expect(visible()).toBeUndefined();

    // The settled sibling's own DOM content must still be correct after the
    // flood regardless of how many times it re-rendered - this probe
    // separates "wasteful" from "wrong": React re-executing a component
    // function is not itself a correctness bug, only a performance one.
    expect(document.querySelector('[data-testid="settled-probe"]')?.textContent).toBe("settled sibling content");

    const rerendersDuringFlood = renderCount - renderCountAfterMount;
    // THIS IS A DOCUMENTED PIN OF CURRENTLY-OBSERVED BEHAVIOR, NOT AN
    // ASPIRATIONAL BOUND (wave-4 T5c, post-fix): TurnBlock still passes the
    // WHOLE enclosing `turn` object through to every item renderer (types.ts's
    // locked ItemRenderProps) - a `turn` prop object created fresh on every
    // mapTurn call (reducer.ts's item/agentMessage/delta case) - but the
    // settled sibling above is registered wrapped in `memo(Component,
    // ignoringTurn)`, exactly like every production renderer this wave
    // memoizes (ToolCallItem, RawItemView, and every messages/ renderer
    // except SystemNoticeItem). `ignoringTurn` compares `item` by reference
    // and `live` by value, deliberately IGNORING `turn`'s identity - the
    // settled sibling's `item` prop stays reference-stable across every
    // delta (reducer.ts's immutable-update discipline only replaces the item
    // a delta actually targets), so React bails out of re-rendering it every
    // time, regardless of how many times the enclosing turn object is
    // rebuilt. Before wave-4's fix, this same probe (unwrapped) re-rendered
    // the settled sibling once per delta - the entire flood - see
    // wave4-report.md's punch list and its T5c addendum. If this
    // assertion goes red, something started re-rendering settled items per
    // delta again: either a renderer prop gained a per-delta-changing value
    // (fix the prop or teach ignoringTurn about it deliberately) or a memo
    // wrap was dropped - loosening this number is exactly the kind of
    // change that must be a conscious decision, not an accommodation.
    expect(rerendersDuringFlood).toBe(0);
  }, 60_000);
});
