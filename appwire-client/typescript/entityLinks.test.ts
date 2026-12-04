// @vitest-environment node

import { describe, expect, test } from "vitest";
import { ENTITY_LINK_SCHEMES, type EntityLinkTarget, isEntityLinkScheme, parseEntityLink } from "./entityLinks";

// Golden ids shared with entityIds.test.ts; identifier/*.go is authoritative.
const OWNER = "02wMz5TxvEMoJEDTDGOTil";
const JOB = `job_${OWNER}_000000000123`;
const DELEGATE = "dlg_02wMz5TxvEMoJEDTDGOTil";
const WATCH = "watch_02wMz5TxvEMoJEDTDGOTil";
const WRONG_VERSION = "02wMz5Txu66lWtmzJELfzf";
const SESSION_REF = "local:thread-1";

function target(href: string): EntityLinkTarget {
  const parsed = parseEntityLink(href);
  if (parsed === undefined) throw new Error(`expected an entity link target for ${JSON.stringify(href)}`);
  return parsed;
}

test("publishes the entity link schemes in wire order", () => {
  expect(ENTITY_LINK_SCHEMES).toEqual(["job", "task", "agent", "session"]);
});

describe("isEntityLinkScheme", () => {
  test.each([
    ["a job scheme", `job:${JOB}`],
    ["a task scheme", "task:3"],
    ["an agent scheme", `agent:${DELEGATE}`],
    ["a session scheme", `session:${SESSION_REF}`],
    ["an uppercase scheme", `AGENT:${DELEGATE}`],
    ["surrounding whitespace", "  task:3  "],
    ["an empty payload", "job:"],
  ])("accepts %s", (_name, href) => {
    expect(isEntityLinkScheme(href)).toBe(true);
  });

  test.each([
    ["a raw id", JOB],
    ["an unknown scheme", `watch:${WATCH}`],
    ["a URL", "https://example.com/path"],
    ["a relative path", `reports/${DELEGATE}.md`],
    ["a bare scheme word", "job"],
    ["an empty string", ""],
  ])("rejects %s", (_name, href) => {
    expect(isEntityLinkScheme(href)).toBe(false);
  });
});

describe("parseEntityLink", () => {
  test("parses explicit schemes into their target kinds", () => {
    expect(parseEntityLink(`job:${JOB}`)).toEqual({ kind: "job", id: JOB });
    expect(parseEntityLink(`JOB:${JOB}`)).toEqual({ kind: "job", id: JOB });
    expect(parseEntityLink(`agent:${DELEGATE}`)).toEqual({ kind: "agent", id: DELEGATE });
    expect(parseEntityLink(`Agent:${DELEGATE}`)).toEqual({ kind: "agent", id: DELEGATE });
    expect(parseEntityLink("task:3")).toEqual({ kind: "task", id: 3 });
    expect(parseEntityLink("TASK:3")).toEqual({ kind: "task", id: 3 });
  });

  test("keeps a session ref's own colon in the payload", () => {
    expect(parseEntityLink(`session:${SESSION_REF}`)).toEqual({ kind: "session", ref: SESSION_REF });
  });

  test("accepts the largest safe task id", () => {
    expect(target("task:9007199254740991")).toEqual({ kind: "task", id: 9007199254740991 });
  });

  test("parses raw scheme-less ids", () => {
    expect(parseEntityLink(JOB)).toEqual({ kind: "job", id: JOB });
    expect(parseEntityLink(DELEGATE)).toEqual({ kind: "agent", id: DELEGATE });
    expect(parseEntityLink(WATCH)).toEqual({ kind: "watch", id: WATCH });
  });

  test.each([
    ["an empty string", ""],
    ["a URL", "https://example.com/path"],
    ["a URL carrying an id", `https://example.com/reports/${DELEGATE}.md`],
    ["a file URL carrying an id", `file:///tmp/${JOB}`],
    ["a relative path carrying an id", `reports/${DELEGATE}.md`],
    ["a scheme-like relative path", "task/3"],
    ["a plain zero", "0"],
    ["a negative number", "-1"],
    ["an unknown explicit scheme", `watch:${WATCH}`],
    ["an empty scheme", `:${JOB}`],
  ])("rejects %s", (_name, href) => {
    expect(parseEntityLink(href)).toBeUndefined();
  });

  test.each([
    ["a wrong-kind job payload", `job:${DELEGATE}`],
    ["a wrong-kind agent payload", `agent:${JOB}`],
    ["a watch under agent", `agent:${WATCH}`],
    ["a bad UUIDv7 job payload", `job:job_${WRONG_VERSION}_000000000123`],
    ["a truncated job id", `job:${JOB.slice(0, -1)}`],
    ["an overlong raw id", `${JOB}x`],
    ["a bad UUIDv7 raw delegate", `dlg_${WRONG_VERSION}`],
    ["a lowercased raw id", JOB.toLowerCase()],
  ])("rejects %s", (_name, href) => {
    expect(parseEntityLink(href)).toBeUndefined();
  });

  test.each([
    ["task zero", "task:0"],
    ["a negative task", "task:-1"],
    ["a leading-zero task", "task:01"],
    ["a fractional task", "task:1.5"],
    ["a word task", "task:abc"],
    ["a spaced task", "task: 3"],
    ["a task past the safe integer range", "task:9007199254740992"],
    ["a huge task", "task:999999999999999999999"],
  ])("rejects %s", (_name, href) => {
    expect(parseEntityLink(href)).toBeUndefined();
  });

  test.each([
    ["a bare session payload", "session:bare"],
    ["an empty session source", "session::thread"],
    ["an empty session thread", "session:local:"],
    ["a session parent traversal", "session:local:.."],
    ["a session slash", "session:local/thread"],
    ["an empty session payload", "session:"],
    ["a two-colon empty tail", "session:local:thread:"],
  ])("rejects %s", (_name, href) => {
    expect(parseEntityLink(href)).toBeUndefined();
  });

  test.each([
    ["a leading space", ` job:${JOB}`],
    ["a trailing newline", `job:${JOB}\n`],
    ["an inner tab", "task:\t3"],
    ["a non-breaking space", `job:${JOB}\u00a0`],
    ["a NUL", `job:${JOB}\u0000`],
    ["a DEL control", `job:${JOB}\u007f`],
    ["a C1 control", `job:${JOB}\u009f`],
  ])("rejects %s", (_name, href) => {
    expect(parseEntityLink(href)).toBeUndefined();
  });
});
