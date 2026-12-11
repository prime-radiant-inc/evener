// @vitest-environment node

import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { expect, test } from "vitest";
import {
  type AttentionClass,
  type AttentionFacts,
  attentionNeedsYou,
  attentionState,
  normalizeWireState,
} from "./sessionAttention";

test("normalizeWireState maps the raw thread vocabulary onto the navigation one", () => {
  expect(normalizeWireState("closed")).toBe("ended");
  expect(normalizeWireState("systemError")).toBe("errored");
  for (const state of ["active", "awaiting", "warning", "restartRequired", "errored", "ended", "notLoaded", "idle"]) {
    expect(normalizeWireState(state)).toBe(state);
  }
});

test("a raw wire state classifies as its normalized twin", () => {
  expect(attentionState("systemError")).toBe(attentionState("errored"));
  expect(attentionState("closed")).toBe(attentionState("ended"));
});

const approval: AttentionFacts = { approvalPending: true };
const ask: AttentionFacts = { askPending: true };
const children: AttentionFacts = { runningChildren: true };
const awaitingAnswer: AttentionFacts = { awaitingAnswer: true };
const wake: AttentionFacts = { wakePending: true };
const jobs: AttentionFacts = { runningJobs: true };
const watches: AttentionFacts = { armedWatches: true };
const everyWake: AttentionFacts = { ...wake, ...jobs, ...watches, ...children };

test.each<[string, AttentionFacts, AttentionClass]>([
  ["errored", {}, "failed"],
  ["errored", { ...ask, ...approval, ...children }, "failed"],
  ["errored", awaitingAnswer, "failed"],
  ["restartRequired", {}, "restartNeeded"],
  // A restart or an end outranks a pending approval and a question.
  ["restartRequired", approval, "restartNeeded"],
  ["restartRequired", ask, "restartNeeded"],
  ["ended", approval, "shutDown"],
  ["notLoaded", approval, "shutDown"],
  ["ended", children, "shutDown"],
  ["warning", {}, "warning"],
  ["warning", approval, "warning"],
  ["warning", ask, "warning"],
  // A blocking warning outranks a live child.
  ["warning", awaitingAnswer, "warning"],
  ["warning", { ...awaitingAnswer, ...children }, "warning"],
  // Only a nonblocking warning yields to live child work.
  ["warning", children, "working"],
  ["warning", { ...approval, ...children }, "warning"],
  ["awaiting", ask, "question"],
  ["awaiting", { ...ask, ...approval }, "question"],
  // A pending question outranks an awaited answer.
  ["awaiting", { ...awaitingAnswer, ...ask }, "question"],
  ["awaiting", approval, "approval"],
  ["awaiting", { ...awaitingAnswer, ...approval }, "approval"],
  // An awaited answer blocks on a person like a question (#8280).
  ["awaiting", awaitingAnswer, "awaitingAnswer"],
  // Running children never demote an awaited answer out of Needs you.
  ["awaiting", { ...awaitingAnswer, ...children }, "awaitingAnswer"],
  ["active", awaitingAnswer, "working"],
  ["idle", awaitingAnswer, "idle"],
  ["active", approval, "approval"],
  ["idle", approval, "approval"],
  // A question needs the session to be awaiting.
  ["active", ask, "working"],
  // Awaiting without a question ended its turn on needs_response: it is
  // finished and rests idle (#2629).
  ["awaiting", {}, "idle"],
  // A finished turn with a live wake source is waiting, not working: the
  // session itself is done and something else will wake it.
  ["awaiting", children, "waiting"],
  ["awaiting", wake, "waiting"],
  ["idle", wake, "waiting"],
  ["idle", jobs, "waiting"],
  ["idle", watches, "waiting"],
  ["idle", everyWake, "waiting"],
  // An in-flight turn keeps working, wake facts or not.
  ["active", everyWake, "working"],
  // A nonblocking warning keeps yielding to the live work behind it.
  ["warning", wake, "working"],
  ["warning", jobs, "working"],
  ["warning", watches, "working"],
  // Needs-you states ignore wake facts.
  ["warning", { ...ask, ...wake }, "warning"],
  ["awaiting", { ...awaitingAnswer, ...jobs }, "awaitingAnswer"],
  ["awaiting", { ...ask, ...watches }, "question"],
  ["idle", { ...approval, ...jobs }, "approval"],
  ["errored", wake, "failed"],
  ["restartRequired", jobs, "restartNeeded"],
  ["ended", watches, "shutDown"],
  ["notLoaded", wake, "shutDown"],
  ["active", {}, "working"],
  ["idle", children, "waiting"],
  ["idle", {}, "idle"],
  ["", {}, "idle"],
  ["someFutureState", {}, "idle"],
  // An unknown state with a wake fact is a rest like idle.
  ["someFutureState", jobs, "waiting"],
  // An unreachable source is never working or needing you.
  ["active", { offline: true }, "shutDown"],
  ["awaiting", { ...ask, ...approval, offline: true }, "shutDown"],
])("%s with %o is %s", (state, facts, expected) => {
  expect(attentionState(state, facts)).toBe(expected);
});

test("the needs-you family is the classes someone has to look at", () => {
  const family: AttentionClass[] = ["question", "approval", "awaitingAnswer", "warning", "restartNeeded"];
  const rest: AttentionClass[] = ["failed", "working", "waiting", "idle", "shutDown"];
  expect(family.filter(attentionNeedsYou)).toEqual(family);
  expect(rest.filter(attentionNeedsYou)).toEqual([]);
});

// The hub's TestNeedsActionFixture reads this same fixture. needs_action and
// needs_response are the hub's classification (hubapi.NeedsAction and
// hubapi.NeedsResponse); attention_class is this client's display ladder,
// including the child and reachability facts the hub never sees.
const needsActionCases = JSON.parse(
  readFileSync(fileURLToPath(new URL("../../testdata/attention/needs_action.json", import.meta.url).href), "utf8"),
) as {
  state: string;
  ask_pending: boolean;
  approval_pending: boolean;
  awaiting_answer: boolean;
  running_children: boolean;
  offline: boolean;
  wake_pending?: boolean;
  running_jobs?: boolean;
  armed_watches?: boolean;
  attention_class: AttentionClass;
}[];

test("attentionState agrees with the hub's needs_action fixture", () => {
  for (const c of needsActionCases) {
    const facts: AttentionFacts = {
      askPending: c.ask_pending,
      approvalPending: c.approval_pending,
      awaitingAnswer: c.awaiting_answer,
      runningChildren: c.running_children,
      wakePending: c.wake_pending,
      runningJobs: c.running_jobs,
      armedWatches: c.armed_watches,
      offline: c.offline,
    };
    expect({ state: c.state, attention: attentionState(c.state, facts) }).toEqual({
      state: c.state,
      attention: c.attention_class,
    });
  }
});
