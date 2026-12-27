import type { ActivityJob, ActivityTree, Thread, ThreadReadResponse } from "@evener/appwire-client";
import { buildEntityView, type EntityView, hydrateThread } from "@evener/appwire-client";
import { askUserArgs } from "@evener/appwire-client/testing/askUserFixtures";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { IDBFactory } from "fake-indexeddb";
import { beforeEach, describe, expect, onTestFinished, test, vi } from "vitest";
import { appliedReceipt } from "../../../../mutationReceiptTestUtils";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { resetConnectionStoreForTests } from "../../../../stores/connection";
import {
  putThreadModel,
  readMutationPersistence,
  resetThreadsStoreForTests,
  subscribeMutationPersistence,
  threadsStore,
} from "../../../../stores/threads";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES } from "../../../../threadTestUtils";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import "../../../doc";
import { resetComposerFocusStoreForTests, useComposerFocusRequest } from "../composerFocus";
import { flushPendingTurnsProjectionForTests } from "../queue/testing/flushPendingTurnsProjection";
import { AskDock, AskDockAnnouncements } from "./AskDock";
import { askDockStore, resetAskDockStoreForTests } from "./askDockStore";
import { ackAskUserCall, ONE_QUESTION } from "./askDockTestUtils";

// --- fixtures (mirrors askDockStore.test.ts's own harness) ---------------

function testThread(ref: string): Thread {
  return {
    id: `thr_${ref}`,
    sessionId: `sess_${ref}`,
    preview: "test",
    ephemeral: false,
    modelProvider: "anthropic/claude-sonnet-4-5",
    createdAt: 1000,
    updatedAt: 1000,
    status: { type: "idle" },
    cwd: "/tmp/project",
    cliVersion: "1.0.0",
    source: "evener",
    evener: { ref, capabilities: CAPABILITIES, queue: { revision: 0 } },
  };
}

function readResponse(ref: string): ThreadReadResponse {
  return {
    thread: testThread(ref),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 0 },
  };
}

// The footer's answered-of-total count.
function answeredCount(): { answered: string | undefined; total: string | undefined } {
  const count = screen.getByTestId("ask-dock-count");
  return { answered: count.dataset.answered, total: count.dataset.total };
}

// The answered-of-total count the live region last announced.
function announcedCount(): { answered: string | undefined; total: string | undefined } {
  const region = screen.getByTestId("ask-dock-announcements");
  return { answered: region.dataset.answered, total: region.dataset.total };
}

// The live region announces a "prompt" when a pending set activates and
// "progress" when the answered count moves.
function expectAnnouncement(kind: "prompt" | "progress"): void {
  const region = screen.getByTestId("ask-dock-announcements");
  expect(region.dataset.kind).toBe(kind);
  expect(region.textContent).not.toBe("");
}

function nextMutationPersistence(targetRef: string): Promise<void> {
  return new Promise((resolve) => {
    const unsubscribe = subscribeMutationPersistence((targetRefs) => {
      if (!targetRefs.includes(targetRef)) return;
      unsubscribe();
      resolve();
    });
    onTestFinished(unsubscribe);
  });
}

function startTurn(fake: FakeClient, ref: string, turnId: string): void {
  fake.emitNotification({
    method: "history/updated",
    params: {
      threadId: `thr_${ref}`,
      ref: "ref-1",
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      turns: [{ id: turnId, status: "inProgress", itemsView: "" }],
    },
  });
}

async function hydrateWithOneAsk(fake: FakeClient, ref = "ref_a"): Promise<void> {
  fake.on("thread/read", () => readResponse(ref));
  await threadsStore.getState().ensureThread(ref);
  startTurn(fake, ref, "turn_1");
  ackAskUserCall(fake, ref, "turn_1", "item_1", "call_1");
}

beforeEach(() => {
  globalThis.indexedDB = new IDBFactory();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetAskDockStoreForTests();
  resetComposerFocusStoreForTests();
  resetWorkspaceStoreForTests();
});

test("renders nothing when there is no pending ask for this ref", async () => {
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");

  const { container } = render(<AskDock ref="ref_a" />);
  expect(container.firstChild).toBeNull();
});

// Touch target (UX fix): the tab strip's own buttons are dense (kata 99yf's
// question-switcher), so a coarse pointer (phone/tablet touch) needs the
// platform's 44px tap floor - the same --tap-min button.module.css's own
// phone block already applies to Button, mirrored here via the (pointer:
// coarse) media feature since this is a plain <button>, not that widget.
// The dock is the transcript's trailing virtual row now (Session.tsx passes
// it as TranscriptBody's trailingRow): it must size to its content so the
// list's measureElement can measure it - a max-height or overflow of its own
// would clip the batch behind an internal scrollbar and lie to the
// measurement, and any flex-basis sizing belongs to a footer slot it no
// longer occupies. It centers on the transcript's --session-measure reading measure
// (turnblock.module.css's --session-measure).
test("renders the pending question in a neutral outlined frame once acked", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);

  render(<AskDock ref="ref_a" />);

  expect(screen.getByText("Deploy?")).toBeTruthy();
  expect(screen.getByText("Ship now?")).toBeTruthy();
  expect(document.querySelector("[data-ask-batch]")?.className).toContain("outlined");
});

test("a question acked after the dock is already mounted appears without remounting the whole dock", async () => {
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");
  render(<AskDock ref="ref_a" />);
  expect(screen.queryByText("Deploy?")).toBeNull();

  await act(async () => {
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");
  });

  expect(screen.getByText("Deploy?")).toBeTruthy();
});

test("shows an N of M answered footer count that updates as questions are answered", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const twoQuestions = [
    { header: "First", question: "q1", options: [{ label: "a", description: "b" }] },
    { header: "Second", question: "q2", options: [{ label: "c", description: "d" }] },
  ];
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");
  startTurn(fake, "ref_a", "turn_1");
  ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1", twoQuestions);

  render(<AskDock ref="ref_a" />);

  expect(answeredCount()).toEqual({ answered: "0", total: "2" });
  await user.click(screen.getByRole("radio", { name: "a" }));
  expect(answeredCount()).toEqual({ answered: "1", total: "2" });
});

test("Send is enabled even with nothing answered - an unresolved question composes as skip", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  render(<AskDock ref="ref_a" />);

  const sendBtn = screen.getByRole("button", { name: /send answers/i });
  expect(sendBtn).not.toHaveProperty("disabled", true);
});

test("clicking Send composes and submits through the plain send() path, then the settled batch disappears", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  const persisted = nextMutationPersistence("ref_a");
  const sendBatch = vi.spyOn(askDockStore, "sendBatch");
  try {
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /send answers/i }));
      await persisted;

      const [record] = (await readMutationPersistence("ref_a")).outbox;
      expect(record?.payload).toMatchObject({
        ref: "ref_a",
        input: [{ type: "text", text: "[answers]\n1. [Deploy?] → skipped (no answer)" }],
      });
      // Persistence is announced before sendBatch removes the submitted batch.
      // Observe the click's real completion, without issuing another send.
      const result = sendBatch.mock.results[0];
      if (result?.type !== "return") throw new Error("Send did not return a batch submission");
      await result.value;
    });
  } finally {
    sendBatch.mockRestore();
  }
  await waitFor(() => expect(askDockStore.getState().byRef.get("ref_a")?.batches ?? []).toEqual([]));
  expect(screen.queryByText("Deploy?")).toBeNull();
});

// Escape is a documented NO-OP on the ask dock, not a missing feature:
// parity-m5-composer.md:120 ("the dock is the one canonical response surface
// and there is no alternate 'collapse' state to escape to") and
// contracts-composer-queue-pending.md's test-ask-card.js row both record it
// as deliberate. AskDock installs no Escape handler at all - this test and
// the one at the end of this file pin the no-op so it stays deliberate.
test("Escape does not dismiss the dock or clear any in-progress selection", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("radio", { name: "Yes" }));
  await user.keyboard("{Escape}");

  expect(screen.getByText("Deploy?")).toBeTruthy();
  expect(screen.getByRole("radio", { name: "Yes" })).toHaveProperty("checked", true);
});

test("auto-focuses the first answer control when the dock first activates", async () => {
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");
  render(<AskDock ref="ref_a" />);

  await act(async () => {
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");
  });

  expect(document.activeElement).toBe(screen.getByRole("radio", { name: "Yes" }));
});

test("does not steal focus from an in-progress answer when a later ask_user call adds more questions", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  render(<AskDock ref="ref_a" />);
  await user.click(screen.getByRole("radio", { name: /something else/i }));
  const freeInput = screen.getByPlaceholderText(/type your answer/i);
  await user.type(freeInput, "partial");
  expect(document.activeElement).toBe(freeInput);

  await act(async () => {
    ackAskUserCall(fake, "ref_a", "turn_1", "item_2", "call_2", [
      { header: "Second", question: "q2", options: [{ label: "x", description: "y" }] },
    ]);
  });

  expect(document.activeElement).toBe(freeInput);
  expect((freeInput as HTMLInputElement).value).toBe("partial");
});

test("useAskDockPending reports whether a given ref currently has a pending ask", async () => {
  const { useAskDockPending } = await import("./AskDock");
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");

  function Probe() {
    return <span>{useAskDockPending("ref_a") ? "pending" : "clear"}</span>;
  }
  render(<Probe />);
  expect(screen.getByText("clear")).toBeTruthy();
  cleanup();

  startTurn(fake, "ref_a", "turn_1");
  ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");
  render(<Probe />);
  expect(screen.getByText("pending")).toBeTruthy();
});

test("has no residual askDockStore state for this ref after the batch settles and the component unmounts", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, "thread_a"),
    turn: { id: "turn_2", status: "inProgress", itemsView: "" },
  }));
  const { unmount } = render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("button", { name: /send answers/i }));
  await waitFor(() => expect(askDockStore.getState().byRef.get("ref_a")?.batches ?? []).toEqual([]));
  unmount();

  expect(askDockStore.getState().byRef.get("ref_a")?.batches ?? []).toEqual([]);
});

// --- kata 99yf: one question on screen at a time, behind a tab strip ------

const TWO_QUESTIONS = [
  { header: "First", question: "q1", options: [{ label: "a", description: "b" }] },
  { header: "Second", question: "q2", options: [{ label: "c", description: "d" }] },
];

async function hydrateWithTwoAsk(
  fake: FakeClient,
  questions: Array<Record<string, unknown>> = TWO_QUESTIONS,
): Promise<void> {
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");
  startTurn(fake, "ref_a", "turn_1");
  ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1", questions);
}

test("a multi-question batch shows only the first question behind a tab strip", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  render(<AskDock ref="ref_a" />);

  expect(screen.getByRole("tablist", { name: "Questions" })).toBeTruthy();
  expect(screen.getByRole("tab", { name: /1\. First/ }).getAttribute("aria-selected")).toBe("true");
  expect(screen.getByRole("tab", { name: /2\. Second/ }).getAttribute("aria-selected")).toBe("false");
  expect(screen.getByText("q1")).toBeTruthy();
  // The whole point of the kata: the second question is NOT on the screen.
  expect(screen.queryByText("q2")).toBeNull();
});

test("a single-question batch renders no tab strip", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  render(<AskDock ref="ref_a" />);

  expect(screen.queryByRole("tablist")).toBeNull();
  expect(screen.getByText("Ship now?")).toBeTruthy();
});

test("clicking a tab switches the visible question", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("tab", { name: /2\. Second/ }));

  expect(screen.queryByText("q1")).toBeNull();
  expect(screen.getByText("q2")).toBeTruthy();
  expect(screen.getByRole("tab", { name: /2\. Second/ }).getAttribute("aria-selected")).toBe("true");
});

test("a one-click answer auto-advances to the next unanswered question and checks its tab", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("radio", { name: "a" }));

  expect(screen.queryByText("q1")).toBeNull();
  expect(screen.getByText("q2")).toBeTruthy();
  // The answered tab keeps its place but gains the answered marker (an
  // aria-label carrying the state for AT, a check glyph on screen).
  const [firstTab, secondTab] = screen.getAllByRole("tab");
  expect(firstTab?.dataset.state).toBe("answered");
  expect(firstTab?.getAttribute("aria-label")).not.toBeNull();
  expect(secondTab?.dataset.state).toBe("open");
  expect(answeredCount()).toEqual({ answered: "1", total: "2" });
});

test("a multi-select answer does not auto-advance - more boxes may follow", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake, [
    {
      header: "Pick",
      question: "q1",
      multi_select: true,
      options: [
        { label: "a", description: "b" },
        { label: "c", description: "d" },
      ],
    },
    { header: "Second", question: "q2", options: [{ label: "e", description: "f" }] },
  ]);
  render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("checkbox", { name: "a" }));

  expect(screen.getByText("q1")).toBeTruthy();
  expect(screen.queryByText("q2")).toBeNull();
});

test("arrow keys move the active tab within the strip", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  render(<AskDock ref="ref_a" />);

  const firstTab = screen.getByRole("tab", { name: /1\. First/ });
  firstTab.focus();
  await user.keyboard("{ArrowRight}");

  const secondTab = screen.getByRole("tab", { name: /2\. Second/ });
  expect(document.activeElement).toBe(secondTab);
  expect(secondTab.getAttribute("aria-selected")).toBe("true");
  expect(screen.getByText("q2")).toBeTruthy();

  await user.keyboard("{ArrowLeft}");
  expect(document.activeElement).toBe(firstTab);
  expect(screen.getByText("q1")).toBeTruthy();
});

test("a late-arriving question growing the batch keeps the in-progress answer's focus", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  render(<AskDock ref="ref_a" />);
  await user.click(screen.getByRole("radio", { name: /something else/i }));
  const freeInput = screen.getByPlaceholderText(/type your answer/i);
  await user.type(freeInput, "partial");
  expect(document.activeElement).toBe(freeInput);

  // The batch grows 1 -> 2 questions: the tab strip appears and the
  // in-progress card must survive that exact re-render with focus intact.
  await act(async () => {
    ackAskUserCall(fake, "ref_a", "turn_1", "item_2", "call_2", [
      { header: "Second", question: "q2", options: [{ label: "x", description: "y" }] },
    ]);
  });

  expect(screen.getByRole("tablist", { name: "Questions" })).toBeTruthy();
  expect(document.activeElement).toBe(freeInput);
  expect((freeInput as HTMLInputElement).value).toBe("partial");
});

// --- kata w2zy: the primary button advances before it submits ------------
//
// AskDock's footer has exactly one primary action (the bottom-right
// button). Before this kata it was hardcoded to "Send answers" and always
// submitted the WHOLE batch on click, even with other questions still
// unanswered - correct for a single question (there is nothing else to do
// with it) but wrong once kata 99yf's one-question-at-a-time tab strip
// shipped: a free-text/multi-select answer (askDockStore's advancesOnAnswer
// intentionally never auto-advances those - more typing or more boxes may
// follow) leaves the reader looking at the question they just answered, and
// the only button on screen would silently submit everything else as
// skipped. (The ask-dialog UX rework later widened this into the full walk
// model - see the next section.)

test("the primary button advances to the next unanswered question, not sends, once the current one is answered", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  // Free text does not auto-advance (kata 99yf), so after answering Q1
  // this way the reader is still looking at Q1 - Jesse's exact repro: one
  // answer filled in, the bottom-right button is the only next move.
  await user.click(screen.getByRole("radio", { name: /something else/i }));
  await user.type(screen.getByPlaceholderText(/type your answer/i), "custom answer");
  expect(screen.getByText("q1")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: /next question/i }));

  expect(screen.getByText("q2")).toBeTruthy();
  expect(screen.queryByText("q1")).toBeNull();
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
});

test("the primary button sends once the last unanswered question is answered - the final advance position", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("radio", { name: /something else/i }));
  await user.type(screen.getByPlaceholderText(/type your answer/i), "first");
  await user.click(screen.getByRole("button", { name: /next question/i }));

  // Answer Q2 with another non-auto-advancing resolution kind - nothing is
  // left unanswered once this lands, so the button's job reverts to send.
  await user.click(screen.getByRole("radio", { name: /something else/i }));
  await user.type(screen.getByPlaceholderText(/type your answer/i), "second");

  const persisted = nextMutationPersistence("ref_a");
  await user.click(screen.getByRole("button", { name: /send answers/i }));
  // Persistence is announced before sendBatch settles the batch, a few
  // microtasks later, so the wait runs inside act, as the Mod+Enter sends'
  // below do.
  await act(async () => {
    await persisted;
  });

  const [record] = (await readMutationPersistence("ref_a")).outbox;
  expect(record?.payload).toMatchObject({ ref: "ref_a" });
});

// --- ask-dialog UX rework: the primary button walks every question --------
//
// The button is "Next question" on every question but the last - answered or
// not - so a multi-question batch is a walk the reader takes, not a form
// they can submit past. "Send answers" only appears on the last question,
// and stays DISABLED while any question lacks an answer (the last one
// included): with every recommended default pre-selected, walking the batch
// is all it takes, and skipping through it is impossible.

test("the primary button reads Next question on any question but the last, answered or not", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  // Q1 is unanswered, yet the only move the footer offers is onward.
  await user.click(screen.getByRole("button", { name: /next question/i }));

  expect(screen.getByText("q2")).toBeTruthy();
  expect(screen.queryByText("q1")).toBeNull();
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
});

test("on the last question with an earlier one still unanswered, the button wraps back to it", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("button", { name: /next question/i })); // -> q2
  expect(screen.getByText("q2")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: /next question/i })); // q1 still open: wrap
  expect(screen.getByText("q1")).toBeTruthy();
  expect(screen.queryByText("q2")).toBeNull();
});

test("Send is disabled on the last question while it is the only unanswered one", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("radio", { name: "a" })); // auto-advances to q2

  const sendBtn = screen.getByRole("button", { name: /send answers/i });
  expect(sendBtn).toHaveProperty("disabled", true);
});

test("a recommended option starts selected and counts as answered", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake, [
    {
      header: "Design",
      question: "Approve?",
      options: [
        { label: "Approve", description: "go", recommended: true },
        { label: "Revise", description: "no" },
      ],
    },
  ]);
  render(<AskDock ref="ref_a" />);

  expect(screen.getByRole("radio", { name: "Approve" })).toHaveProperty("checked", true);
  expect(screen.getByText(/1 of 1 question answered/i)).toBeTruthy();
});

// --- keyboard submit (UX fix): Mod+Enter on the batch, plain Enter in the
// single-line free-text answer input, both invoking the same primary action
// a click on the footer button already does.

test.each([
  ["metaKey", { metaKey: true }],
  ["ctrlKey", { ctrlKey: true }],
] as const)("Mod+Enter with %s on the answer radio invokes the primary action", async (_modifier, keys) => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  const persisted = nextMutationPersistence("ref_a");
  await act(async () => {
    fireEvent.keyDown(screen.getByRole("radio", { name: "Yes" }), { key: "Enter", ...keys });
    await persisted;
  });

  const [record] = (await readMutationPersistence("ref_a")).outbox;
  expect(record?.payload).toMatchObject({ ref: "ref_a" });
});

// The question prose renders markdown, so its links are focusable: the
// platform chord on a focused link opens the link, and the batch's
// Mod+Enter-anywhere submit must not convert it into an answer send -
// submitting would ship the preselected recommendation before the reader
// opened the material the question links to.
test("Mod+Enter on a focused link in the question prose opens the link, not the answer", async () => {
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");
  startTurn(fake, "ref_a", "turn_1");
  ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1", [
    {
      header: "Deploy?",
      question: "Ship now, per [the runbook](https://example.com/runbook)?",
      options: [{ label: "Yes", description: "" }],
    },
  ]);
  render(<AskDock ref="ref_a" />);

  const link = screen.getByRole("link", { name: "the runbook" });
  link.focus();
  // fireEvent returns false when a handler prevented the default action;
  // the browser must keep the link activation.
  const defaultPreserved = fireEvent.keyDown(link, { key: "Enter", ctrlKey: true });

  expect(defaultPreserved).toBe(true);
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
  const { outbox } = await readMutationPersistence("ref_a");
  expect(outbox).toHaveLength(0);
});

// Question prose resolves file:// report links through the transcript's
// document machinery, same as assistant prose. The dock is
// ConversationBody's trailing row inside TranscriptBody's own render
// provider, so the test wraps it the same way production does.
test("a file:// report link in the question opens the document beside", async () => {
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");
  startTurn(fake, "ref_a", "turn_1");
  ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1", [
    {
      header: "Deploy?",
      question: "See [the report](file:///tmp/project/docs/report.md) first?",
      options: [{ label: "Yes", description: "" }],
    },
  ]);
  const thread = threadsStore.getState().threads.get("ref_a");
  render(
    <TranscriptRenderProvider sessionRef="ref_a" thread={thread} sourcePaneId="pane_fixture">
      <AskDock ref="ref_a" paneId="pane_fixture" />
    </TranscriptRenderProvider>,
  );

  const open = screen.getByRole("button", { name: "Open beside: docs/report.md" });
  fireEvent.click(open);
  expect(workspaceStore.getState().panes).toMatchObject([
    { type: "doc", params: { session: "ref_a", path: "docs/report.md", kind: "file" } },
  ]);
});

// A question can name a job or delegate the session already shows
// (docs/product/session-activity.md's inline controls). The dock is
// ConversationBody's trailing row INSIDE TranscriptBody's own render
// provider, which carries the session model, the pane id and the shared
// entity map - so the dock must INHERIT that context, never shadow it with
// a thinner nested provider that clears the entity map.
const ASK_ENTITY_OWNER = "02wMz5TxvEMoJEDTDGOTil";
const ASK_JOB = `job_${ASK_ENTITY_OWNER}_000000000123`;

function askEntityViews(): ReadonlyMap<string, EntityView> {
  const job: ActivityJob = {
    jobId: ASK_JOB,
    ownerSessionId: ASK_ENTITY_OWNER,
    ownerRef: "ref_a",
    type: "shell",
    status: "completed",
    outcome: "success",
    terminal: true,
    background: false,
    hasOutput: true,
    description: "Compile the frontend",
    command: "npm run build",
    startedAt: "2026-09-13T20:00:00Z",
    exitCode: 0,
    outputBytes: 12,
  };
  const tree: ActivityTree = {
    revision: 1,
    root: {
      kind: "session",
      sessionId: ASK_ENTITY_OWNER,
      ref: "ref_a",
      label: "root",
      aggregate: "completed",
      counts: { active: 0, failed: 0, completed: 2, complete: true },
      entries: [{ kind: "shell", job }],
      branch: {},
    },
  };
  return buildEntityView({ sessionRef: "ref_a", tree, turns: [], stale: false, ended: false });
}

test("a job id in the question prose resolves from the transcript's entity map", async () => {
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => readResponse("ref_a"));
  await threadsStore.getState().ensureThread("ref_a");
  startTurn(fake, "ref_a", "turn_1");
  ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1", [
    {
      header: "Deploy?",
      question: `What about job ${ASK_JOB} that just finished?`,
      options: [{ label: "Yes", description: "" }],
    },
  ]);
  const thread = threadsStore.getState().threads.get("ref_a");
  render(
    <TranscriptRenderProvider
      sessionRef="ref_a"
      thread={thread}
      sourcePaneId="pane_fixture"
      entities={askEntityViews()}
    >
      <AskDock ref="ref_a" paneId="pane_fixture" />
    </TranscriptRenderProvider>,
  );

  expect(screen.getByRole("link").getAttribute("href")).toBe(`job:${ASK_JOB}`);
});

test("Mod+Enter advances rather than sends when another question is still unanswered", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("radio", { name: /something else/i }));
  await user.type(screen.getByPlaceholderText(/type your answer/i), "custom answer");
  fireEvent.keyDown(screen.getByPlaceholderText(/type your answer/i), { key: "Enter", metaKey: true });

  expect(screen.getByText("q2")).toBeTruthy();
  expect(screen.queryByText("q1")).toBeNull();
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
});

test("Mod+Enter on the last question with the walk unfinished does not bypass the disabled Send button", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  // Answer q1, advance to q2. q2 is the LAST question and still unanswered:
  // the footer Send button is disabled in this state, so the keyboard chord
  // must be too (roborev PR #884) - submitting here would send the batch
  // with q2 implicitly skipped.
  await user.click(screen.getByRole("radio", { name: /something else/i }));
  await user.type(screen.getByPlaceholderText(/type your answer/i), "custom answer");
  fireEvent.keyDown(screen.getByPlaceholderText(/type your answer/i), { key: "Enter", metaKey: true });
  expect(screen.getByText("q2")).toBeTruthy();

  const sendButton = screen.getByRole("button", { name: /send/i });
  expect(sendButton).toHaveProperty("disabled", true);
  fireEvent.keyDown(sendButton, { key: "Enter", metaKey: true });

  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
});

test("Alt+Enter in the free-text answer input does not invoke the primary action", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  // Bare Enter in this input is a submit chord; Alt+Enter is NOT - the
  // bare-Enter path requires every modifier clear (roborev PR #884 round 2).
  await user.click(screen.getByRole("radio", { name: /something else/i }));
  await user.type(screen.getByPlaceholderText(/type your answer/i), "custom answer");
  fireEvent.keyDown(screen.getByPlaceholderText(/type your answer/i), { key: "Enter", altKey: true });

  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
});

test("modified arrows in the tab strip keep their global meaning - no tab move, no preventDefault", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  render(<AskDock ref="ref_a" />);

  // Alt+Arrow* and Alt+Home/End are the global transcript scroll/jump chords;
  // from a tab BUTTON the dispatcher's editable test does not shield them, so
  // the walk must leave modified events alone entirely (roborev PR #884).
  const firstTab = screen.getByRole("tab", { name: /1\. First/ });
  firstTab.focus();
  const notPrevented = fireEvent.keyDown(firstTab, { key: "ArrowRight", altKey: true });

  expect(notPrevented).toBe(true);
  expect(firstTab.getAttribute("aria-selected")).toBe("true");
  expect(screen.getByText("q1")).toBeTruthy();
  expect(screen.queryByText("q2")).toBeNull();
});

test("Shift+Arrow still moves tabs - no global binding claims it (the round-2 guard's regression)", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithTwoAsk(fake);
  render(<AskDock ref="ref_a" />);

  const firstTab = screen.getByRole("tab", { name: /1\. First/ });
  firstTab.focus();
  const prevented = fireEvent.keyDown(firstTab, { key: "ArrowRight", shiftKey: true });

  expect(prevented).toBe(false); // the walk consumed it
  expect(screen.getByRole("tab", { name: /2\. Second/ }).getAttribute("aria-selected")).toBe("true");
  expect(screen.getByText("q2")).toBeTruthy();
});

test("a consumed Mod+Enter does not propagate to window-level listeners", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  // The dock consumes the chord; a window-level binding that ignores
  // defaultPrevented (rail.toggle) remapped onto Mod+Enter must not also
  // fire. stopPropagation, not just preventDefault (roborev PR #884).
  const seen: string[] = [];
  const listener = (event: KeyboardEvent) => seen.push(event.key);
  window.addEventListener("keydown", listener);
  try {
    fireEvent.keyDown(screen.getByRole("radio", { name: "Yes" }), { key: "Enter", metaKey: true });
    expect(seen).toEqual([]);
  } finally {
    window.removeEventListener("keydown", listener);
  }
});

test("a consumed batch-jump chord does not propagate to window-level listeners", async () => {
  const fake = connectReadyFakeClient();
  await renderTwoBatches(fake); // renders the dock itself

  const seen: string[] = [];
  const listener = (event: KeyboardEvent) => seen.push(event.key);
  window.addEventListener("keydown", listener);
  try {
    fireEvent.keyDown(screen.getAllByRole("radio", { name: "Yes" })[0]!, { key: "PageDown", altKey: true });
    expect(seen).toEqual([]);
  } finally {
    window.removeEventListener("keydown", listener);
  }
});

test("plain Enter in the free-text answer input invokes the primary action", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  await user.click(screen.getByRole("radio", { name: /something else/i }));
  await user.type(screen.getByPlaceholderText(/type your answer/i), "custom answer");

  const persisted = nextMutationPersistence("ref_a");
  await act(async () => {
    fireEvent.keyDown(screen.getByPlaceholderText(/type your answer/i), { key: "Enter" });
    await persisted;
  });

  const [record] = (await readMutationPersistence("ref_a")).outbox;
  expect(record?.payload).toMatchObject({ ref: "ref_a" });
});

test("plain Enter elsewhere in the batch (not the free-text input) does not invoke the primary action", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  fireEvent.keyDown(screen.getByRole("radio", { name: "Yes" }), { key: "Enter" });

  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
});

test("Mod+Enter is ignored while an IME composition is in progress", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  fireEvent.keyDown(screen.getByRole("radio", { name: "Yes" }), { key: "Enter", metaKey: true, isComposing: true });

  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
});

test("an IME commit reported only through keyCode 229 (no isComposing) does not submit", async () => {
  // Some browsers report the composition-confirm keydown solely through the
  // legacy keyCode 229: without that fallback the commit Enter would submit
  // or advance the batch (roborev PR #884 round 7). The dock shares the
  // dispatcher's isIMECompositionKeydown guard.
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  const radio = screen.getByRole("radio", { name: "Yes" });
  fireEvent.keyDown(radio, { key: "Enter", keyCode: 229, metaKey: true });

  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
});

// Bare Enter in the free-text input is a submit chord; Alt+Enter is NOT -
// the bare-Enter path requires every modifier clear (roborev PR #884 round 2).
// Some browsers report the composition-confirm keydown solely through the
// legacy keyCode 229: without that fallback the commit Enter would submit or
// advance the batch (roborev PR #884 round 7). The dock shares the
// dispatcher's isIMECompositionKeydown guard.
const negativeEnterCases = [
  {
    name: "Alt+Enter in the free-text answer input does not invoke the primary action",
    target: "free-text",
    keys: { key: "Enter", altKey: true },
  },
  {
    name: "plain Enter on the answer radio does not invoke the primary action",
    target: "radio",
    keys: { key: "Enter" },
  },
  {
    name: "Mod+Enter on the answer radio is ignored while an IME composition is in progress",
    target: "radio",
    keys: { key: "Enter", metaKey: true, isComposing: true },
  },
  {
    name: "an IME commit reported only through keyCode 229 on the answer radio does not submit",
    target: "radio",
    keys: { key: "Enter", keyCode: 229, metaKey: true },
  },
] as const;

test.each(negativeEnterCases)("$name", async ({ target, keys }) => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  let answerControl: HTMLElement;
  if (target === "free-text") {
    await user.click(screen.getByRole("radio", { name: /something else/i }));
    const input = screen.getByPlaceholderText(/type your answer/i);
    await user.type(input, "custom answer");
    answerControl = input;
  } else {
    answerControl = screen.getByRole("radio", { name: "Yes" });
  }
  fireEvent.keyDown(answerControl, { ...keys });
  await flushPendingTurnsProjectionForTests();
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
  const { outbox } = await readMutationPersistence("ref_a");
  expect(outbox).toHaveLength(0);
});

// The dock is the transcript's trailing virtual row (Session.tsx), so
// scrolling far away UNMOUNTs it and scrolling back remounts it. Activation
// auto-focus must fire once per pending set, not once per mount: a remount
// of an already-pending dock must leave focus wherever the reader put it
// (roborev PR #854). The edge therefore lives in askDockStore, not in a
// component ref that resets on every mount.
test("a virtualized remount of an already-pending dock does not steal focus", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);

  const first = render(<AskDock ref="ref_a" />);
  // The initial activation contract is unchanged: first appearance focuses
  // the first answer control.
  const firstDock = document.querySelector("[data-ask-response-dock]");
  expect(firstDock?.contains(document.activeElement)).toBe(true);
  first.unmount();

  // The reader has scrolled away and put focus elsewhere.
  const elsewhere = render(
    <button type="button" data-testid="elsewhere">
      x
    </button>,
  );
  elsewhere.getByTestId("elsewhere").focus();

  render(<AskDock ref="ref_a" />);

  expect(document.activeElement).toBe(elsewhere.getByTestId("elsewhere"));
});

test("a fresh pending set after a fully resolved one re-activates auto-focus", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  const first = render(<AskDock ref="ref_a" />);
  await user.click(screen.getByRole("button", { name: /send answers/i }));
  await waitFor(() => expect(askDockStore.getState().byRef.get("ref_a")?.batches ?? []).toEqual([]));
  first.unmount();

  // A second, genuinely new question arrives after everything resolved.
  startTurn(fake, "ref_a", "turn_2");
  ackAskUserCall(fake, "ref_a", "turn_2", "item_2", "call_2");
  render(<AskDock ref="ref_a" />);

  const dock = document.querySelector("[data-ask-response-dock]");
  await waitFor(() => expect(dock?.contains(document.activeElement)).toBe(true));
});

// The dock is a virtual row now: it can mount in the list's overscan while
// the reader is scrolled away, and a focus() there would move the reader's
// context to an off-screen control (roborev PR #854). Activation focus is
// therefore gated on the dock intersecting the viewport at all - and once
// it IS visible, plain focus() is intentional: the browser reveals the
// focused control, which is exactly what a tall dock whose first control
// sits above the fold needs (the pill's jump aligns the dock's END, so the
// first control of a tall batch can still be off-screen without it).
// jsdom performs no scrolling, so the scroll half is the browser's to own;
// what this pins is the gate: NO focus call while off-screen, one once
// visible (the round-5 test pins the same gate from the store side).
test("activation focus waits for visibility, then lets the browser reveal the control", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  const focusSpy = vi.spyOn(HTMLElement.prototype, "focus");
  vi.stubGlobal("IntersectionObserver", ControlledIntersectionObserver);
  try {
    render(<AskDock ref="ref_a" />);
    const observer = ControlledIntersectionObserver.instances.at(-1);
    if (!observer) throw new Error("the dock did not install an IntersectionObserver");

    observer.report(false);
    expect(focusSpy).not.toHaveBeenCalled();

    act(() => observer.report(true));
    const dock = document.querySelector("[data-ask-response-dock]");
    await waitFor(() => expect(dock?.contains(document.activeElement)).toBe(true));
    expect(focusSpy).toHaveBeenCalled();
  } finally {
    focusSpy.mockRestore();
    vi.unstubAllGlobals();
    ControlledIntersectionObserver.instances = [];
  }
});

// --- visibility-gated activation focus + externalized live region ---------
// (roborev PR #854 round 5)

// Scriptable IntersectionObserver: instances collect observed elements and
// report() drives the callback, so tests decide when the dock is "visible".
class ControlledIntersectionObserver {
  static instances: ControlledIntersectionObserver[] = [];
  private observed = new Set<Element>();
  constructor(private readonly callback: IntersectionObserverCallback) {
    ControlledIntersectionObserver.instances.push(this);
  }
  observe(target: Element): void {
    this.observed.add(target);
  }
  unobserve(): void {}
  disconnect(): void {}
  report(isIntersecting: boolean): void {
    this.callback(
      [...this.observed].map((target) => ({ target, isIntersecting }) as IntersectionObserverEntry),
      this as unknown as IntersectionObserver,
    );
  }
}

// preventScroll stops the SCROLL, not the theft: a dock mounting in the
// list's overscan while the reader is scrolled away would still pull focus
// to an off-screen control. Activation focus is therefore gated on the dock
// actually intersecting the viewport - which also composes with the
// new-content pill: its jump brings the dock into view, and the
// intersection is what lands focus in the first control.
test("activation while off-screen steals no focus; becoming visible focuses the first control", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  vi.stubGlobal("IntersectionObserver", ControlledIntersectionObserver);
  try {
    render(<AskDock ref="ref_a" />);
    const observer = ControlledIntersectionObserver.instances.at(-1);
    if (!observer) throw new Error("the dock did not install an IntersectionObserver");

    observer.report(false);
    expect(document.activeElement).toBe(document.body);
    expect(askDockStore.getState().byRef.get("ref_a")?.pendingGreeted ?? false).toBe(false);

    act(() => observer.report(true));
    const dock = document.querySelector("[data-ask-response-dock]");
    await waitFor(() => expect(dock?.contains(document.activeElement)).toBe(true));
    expect(askDockStore.getState().byRef.get("ref_a")?.pendingGreeted).toBe(true);
  } finally {
    vi.unstubAllGlobals();
    ControlledIntersectionObserver.instances = [];
  }
});

// One conversation can now be mounted in two seats at once (an ordinary
// pane and a cascade column embedding it), so a ref can have two docks
// on screen. Both install a visibility callback that captured
// pendingGreeted=false before either ran; when a question activates only
// ONE seat may claim the shared activation and take focus - the second
// must not steal keyboard focus from the first.
test("of two visible docks sharing a ref, only one claims the activation and focuses", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  const focusSpy = vi.spyOn(HTMLElement.prototype, "focus");
  vi.stubGlobal("IntersectionObserver", ControlledIntersectionObserver);
  try {
    render(
      <>
        <AskDock ref="ref_a" paneId="pane_a" />
        <AskDock ref="ref_a" paneId="pane_b" />
      </>,
    );
    const [first, second] = ControlledIntersectionObserver.instances;
    if (!first || !second) throw new Error("both docks must install an IntersectionObserver");

    // The race the finding names: both callbacks fire before either store
    // update re-renders the pair, so both closures still see the old
    // pendingGreeted. The claim must be re-checked inside the callback.
    act(() => {
      first.report(true);
      second.report(true);
    });

    const docks = Array.from(document.querySelectorAll<HTMLElement>("[data-ask-response-dock]"));
    expect(docks).toHaveLength(2);
    const [dockA, dockB] = docks;
    if (!dockA || !dockB) throw new Error("expected two mounted docks");
    // Exactly one seat received the activation auto-focus...
    expect(focusSpy).toHaveBeenCalledTimes(1);
    // ...and it is the first claimant, so the second seat did not steal it.
    expect(dockA.contains(document.activeElement)).toBe(true);
    expect(dockB.contains(document.activeElement)).toBe(false);
    expect(askDockStore.getState().byRef.get("ref_a")?.pendingGreeted).toBe(true);
  } finally {
    focusSpy.mockRestore();
    vi.unstubAllGlobals();
    ControlledIntersectionObserver.instances = [];
  }
});

// The dock's row is virtualized: any aria-live region inside it re-inserts
// on every scroll-away/scroll-back remount and re-announces unchanged text.
// The row's own text (the prompt caption, the answered count) is visual
// only; the ONE live region is AskDockAnnouncements, mounted outside the
// virtual list by Session.tsx.
test("the dock row carries no live regions", async () => {
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  render(<AskDock ref="ref_a" />);

  const dock = await screen.findByText("Ship now?");
  const root = dock.closest("[data-ask-response-dock]");
  expect(root?.querySelector("[aria-live]")).toBeNull();
  expect(root?.querySelector('[role="status"]')).toBeNull();
});

describe("AskDockAnnouncements (the one live region, mounted outside the virtual list)", () => {
  test("announces the prompt when a pending set arrives, and clears when it resolves", async () => {
    const fake = connectReadyFakeClient();
    fake.on("turn/start", () => new Promise(() => {}));
    await hydrateWithOneAsk(fake);
    render(<AskDockAnnouncements ref="ref_a" />);

    expectAnnouncement("prompt");

    await act(async () => {
      const batchId = askDockStore.getState().byRef.get("ref_a")?.batches[0]?.id;
      if (batchId === undefined) throw new Error("batch did not reconcile");
      await askDockStore.sendBatch("ref_a", batchId);
    });
    await waitFor(() => expect(screen.getByTestId("ask-dock-announcements").textContent).toBe(""));
    expect(screen.getByTestId("ask-dock-announcements").dataset.kind).toBeUndefined();
  });

  test("announces answered-count transitions while pending", async () => {
    const fake = connectReadyFakeClient();
    await hydrateWithTwoAsk(fake);
    render(<AskDockAnnouncements ref="ref_a" />);
    expectAnnouncement("prompt");
    const prompt = screen.getByTestId("ask-dock-announcements").textContent;

    const [firstKey, secondKey] =
      askDockStore
        .getState()
        .byRef.get("ref_a")
        ?.batches[0]?.questions.map((question) => question.key) ?? [];
    if (firstKey === undefined || secondKey === undefined) throw new Error("batch did not reconcile");
    act(() => {
      askDockStore.setAnswer("ref_a", firstKey, { kind: "option", labels: ["a"] });
    });

    await waitFor(() => expectAnnouncement("progress"));
    expect(announcedCount()).toEqual({ answered: "1", total: "2" });
    const firstProgress = screen.getByTestId("ask-dock-announcements").textContent;
    expect(firstProgress).not.toBe(prompt);

    // A second answer moves the count again while the kind stays progress.
    act(() => {
      askDockStore.setAnswer("ref_a", secondKey, { kind: "option", labels: ["c"] });
    });

    await waitFor(() => expect(announcedCount()).toEqual({ answered: "2", total: "2" }));
    expectAnnouncement("progress");
    expect(screen.getByTestId("ask-dock-announcements").textContent).not.toBe(firstProgress);
  });

  test("a dock row remount never re-announces: the announcements component owns the only live region", async () => {
    const fake = connectReadyFakeClient();
    await hydrateWithOneAsk(fake);
    render(
      <>
        <AskDockAnnouncements ref="ref_a" />
        <AskDock ref="ref_a" />
      </>,
    );
    const region = screen.getByTestId("ask-dock-announcements");
    expectAnnouncement("prompt");
    // The region's content is stable across anything the row does - the row
    // holds no live region at all (the sibling test above pins that), so a
    // virtualized remount has nothing to re-announce with.
    expect(region.getAttribute("aria-live")).toBe("polite");
  });
});

test("a session ref change re-announces the new session's pending prompt", async () => {
  // Session panes are reused across refs (a sidebar click swaps the ref on a
  // persistent pane - useTranscriptScroll's refForInitRef comment), so the
  // announcements component must treat a ref change as a fresh activation
  // even when both sessions' pending counts are identical (roborev PR #854).
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake, "ref_a");
  await hydrateWithOneAsk(fake, "ref_b");

  const { rerender } = render(<AskDockAnnouncements ref="ref_a" />);
  const region = screen.getByTestId("ask-dock-announcements");
  const firstNode = region.firstChild;
  expectAnnouncement("prompt");
  const prompt = region.textContent;

  rerender(<AskDockAnnouncements ref="ref_b" />);

  // Identical text, but a NEW announcement node: a live region announces
  // content mutations, and unchanged text is no mutation - the transition
  // must remount the content to be heard at all.
  expectAnnouncement("prompt");
  expect(region.textContent).toBe(prompt);
  expect(region.firstChild).not.toBe(firstNode);
});

test("an atomic pending-set replacement with an identical count re-announces the prompt", async () => {
  // The answered count is the announcements component's only in-set signal;
  // a replacement whose new set has the SAME count (e.g. both carry a
  // recommended pre-seeded answer) changes neither pending nor count, so
  // without the activation epoch no announcement would fire for the new
  // question (roborev PR #854).
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake); // recommended option pre-seeds an answer
  render(<AskDockAnnouncements ref="ref_a" />);
  const region = screen.getByTestId("ask-dock-announcements");
  const firstNode = region.firstChild;
  expectAnnouncement("prompt");

  // One snapshot resync: call_1 answered (user message after it), call_2
  // pending after that message - one reconcile swaps the batch set.
  const thread = {
    ...readResponse("ref_a").thread,
    evener: { ...readResponse("ref_a").thread.evener, askPending: true },
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          { type: "userMessage", id: "u1", turnId: "turn_1", text: "hi", status: "completed" },
          {
            type: "commandExecution",
            id: "item_1",
            turnId: "turn_1",
            toolName: "ask_user",
            callId: "call_1",
            status: "completed",
            argumentsJson: askUserArgs(ONE_QUESTION),
          },
          { type: "userMessage", id: "u2", turnId: "turn_1", text: "[answers] yes", status: "completed" },
          {
            type: "commandExecution",
            id: "item_2",
            turnId: "turn_1",
            toolName: "ask_user",
            callId: "call_2",
            status: "completed",
            argumentsJson: askUserArgs(ONE_QUESTION),
          },
        ],
      },
    ],
  };
  act(() => {
    putThreadModel("ref_a", hydrateThread({ thread } as never, "ref_a", Date.now()));
  });

  await waitFor(() => expectAnnouncement("prompt"));
  expect(region.firstChild).not.toBe(firstNode);
});

// --- Phase 3 keyboard operation -------------------------------------------
//
// Three pins on top of the walk/submit keys above:
//
// - Escape STAYS a no-op (parity-m5-composer.md:120 documents the no-dismiss
//   behavior as deliberate) - and pressing it inside the dock must not leak
//   into anything else either (no send, no cleared answer/note). The only
//   window-level Escape consumers are SelectionQuote's selection clear (which
//   reads no dock state) and the settings scope's close (pushed only while
//   Settings is open); the composer has no Escape-to-clear at all.
// - Alt+PageDown/Alt+PageUp jump focus between question BATCHES directly
//   (the tab strip's ArrowLeft/Right walk only moves within one batch).
//   Alt+Page* is chosen over Alt+Arrow* because the Phase 3 transcript
//   scroll bindings own Alt+ArrowUp/Down with allowInEditable: false - and
//   the dispatcher's editable test only covers INPUT/TEXTAREA/SELECT, so
//   from the dock's tab/send BUTTONS those chords would scroll the
//   transcript. Bare PageUp/PageDown keep their native meaning (the dock is
//   its own overflow-y scroller). No registered chord or native text-editing
//   meaning uses Alt+PageUp/Down.
// - A send that empties the dock requests composer focus through
//   composerFocus.ts's requestComposerFocus seam (the same one ⌘I drives);
//   a send with batches still pending moves focus to the next batch's entry
//   control instead, because the composer input row is still hidden/inert.

const SECOND_ASK = [{ header: "Later", question: "q_later", options: [{ label: "later-opt", description: "d" }] }];

// renderTwoBatches drives the REAL two-batch route
// (protocol/reconcileBatches.ts: a batch mid-send is frozen, so the late
// ask_user call mints a sibling batch instead of joining the open one). Determinism lives in the ordering, not
// in any timing: the click and the ack run in ONE synchronous block (act's
// callback executes synchronously), and send() can only resolve after its
// durable outbox write - an IndexedDB round trip that cannot complete inside
// a synchronous block - so the ack is guaranteed to land while batch 1 is
// still sending. turn/start stays parked so nothing else settles the batch.
async function renderTwoBatches(
  fake: FakeClient,
  secondQuestions: Array<Record<string, unknown>> = SECOND_ASK,
): Promise<void> {
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: /send answers/i }));
    ackAskUserCall(fake, "ref_a", "turn_1", "item_2", "call_2", secondQuestions);
  });
  expect(askDockStore.getState().byRef.get("ref_a")?.batches.length).toBe(2);
}

test("Escape inside the dock sends nothing and preserves both the answer and a typed note", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(<AskDock ref="ref_a" />);

  const yes = screen.getByRole("radio", { name: "Yes" });
  await user.click(yes);
  const note = screen.getByPlaceholderText(/note \(optional\)/i);
  await user.type(note, "keep me");
  await user.keyboard("{Escape}");
  yes.focus();
  await user.keyboard("{Escape}");

  expect(screen.getByText("Deploy?")).toBeTruthy();
  expect(screen.getByRole("radio", { name: "Yes" })).toHaveProperty("checked", true);
  expect((note as HTMLInputElement).value).toBe("keep me");
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
});

test("Alt+PageDown/Alt+PageUp jump focus between batches, wrapping at both ends", async () => {
  const fake = connectReadyFakeClient();
  await renderTwoBatches(fake);

  // Batch 1 is mid-send, so its editing controls are disabled (roborev PR
  // #884 round 10): the jump into it lands on the batch CONTAINER
  // (focusBatchEntry's fallback) rather than a dead disabled radio.
  const openRadio = screen.getByRole("radio", { name: "later-opt" });
  const sendingContainer = document.querySelector('[data-ask-batch="ask-batch-1"]');
  if (!(sendingContainer instanceof HTMLElement)) throw new Error("batch 1 container missing");

  openRadio.focus();
  // Past the last batch: wrap to the first - the mid-send one.
  fireEvent.keyDown(openRadio, { key: "PageDown", altKey: true });
  expect(document.activeElement).toBe(sendingContainer);

  // Before the first batch: wrap back to the last - the open one.
  fireEvent.keyDown(sendingContainer, { key: "PageUp", altKey: true });
  expect(document.activeElement).toBe(openRadio);
});

test("batch jump lands on the target batch's selected tab when it has a tab strip", async () => {
  const fake = connectReadyFakeClient();
  await renderTwoBatches(fake, [
    { header: "Alpha", question: "q_alpha", options: [{ label: "alpha-opt", description: "" }] },
    { header: "Beta", question: "q_beta", options: [{ label: "beta-opt", description: "" }] },
  ]);

  const batch1Radio = screen.getByRole("radio", { name: "Yes" });
  batch1Radio.focus();
  fireEvent.keyDown(batch1Radio, { key: "PageDown", altKey: true });

  const selectedTab = screen.getByRole("tab", { name: /1\. Alpha/ });
  expect(selectedTab.getAttribute("aria-selected")).toBe("true");
  expect(document.activeElement).toBe(selectedTab);
});

test("a mid-send batch's editing controls are disabled while the open batch stays editable", async () => {
  const fake = connectReadyFakeClient();
  await renderTwoBatches(fake);

  // The successful send REMOVES the batch, so an edit made mid-flight would
  // be silently discarded - every editing control of the sending batch
  // disables until the send settles (roborev PR #884 round 10).
  const sending = document.querySelector('[data-ask-batch="ask-batch-1"]');
  const open = document.querySelector('[data-ask-batch="ask-batch-2"]');
  if (!(sending instanceof HTMLElement) || !(open instanceof HTMLElement)) throw new Error("batch containers missing");
  for (const control of sending.querySelectorAll("input, button")) {
    // The footer's Send is long-since disabled mid-send; the new part is the
    // answer controls.
    expect(control).toHaveProperty("disabled", true);
  }
  expect(open.querySelector('input[type="radio"]')).toHaveProperty("disabled", false);

  // The store boundary refuses the same writes (the UI is not the contract).
  const sendingKey = askDockStore.getState().byRef.get("ref_a")?.batches[0]?.questions[0]?.key;
  const openKey = askDockStore.getState().byRef.get("ref_a")?.batches[1]?.questions[0]?.key;
  if (sendingKey === undefined || openKey === undefined) throw new Error("question keys missing");
  askDockStore.setAnswer("ref_a", sendingKey, { kind: "option", labels: ["Yes"] });
  askDockStore.setNote("ref_a", sendingKey, "mid-flight edit");
  expect(askDockStore.getState().byRef.get("ref_a")?.answers[sendingKey]?.resolution ?? null).toBeNull();
  expect(askDockStore.getState().byRef.get("ref_a")?.answers[sendingKey]?.note ?? "").toBe("");
  act(() => askDockStore.setNote("ref_a", openKey, "fine here"));
  expect(askDockStore.getState().byRef.get("ref_a")?.answers[openKey]?.note).toBe("fine here");
});

test("plain PageUp/PageDown keep their native meaning - no batch jump without Alt", async () => {
  const fake = connectReadyFakeClient();
  await renderTwoBatches(fake);

  // Batch 1 is mid-send, so only batch 2 has a radio that can hold focus.
  const openRadio = screen.getByRole("radio", { name: "later-opt" });
  openRadio.focus();
  expect(document.activeElement).toBe(openRadio);
  fireEvent.keyDown(openRadio, { key: "PageDown" });
  expect(document.activeElement).toBe(openRadio);
  fireEvent.keyDown(openRadio, { key: "PageUp" });
  expect(document.activeElement).toBe(openRadio);
});

test("a send that empties the dock requests composer focus", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, "thread_a"),
    turn: { id: "turn_2", status: "inProgress", itemsView: "" },
  }));
  // The composerFocus store's only read seam is its hook (composerFocus.ts),
  // so the assertion renders a probe over it rather than reaching into the
  // module's private store.
  function Probe() {
    return <span>{useComposerFocusRequest("ref_a") ? "requested" : "none"}</span>;
  }
  render(
    <>
      <AskDock ref="ref_a" />
      <Probe />
    </>,
  );

  const persisted = nextMutationPersistence("ref_a");
  await user.click(screen.getByRole("button", { name: /send answers/i }));
  await persisted;

  await waitFor(() => expect(screen.getByText("requested")).toBeTruthy());
});

test("a send that empties the dock requests focus only at the dock's own seat", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", (params) => ({
    receipt: appliedReceipt(params.clientMutationId, "thread_a"),
    turn: { id: "turn_2", status: "inProgress", itemsView: "" },
  }));
  // Two seats share the ref, like an ordinary pane and an embedded column:
  // the completed ask's focus request belongs to the dock's own seat alone.
  function SeatProbe(props: { paneId: string }) {
    return (
      <span data-testid={`focus-probe-${props.paneId}`}>
        {useComposerFocusRequest("ref_a", props.paneId) ? "requested" : "none"}
      </span>
    );
  }
  render(
    <>
      <AskDock ref="ref_a" paneId="pane_b" />
      <SeatProbe paneId="pane_a" />
      <SeatProbe paneId="pane_b" />
    </>,
  );

  const persisted = nextMutationPersistence("ref_a");
  await user.click(screen.getByRole("button", { name: /send answers/i }));
  await persisted;

  await waitFor(() => expect(screen.getByTestId("focus-probe-pane_b").textContent).toBe("requested"));
  expect(screen.getByTestId("focus-probe-pane_a").textContent).toBe("none");
});

test("post-send focus lands on the first NON-sending remaining batch when several sends are in flight", async () => {
  // Two batches mid-send with an open batch behind them: batch 1's send
  // resolving must move focus to batch 3 (editable), not batch 2 (disabled
  // mid-flight controls) (roborev PR #884 round 13). Settlement timing is
  // controlled by stubbing threadsStore.send with parked promises.
  const fake = connectReadyFakeClient();
  await hydrateWithOneAsk(fake);
  render(<AskDock ref="ref_a" />);
  const sendResolvers: Array<() => void> = [];
  const realSend = threadsStore.getState().send;
  threadsStore.setState({ send: () => new Promise<void>((resolve) => sendResolvers.push(resolve)) });
  onTestFinished(() => threadsStore.setState({ send: realSend }));

  // Batch 1 sends; the late ask mints batch 2 beside it.
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: /send answers/i }));
    ackAskUserCall(fake, "ref_a", "turn_1", "item_2", "call_2", SECOND_ASK);
  });
  expect(askDockStore.getState().byRef.get("ref_a")?.batches.length).toBe(2);

  // Answer and send batch 2; the next late ask mints batch 3.
  const THIRD_ASK = [{ header: "Third", question: "q_third", options: [{ label: "third-opt", description: "d" }] }];
  await act(async () => {
    fireEvent.click(screen.getByRole("radio", { name: "later-opt" }));
  });
  await act(async () => {
    fireEvent.click(screen.getAllByRole("button", { name: /send answers/i })[1]!);
    ackAskUserCall(fake, "ref_a", "turn_1", "item_3", "call_3", THIRD_ASK);
  });
  expect(askDockStore.getState().byRef.get("ref_a")?.batches.length).toBe(3);

  // Batch 1's send resolves with batch 2 still in flight and batch 3 open.
  const settle = sendResolvers[0];
  if (settle === undefined) throw new Error("batch 1's send never started");
  await act(async () => {
    settle();
  });

  await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("radio", { name: "third-opt" })));
});

test("a send with another batch still pending moves focus to the remaining batch, not the composer", async () => {
  const fake = connectReadyFakeClient();
  function Probe() {
    return <span>{useComposerFocusRequest("ref_a") ? "requested" : "none"}</span>;
  }
  await hydrateWithOneAsk(fake);
  fake.on("turn/start", () => new Promise(() => {}));
  render(
    <>
      <AskDock ref="ref_a" />
      <Probe />
    </>,
  );
  // Focus lives in batch 1; its send starts (parked turn/start) and the
  // late ask mints batch 2 while batch 1 is genuinely mid-send - one
  // synchronous block, so the send cannot settle first (renderTwoBatches's
  // own comment has the determinism argument).
  screen.getByRole("radio", { name: "Yes" }).focus();
  const persisted = nextMutationPersistence("ref_a");
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: /send answers/i }));
    ackAskUserCall(fake, "ref_a", "turn_1", "item_2", "call_2", SECOND_ASK);
  });
  expect(askDockStore.getState().byRef.get("ref_a")?.batches.length).toBe(2);

  await persisted;
  await waitFor(() => expect(askDockStore.getState().byRef.get("ref_a")?.batches.length).toBe(1));

  // Batch 1 unmounted with the focus in it; focus lands on the remaining
  // batch's first answer control, and the still-hidden composer is NOT
  // asked for focus.
  await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("radio", { name: "later-opt" })));
  expect(screen.getByText("none")).toBeTruthy();
});
