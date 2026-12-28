import type { ItemModel, TurnModel } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { notificationWireItem } from "@evener/appwire-client/testing/notificationWireFixtures";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { lazy, StrictMode } from "react";
import { afterAll, afterEach, expect, test, vi } from "vitest";
import { registerPaneForTests } from "../../../../shell/paneRegistry";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { navigationStore } from "../../../../stores/navigation/store";
import { resetDisclosureStoreForTests } from "../../../../widgets/disclosure/disclosureStore";
import { ignoringTurn, itemRendererFor } from "../types";
import { SteeringItem } from "./SteeringItem";

afterEach(() => {
  cleanup();
  resetDisclosureStoreForTests();
  resetWorkspaceStoreForTests();
  navigationStore.setState({ resources: new Map() });
});

afterAll(
  registerPaneForTests({
    id: "session",
    title: () => "test session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  }),
);

const turn: TurnModel = { id: "turn_1", status: "completed", items: [] };

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "steering", text: "", ...overrides };
}

// The kind the divider's label names (its label span's data-kind), undefined
// when the label claims none.
function steeringKind(divider: HTMLElement = screen.getByTestId("steering-item")): string | undefined {
  return divider.querySelector<HTMLElement>(":scope > summary [data-kind]")?.dataset.kind;
}

test('self-registers under the wire\'s steering item type ("steering")', () => {
  expect(itemRendererFor("steering")).toBe(SteeringItem);
});

test("is memoized ignoring turn identity - a fresh turn object on every streaming delta must not re-render an unrelated settled steering row", () => {
  expect(SteeringItem.$$typeof).toBe(Symbol.for("react.memo"));
  expect((SteeringItem as unknown as { compare: unknown }).compare).toBe(ignoringTurn);
});

// --- source: "user" -> a normal user message, never the divider ------------
// Parity issue #24 (internal/appprojector/appwire_projection.go:588,
// internal/apptranscript/apptranscript.go:225-228): steering the human
// typed themselves is indistinguishable from a normal prompt.

test('source "user" renders as a normal user message bubble (the "You" tag) with Markdown, not the divider', () => {
  render(
    <SteeringItem
      item={item({ text: "focus on **the tests** in `parser.ts`", source: "user" })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("user-message-item").dataset.speaker).toBe("user");
  const bubble = screen.getByTestId("user-bubble");
  expect(bubble.querySelector("strong")?.textContent).toBe("the tests");
  expect(bubble.querySelector("code")?.textContent).toBe("parser.ts");
  expect(screen.queryByTestId("steering-item")).toBeNull();
});

test('source "user" steering with images renders the same gallery thumbnails a real user message would', () => {
  render(
    <SteeringItem
      item={item({ text: "look", source: "user", images: [{ src: "a" }, { src: "b" }] })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getAllByTestId("image-gallery-thumb")).toHaveLength(2);
});

// A user steer lands MID-turn, interrupting work already under way rather than
// starting new work, so it reuses the prompt's look without claiming the
// exchange boundary a prompt marks. Asserted here, at the branch SteeringItem
// actually takes, not only at UserMessageView's own opensExchange prop.
test('source "user" steering does NOT open an exchange - it interrupts one', () => {
  render(<SteeringItem item={item({ text: "actually, stop", source: "user" })} turn={turn} live={false} />);
  expect(screen.getByTestId("user-message-item").getAttribute("data-opens-exchange")).toBeNull();
});

test("a Manager steer opens the sending session on its own host without starting an exchange", async () => {
  const managerRef = "remote:manager-origin";
  render(
    <SteeringItem
      item={item({ text: "same input", source: "user", actor: { kind: "manager", managerRef } })}
      sessionRef="local:worker"
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("user-message-item").getAttribute("data-opens-exchange")).toBeNull();
  const sender = screen.getByRole("link", { name: new RegExp(managerRef) });
  await userEvent.setup().click(sender);
  expect(workspaceStore.getState().panes.map((pane) => pane.params)).toContainEqual({ ref: managerRef });
});

test("a user-sourced human-note steer renders the labeled divider, not a user bubble", () => {
  render(
    <SteeringItem
      item={item({ text: "human updated their whiteboard: hello", source: "user", steeringKind: "human-note" })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("steering-item")).toBeTruthy();
  expect(screen.queryByTestId("user-message-item")).toBeNull();
  expect(steeringKind()).toBe("human-note");
});

// --- daemon-sourced (no source, or any non-"user" source) -> quiet divider --

test("no source at all renders the collapsible steering divider, not a user bubble", () => {
  render(<SteeringItem item={item({ text: "<SYSTEM-REMINDER>nudge</SYSTEM-REMINDER>" })} turn={turn} live={false} />);
  expect(screen.getByTestId("steering-item")).toBeTruthy();
  expect(screen.queryByTestId("user-message-item")).toBeNull();
});

test("the divider is collapsed by default and expands to show the verbatim text", () => {
  render(<SteeringItem item={item({ text: "the raw steering body" })} turn={turn} live={false} />);
  const details = screen.getByTestId("steering-item") as HTMLDetailsElement;
  expect(details.open).toBe(false);
  fireEvent.click(details.querySelector("summary")!);
  expect(details.open).toBe(true);
  expect(details.textContent).toContain("the raw steering body");
});

// yt2q: the steering divider's open/closed state lives in the shared
// disclosureStore keyed by item.id, so expanding it survives a remount.
test("an expanded steering divider stays open across an unmount+remount with the same item id (store-backed)", () => {
  const steer = item({ id: "item_steer_remount", text: "the raw steering body" });
  const { unmount } = render(<SteeringItem item={steer} turn={turn} live={false} />);
  const details = screen.getByTestId("steering-item") as HTMLDetailsElement;
  expect(details.open).toBe(false);
  fireEvent.click(details.querySelector("summary")!);
  expect((screen.getByTestId("steering-item") as HTMLDetailsElement).open).toBe(true);

  unmount();
  render(<SteeringItem item={steer} turn={turn} live={false} />);
  expect((screen.getByTestId("steering-item") as HTMLDetailsElement).open).toBe(true);
});

test("the same steering item id has independent disclosure state in different sessions", () => {
  const shared = item({ id: "same_item", text: "the raw steering body" });
  render(
    <>
      <SteeringItem item={shared} turn={turn} live={false} sessionRef="session_a" />
      <SteeringItem item={shared} turn={turn} live={false} sessionRef="session_b" />
    </>,
  );

  const dividers = screen.getAllByTestId("steering-item") as HTMLDetailsElement[];
  expect(dividers).toHaveLength(2);
  expect(dividers[0]?.open).toBe(false);
  expect(dividers[1]?.open).toBe(false);

  fireEvent.click(dividers[0]!.querySelector("summary")!);
  expect(dividers[0]?.open).toBe(true);
  expect(dividers[1]?.open).toBe(false);
});

test("blank text with no source and no images renders nothing distinguishable", () => {
  const { container } = render(<SteeringItem item={item({ text: "" })} turn={turn} live={false} />);
  expect(container.firstChild).toBeNull();
});

test('a non-"user", non-empty source (defensive - only "user" is special-cased) still gets the divider treatment', () => {
  render(<SteeringItem item={item({ text: "daemon nudge", source: "system" })} turn={turn} live={false} />);
  expect(screen.getByTestId("steering-item")).toBeTruthy();
});

test("a daemon-sourced steering item with BOTH real text and images renders the text and drops the image count (documented limitation, matches legacy §8 - pinned so a future change is deliberate)", () => {
  render(
    <SteeringItem
      item={item({ text: "daemon nudge with a picture", images: [{ src: "a" }, { src: "b" }] })}
      turn={turn}
      live={false}
    />,
  );
  const el = screen.getByTestId("steering-item");
  fireEvent.click(el.querySelector("summary")!);
  expect(el.textContent).toContain("daemon nudge with a picture");
  expect(screen.queryByTestId("user-message-image-placeholder")).toBeNull();
  expect(el.textContent).not.toMatch(/\[\d+ images?\]/);
});

// --- the wire's steering kind labels the row, or claims nothing at all -----
// The daemon names what it injected (events.SteeringKind* on the Go side);
// the row shows that label instead of pattern-matching the message's prose.
// Absent a kind - a daemon predating the field, or a kind with no entry in
// the shared kind labels - the row claims nothing: a bare "System steered" with no
// colon, since a colon promises a value.

test("labels a steer from its wire kind", () => {
  render(
    <SteeringItem
      item={item({ text: "You have completed all tasks", steeringKind: "tasks-done" })}
      turn={turn}
      live={false}
    />,
  );
  expect(steeringKind()).toBe("tasks-done");
  expect(screen.getByTestId("steering-glyph")).toBeTruthy();
});

test("labels provider-failure steering from the wire kind", () => {
  render(
    <SteeringItem
      item={item({ text: "The provider stopped responding", steeringKind: "provider-failure" })}
      turn={turn}
      live={false}
    />,
  );
  expect(steeringKind()).toBe("provider-failure");
});

test("labels an interrupted salvage draft from the wire kind", () => {
  render(
    <SteeringItem
      item={item({
        text: "This response was interrupted; the content above was produced before the interruption and was not delivered.",
        steeringKind: "interrupted-salvage",
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(steeringKind()).toBe("interrupted-salvage");
});

// No kind means the daemon did not say. A colon promises a value.
test("claims nothing when the wire carries no kind", () => {
  render(<SteeringItem item={item({ text: "unclassifiable" })} turn={turn} live={false} />);
  expect(steeringKind()).toBeUndefined();
});

// The OTHER half of "no colon": a kind the wire DID send, but this UI has no
// label for - a daemon newer than this UI (steeringLabel, @evener/appwire-client), or -
// live today - a "notification" kind whose markup fails to parse and falls
// through to the divider path instead of a card. Absent and unmapped must
// both render bare; only one of the two was pinned before this test.
test("claims nothing when the wire kind is unmapped, not just when it's absent", () => {
  render(<SteeringItem item={item({ text: "x", steeringKind: "agent-message" })} turn={turn} live={false} />);
  const divider = screen.getByTestId("steering-item");
  expect(steeringKind(divider)).toBeUndefined();
  expect(divider.querySelector("summary")?.textContent).not.toContain("agent-message");
});

// The prose that used to drive classification must no longer do so.
test("does not infer a kind from the text", () => {
  render(
    <SteeringItem item={item({ text: "You have completed all tasks on your task list." })} turn={turn} live={false} />,
  );
  expect(steeringKind()).toBeUndefined();
});

// current-task/task-list: the tasks panel + task-update card already own
// this surface (parity-m4 §8:209-217), so these kinds render nothing here.
test.each([["current-task"], ["task-list"]])("suppresses %s - the tasks panel owns that surface", (kind) => {
  const { container } = render(
    <SteeringItem item={item({ text: "x", steeringKind: kind })} turn={turn} live={false} />,
  );
  expect(container.firstChild).toBeNull();
});

// task-inactive is a labeled kind (STEERING_KIND_LABELS), NOT a suppressed
// one - only current-task/task-list are in SUPPRESSED, so the other task
// reminders render with their label.
test("a task-inactive kind renders labeled, not suppressed", () => {
  render(<SteeringItem item={item({ text: "x", steeringKind: "task-inactive" })} turn={turn} live={false} />);
  expect(steeringKind()).toBe("task-inactive");
});

// Ordering pin: the source==="user" check must run BEFORE the SUPPRESSED
// check, so a user-sourced message is never silently dropped just because
// its (irrelevant, human-typed) steeringKind happens to collide with a
// suppressed daemon kind. Unreachable today - every user-sourced enqueue
// site passes an empty kind - but the ordering is load-bearing the moment
// that changes, and nothing else in this file pins the ordering itself.
test('source "user" is checked before suppression - a user-sourced steer is never dropped by a colliding kind', () => {
  render(
    <SteeringItem
      item={item({ text: "focus on the tests", source: "user", steeringKind: "current-task" })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("user-message-item")).toBeTruthy();
  expect(screen.queryByTestId("steering-item")).toBeNull();
});

// --- card routing stays content-driven, independent of the kind ------------
// The trigger is <job-notification> markup, or the fixed "Observer callback:\n"
// header - structured payloads that can't false-positive the way a prose
// pattern like /completed all tasks/ could - so a card renders whether or not
// the steer carries a kind at all (contracts §17).

const JOB_NOTIFICATION_STEERING = `<job-notification job_id="job_7" event="completed" job_type="delegate" status="completed" reason="" output_bytes="9" transcript_ref="local:ref_x">
Job job_7 completed.
excerpt:
finished the lane
</job-notification>`;

// The openable shape: a delegate notification is the one block kind whose
// transcript_ref, when present, names a child session thread, so it is the
// one that carries the head's Open control. The live producer stamps
// delegate_id only (delegate_delivery.go / delegate_runtime.go); the parser
// keeps transcript_ref for durable-transcript fidelity, and this fixture
// exercises that contract shape.
const DELEGATE_NOTIFICATION_STEERING = `<delegate-notification delegate_id="dlg_7" event="completed" status="completed" transcript_ref="local:ref_x">
Delegate dlg_7 completed.
</delegate-notification>`;

test("delegate-notification renders a Delegate card distinct from a shell Job card", () => {
  const text = `${DELEGATE_NOTIFICATION_STEERING}
<job-notification job_id="job_shell" event="completed" job_type="shell" status="completed" transcript_ref="job:job_shell">
Job job_shell completed.
</job-notification>`;

  render(<SteeringItem item={item({ text, steeringKind: "notification" })} turn={turn} live={false} />);
  const cards = screen.getAllByTestId("notification-card");
  expect(cards.map((card) => [card.dataset.type, card.dataset.outcome])).toEqual([
    ["delegate", "completed"],
    ["job", "completed"],
  ]);
});

// The daemon's own frames (agent/testdata/notificationwire): a subagent's
// report carries its result as TerminalPacket JSON, never the attribute shape
// above, and the card must say who reported and what.
test("a subagent's recorded report renders its name and message, never the raw packet", () => {
  render(
    <SteeringItem item={item({ text: notificationWireItem("delegate-reported").text })} turn={turn} live={false} />,
  );
  const card = screen.getByTestId("notification-card");
  expect([card.dataset.type, card.dataset.outcome, card.dataset.update]).toEqual(["delegate", "completed", undefined]);
  expect(card.textContent).toContain("Fix race in tree settle");
  // The report renders as the message bubble, and the packet's JSON never
  // reaches the card.
  expect(screen.getByTestId("notification-message").textContent).toContain(
    "Done: the settle pass now waits for the drain.",
  );
  expect(card.textContent).not.toContain('"kind"');
});

test("a subagent's recorded update renders as an update with its message, never as a report", () => {
  render(<SteeringItem item={item({ text: notificationWireItem("delegate-update").text })} turn={turn} live={false} />);
  const card = screen.getByTestId("notification-card");
  expect([card.dataset.type, card.dataset.outcome, card.dataset.update]).toEqual(["delegate", undefined, "true"]);
  expect(card.textContent).toContain("Fix race in tree settle");
  expect(screen.getByTestId("notification-message").textContent).toContain("Which table holds the drain cursor");
});

// A failure whose whole error is one line IS its head's ending, so the row
// renders as a static line: the cause on the head, no report body to expand.
test("a subagent's recorded one-line failure says its cause on the head and renders no report body", () => {
  render(
    <SteeringItem
      item={item({ text: notificationWireItem("delegate-failed-unnamed").text })}
      turn={turn}
      live={false}
    />,
  );
  const card = screen.getByTestId("notification-card");
  expect([card.dataset.type, card.dataset.outcome]).toEqual(["delegate", "failed"]);
  expect(card.textContent).toContain("go test exited 1 three times");
  expect(card.closest("details")).toBeNull();
  expect(screen.queryByTestId("notification-message")).toBeNull();
});

test("a job-notification steer renders a notification card (not a steering divider)", () => {
  render(<SteeringItem item={item({ text: JOB_NOTIFICATION_STEERING })} turn={turn} live={false} />);
  expect(screen.getByTestId("notification-card")).toBeTruthy();
  expect(screen.queryByTestId("steering-item")).toBeNull();
  expect(screen.getByTestId("notification-card").dataset.type).toBe("job");
});

test("a job-notification steer expands the notification before asserting card body content", () => {
  render(<SteeringItem item={item({ text: JOB_NOTIFICATION_STEERING })} turn={turn} live={false} />);
  // At activity level the card auto-expands (expandByDefault=true).
  expect(screen.getByTestId("notification-card-root")).toBeTruthy();
  expect(screen.getByTestId("notification-card").dataset.type).toBe("job");
});

test("a completed shell job renders its ANSI excerpt as styled text instead of escape fragments", () => {
  const text = `<job-notification job_id="job_shell" event="completed" job_type="shell" status="completed" reason="exit_zero" output_bytes="80" exit_code="0">
Job job_shell completed.
excerpt:
\u001b[2m Test Files \u001b[22m \u001b[1m\u001b[31m1 failed\u001b[39m\u001b[22m\u001b[2m | \u001b[1m\u001b[32m283 passed\u001b[39m\u001b[22m
</job-notification>`;
  render(<SteeringItem item={item({ text })} turn={turn} live={false} />);

  // At activity level the card auto-expands (expandByDefault=true).

  const excerpt = screen.getByTestId("notification-field-excerpt");
  expect(excerpt.textContent).toBe(" Test Files  1 failed | 283 passed");
  expect(screen.getByText("1 failed").closest('[data-ansi-fg="red"]')).toBeTruthy();
  expect(screen.getByText("283 passed").closest('[data-ansi-fg="green"]')).toBeTruthy();
  expect(excerpt.querySelector("[data-ansi-dim]")?.textContent).toBe(" Test Files ");
});

// --- kata cq7j: the bounded primary shell excerpt must be tail-directional -
// the newest (most useful) retained output visible, the oldest elided - and
// must never cut inside an SGR escape sequence. NotificationCard's
// EXCERPT_PREVIEW is 500; this constructs retained shell output long enough
// to force truncation, with an EARLY_TAIL sentinel near the start (must be
// elided) and a FINAL_RESULT sentinel at the end (must stay visible), and an
// SGR "turn red" sequence positioned so the naive `decoded.slice(0, 500)`
// head-cut - and even a naive tail-cut - would land inside the escape bytes
// themselves (mirrors shellTool.test.tsx's "a live shell tail never starts
// inside an ANSI sequence", scaled to the notification card's smaller
// preview budget).
test("a completed shell job's primary excerpt shows the final retained output, not the oldest, and never cuts inside an SGR sequence", () => {
  const EARLY_TAIL = "EARLY_TAIL_MARKER";
  const FINAL_RESULT = "FINAL_RESULT_MARKER";
  const prefix = EARLY_TAIL + "e".repeat(50 - EARLY_TAIL.length); // exactly 50 chars
  const colorOn = "[31m"; // 5 chars; the kept tail starts 2 chars into this
  const suffixFiller = "x".repeat(497 - FINAL_RESULT.length);
  const decoded = prefix + colorOn + suffixFiller + FINAL_RESULT; // 552 chars total, 52 over the 500 budget

  const text = `<job-notification job_id="job_tail" event="completed" job_type="shell" status="completed" reason="exit_zero" output_bytes="552" exit_code="0">
Job job_tail completed.
excerpt:
${decoded}
</job-notification>`;
  render(<SteeringItem item={item({ text })} turn={turn} live={false} />);
  // At activity level the card auto-expands (expandByDefault=true).

  const excerpt = screen.getByTestId("notification-field-excerpt");
  // Explicit truncation affordance, final content visible, older content
  // elided, and the reconstructed style spans exactly the kept text - no
  // leaked "31m" or "[31m" fragment from the cut escape sequence.
  expect(excerpt.textContent).toBe(`…${suffixFiller}${FINAL_RESULT}`);
  expect(excerpt.textContent).not.toContain(EARLY_TAIL);
  expect(excerpt.querySelector('[data-ansi-fg="red"]')?.textContent).toBe(`${suffixFiller}${FINAL_RESULT}`);
});

// --- kata 9cnq: communicate-envelope parsing must be gated on job_type, not
// detected from JSON shape. A shell job's stdout is literal output; it must
// render literally even when it coincidentally parses as JSON with the same
// message/data keys a delegate's communicate envelope uses. -----------------

test("a completed shell job whose stdout happens to be JSON renders the literal JSON, not a communicate card", () => {
  const text = `<job-notification job_id="job_shell" event="completed" job_type="shell" status="completed" reason="exit_zero" output_bytes="80" exit_code="0">
Job job_shell completed.
excerpt:
{"message":"**literal shell output**","data":{"status":"ok","concerns":["from stdout"]}}
</job-notification>`;
  render(<SteeringItem item={item({ text })} turn={turn} live={false} />);
  // At activity level the card auto-expands (expandByDefault=true).

  const root = screen.getByTestId("notification-card-root");
  // The raw JSON text is reader-visible verbatim (not consumed as an envelope).
  expect(root.textContent).toContain('{"message":"**literal shell output**"');
  // Markdown is not activated: "**literal shell output**" stays literal text,
  // never a <strong> element.
  expect(root.querySelector("strong")).toBeNull();
  // The coincidental data.concerns array is not promoted to the card's
  // concerns line.
  expect(root.textContent).not.toContain("Concerns:");
  // A clean exit with no promoted concerns reads as success, not warning.
  expect(screen.getByTestId("notification-card").getAttribute("data-tone")).toBe("success");
});

// Companion coverage for the same kata: the communicate-envelope gate must
// not disturb the unrelated ANSI excerpt path for ordinary (non-JSON) shell
// output - the fix is a job_type gate, not a change to excerpt rendering.
test("a shell excerpt that merely starts with '{' still renders through the ANSI path when it is not valid JSON", () => {
  const text = `<job-notification job_id="job_shell2" event="completed" job_type="shell" status="completed" reason="exit_zero" output_bytes="20" exit_code="0">
Job job_shell2 completed.
excerpt:
{not json} [31mFAIL[39m
</job-notification>`;
  render(<SteeringItem item={item({ text })} turn={turn} live={false} />);
  // At activity level the card auto-expands (expandByDefault=true).

  expect(screen.getByText("FAIL").closest('[data-ansi-fg="red"]')).toBeTruthy();
});

test("a notification restores its owning session to main before opening the child beside it", async () => {
  const key = { kind: "location", ref: "local:owner" } as const;
  const resources = new Map(navigationStore.getState().resources);
  resources.set(keyID(key), {
    key,
    data: {
      generation_id: "generation_test",
      revision: 1,
      ref: "local:owner",
      top_level_ref: "local:owner",
      top_level: true,
    },
    loadedRevision: 1,
    targetRevision: null,
    forceToken: 0,
    etag: "etag",
    loading: false,
    stale: false,
    error: null,
    generationID: "generation_test",
  });
  navigationStore.setState({ resources });
  workspaceStore.getState().openPane("session", { ref: "local:unrelated" });
  const user = userEvent.setup();
  render(
    <SteeringItem
      item={item({ text: DELEGATE_NOTIFICATION_STEERING })}
      turn={turn}
      live={false}
      sessionRef="local:owner"
    />,
  );

  await user.click(screen.getByRole("button", { name: "Open subagent" }));

  const panes = workspaceStore.getState().panes;
  const owner = panes.find(
    (pane) => pane.type === "session" && pane.params && (pane.params as { ref?: string }).ref === "local:owner",
  );
  const child = panes.find(
    (pane) => pane.type === "session" && (pane.params as { ref?: string }).ref === "local:ref_x",
  );
  expect(owner?.slot).toBe("main");
  expect(owner?.params).toEqual({ ref: "local:owner" });
  expect(
    panes.some((pane) => pane.type === "session" && (pane.params as { ref?: string }).ref === "local:unrelated"),
  ).toBe(false);
  expect(child?.slot).toBe("secondary");
  expect(child?.params).toEqual({ ref: "local:ref_x" });
});

test("a notification card always keeps the verbatim block inspectable in a raw disclosure", () => {
  render(<SteeringItem item={item({ text: JOB_NOTIFICATION_STEERING })} turn={turn} live={false} />);
  // At activity level the card auto-expands (expandByDefault=true).
  expect(screen.getByTestId("notification-raw").textContent).toContain("job_7");
});

test("two job-notification blocks in one steer render two distinct cards", () => {
  const two = `${JOB_NOTIFICATION_STEERING}\n<job-notification job_id="job_8" event="failed" job_type="shell" status="failed" reason="bad" output_bytes="1" exit_code="3">
Job job_8 failed.
</job-notification>`;
  render(<SteeringItem item={item({ text: two })} turn={turn} live={false} />);
  expect(screen.getAllByTestId("notification-card")).toHaveLength(2);
});

test("routes a notification kind to a card", () => {
  const text = '<job-notification job_id="j1" status="completed">done\nexcerpt:\nall good</job-notification>';
  render(<SteeringItem item={item({ text, steeringKind: "notification" })} turn={turn} live={false} />);
  expect(screen.getByTestId("notification-card")).toBeTruthy();
});

test("a mixed notification steer keeps its wire-kind label on the leftover divider", () => {
  render(
    <SteeringItem
      item={item({ text: `${JOB_NOTIFICATION_STEERING}\ntrailing steering prose`, steeringKind: "tasks-done" })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("notification-card")).toBeTruthy();
  expect(steeringKind()).toBe("tasks-done");
  const kindLabel = screen.getByTestId("steering-item").querySelector("summary")?.textContent;
  fireEvent.click(screen.getByTestId("steering-item").querySelector("summary")!);
  expect(screen.getByText("trailing steering prose")).toBeTruthy();
  cleanup();
  // The same leftover prose without the wire kind labels differently, so the
  // kind is what named the divider.
  render(
    <SteeringItem
      item={item({ text: `${JOB_NOTIFICATION_STEERING}\ntrailing steering prose` })}
      turn={turn}
      live={false}
    />,
  );
  expect(steeringKind()).toBeUndefined();
  expect(screen.getByTestId("steering-item").querySelector("summary")?.textContent).not.toBe(kindLabel);
});

// issue #48: text between two notification blocks used to be stripped out
// and re-merged into a single divider rendered AFTER both cards, so
// "middle steering text" (written between the two blocks) rendered below
// both instead of between them. Fragments must render in source order.
test("text between two notification blocks renders as its own divider, positioned between the two cards (issue #48)", () => {
  const secondBlock = `<job-notification job_id="job_8" event="failed" job_type="shell" status="failed" reason="bad" output_bytes="1" exit_code="3">
Job job_8 failed.
</job-notification>`;
  const text = `${JOB_NOTIFICATION_STEERING}\n\nmiddle steering text\n\n${secondBlock}`;
  const { container } = render(<SteeringItem item={item({ text })} turn={turn} live={false} />);

  const nodes = Array.from(
    container.querySelectorAll('[data-testid="notification-card"], [data-testid="steering-item"]'),
  );
  expect(nodes.map((n) => n.getAttribute("data-testid"))).toEqual([
    "notification-card",
    "steering-item",
    "notification-card",
  ]);
  fireEvent.click(nodes[1]!.querySelector("summary")!);
  expect(nodes[1]?.textContent).toContain("middle steering text");
});

// The card's trigger is <job-notification> markup, not the kind: structured
// markup cannot false-positive the way a prose pattern can, so a pre-Kind
// transcript still gets its card.
test("a pre-Kind steer carrying a job-notification block still renders a card", () => {
  const text = '<job-notification job_id="j1" status="completed">done\nexcerpt:\nall good</job-notification>';
  render(<SteeringItem item={item({ text })} turn={turn} live={false} />);
  expect(screen.getByTestId("notification-card")).toBeTruthy();
});

// Pins the same guarantee for the OTHER structured trigger: a review of an
// earlier task raised a concern that deleting the prose classifier would
// silently kill the observer-callback card too. It does not -
// parseObserverCallback keys off the fixed "Observer callback:\n" header, not
// a kind - but that must be pinned, not left resting on an argument.
test("an observer callback with no steeringKind still renders its notification card", () => {
  render(
    <SteeringItem
      item={item({ text: "Observer callback:\nmessage: the sidecar noticed the build broke" })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("notification-card")).toBeTruthy();
  expect(screen.queryByTestId("steering-item")).toBeNull();
});

// --- structure: glyph leading, chevron trailing, one ink for the row -------

test("the diamond leads the summary, then the label, then the Disclosure's own chevron", () => {
  render(<SteeringItem item={item({ text: "x", steeringKind: "loop-detected" })} turn={turn} live={false} />);
  const summary = screen.getByTestId("steering-item").querySelector("summary");
  const kids = Array.from(summary?.firstElementChild?.children ?? []);
  expect(kids[0]?.getAttribute("data-testid")).toBe("steering-rail-icon");
  expect(kids[0]?.querySelector('[data-testid="steering-glyph"]')).not.toBeNull();
  expect(kids[1]?.querySelector("svg")).toBeNull();
  expect(kids[1]?.textContent).not.toBe("");
  const chevron = kids[kids.length - 1];
  expect(chevron?.getAttribute("aria-hidden")).toBe("true");
  expect(chevron?.querySelector("svg")).not.toBeNull();
  expect(screen.queryByTestId("steering-chevron")).toBeNull();
});

test("a collapsed divider keeps its steered text out of the document until opened", () => {
  render(<SteeringItem item={item({ text: "the steered note" })} turn={turn} live={false} />);
  expect(screen.queryByText("the steered note")).toBeNull();
  fireEvent.click(screen.getByTestId("steering-item").querySelector("summary")!);
  expect(screen.getByText("the steered note")).toBeTruthy();
});

test("the body opens with the SYSTEM-REMINDER wrapper stripped", () => {
  render(
    <SteeringItem
      item={item({ text: "<SYSTEM-REMINDER>the note</SYSTEM-REMINDER>", steeringKind: "hook-context" })}
      turn={turn}
      live={false}
    />,
  );
  fireEvent.click(screen.getByTestId("steering-item").querySelector("summary")!);
  expect(screen.getByText("the note")).toBeTruthy();
});

// --- kata (rail nav React invariant): two notifications with byte-identical
// rawText must not collide as React keys ----------------------------------
//
// A generic watch-timeout notification (job_id="" - the daemon never
// assigned one, since a watch poller isn't itself a job) carries no field
// that distinguishes one occurrence from the next: same event, same status,
// same canned "Watch event triggered" body. Two of them landing in one
// steer's text (a poller firing twice before its own turn settles) produce
// two ParsedNotification objects whose `rawText` - the verbatim block - is
// character-for-character identical. Keying NotificationCard by `n.rawText`
// (the bug) collides on that, which React downgrades to "Encountered two
// children with the same key" on mount and, on the following update (an
// in-place streamed edit to `item`, the real-world trigger - reducer.ts
// replaces the item object on every delta), corrupts the reconciler's
// fiber-flags bookkeeping badly enough to also trip React's internal
// "Expected static flag was missing" sanity check (ReactFiberHooks'
// finishRenderingHooks, which compares the previous commit's fiber.flags
// against this render's whenever `current !== null`, i.e. on any update,
// not the first mount - hence the second render below, not just the first).
const DUPLICATE_WATCH_NOTIFICATION = `<job-notification job_id="" event="watch" job_type="watch" status="watch" reason="event: JOB_FINISHED" output_bytes="0">
Watch event triggered: event: JOB_FINISHED.
</job-notification>`;

test("two byte-identical job-notification blocks in one steer render two distinct cards, not one key collision", () => {
  const errors: unknown[][] = [];
  const spy = vi.spyOn(console, "error").mockImplementation((...args: unknown[]) => {
    errors.push(args);
  });
  try {
    const first = item({ id: "item_dup_watch", text: DUPLICATE_WATCH_NOTIFICATION });
    const { rerender } = render(
      <StrictMode>
        <SteeringItem item={first} turn={turn} live={true} />
      </StrictMode>,
    );

    // The real-world trigger: a streamed delta rebuilds `item` (reducer.ts's
    // immutable-update discipline - see ignoringTurn's own comment above) as
    // a SECOND identical notification arrives, still under the same item id.
    // This is the update pass (`current !== null`) that exposes the fiber
    // mismatch - the bug shipped exactly this shape, not the first mount.
    const second = item({
      id: "item_dup_watch",
      text: `${DUPLICATE_WATCH_NOTIFICATION}\n${DUPLICATE_WATCH_NOTIFICATION}`,
    });
    rerender(
      <StrictMode>
        <SteeringItem item={second} turn={turn} live={true} />
      </StrictMode>,
    );
    const third = item({ id: "item_dup_watch", text: DUPLICATE_WATCH_NOTIFICATION });
    rerender(
      <StrictMode>
        <SteeringItem item={third} turn={turn} live={true} />
      </StrictMode>,
    );
    rerender(
      <StrictMode>
        <SteeringItem item={second} turn={turn} live={true} />
      </StrictMode>,
    );

    expect(screen.getAllByTestId("notification-card")).toHaveLength(2);

    const messages = errors.map((args) => String(args[0]));
    expect(messages.some((m) => m.includes("two children with the same key"))).toBe(false);
    expect(messages.some((m) => m.includes("Expected static flag was missing"))).toBe(false);
  } finally {
    spy.mockRestore();
  }
});

test.each([
  ["local:me", "local:sender"],
  ["remote:me", "remote:sender"],
])("a message to %s from another session shows its sender and text, and opens %s", async (sessionRef, sender) => {
  workspaceStore.setState({
    panes: [{ id: "main", type: "session", params: { ref: sessionRef }, slot: "main" }],
    focusedPaneId: "main",
  });
  const text =
    '<agent-peer-message from="local:sender" name="Reader rows" project="evener">\nTouching it?\n</agent-peer-message>';
  render(
    <SteeringItem
      item={item({ text, source: "peer", steeringKind: "session-message" })}
      turn={turn}
      sessionRef={sessionRef}
      live={false}
    />,
  );
  const card = screen.getByTestId("notification-card");
  expect(card.dataset.type).toBe("session");
  expect(card.textContent).toContain("Reader rows");
  expect(screen.getByTestId("notification-message").textContent).toContain("Touching it?");
  await userEvent.setup().click(card.querySelector<HTMLElement>(":scope > span button") as HTMLElement);
  expect(workspaceStore.getState().panes.map((pane) => pane.params)).toContainEqual({ ref: sender });
});
