// jsdom has no CSS Custom Highlight API, so these tests supply the two
// globals a supporting browser has and read back what Find registers.
import { findNeedle, makeTranscriptDisplayConfig, projectThread, type WatchEntityView } from "@evener/appwire-client";
import { testHydrate } from "@evener/appwire-client/testing/reducerTestKit";
import { render, within } from "@testing-library/react";
import { createElement } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { TranscriptRenderProvider } from "../../../transcriptDisplay/renderContext";
import { AgentMarkdown } from "../transcript/messages/AgentMarkdown";
import { transcriptRowsForProjection } from "../transcript/transcriptRows";
import { type FindHit, findHits } from "./findHits";
import { landingScrollTop, markTranscript } from "./findMarks";

class FakeHighlight {
  readonly ranges: Range[];
  constructor(...ranges: Range[]) {
    this.ranges = ranges;
  }
}

let registry: Map<string, FakeHighlight>;

beforeEach(() => {
  registry = new Map();
  vi.stubGlobal("Highlight", FakeHighlight);
  vi.stubGlobal("CSS", { highlights: registry });
});

afterEach(() => {
  vi.unstubAllGlobals();
  document.body.innerHTML = "";
});

function port(entries: Record<string, string>): HTMLElement {
  const el = document.createElement("div");
  for (const [key, text] of Object.entries(entries)) {
    const anchor = document.createElement("div");
    anchor.setAttribute("data-view-anchor-id", key);
    anchor.setAttribute("data-view-anchor-index", "0");
    anchor.textContent = text;
    el.appendChild(anchor);
  }
  document.body.appendChild(el);
  return el;
}

const hit = (key: string): FindHit => ({ key, itemId: key, rowIndex: 0 });
const painted = (name: string) => (registry.get(name)?.ranges ?? []).map((range) => range.toString());

test("the current entry's words and the other matches are painted separately", () => {
  const el = port({ a: "a Needle and a needle", b: "one needle" });
  markTranscript(el, [hit("a"), hit("b")], "b", "needle");
  expect(painted("evener-find")).toEqual(["Needle", "needle"]);
  expect(painted("evener-find-current")).toEqual(["needle"]);
  markTranscript(el, [], null, "");
  expect(registry.size).toBe(0);
});

test.each([false, true])(
  "Find paints authored words and bare IDs across generated entity link labels (later literal: %s)",
  (laterLiteral) => {
    const id = "watch_02wMz5TxvEMoJEDTDGOTil";
    const fragment = id.slice(-8);
    const ownerRef = "local:02wMz5TxvEMoJEDTDGOTil";
    const title = "Started watch worker";
    const authored = "worker";
    const literalTask = "TASK 7";
    const unresolved = "watch_02wAx5TxvEXaQEDTDGTAbc";
    const source =
      `[**${authored}**](${id}) Started ${id} today.${laterLiteral ? ` \`${id}\`` : ""} ${unresolved}. ` +
      `See [](task:7) below. ${literalTask}. Read[ ](task:8)on.`;
    const items = Object.entries({ adjacent: id, message: source }).map(([key, text]) => ({
      id: key,
      turnId: "t",
      type: "agentMessage",
      text,
    }));
    const thread = testHydrate({
      evener: { ref: ownerRef },
      turns: [{ id: "t", status: "completed", itemsView: "full", items }],
    });
    const view: WatchEntityView = {
      kind: "watch",
      id,
      logicalId: id,
      ownerRef,
      stale: true,
      ended: false,
      lastKnown: true,
      watch: { id, state: "watching", note: title },
    };
    const { container: el, unmount } = render(
      items.map((item, index) =>
        createElement(
          "div",
          { key: item.id, "data-view-anchor-id": item.id, "data-view-anchor-index": index },
          createElement(AgentMarkdown, { source: item.text }),
        ),
      ),
      {
        wrapper: (props) =>
          createElement(TranscriptRenderProvider, {
            ...props,
            thread,
            sessionRef: ownerRef,
            entities: new Map([[id, view]]),
          }),
      },
    );
    const message = el.lastElementChild as HTMLElement;
    expect(
      within(message)
        .getByRole("link", { name: new RegExp(title) })
        .getAttribute("href"),
    ).toBe(id);
    const rows = transcriptRowsForProjection(
      projectThread(thread, makeTranscriptDisplayConfig({ kind: "preset", level: "chat" })),
    );
    const unlabeled = message.querySelector('a[href="task:7"]');
    expect(unlabeled).not.toBeNull();
    const whitespace = message.querySelector('a[href="task:8"]');
    expect(whitespace).not.toBeNull();
    for (const [query, ranges, matchesAdjacent] of [
      [literalTask, [literalTask], false],
      ["See below", [`See ${unlabeled?.textContent} below`], false],
      ["Read on", [`Read${whitespace?.textContent}on`], false],
      [unresolved.slice(-8), [unresolved.slice(-8)], false],
      ["Started watch", [`Started ${title}`], false],
      [authored, [authored], false],
      [id, laterLiteral ? [title, id] : [title], true],
      [fragment, laterLiteral ? [title, fragment] : [title], true],
      ["m", laterLiteral ? [title, "M", "M"] : [title], true],
      [`Started ${id}`, [`Started ${title}`], false],
      [`${fragment} today`, [`${title} today`], false],
    ] as const) {
      const hits = findHits(rows, query);
      expect(hits.map((found) => found.itemId)).toEqual(matchesAdjacent ? ["adjacent", "message"] : ["message"]);
      const marked = markTranscript(el, hits, "message", findNeedle(query));
      expect(marked.current).toBe(message);
      expect(marked.focus?.toString()).toBe(ranges[0]);
      expect(message.contains(marked.focus?.commonAncestorContainer ?? null)).toBe(true);
      expect(painted("evener-find-current")).toEqual(ranges);
      expect(painted("evener-find")).toEqual(matchesAdjacent ? [title] : []);
    }
    unmount();
  },
);

// A conversation whose transcript is not mounted has no port, and its Find
// must clean up nothing: another open conversation's current mark is not its
// to take away.
test("a null port leaves another conversation's current mark alone", () => {
  const mine = port({ a: "a needle" });
  markTranscript(mine, [hit("a")], "a", "needle");
  const theirs = document.createElement("div");
  const anchor = document.createElement("div");
  anchor.setAttribute("data-view-anchor-id", "theirs");
  anchor.setAttribute("data-find-current", "");
  theirs.appendChild(anchor);
  document.body.appendChild(theirs);

  const marked = markTranscript(null, [], null, "");
  expect(marked.current).toBeNull();
  expect(anchor.getAttribute("data-find-current")).toBe("");
});

test("the current message keeps a focus range when earlier matches exhaust the paint budget", () => {
  const el = port({ earlier: "needle ".repeat(1500), current: `${"prefix ".repeat(50)}needle` });
  const marked = markTranscript(el, [hit("earlier"), hit("current")], "current", "needle");
  expect(marked.current?.getAttribute("data-view-anchor-id")).toBe("current");
  expect(marked.focus?.toString()).toBe("needle");
  expect(painted("evener-find-current")).toEqual(["needle"]);
  expect(painted("evener-find")).toHaveLength(1499);
});

test("a letter whose lowercase form is longer does not shift or break the painted words", () => {
  // "İ" lowercases to two code units, so offsets in the lowercased text do
  // not address the same characters in the text on screen.
  const el = port({ a: "İx and İstanbul x" });
  expect(() => markTranscript(el, [hit("a")], "a", "x")).not.toThrow();
  expect(painted("evener-find-current")).toEqual(["x", "x"]);
  markTranscript(el, [hit("a")], "a", "stanbul");
  expect(painted("evener-find-current")).toEqual(["stanbul"]);
});

test("a word-final Greek sigma paints where the same whole-string search finds it", () => {
  const el = port({ a: "ΟΣ" });
  markTranscript(el, [hit("a")], "a", "ος");
  expect(painted("evener-find-current")).toEqual(["ΟΣ"]);
});

test("a supplementary uppercase letter paints its entire two-unit source character", () => {
  const el = port({ a: "𐐀" });
  markTranscript(el, [hit("a")], "a", "𐐨");
  expect(painted("evener-find-current")).toEqual(["𐐀"]);
});

test("a phrase is painted across the nodes it spans, skipping what is hidden from readers", () => {
  // A code block renders each line as its own element, with a line number
  // between them that is not part of the text.
  const el = port({ a: "" });
  const anchor = el.firstElementChild as HTMLElement;
  anchor.innerHTML =
    '<span style="display:flex"><span>find the needle</span></span>' +
    '<span style="display:flex"><span aria-hidden="true">2</span><span>thread here</span></span>';
  markTranscript(el, [hit("a")], "a", "needle thread");
  const ranges = registry.get("evener-find-current")?.ranges ?? [];
  expect(ranges).toHaveLength(1);
  expect(ranges[0]?.startContainer.nodeValue).toBe("find the needle");
  expect(ranges[0]?.startOffset).toBe("find the ".length);
  expect(ranges[0]?.endContainer.nodeValue).toBe("thread here");
  expect(ranges[0]?.endOffset).toBe("thread".length);
  // The line number itself is never a match.
  markTranscript(el, [hit("a")], "a", "2");
  expect(registry.has("evener-find-current")).toBe(false);
});

test("words run together across inline formatting are one phrase; separate blocks are separate words", () => {
  // Coloured output puts each colour run in its own element with nothing
  // between them.
  const el = port({ a: "" });
  const anchor = el.firstElementChild as HTMLElement;
  anchor.innerHTML = "<p><span>error</span>: build <b>fail</b><i>ed</i></p><p>next</p>";
  markTranscript(el, [hit("a")], "a", "error: build failed");
  const ranges = registry.get("evener-find-current")?.ranges ?? [];
  expect(ranges).toHaveLength(1);
  expect(ranges[0]?.startContainer.nodeValue).toBe("error");
  expect(ranges[0]?.endContainer.nodeValue).toBe("ed");
  // Two paragraphs never read as one word, and do read as two.
  markTranscript(el, [hit("a")], "a", "failednext");
  expect(registry.has("evener-find-current")).toBe(false);
  markTranscript(el, [hit("a")], "a", "failed next");
  expect(painted("evener-find-current")).toHaveLength(1);
});

test("a line break inside one element separates words", () => {
  const el = port({ a: "" });
  (el.firstElementChild as HTMLElement).innerHTML = "<p>first<br>second</p>";
  markTranscript(el, [hit("a")], "a", "first second");
  expect(painted("evener-find-current")).toHaveLength(1);
});

test("two transcripts keep their own painted words", () => {
  const left = port({ a: "left needle" });
  const right = port({ b: "right needle" });
  markTranscript(left, [hit("a")], "a", "needle");
  markTranscript(right, [hit("b")], "b", "needle");
  expect(painted("evener-find-current")).toHaveLength(2);
  // Closing Find in one leaves the other's words painted.
  markTranscript(right, [], null, "");
  expect(painted("evener-find-current")).toEqual(["needle"]);
  markTranscript(left, [], null, "");
  expect(registry.size).toBe(0);
});

test("a transcript in another window paints in that window", () => {
  // A popped-out session renders into its own document, whose highlight
  // registry is the only one that paints there.
  const frame = document.createElement("iframe");
  document.body.appendChild(frame);
  const view = frame.contentWindow as Window & { CSS?: unknown; Highlight?: unknown };
  const popout = new Map<string, FakeHighlight>();
  view.CSS = { highlights: popout };
  view.Highlight = FakeHighlight;
  const el = view.document.createElement("div");
  el.innerHTML = '<div data-view-anchor-id="a" data-view-anchor-index="0"><p>one <b>need</b>le here</p></div>';
  view.document.body.appendChild(el);

  const marks = markTranscript(el, [hit("a")], "a", "needle");
  expect(marks.current?.getAttribute("data-view-anchor-id")).toBe("a");
  expect((popout.get("evener-find-current")?.ranges ?? []).map((range) => range.toString())).toEqual(["needle"]);
  expect(registry.size).toBe(0);
  markTranscript(el, [], null, "");
  expect(popout.size).toBe(0);
});

test("words are painted in what the message says, not in the row's speaker header", () => {
  const el = port({ a: "" });
  (el.firstElementChild as HTMLElement).innerHTML =
    "<div>Agent</div><div data-message-body><p>long opening</p><p>the agent replied</p></div>";
  const marks = markTranscript(el, [hit("a")], "a", "agent");
  expect(painted("evener-find-current")).toEqual(["agent"]);
  expect(marks.focus?.startContainer.nodeValue).toBe("the agent replied");
  // The outline stays on the whole row.
  expect(marks.current?.getAttribute("data-view-anchor-id")).toBe("a");

  vi.stubGlobal("Highlight", undefined);
  vi.stubGlobal("CSS", undefined);
  const withoutHighlights = markTranscript(el, [hit("a")], "a", "agent");
  expect(withoutHighlights.current).toBe(marks.current);
  expect(withoutHighlights.focus).not.toBeNull();
  expect(withoutHighlights.focus?.startOffset).toBe(4);
});

test("a landing leaves the reader off the live end, wherever the match sits", () => {
  // A 400px port over 1000px of content: the end is scrollTop 600.
  const sized = (scrollTop: number, scrollHeight = 1000) => {
    const el = document.createElement("div");
    Object.defineProperties(el, {
      scrollHeight: { value: scrollHeight },
      clientHeight: { value: 400 },
      scrollTop: { value: scrollTop, writable: true },
    });
    el.getBoundingClientRect = () => new DOMRect(0, 0, 300, 400);
    return el;
  };
  const at = (top: number, height = 40) => new DOMRect(0, top, 300, height);
  const offEnd = (value: number | null) => {
    expect(value).not.toBeNull();
    expect(value).toBeLessThan(600 - 4);
    expect(value).toBeGreaterThan(600 - 12);
  };
  // Comfortably in view, reader at the end: only the nudge.
  offEnd(landingScrollTop(sized(600), at(150)));
  offEnd(landingScrollTop(sized(598), at(150)));
  // The last message, low in the port: revealing it cannot scroll past the end.
  offEnd(landingScrollTop(sized(600), at(350)));
  // Above the port, far from the end: brought a third of the way down.
  expect(landingScrollTop(sized(300), at(-100))).toBe(300 - 100 - 120);
  // In view and already off the end: left alone.
  expect(landingScrollTop(sized(300), at(150))).toBeNull();
  // Nothing to scroll: the whole conversation is on screen.
  expect(landingScrollTop(sized(0, 300), at(150))).toBeNull();
});
