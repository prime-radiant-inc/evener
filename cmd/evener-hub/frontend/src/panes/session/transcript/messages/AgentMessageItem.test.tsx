import type { ItemModel, TurnModel } from "@evener/appwire-client";
import { render, screen, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { expect, test } from "vitest";
import { SessionNowContext } from "../../liveness";
import { ignoringTurn, itemRendererFor } from "../types";
import { AgentMessageItem } from "./AgentMessageItem";
import { SpeakerHeader } from "./SpeakerHeader";

const turn: TurnModel = { id: "turn_1", status: "inProgress", items: [] };

const STARTED_AT = "2026-07-29T12:41:00Z";
const STARTED_ISO = new Date(STARTED_AT).toISOString();
const NOW = Date.parse("2026-07-29T12:46:00Z");
const renderMessage = (ui: ReactNode) =>
  render(ui, { wrapper: ({ children }) => <SessionNowContext value={NOW}>{children}</SessionNowContext> });

// The opener's speaker header in parts: whether it names the speaker, the
// meta's agent label and timestamp instant (null when absent), and whether the
// meta holds anything beyond the one part shown (a dangling separator).
function speakerHeader(): { named: boolean; label: string | null; time: string | null; onlyPart: boolean } {
  const header = screen.getByTestId("agent-speaker-header");
  const [name, meta] = [...header.children];
  const label = meta?.querySelector('[data-slot="label"]')?.textContent ?? null;
  const time = meta?.querySelector("time");
  const parts = [label, time?.textContent].filter((part) => part != null);
  return {
    named: (name?.textContent ?? "") !== "",
    label,
    time: time?.getAttribute("datetime") ?? null,
    onlyPart: parts.length === 1 && meta?.textContent === parts[0],
  };
}

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "agentMessage", text: "", ...overrides };
}

test('self-registers under the wire\'s agent-message item type ("agentMessage")', () => {
  expect(itemRendererFor("agentMessage")).toBe(AgentMessageItem);
});

test("is memoized ignoring turn identity - a fresh turn object on every streaming delta must not re-render an unrelated settled agent message", () => {
  expect(AgentMessageItem.$$typeof).toBe(Symbol.for("react.memo"));
  expect((AgentMessageItem as unknown as { compare: unknown }).compare).toBe(ignoringTurn);
});

// --- settled: Markdown ------------------------------------------------------

test("settled renders through Markdown - a markdown token actually gets parsed, not shown as literal source", () => {
  renderMessage(<AgentMessageItem item={item({ text: "**bold text**" })} turn={turn} live={false} />);
  const strong = screen.getByText("bold text");
  expect(strong.tagName).toBe("STRONG");
});

test("settled with blank text and no pendingText renders nothing at all", () => {
  const { container } = renderMessage(<AgentMessageItem item={item({ text: "" })} turn={turn} live={false} />);
  expect(container.firstChild).toBeNull();
});

// --- live: Markdown with auto-close ------------------------------------------
// Agent prose parses markdown WHILE streaming (Jesse, 2026-08-03), through
// the same Markdown widget as the settled path - with the widget's `live`
// flag, so constructs truncated at the stream tail are closed for the
// preview (widgets/markdown/streaming.ts).

test("live parses markdown WHILE streaming - emphasis renders as emphasis, not literal source", () => {
  const { container } = renderMessage(
    <AgentMessageItem item={item({ pendingText: ["**bold", " text**"] })} turn={turn} live={true} />,
  );
  expect(container.querySelector("strong")?.textContent).toBe("bold text");
  expect(screen.queryByTestId("streaming-text")).toBeNull();
});

test("live auto-closes a marker truncated at the stream tail - bold renders before its closer arrives", () => {
  const { container } = renderMessage(
    <AgentMessageItem item={item({ pendingText: ["the answer is **bo"] })} turn={turn} live={true} />,
  );
  expect(container.querySelector("strong")?.textContent).toBe("bo");
  expect(container.textContent).not.toContain("**");
});

test("auto-close is preview-only: a genuinely unterminated SETTLED source stays literal", () => {
  const { container } = renderMessage(
    <AgentMessageItem item={item({ text: "the answer is **bo" })} turn={turn} live={false} />,
  );
  expect(container.querySelector("strong")).toBeNull();
  expect(container.textContent).toContain("**bo");
});

test("live with no pendingText yet (item just started, zero deltas so far) renders nothing rather than an empty shell", () => {
  const { container } = renderMessage(
    <AgentMessageItem item={item({ pendingText: undefined })} turn={turn} live={true} />,
  );
  expect(container.firstChild).toBeNull();
});

test("live with an empty pendingText array is treated the same as no pendingText", () => {
  const { container } = renderMessage(<AgentMessageItem item={item({ pendingText: [] })} turn={turn} live={true} />);
  expect(container.firstChild).toBeNull();
});

test("incremental growth: re-rendering with more pendingText chunks grows the streamed content without duplication", () => {
  const { rerender } = renderMessage(
    <AgentMessageItem item={item({ pendingText: ["Hel"] })} turn={turn} live={true} />,
  );
  expect(screen.getByTestId("agent-message-stream").textContent?.trim()).toBe("Hel");
  rerender(<AgentMessageItem item={item({ pendingText: ["Hel", "lo"] })} turn={turn} live={true} />);
  expect(screen.getByTestId("agent-message-stream").textContent?.trim()).toBe("Hello");
});

// --- the live-to-settled transition: the canonical T1 pattern --------------
// Mirrors RawItemView.test.tsx's own "live streaming settles on the same
// instance without residue" test - every renderer in this stream follows
// this shape per the wave-4 T2 binding constraints.

test("live streaming settles cleanly: the stream wrapper unmounts, settled Markdown takes over, no duplicated content", () => {
  const liveItem = item({ pendingText: ["Hel", "lo"] });
  const { rerender } = renderMessage(<AgentMessageItem item={liveItem} turn={turn} live={true} />);
  expect(screen.getByTestId("agent-message-stream").textContent?.trim()).toBe("Hello");

  const settledItem = { ...liveItem, text: "Hello", pendingText: undefined };
  rerender(<AgentMessageItem item={settledItem} turn={{ ...turn, status: "completed" }} live={false} />);

  expect(screen.queryByTestId("agent-message-stream")).toBeNull();
  expect(screen.queryAllByText("Hello").length).toBe(1);
});

// --- the rapid-settle sequence: DOMAIN FINDING from T1's live run ----------
// This harness routes final answers through a one-shot communicate tool, so
// agentMessage streaming windows can be very short - a stream that starts
// and settles within one or two renders must still look right (no residue,
// no flash between the live and settled DOM shapes).

test("rapid-settle: a single-chunk live frame immediately followed by settlement still lands correctly", () => {
  const liveItem = item({ pendingText: ["Done."] });
  const { rerender } = renderMessage(<AgentMessageItem item={liveItem} turn={turn} live={true} />);
  expect(screen.getByTestId("agent-message-stream").textContent?.trim()).toBe("Done.");

  const settledItem = { ...liveItem, text: "Done.", pendingText: undefined };
  rerender(<AgentMessageItem item={settledItem} turn={{ ...turn, status: "completed" }} live={false} />);
  expect(screen.queryByTestId("agent-message-stream")).toBeNull();
  expect(screen.getByText("Done.")).toBeTruthy();
});

test("rapid-settle: settling WITHOUT ever having rendered live (turn/completed arrives with no prior delta frame) renders straight to Markdown", () => {
  // TURN_COMPLETED-with-no-prior-END is a real wire case (parity #7,
  // idempotent-finalize) - the item can go from not-yet-rendered straight
  // to settled with full text, no live frame ever observed by this
  // component instance.
  renderMessage(<AgentMessageItem item={item({ text: "straight to settled" })} turn={turn} live={false} />);
  expect(screen.queryByTestId("agent-message-stream")).toBeNull();
  expect(screen.getByText("straight to settled")).toBeTruthy();
});

test("both live and settled render inside the same stable wrapper testid", () => {
  const { container, rerender } = renderMessage(
    <AgentMessageItem item={item({ pendingText: ["x"] })} turn={turn} live={true} />,
  );
  expect(container.querySelector('[data-testid="agent-message-item"]')).toBeTruthy();
  rerender(<AgentMessageItem item={item({ text: "x", pendingText: undefined })} turn={turn} live={false} />);
  expect(container.querySelector('[data-testid="agent-message-item"]')).toBeTruthy();
});

// --- the speaker header (slack-lean spec, decisions 1-2) -------------------
// Replaces the old caption eyebrow at exactly the same trigger: exchange
// boundaries only (opensExchange), in BOTH the live and settled branches.

test("the shared speaker header renders name, meta and actions as one row", () => {
  const { container } = render(
    <SpeakerHeader name="speaker" meta="meta" actions={<button type="button">act</button>} />,
  );
  const header = container.firstElementChild as HTMLElement;
  expect([...header.children].map((child) => child.textContent)).toEqual(["speaker", "meta", "act"]);
  expect(within(header).getByRole("button", { name: "act" })).toBeTruthy();
});

test("the shared speaker header omits an empty meta slot instead of reserving its gap", () => {
  const { container } = render(<SpeakerHeader name="speaker" />);
  expect((container.firstElementChild as HTMLElement).children).toHaveLength(1);
});

test("exchange-opening agent message shows the speaker header: name, meta, and a decorative avatar", () => {
  renderMessage(
    <AgentMessageItem
      item={item({ text: "the reply", startedAt: STARTED_AT })}
      turn={turn}
      live={false}
      opensExchange
      agentLabel="k3"
    />,
  );
  const root = screen.getByTestId("agent-message-item");
  expect(root.dataset.opensExchange).toBe("true");
  expect(speakerHeader()).toMatchObject({ named: true, label: "k3", time: STARTED_ISO });
  expect(screen.getByTitle("Model · k3").textContent).toBe("k3");
  // The avatar is decorative - the header names the speaker in words, so
  // exposing the tile would announce the same fact twice.
  const avatar = within(root).getByTestId("speaker-avatar");
  expect(avatar.getAttribute("aria-hidden")).toBe("true");
});

test("the speaker header renders in the LIVE branch too - the eyebrow appeared in both, and the header keeps that parity", () => {
  renderMessage(
    <AgentMessageItem
      item={item({ pendingText: ["streaming"], startedAt: STARTED_AT })}
      turn={turn}
      live={true}
      opensExchange
      agentLabel="k3"
    />,
  );
  expect(speakerHeader()).toMatchObject({ named: true, label: "k3", time: STARTED_ISO });
  expect(screen.getByTestId("agent-message-stream").textContent?.trim()).toBe("streaming");
});

test("the speaker header survives the live-to-settled transition on the same instance", () => {
  const liveItem = item({ pendingText: ["Hi"], startedAt: STARTED_AT });
  const { rerender } = renderMessage(
    <AgentMessageItem item={liveItem} turn={turn} live={true} opensExchange agentLabel="k3" />,
  );
  expect(screen.getByTestId("agent-speaker-header")).toBeTruthy();
  rerender(
    <AgentMessageItem
      item={{ ...liveItem, text: "Hi", pendingText: undefined }}
      turn={{ ...turn, status: "completed" }}
      live={false}
      opensExchange
      agentLabel="k3"
    />,
  );
  expect(screen.queryByTestId("agent-message-stream")).toBeNull();
  expect(speakerHeader()).toMatchObject({ named: true, label: "k3", time: STARTED_ISO });
});

// Meta composition: "{label} · {time}", each part only when defined - never
// a dangling separator, and no meta element at all when both are absent.

test("meta with label only (no startedAt): just the label, no dangling separator", () => {
  renderMessage(<AgentMessageItem item={item({ text: "r" })} turn={turn} live={false} opensExchange agentLabel="k3" />);
  expect(speakerHeader()).toEqual({ named: true, label: "k3", time: null, onlyPart: true });
});

test("meta with time only (no agentLabel): just the time, no dangling separator", () => {
  renderMessage(
    <AgentMessageItem item={item({ text: "r", startedAt: STARTED_AT })} turn={turn} live={false} opensExchange />,
  );
  expect(speakerHeader()).toEqual({ named: true, label: null, time: STARTED_ISO, onlyPart: true });
});

test("meta with neither label nor time: no meta element at all, just the name", () => {
  renderMessage(<AgentMessageItem item={item({ text: "r" })} turn={turn} live={false} opensExchange />);
  const header = screen.getByTestId("agent-speaker-header");
  expect(speakerHeader()).toMatchObject({ named: true, label: null, time: null });
  // One child: the name span only - an empty meta span would still carry
  // the flex gap and reserve visual space.
  expect(header.children.length).toBe(1);
});

test("meta with an unparseable startedAt drops the time rather than guessing", () => {
  renderMessage(
    <AgentMessageItem
      item={item({ text: "r", startedAt: "not a timestamp" })}
      turn={turn}
      live={false}
      opensExchange
      agentLabel="k3"
    />,
  );
  expect(speakerHeader()).toEqual({ named: true, label: "k3", time: null, onlyPart: true });
});

test("continuations retain the agent mark without repeating the header or exchange marker", () => {
  renderMessage(
    <AgentMessageItem
      item={item({ text: "more work", startedAt: STARTED_AT })}
      turn={turn}
      live={false}
      agentLabel="k3"
    />,
  );
  const root = screen.getByTestId("agent-message-item");
  expect(root.dataset.opensExchange).toBeUndefined();
  expect(screen.queryByTestId("agent-speaker-header")).toBeNull();
  expect(screen.getByTestId("speaker-avatar")).toBeTruthy();
});

test("mid-exchange LIVE fragments render no header either - the trigger is opensExchange, not liveness", () => {
  renderMessage(<AgentMessageItem item={item({ pendingText: ["work"] })} turn={turn} live={true} agentLabel="k3" />);
  expect(screen.queryByTestId("agent-speaker-header")).toBeNull();
  expect(screen.getByTestId("speaker-avatar")).toBeTruthy();
});

// --- terminal (exchange-concluding) wash -----------------------------------
// Option B: the final agent prose concluding an exchange carries the neutral
// ink wash; every other fragment stays a flat document. Settled only: a live
// tail never closes, so the wash cannot flicker mid-stream.

test("a settled closer carries the terminal class on its bubble", () => {
  renderMessage(<AgentMessageItem item={item({ text: "done" })} turn={turn} live={false} closesExchange />);
  expect(screen.getByTestId("agent-bubble").className).toContain("terminal");
});

test("a settled non-closer carries no terminal class", () => {
  renderMessage(<AgentMessageItem item={item({ text: "more work" })} turn={turn} live={false} />);
  expect(screen.getByTestId("agent-bubble").className).not.toContain("terminal");
});

test("a live closer carries no terminal class - the wash is settled-only", () => {
  renderMessage(<AgentMessageItem item={item({ pendingText: ["almost"] })} turn={turn} live={true} closesExchange />);
  expect(screen.getByTestId("agent-bubble").className).not.toContain("terminal");
});

// --- agent prose is the transcript's hero (kata 7pa0) -----------------------
// jsdom computes no cascade (it structurally cannot see a token step up the
// ramp), so this reads the three stylesheets' own source instead - the same
// technique markdown.test.tsx/StreamingText.test.tsx already use for the
// --markdown-ink hook and the reduced-motion caret. The point isn't any one
// file in isolation: it's that all three agree, which is exactly what keeps
// a message from visibly resizing the instant it settles.

// The opener row's gap carries the same single-sourced --speaker-gap
// UserMessageItem.test.tsx documents (10px, declared once on .turn in
// turnblock.module.css). The (, 10px) fallback covers the "Intent" focused
// view (Session.tsx's focusedTranscript branch), which renders this item
// directly - never under .turn - so there is no ancestor to inherit the
// custom property from there (kata T9; Session.test.tsx's own "declared
// exactly once" test covers the source side of this contract).
// --- the chat bubble (2026-07-30-transcript-chat-bubbles-design.md) --------
// Every fragment bubbles: opener tailed toward the avatar, continuations
// fully rounded, the SAME wrapper live and settled.

test("every fragment renders its prose inside the bubble wrapper, live and settled", () => {
  const { rerender } = renderMessage(<AgentMessageItem item={item({ pendingText: ["x"] })} turn={turn} live={true} />);
  const liveBubble = screen.getByTestId("agent-bubble");
  expect(liveBubble.contains(screen.getByTestId("agent-message-stream"))).toBe(true);
  rerender(<AgentMessageItem item={item({ text: "x", pendingText: undefined })} turn={turn} live={false} />);
  const settledBubble = screen.getByTestId("agent-bubble");
  expect(settledBubble.textContent).toContain("x");
});

test("an opener bubble sits in the column under the speaker header; a continuation bubbles with its avatar and no header", () => {
  renderMessage(
    <AgentMessageItem item={item({ text: "the reply" })} turn={turn} live={false} opensExchange agentLabel="k3" />,
  );
  const root = screen.getByTestId("agent-message-item");
  const header = screen.getByTestId("agent-speaker-header");
  const bubble = screen.getByTestId("agent-bubble");
  expect(header.compareDocumentPosition(bubble) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(root.className).not.toBe(bubble.className);
});

test("a continuation fragment's bubble carries the uniform-radius continuation class", () => {
  renderMessage(<AgentMessageItem item={item({ text: "more work" })} turn={turn} live={false} agentLabel="k3" />);
  const bubble = screen.getByTestId("agent-bubble");
  expect(bubble.className).toContain("continuation");
  expect(screen.queryByTestId("agent-speaker-header")).toBeNull();
});

// The live path renders through the SAME Markdown widget as the settled
// path (Jesse, 2026-08-03: streaming messages are markdown-rendered too),
// so size/ink parity no longer needs two stylesheets agreeing on a hook -
// it is the same component. What the live branch adds is the caret: the
// design system's one reserved streaming cue, now attached to the stream
// wrapper instead of StreamingText's .live class. jsdom computes no
// cascade, so the caret contract is checked at the declaration level, the
// same technique StreamingText.test.tsx uses for its own caret.

for (const live of [false, true]) {
  test(`continuation message exposes its timestamp while live=${live}`, () => {
    const { container } = renderMessage(
      <AgentMessageItem
        item={item({ text: "reply", pendingText: ["reply"], startedAt: STARTED_AT })}
        turn={turn}
        live={live}
      />,
    );
    const time = container.querySelector("time");
    expect(time?.dateTime).toBe("2026-07-29T12:41:00.000Z");
    expect(time?.textContent).toBeTruthy();
    expect(time?.title).toBeTruthy();
  });
}

// Stamp placement (Jesse, 2026-09-08): a mid-exchange fragment's time is a
// margin note, not a caption line above the prose. It rides a .stamp wrapper
// AFTER the bubble in DOM order, so below the gutter breakpoint plain flow
// puts it under the content; above the breakpoint the stylesheet takes it
// out of flow into the right margin. The opener's header keeps its inline
// time - that one never added height.

test("a continuation's timestamp rides a stamp wrapper after the bubble", () => {
  renderMessage(<AgentMessageItem item={item({ text: "reply", startedAt: STARTED_AT })} turn={turn} live={false} />);
  const root = screen.getByTestId("agent-message-item");
  const stamp = root.querySelector("[class*='stamp']");
  if (!stamp) throw new Error("continuation is missing its stamp wrapper");
  expect(stamp.querySelector("time")?.getAttribute("datetime")).toBe(STARTED_ISO);
  const bubble = screen.getByTestId("agent-bubble");
  expect(bubble.compareDocumentPosition(stamp) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
});

test("a continuation with no startedAt renders no stamp wrapper at all", () => {
  renderMessage(<AgentMessageItem item={item({ text: "reply" })} turn={turn} live={false} />);
  expect(screen.getByTestId("agent-message-item").querySelector("[class*='stamp']")).toBeNull();
});

test("an exchange opener keeps its time inline in the speaker header - no stamp wrapper", () => {
  renderMessage(
    <AgentMessageItem item={item({ text: "r", startedAt: STARTED_AT })} turn={turn} live={false} opensExchange />,
  );
  const root = screen.getByTestId("agent-message-item");
  expect(root.querySelector("[class*='stamp']")).toBeNull();
  expect(speakerHeader()).toEqual({ named: true, label: null, time: STARTED_ISO, onlyPart: true });
});

// jsdom computes no cascade, so the stamp's layout contract is checked at
// the declaration level - but only its STRUCTURAL load-bearing edges (the
// same technique the caret tests above use, kept minimal per the PR 1041
// review: exact offsets, gaps, and alignment tokens are geometry the browser
// guards own, not behavior regexes should pin). The contract: in-flow on
// its own line by default, out of flow (no added height) only when the
// transcript list itself has room - a CONTAINER query, so a narrow dock
// split can never leave the flow and clip the stamp away - and .message as
// its containing block.
