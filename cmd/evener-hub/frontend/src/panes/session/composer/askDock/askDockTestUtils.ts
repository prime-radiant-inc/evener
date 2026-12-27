// Shared building blocks for tests that drive the ask-pending wire sequence:
// an ask_user call's item/started + item/completed pair, followed by the
// thread/status/changed frame that carries askPending. Used by
// askDockStore.test.ts, AskDock.test.tsx and Composer.integration.test.tsx,
// which otherwise each grow their own copy of "what the hub sends when a
// turn ends on an ask_user call". Callers that render a component still
// wrap these calls in their own `act()` after mount, exactly as before this
// file existed - this module only builds and emits notifications.
import type { AnyNotification, ThreadReadResponse } from "@evener/appwire-client";
import { askUserArgs, askUserQuestion } from "@evener/appwire-client/testing/askUserFixtures";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { testThread } from "../../../../threadTestUtils";

// AskDock tests expect an unrecommended question so batches start unanswered,
// and match the "Ship now?" prompt text.
export const ONE_QUESTION = [askUserQuestion({ question: "Ship now?", recommended: false })] as const;

// The hub stamps askPending onto the thread/status/changed frame that goes
// with the turn ending on an ask_user call (server/appwire_status_stamps.go's
// stampAskPendingOnStatusChange) - the wire is the only source for the flag
// (deriveAskQuestions.ts), so a fixture that never sends this frame can
// never show a pending batch/dock.
export function askPendingStatusChanged(ref: string): AnyNotification {
  return {
    method: "thread/status/changed",
    params: { threadId: `thr_${ref}`, ref, status: { type: "awaiting" }, askPending: true },
  };
}

export function readResponse(ref: string): ThreadReadResponse {
  // Establishes the versioned-history baseline (bootGeneration/epoch/
  // snapshot.incarnation) every history/updated push in the ask-dock fixtures
  // carries ("1"/1/"inc-1"): a read that omits `snapshot` hydrates a
  // pre-v6, unversioned model instead, and the first live push then reads as
  // an incarnation CHANGE from the (unset) baseline — classifySignal calls
  // that "invalidate", not "apply", so the pushed item never merges and no
  // batch is ever seen.
  return { thread: testThread(ref), bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length: 0 } };
}

// startTurn emits turn/started - every item/started|completed notification
// below requires its turn to already exist in the model
// (reducer.ts's resolveInsertTurnId), exactly like the real wire: a turn
// always starts before any of its items do. Each distinct turnId used by a
// test must be started exactly once.
export function startTurn(fake: FakeClient, ref: string, turnId: string): void {
  fake.emitNotification({
    method: "history/updated",
    params: {
      threadId: `thr_${ref}`,
      ref,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      turns: [{ id: turnId, status: "inProgress", itemsView: "" }],
    },
  });
}

// ackAskUserCall assumes `turnId` has already been started (startTurn).
export function ackAskUserCall(
  fake: FakeClient,
  ref: string,
  turnId: string,
  itemId: string,
  callId: string,
  questions: readonly unknown[] = ONE_QUESTION,
): void {
  const base = {
    threadId: `thr_${ref}`,
    ref,
    turnId,
    item: {
      type: "commandExecution",
      id: itemId,
      turnId,
      toolName: "ask_user",
      callId,
      argumentsJson: askUserArgs(questions),
    },
  };
  fake.emitNotification({
    method: "history/updated",
    params: {
      threadId: base.threadId,
      ref: base.ref,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      items: [{ ...base.item, turnId: base.turnId, status: "inProgress" }],
    },
  });
  fake.emitNotification({
    method: "history/updated",
    params: {
      threadId: base.threadId,
      ref: base.ref,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      items: [{ ...base.item, turnId: base.turnId, status: "completed" }],
    },
  });
  fake.emitNotification(askPendingStatusChanged(ref));
}
