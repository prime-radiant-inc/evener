import { expect, test } from "vitest";
import { validItem, validOverlayItem } from "./transcriptValidators";

// The actor persisted on the first turn of a session started by start_session
// credits the parent agent, not a human or a manager.
const agentActor = {
  kind: "agent",
  agentRef: "local:workspace",
  agentSessionId: "actual-parent",
};

const agentAuthorship = {
  author: {
    kind: "agent",
    sessionRef: "east:child",
    ownerRef: "east:parent",
    delegateId: "dlg_child",
    delegateName: "Child",
  },
  inherited: true,
};

function cachedItem(actor: unknown, authorship?: unknown) {
  return {
    id: "item_1",
    turnId: "turn_1",
    type: "userMessage",
    text: "same input",
    ...(authorship === undefined ? {} : { authorship }),
    actor,
  };
}

test("validItem accepts the agent actor of a start_session first turn", () => {
  expect(validItem(cachedItem(agentActor))).toBe(true);
  expect(validItem(cachedItem(agentActor, agentAuthorship))).toBe(true);
});

test("validOverlayItem accepts a wire item carrying the agent actor", () => {
  const overlay = {
    key: "overlay_1",
    kind: "userMessage",
    item: {
      id: "item_1",
      type: "userMessage",
      text: "same input",
      actor: agentActor,
    },
  };
  expect(validOverlayItem(overlay)).toBe(true);
});

test("validItem still accepts human and manager actors", () => {
  expect(validItem(cachedItem({ kind: "human" }))).toBe(true);
  expect(validItem(cachedItem({ kind: "human", managerRef: "local:manager-origin" }))).toBe(true);
  expect(validItem(cachedItem({ kind: "manager" }))).toBe(true);
  expect(validItem(cachedItem({ kind: "manager", managerRef: "local:manager-origin" }))).toBe(true);
});

test.each([
  {
    label: "agent without identity fields",
    actor: { kind: "agent" },
  },
  {
    label: "agent missing agentSessionId",
    actor: { kind: "agent", agentRef: "local:workspace" },
  },
  {
    label: "agent missing agentRef",
    actor: { kind: "agent", agentSessionId: "actual-parent" },
  },
  {
    label: "agent with a non-string agentRef",
    actor: { kind: "agent", agentRef: 7, agentSessionId: "actual-parent" },
  },
  {
    label: "agent with a non-string agentSessionId",
    actor: { kind: "agent", agentRef: "local:workspace", agentSessionId: ["actual-parent"] },
  },
  {
    label: "agent carrying a managerRef",
    actor: {
      kind: "agent",
      agentRef: "local:workspace",
      agentSessionId: "actual-parent",
      managerRef: "local:manager-origin",
    },
  },
])("validItem rejects a malformed actor: $label", ({ actor }) => {
  expect(validItem(cachedItem(actor))).toBe(false);
});

test.each([
  { label: "unknown kind", actor: { kind: "user" } },
  { label: "empty kind", actor: { kind: "" } },
  { label: "non-string kind", actor: { kind: 3 } },
  { label: "empty actor record", actor: {} },
  { label: "human carrying agentRef", actor: { kind: "human", agentRef: "local:workspace" } },
  { label: "manager carrying agentRef", actor: { kind: "manager", agentRef: "local:workspace" } },
  { label: "human with a non-string managerRef", actor: { kind: "human", managerRef: 7 } },
  { label: "manager with a non-string managerRef", actor: { kind: "manager", managerRef: [1] } },
  { label: "actor that is not a record", actor: "agent" },
])("validItem rejects a non-agent actor shape: $label", ({ actor }) => {
  expect(validItem(cachedItem(actor))).toBe(false);
});

test("validOverlayItem rejects a wire item with a malformed agent actor", () => {
  const overlay = {
    key: "overlay_1",
    kind: "userMessage",
    item: {
      id: "item_1",
      type: "userMessage",
      actor: { kind: "agent", agentRef: "local:workspace" },
    },
  };
  expect(validOverlayItem(overlay)).toBe(false);
});
