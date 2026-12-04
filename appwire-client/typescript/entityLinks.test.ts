// @vitest-environment node

import { expect, test } from "vitest";
import { hasEntityLinkScheme, parseEntityLink } from "./entityLinks";

const OWNER = "02wMz5TxvEMoJEDTDGOTil";
const JOB = `job_${OWNER}_000000000123`;
const DELEGATE = `dlg_${OWNER}`;
const WATCH = `watch_${OWNER}`;

test("parses canonical entity schemes", () => {
  expect(parseEntityLink(`job:${JOB}`)).toEqual({ kind: "job", id: JOB });
  expect(parseEntityLink("task:42")).toEqual({ kind: "task", id: 42 });
  expect(parseEntityLink(`agent:${DELEGATE}`)).toEqual({ kind: "agent", id: DELEGATE });
  expect(parseEntityLink("session:local:sess_1")).toEqual({ kind: "session", ref: "local:sess_1" });
  expect(parseEntityLink("session:m5:sess_1")).toEqual({ kind: "session", ref: "m5:sess_1" });
  expect(parseEntityLink(`  JOB:${JOB}  `)).toEqual({ kind: "job", id: JOB });
});

test("parses raw scheme-less Evener IDs", () => {
  expect(parseEntityLink(JOB)).toEqual({ kind: "job", id: JOB });
  expect(parseEntityLink(DELEGATE)).toEqual({ kind: "agent", id: DELEGATE });
  expect(parseEntityLink(WATCH)).toEqual({ kind: "watch", id: WATCH });
});

test("rejects malformed entity targets and non-entity links", () => {
  expect(parseEntityLink("job:not-a-job")).toBeUndefined();
  expect(parseEntityLink(`job:${DELEGATE}`)).toBeUndefined();
  expect(parseEntityLink("task:0")).toBeUndefined();
  expect(parseEntityLink("task:-3")).toBeUndefined();
  expect(parseEntityLink("task:abc")).toBeUndefined();
  expect(parseEntityLink("task:99999999999999999999")).toBeUndefined();
  expect(parseEntityLink("agent:dlg_bad")).toBeUndefined();
  expect(parseEntityLink(`agent:${JOB}`)).toBeUndefined();
  expect(parseEntityLink("session:missing-colon")).toBeUndefined();
  expect(parseEntityLink("session:local:../escape")).toBeUndefined();
  expect(parseEntityLink("file:///tmp/out.md")).toBeUndefined();
  expect(parseEntityLink("src/index.ts")).toBeUndefined();
  expect(parseEntityLink("https://example.com")).toBeUndefined();
  expect(parseEntityLink("javascript:alert(1)")).toBeUndefined();
});

test("hasEntityLinkScheme identifies entity URI schemes including malformed payloads", () => {
  expect(hasEntityLinkScheme("job:bad")).toBe(true);
  expect(hasEntityLinkScheme("TASK:0")).toBe(true);
  expect(hasEntityLinkScheme("agent:bad")).toBe(true);
  expect(hasEntityLinkScheme("session:bad")).toBe(true);
  expect(hasEntityLinkScheme("https://example.com")).toBe(false);
  expect(hasEntityLinkScheme("file:///tmp/a.md")).toBe(false);
});
