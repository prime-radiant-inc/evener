import { expect, test } from "vitest";
import type { EvictionBody, EvictionSession } from "./transcriptCachePlanners";
import { planEviction } from "./transcriptCachePlanners";

function session(key: string, overrides: Partial<EvictionSession> = {}): EvictionSession {
  return { key, outlineBytes: 100, bodyBytes: 0, accessedAt: 0, ...overrides };
}

function body(key: string, transcriptKey: string, overrides: Partial<EvictionBody> = {}): EvictionBody {
  return { key, transcriptKey, encodedBytes: 100, accessedAt: 0, ...overrides };
}

test("expireOnlyArchived expires only archived sessions past the TTL, never unarchived or active ones", () => {
  const plan = planEviction<string, EvictionSession, EvictionBody>({
    sessions: [
      session("archived-old", { archived: true }),
      session("unarchived-old"),
      session("active-archived", { archived: true }),
    ],
    bodies: [],
    activeKey: "active-archived",
    incomingBytes: 0,
    maxBytes: 100_000,
    ttlMs: 1_000,
    now: 5_000,
    expireOnlyArchived: true,
  });

  expect(plan.deleteSessions.map((row) => row.key)).toEqual(["archived-old"]);
});

test("expires an aged session with no archive flag by default", () => {
  const plan = planEviction<string, EvictionSession, EvictionBody>({
    sessions: [session("legacy-old"), session("active")],
    bodies: [],
    activeKey: "active",
    incomingBytes: 0,
    maxBytes: 100_000,
    ttlMs: 1_000,
    now: 5_000,
  });

  expect(plan.deleteSessions.map((row) => row.key)).toEqual(["legacy-old"]);
});

test("expireOnlyArchived expires archived sessions and retains unarchived and legacy ones", () => {
  const plan = planEviction<string, EvictionSession, EvictionBody>({
    sessions: [
      session("archived-old", { archived: true }),
      session("unarchived-old", { archived: false }),
      session("legacy-old"),
      session("active"),
    ],
    bodies: [],
    activeKey: "active",
    incomingBytes: 0,
    maxBytes: 100_000,
    ttlMs: 1_000,
    now: 5_000,
    expireOnlyArchived: true,
  });

  expect(plan.deleteSessions.map((row) => row.key)).toEqual(["archived-old"]);
});

test("evicts an archived body before an older unarchived body", () => {
  const plan = planEviction<string, EvictionSession, EvictionBody>({
    sessions: [
      session("active", { bodyBytes: 100, accessedAt: 50 }),
      session("archived", { archived: true, bodyBytes: 100, accessedAt: 900 }),
      session("unarchived", { bodyBytes: 100, accessedAt: 100 }),
    ],
    bodies: [
      body("active", "active-body", { accessedAt: 50 }),
      body("archived", "archived-body", { accessedAt: 900 }),
      body("unarchived", "unarchived-body", { accessedAt: 100 }),
    ],
    activeKey: "active",
    incomingBytes: 50,
    maxBytes: 600,
    ttlMs: 1_000,
    now: 1_000,
  });

  expect(plan.deleteBodies.map((row) => row.transcriptKey)).toEqual(["archived-body"]);
});

test("evicts archived session outlines before older unarchived outlines and never the active outline", () => {
  const sessions = [
    session("active"),
    session("archived", { archived: true, accessedAt: 900 }),
    session("unarchived", { accessedAt: 100 }),
  ];
  const oneDeletion = planEviction<string, EvictionSession, EvictionBody>({
    sessions,
    bodies: [],
    activeKey: "active",
    incomingBytes: 50,
    maxBytes: 300,
    ttlMs: 1_000,
    now: 1_000,
  });
  expect(oneDeletion.deleteSessions.map((row) => row.key)).toEqual(["archived"]);

  const nonActiveExhausted = planEviction<string, EvictionSession, EvictionBody>({
    sessions,
    bodies: [],
    activeKey: "active",
    incomingBytes: 1_000,
    maxBytes: 300,
    ttlMs: 1_000,
    now: 1_000,
  });
  expect(nonActiveExhausted.deleteSessions.map((row) => row.key)).toEqual(["archived", "unarchived"]);
});
