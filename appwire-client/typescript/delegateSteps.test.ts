// @vitest-environment node

import { expect, test } from "vitest";
import {
  delegateSendEarlierLabel,
  delegateSendEarlierResponses,
  delegateSendFooter,
  delegateSendResponse,
  delegateSendWaitIgnoredReason,
  delegateSendWords,
} from "./delegateSteps";
import { qualifySessionRef } from "./steeringNotifications";
import { subagentWireStep } from "./testing/subagentWireFixtures";
import { toolStepSummary, toolStepWords } from "./toolSummaries";

// The recorded delegate and delegate_send calls (agent/testdata/subagentwire),
// worded as the web words them: a delegate by its intent, a send by the
// delegate it messaged and the status its footer reports. The first send
// steered the running delegate; the second waited for its reply, so its
// footer reports the generation completed.
test("words the recorded delegate and delegate_send calls as the web does", () => {
  const delegate = subagentWireStep("call_delegate_1");
  expect(toolStepWords(delegate)).toEqual({ verb: "Fix race in tree settle" });
  expect(toolStepSummary(delegate)).toBe("Fix race in tree settle");
  const send = subagentWireStep("call_send_1");
  expect(toolStepWords(send)).toEqual({
    verb: "Sent a message to delegate",
    target: "dlg_02wMz5TxvSettleRace001",
    detail: "running",
  });
  expect(toolStepSummary(send)).toBe("Sent a message to delegate dlg_02wMz5TxvSettleRace001 · running");
  const waited = subagentWireStep("call_send_2");
  expect(toolStepWords(waited)).toEqual({
    verb: "Sent a message to delegate",
    target: "dlg_02wMz5TxvSettleRace001",
    detail: "completed",
  });
  expect(toolStepSummary(waited)).toBe("Sent a message to delegate dlg_02wMz5TxvSettleRace001 · completed");
});

// A send's status is the footer's own status field: a delivered or
// undelivered send says so, and a footer with no status that says the
// delegate runs in the background reads "running", as the web's rows always
// have. Its fallbacks: a send that names no delegate, and a delegate call
// with no intent.
test("reads a send's status from its footer's status field, and words the fallbacks", () => {
  const send = (output: string, args: Record<string, unknown> = { to: "dlg_x" }) =>
    toolStepWords({ toolName: "delegate_send", argumentsJSON: JSON.stringify(args), output });
  const sent = { verb: "Sent a message to delegate", target: "dlg_x" };
  expect(send("[delegate_id dlg_x · completed]")).toEqual({ ...sent, detail: "completed" });
  expect(send("[delegate_id dlg_x · completed · completed]")).toEqual({ ...sent, detail: "completed" });
  expect(send("[delegate_id dlg_x · steered · delivered]")).toEqual({ ...sent, detail: "delivered" });
  expect(send("[delegate_id dlg_x · queued · not_delivered]")).toEqual({ ...sent, detail: "not delivered" });
  expect(send("[delegate_id dlg_x · steered · running in background]")).toEqual({ ...sent, detail: "running" });
  expect(send("[delegate_id dlg_x · steered]")).toEqual(sent);
  expect(send("no footer")).toEqual(sent);
  expect(send("[delegate_id dlg_x · steered · delivered]", {})).toEqual({
    verb: "Sent a message to a delegate",
    detail: "delivered",
  });
  expect(toolStepWords({ toolName: "delegate", argumentsJSON: "{}", description: "  " })).toEqual({
    verb: "Used delegate",
  });
});

// What a send exchanged, as both clients show it: the recorded waiting send's
// reply, from its raw state, and none for the steer, whose output is only its
// footer. Without a raw state the reply is what the tool printed above the
// footer, or all of it when there is no footer.
test("reads a send's reply from its raw state, else from above its footer", () => {
  expect(delegateSendResponse(subagentWireStep("call_send_2"))).toBe(
    "Yes: tree settle now waits for the drain, and a test pins the order.",
  );
  expect(delegateSendResponse(subagentWireStep("call_send_1"))).toBeUndefined();
  expect(delegateSendResponse({ output: "Done.\nAll green.\n[delegate_id dlg_x · completed · completed]" })).toBe(
    "Done.\nAll green.",
  );
  expect(delegateSendResponse({ output: "[delegate_id dlg_x · steered · running]" })).toBeUndefined();
  expect(delegateSendResponse({ output: "no footer" })).toBe("no footer");
  expect(delegateSendResponse({})).toBeUndefined();
});

// A wait the send couldn't honour says why, from its raw state first, then
// its footer; a send that waited, or didn't ask to, has no reason.
test("reads why a send's wait was ignored from its raw state, else its footer", () => {
  const raw = { action: "steered", running_in_background: true, wait_ignored_reason: " delegate is already running " };
  expect(delegateSendWaitIgnoredReason({ raw, output: "" })).toBe("delegate is already running");
  expect(
    delegateSendWaitIgnoredReason({
      output: "[delegate_id dlg_x · steered · running · running in background · wait ignored: delegate is busy]",
    }),
  ).toBe("delegate is busy");
  expect(delegateSendWaitIgnoredReason(subagentWireStep("call_send_2"))).toBeUndefined();
  expect(delegateSendWaitIgnoredReason({ output: "[delegate_id dlg_x · steered · running]" })).toBeUndefined();
});

// A send whose wait carried results the caller had not yet received (#3906)
// has them, oldest first, in its raw state's earlier_results, each in the
// reply's own shape (as marshalDelegateSendResult writes it); its own reply
// stays the newest. Every entry is kept, one with no text included: it is
// delivered here and nowhere else.
test("reads the earlier results a send's wait carried, oldest first", () => {
  const entry = (status: string, output: string, reason?: string) => ({
    delegate_id: "dlg_x",
    type: "delegate",
    status,
    ...(reason ? { reason } : {}),
    running_in_background: false,
    action: "completed",
    output,
    truncated: false,
  });
  const raw = {
    ...entry("completed", "third"),
    earlier_results: [entry("completed", "first"), entry("failed", "", "boom")],
  };
  const earlier = delegateSendEarlierResponses({ raw, output: "" });
  expect(earlier).toEqual([
    { text: "first", status: "completed" },
    { text: "boom", status: "failed" },
  ]);
  expect(earlier.map((entry, index) => delegateSendEarlierLabel(entry, index, earlier.length))).toEqual([
    "earlier reply 1 of 2",
    "earlier reply 2 of 2 · failed",
  ]);
  expect(delegateSendResponse({ raw, output: "" })).toBe("third");
  expect(delegateSendEarlierResponses(subagentWireStep("call_send_2"))).toEqual([]);
  expect(delegateSendEarlierResponses({ raw: { ...raw, earlier_results: "nope" }, output: "" })).toEqual([]);
  expect(delegateSendEarlierResponses({ output: "no state" })).toEqual([]);
});

// An update the wait carried ahead of the reply (agent/session_tools_jobs.go's
// delegateSendResultFrom: action "update", the message as output, no status)
// reads as an update, never as an earlier reply.
test("reads an earlier update as an update with its message", () => {
  const raw = {
    delegate_id: "dlg_x",
    type: "delegate",
    status: "completed",
    running_in_background: false,
    action: "completed",
    output: "done",
    truncated: false,
    earlier_results: [
      {
        delegate_id: "dlg_x",
        type: "delegate",
        running_in_background: false,
        action: "update",
        output: "which table?",
        truncated: false,
      },
    ],
  };
  const earlier = delegateSendEarlierResponses({ raw, output: "" });
  expect(earlier).toEqual([{ text: "which table?", update: true }]);
  expect(delegateSendEarlierLabel(earlier[0] ?? { text: "" }, 0, 1)).toBe("earlier update 1 of 1");
});

// A reply that carried earlier results and has no text of its own has no
// reply, whatever it printed: its printed output holds the earlier results,
// and lines after the footer (a worktree, a warning) would otherwise hide the
// footer and hand all of it over as the reply.
test("reads no reply for a send with no text of its own that carried earlier results", () => {
  const printed =
    "earlier result 1 of 1, not delivered before:\nFIRST\n[delegate_id dlg_x · completed · completed]\n\n" +
    "latest result:\n[delegate_id dlg_x · completed · failed]\nworktree: path=/w, branch=b, head=h, 0 commits ahead, dirty=false";
  const entry = (status: string, output: string) => ({
    delegate_id: "dlg_x",
    type: "delegate",
    status,
    running_in_background: false,
    action: "completed",
    output,
    truncated: false,
  });
  const raw = { ...entry("failed", ""), earlier_results: [entry("completed", "FIRST")] };
  expect(delegateSendResponse({ raw, output: printed })).toBeUndefined();
  expect(delegateSendEarlierResponses({ raw, output: printed })).toEqual([{ text: "FIRST", status: "completed" }]);
  const silent = { ...raw, earlier_results: [entry("completed", " ")] };
  expect(delegateSendEarlierResponses({ raw: silent, output: printed })).toEqual([
    { text: "(no reply)", status: "completed" },
  ]);
});

// formatDelegateSend prints worktree, warning and disposal-hint lines after
// the footer; the footer is still found above them, so the reply, status and
// wait note read as they do without them.
test("finds a send's footer above the worktree, warning and disposal-hint lines after it", () => {
  const output =
    "Done.\n[delegate_id dlg_x · completed · completed]\n" +
    "worktree: path=/w, branch=b, head=h, 0 commits ahead, dirty=false\nwarning: lint skipped\ndisposal_hint: dispose it";
  expect(delegateSendFooter(output)?.status).toBe("completed");
  expect(delegateSendResponse({ output })).toBe("Done.");
  expect(delegateSendResponse({ output: output.replace("Done.\n", "") })).toBeUndefined();
});

// Another session answers later, in a message of its own, so the send's receipt
// is never its reply. The line says only when the message is being held.
test("a message to another session has a receipt and no reply", () => {
  const send = (delivery: string) => ({
    argumentsJSON: JSON.stringify({ to: "local:other", content: "Touching it?" }),
    output: JSON.stringify({ delivery, messageId: "m1" }),
    raw: undefined,
  });
  expect(delegateSendResponse(send("woken"))).toBeUndefined();
  expect(delegateSendWords(send("woken")).detail).toBeUndefined();
  expect(delegateSendWords(send("next_step")).detail).toBeUndefined();
  const waiting = delegateSendWords(send("waiting_for_user")).detail;
  const stopped = delegateSendWords(send("stopped_by_user")).detail;
  expect(waiting).toBeTruthy();
  expect(stopped).toBeTruthy();
  expect(stopped).not.toBe(waiting);
});

test("a local session ref read through another host names that host's session", () => {
  expect(qualifySessionRef("local:other", "local:me")).toBe("local:other");
  expect(qualifySessionRef("local:other", "remote:me")).toBe("remote:other");
  expect(qualifySessionRef("elsewhere:other", "remote:me")).toBe("elsewhere:other");
});
