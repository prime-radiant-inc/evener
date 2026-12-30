import type { ProjectedEntry } from "@evener/appwire-client";
import { afterEach, describe, expect, test, vi } from "vitest";
import { createStreamSettlementMap } from "../stableEntryKey";
import {
  captureTopAnchor,
  positionForAnchor,
  readingEntryPoint,
  restoreTopAnchor,
  unseenReplyLandingOffset,
  type ViewAnchorPosition,
} from "./viewAnchor";

function position(id: string, index: number, sourceIndex = index): ViewAnchorPosition {
  return { id, sourceIndex, index, offset: 0, isMessage: false };
}

describe("positionForAnchor", () => {
  test("resolves a stream anchor recorded while it was mounted to its settled key", () => {
    const settlement = createStreamSettlementMap();
    const streamed: ProjectedEntry = {
      kind: "item",
      id: "stream:r1/0:agentMessage",
      turnId: "turn_1",
      sourceIndex: 2,
      isMessage: true,
      item: {
        id: "stream:r1/0:agentMessage",
        turnId: "turn_1",
        type: "agentMessage",
        text: "Looking",
        status: "inProgress",
        roundId: "r1",
      },
    };
    const recorded: ProjectedEntry = {
      kind: "item",
      id: "item_reply_1",
      turnId: "turn_1",
      sourceIndex: 2,
      isMessage: true,
      item: {
        id: "item_reply_1",
        turnId: "turn_1",
        type: "agentMessage",
        text: "Looking",
        status: "completed",
        roundId: "r1",
        transcriptKey: "key-reply",
      },
    };
    // The mounted stream is the only entry, then the projection records it.
    expect(settlement.reconcile([streamed]).migratedDisclosures).toEqual([]);
    expect(settlement.reconcile([recorded]).migratedDisclosures).toEqual([
      { from: "stream:r1/0:agentMessage", to: "key-reply" },
    ]);

    const positions = [position("key-reply", 3)];
    expect(positionForAnchor({ id: "stream:r1/0:agentMessage" }, positions, settlement)?.id).toBe("key-reply");
    // Without the handoff map the stale stream id resolves to nothing.
    expect(positionForAnchor({ id: "stream:r1/0:agentMessage" }, positions)).toBeUndefined();
  });

  test("resolves an action anchor to the recorded item its view key differs from", () => {
    // Intent names the action `intent:<item id>`; Tools names the same source
    // item by its recorded transcript key.
    const positions: ViewAnchorPosition[] = [
      { id: "key-tool-a", sourceIndex: 4, index: 2, offset: 0, isMessage: false },
      { id: "key-reply", sourceIndex: 5, index: 3, offset: 0, isMessage: true },
    ];

    expect(positionForAnchor({ id: "intent:tool_a", sourceIndex: 4 }, positions)).toBe(positions[0]);
    expect(positionForAnchor({ id: "intent:tool_a" }, positions)).toBeUndefined();
  });

  test("resolves a folded run's member before a prepended item at the captured source index", () => {
    // An older split-turn page prepends a prompt and an adjacent read. The
    // prompt lands at the captured call's old source index, while the call
    // itself has folded into the run whose members still name it.
    const positions: ViewAnchorPosition[] = [
      position("key-prompt", 0, 4),
      {
        id: "tools:key-read-b:0",
        sourceIndex: 6,
        index: 1,
        offset: 0,
        isMessage: false,
        members: ["key-read-a", "key-read-b"],
      },
    ];

    expect(positionForAnchor({ id: "key-read-b", sourceIndex: 4 }, positions)).toBe(positions[1]);
    // A view change with no identity or member match keeps the index fallback.
    expect(positionForAnchor({ id: "intent:tool_a", sourceIndex: 4 }, positions)).toBe(positions[0]);
  });
});

describe("restoring a captured top anchor", () => {
  type PureRestoreRow = [
    name: string,
    positions: ViewAnchorPosition[],
    captures: Array<{ captured: ViewAnchorPosition; restored: ReturnType<typeof restoreTopAnchor> }>,
  ];

  test.each([
    [
      "an anchor captured on a call that has since folded restores to its run row",
      // Only the first folded entry's id used to map to the run; the second
      // and third had no anchor to restore to.
      [
        { id: "run:a", sourceIndex: 0, index: 0, offset: 0, isMessage: false, members: ["a", "b", "c"] },
        { id: "agent-4", sourceIndex: 4, index: 1, offset: 0, isMessage: true },
      ],
      [
        {
          captured: { id: "b", sourceIndex: 1, index: 0, offset: 12, isMessage: false },
          restored: { id: "run:a", index: 0, offset: 12 },
        },
      ],
    ],
    // One source item wears a different id per view - intent:<id> in Intent,
    // <id> in Tools/Full, run:<id> once it folds - so a restore across a view
    // change has to match by source identity (with the source index agreeing),
    // not by the literal id.
    [
      "a position captured on an intent proxy restores to the same source item in a tool-call view",
      [
        { id: "a", sourceIndex: 0, index: 0, offset: 0, isMessage: false },
        { id: "b", sourceIndex: 1, index: 1, offset: 0, isMessage: false },
        { id: "agent-4", sourceIndex: 4, index: 2, offset: 0, isMessage: true },
      ],
      [
        {
          captured: { id: "intent:b", sourceIndex: 1, index: 0, offset: 7, isMessage: false },
          restored: { id: "b", index: 1, offset: 7 },
        },
      ],
    ],
    [
      "a position captured on an intent proxy restores to the folded run that now holds its source item",
      [
        { id: "run:a", sourceIndex: 0, index: 0, offset: 0, isMessage: false, members: ["a", "b", "c"] },
        { id: "agent-4", sourceIndex: 4, index: 1, offset: 0, isMessage: true },
      ],
      [
        {
          captured: { id: "intent:b", sourceIndex: 1, index: 0, offset: 7, isMessage: false },
          restored: { id: "run:a", index: 0, offset: 7 },
        },
      ],
    ],
    [
      "a tool-call view position restores to its intent proxy in Intent view",
      [
        { id: "intent:b", sourceIndex: 1, index: 3, offset: 0, isMessage: false },
        { id: "agent-4", sourceIndex: 4, index: 4, offset: 0, isMessage: true },
      ],
      [
        {
          captured: { id: "b", sourceIndex: 1, index: 0, offset: 7, isMessage: false },
          restored: { id: "intent:b", index: 3, offset: 7 },
        },
      ],
    ],
    [
      "the same identity at a different source index is another item: the nearest message wins instead",
      [
        { id: "agent-0", sourceIndex: 0, index: 0, offset: 0, isMessage: true },
        { id: "intent:b", sourceIndex: 5, index: 1, offset: 0, isMessage: false },
      ],
      [
        {
          captured: { id: "b", sourceIndex: 1, index: 0, offset: 7, isMessage: false },
          restored: { id: "agent-0", index: 0, offset: 7 },
        },
      ],
    ],
    [
      "captures and restores the same stable entry and viewport offset",
      [{ id: "turn-4", sourceIndex: 4, index: 2, offset: 18, isMessage: true }],
      [
        {
          captured: { id: "turn-4", sourceIndex: 4, index: 4, offset: 18, isMessage: true },
          restored: { id: "turn-4", index: 2, offset: 18 },
        },
      ],
    ],
    [
      "falls forward when the following user or agent entry is the nearest surviving message",
      [
        { id: "user-2", sourceIndex: 2, index: 1, offset: 70, isMessage: true },
        { id: "agent-5", sourceIndex: 5, index: 2, offset: -30, isMessage: true },
      ],
      [
        {
          captured: { id: "tool-4", sourceIndex: 4, index: 4, offset: 18, isMessage: false },
          restored: { id: "agent-5", index: 2, offset: 18 },
        },
      ],
    ],
    [
      "a hidden anchor falls back to the preceding message when it is closer than the following message",
      [
        { id: "user-8", sourceIndex: 8, index: 3, offset: 70, height: 40, isMessage: true },
        { id: "agent-12", sourceIndex: 12, index: 4, offset: -30, height: 40, isMessage: true },
      ],
      [
        {
          captured: { id: "tool-9", sourceIndex: 9, index: 9, offset: 18, height: 40, isMessage: false },
          restored: { id: "user-8", index: 3, offset: 18 },
        },
      ],
    ],
  ] as PureRestoreRow[])("%s", (_name, positions, captures) => {
    for (const { captured, restored } of captures) {
      expect(restoreTopAnchor(captureTopAnchor(captured), positions)).toEqual(restored);
    }
  });

  test("exact and nearest restoration stay within transformed row indexes", () => {
    const transformedAnchors: ViewAnchorPosition[] = [
      { id: "tool-1", sourceIndex: 1, index: 0, offset: 0, isMessage: false },
      { id: "agent-2", sourceIndex: 2, index: 0, offset: 0, isMessage: true },
      { id: "agent-4", sourceIndex: 4, index: 1, offset: 0, isMessage: true },
    ];
    const firstAnchor = transformedAnchors[0];
    if (!firstAnchor) throw new Error("missing transformed test anchor");

    expect(restoreTopAnchor(captureTopAnchor(firstAnchor), transformedAnchors)).toEqual({
      id: "tool-1",
      index: 0,
      offset: 0,
    });
    expect(
      restoreTopAnchor(
        captureTopAnchor({ id: "hidden", sourceIndex: 3, index: 0, offset: 18, isMessage: false }),
        transformedAnchors,
      ),
    ).toEqual({ id: "agent-2", index: 0, offset: 18 });
    expect(transformedAnchors.every((anchor) => anchor.index >= 0 && anchor.index < 2)).toBe(true);
  });
});

describe("measured transcript positions", () => {
  const originalHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "clientHeight");

  afterEach(() => {
    if (originalHeight) Object.defineProperty(HTMLElement.prototype, "clientHeight", originalHeight);
    document.body.replaceChildren();
  });

  function box(top: number, height: number, root: HTMLElement): void {
    root.getBoundingClientRect = () =>
      ({ top, bottom: top + height, height, left: 0, right: 0, width: 0, x: 0, y: top, toJSON: () => ({}) }) as DOMRect;
  }

  function port(viewportHeight = 800): HTMLElement {
    const el = document.createElement("div");
    Object.defineProperty(el, "clientHeight", { configurable: true, value: viewportHeight });
    box(0, viewportHeight, el);
    document.body.append(el);
    return el;
  }

  function entry(parent: HTMLElement, id: string, top: number, height: number): HTMLElement {
    const el = document.createElement("div");
    el.dataset.viewAnchorId = id;
    el.dataset.viewAnchorIndex = "7";
    const rect = new DOMRect(0, top, 320, height);
    el.getBoundingClientRect = vi.fn(() => rect);
    el.getClientRects = () => [rect] as unknown as DOMRectList;
    parent.append(el);
    return el;
  }

  test("measures through the first innermost crossing entry once, leaving later siblings alone", () => {
    const el = port();
    const row = document.createElement("div");
    row.dataset.rowId = "row";
    box(-80, 900, row);
    el.append(row);
    entry(row, "earlier", 5, 20);
    const group = entry(row, "group", -20, 200);
    const child = entry(group, "child", -7, 25);
    entry(child, "below", 4, 8);
    const sibling = entry(group, "sibling", -3, 12);

    expect(readingEntryPoint(el)).toMatchObject({ row: 7, id: "child", offset: -7, offsetInRow: 73, height: 25 });
    expect(child.getBoundingClientRect).toHaveBeenCalledTimes(1);
    expect(sibling.getBoundingClientRect).not.toHaveBeenCalled();
  });

  test("falls back to the first innermost visible box and keeps a missing index unresolved", () => {
    const el = port();
    entry(el, "above", -20, 20);
    entry(el, "below", 800, 10);
    const hidden = entry(el, "hidden", -10, 15);
    hidden.getClientRects = () => [] as unknown as DOMRectList;
    const group = entry(el, "group", 10, 200);
    const first = entry(group, "first", 50, 20);
    entry(group, "second", 30, 15);

    expect(readingEntryPoint(el)).toMatchObject({ id: "first", offset: 50, offsetInRow: 0 });
    delete first.dataset.viewAnchorIndex;
    expect(readingEntryPoint(el)).toBeUndefined();
  });

  test("lands at the prompt top while the user's message fits in the opening share", () => {
    const el = port(800);
    const prompt = document.createElement("div");
    prompt.dataset.turnId = "t1";
    box(100, 120, prompt);
    const divider = document.createElement("div");
    divider.setAttribute("data-seen-divider", "");
    divider.dataset.turnId = "t1";
    box(240, 32, divider);
    el.append(prompt, divider);

    expect(unseenReplyLandingOffset(el)).toBe(100);
  });

  test("lands at the divider when the prompt pushes it past 40% of the viewport", () => {
    const el = port(600);
    const prompt = document.createElement("div");
    prompt.dataset.turnId = "t1";
    box(50, 400, prompt);
    const divider = document.createElement("div");
    divider.setAttribute("data-seen-divider", "");
    box(470, 32, divider);
    // An item row of the same turn carries the turn id, as every item-level row does.
    const row = document.createElement("div");
    row.dataset.turnId = "t1";
    box(462, 40, row);
    el.append(prompt, row, divider);

    expect(unseenReplyLandingOffset(el)).toBe(470);
  });

  test("reads the turn id off the closest turn row when the divider carries none", () => {
    const el = port(800);
    const turn = document.createElement("div");
    turn.dataset.turnId = "t1";
    box(120, 300, turn);
    const divider = document.createElement("div");
    divider.setAttribute("data-seen-divider", "");
    turn.append(divider);
    box(180, 32, divider);
    el.append(turn);

    expect(unseenReplyLandingOffset(el)).toBe(120);
  });
});
