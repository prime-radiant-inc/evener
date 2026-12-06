// @vitest-environment node

import type { ItemModel, TurnError, TurnModel } from "@evener/appwire-client";
import { expect, test } from "vitest";
import { asTurnError, classifyTurnError, failureText } from "./turnFailure";

function err(overrides: Partial<TurnError> = {}): TurnError {
  return { message: "something broke", ...overrides };
}

// The two recovery labels, read off one plain and one hub failure, so each
// case below checks which one it got rather than the label's wording.
const RETRY = classifyTurnError(err()).recoveryLabel;
const RECONNECT = classifyTurnError(err({ source: "hub" })).recoveryLabel;

test("a reconnect-class failure offers a different recovery than a plain retry", () => {
  expect(RECONNECT).not.toBe(RETRY);
});

test("asTurnError narrows a real error object and rejects everything else", () => {
  expect(asTurnError({ message: "boom" })?.message).toBe("boom");
  expect(asTurnError(undefined)).toBeUndefined();
  expect(asTurnError(null)).toBeUndefined();
  expect(asTurnError("boom")).toBeUndefined();
  expect(asTurnError({ title: "no message" })).toBeUndefined();
});

test("a provider cause becomes a provider badge carrying its HTTP status", () => {
  const info = classifyTurnError(err({ cause: { kind: "provider", provider: "openai", status: 429 } }));
  expect(info.badge).toBe("provider 429");
  expect(info.connection).toBe(false);
  expect(info.recoveryLabel).toBe(RETRY);
});

test("a provider cause with no status is just 'provider'", () => {
  expect(classifyTurnError(err({ cause: { kind: "provider" } })).badge).toBe("provider");
});

test("a hub-source failure is a connection error with a reconnect recovery label", () => {
  const info = classifyTurnError(err({ source: "hub", message: "local daemon unavailable" }));
  expect(info.badge).toBe("connection");
  expect(info.connection).toBe(true);
  expect(info.recoveryLabel).toBe(RECONNECT);
});

// One case per keyword, spelled out rather than ranged over RECONNECT_KEYWORDS:
// a table derived from the implementation would keep passing if a keyword were
// deleted from it. Go carries the same vocabulary and the same shape of table
// (agent/diagnostic), and TestHubFailureKeywordsMatchWebClient in cmd/evener-hub
// fails if the two lists stop agreeing.
test.each([
  "resume timed out waiting for rendezvous",
  "daemon spawn failed",
  "process exited before rendezvous",
  "appwire connection dropped",
  "websocket: close 1006 (abnormal closure)",
  "stream failed to connect",
  "source not found: ref_a",
  "local daemon unavailable: dial tcp 127.0.0.1:9180: connect: connection refused",
  "session unavailable",
])("a reconnect-class message with no hub source still classifies as connection: %s", (message) => {
  const info = classifyTurnError(err({ message }));
  expect(info.connection).toBe(true);
  expect(info.badge).toBe("connection");
  expect(info.recoveryLabel).toBe(RECONNECT);
});

test("an unrelated failure is not dragged into the reconnect class", () => {
  expect(classifyTurnError(err({ message: "the tool wrote no output" })).connection).toBe(false);
});

test("a plain source with no cause becomes that source's badge", () => {
  expect(classifyTurnError(err({ source: "agent" })).badge).toBe("agent");
});

test("a bare error with no source or cause falls back to the generic 'error' badge and Retry", () => {
  const info = classifyTurnError(err());
  expect(info.badge).toBe("error");
  expect(info.recoveryLabel).toBe(RETRY);
});

test("the hint rides through when present, and an empty message falls back", () => {
  expect(classifyTurnError(err({ hint: "check your API key" })).hint).toBe("check your API key");
  expect(classifyTurnError(err({ message: "   " })).message.trim()).not.toBe("");
});

// The row's description is a stated intent, read by the one rule every intent
// reader shares (statedIntentOf): trimmed, and blank means absent. On the echo
// branch the description is the preferred line, so these two pin that a blank
// one yields to the failure message instead of masking it with whitespace.
function failureItem(overrides: Partial<ItemModel> = {}): ItemModel {
  return {
    id: "item_err",
    turnId: "turn_1",
    type: "systemMessage",
    eventKind: "error",
    text: "the provider exploded",
    status: "completed",
    ...overrides,
  };
}

function failedTurn(overrides: Partial<TurnModel> = {}): TurnModel {
  return { id: "turn_1", status: "failed", items: [], error: { message: "the provider exploded" }, ...overrides };
}

test("an error row whose description is only whitespace says the failure message", () => {
  expect(failureText(failureItem({ description: "   " }), failedTurn())).toBe("the provider exploded");
});

test("an error row with a stated description says that intent, trimmed, in place of the message", () => {
  expect(failureText(failureItem({ description: "  Ship the release  " }), failedTurn())).toBe("Ship the release");
});
