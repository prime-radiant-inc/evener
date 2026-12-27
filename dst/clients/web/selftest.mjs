// End-to-end check of the web client host over its real stdin/stdout protocol.
//   node selftest.mjs [--resets 10000]
// Scripts a fake hub through sends, lost replies, crashes at every point of a send, storage faults and two tabs, and
// requires one identity per message, nothing lost, and byte-identical answers from fresh and reused processes.

import assert from "node:assert/strict";
import { finish, forks, methodOf, notes, onceOnly, opened, organize, pictures, PIXEL, places, resetsAsked, selftest, settings, survey, visits } from "./checks.mjs";
import { REF } from "./fakehub.mjs";

const PANE = `/s/${encodeURIComponent(REF)}`;

const reopen = (s) => s.boot("a", "p", PANE);

const SCENARIOS = {
  async "a reply lost with the connection"(host, options) {
    const s = await opened(host, options);
    let fate = "mute";
    s.fate = (frame) => (methodOf(frame) === "turn/start" ? fate : "deliver");
    assert.equal((await s.act({ do: "send", text: "hi there" })).taken, true);
    const during = await s.view();
    assert.equal(during.connected, false);
    assert.deepEqual(places(during, "hi there"), ["pending"]);
    fate = "deliver";
    await s.pass(5000);
    onceOnly(s, "hi there");
    assert.deepEqual(places(await s.view(), "hi there"), ["transcript"]);
    await finish(s, "an answer");
    const { open } = await s.view();
    assert.equal(open.status, "idle");
    assert.equal(open.rows.at(-1).text, "an answer");
    return s;
  },
  async "a request the hub never saw"(host, options) {
    const s = await opened(host, options);
    let losses = 3;
    s.fate = (frame) => (methodOf(frame) === "turn/start" && losses-- > 0 ? "lose" : "deliver");
    await s.act({ do: "send", text: "hi there", images: [{ name: "a.png", bytes: PIXEL }] });
    await s.pass(60_000);
    onceOnly(s, "hi there");
    assert.deepEqual(places(await s.view(), "hi there"), ["transcript"]);
    return s;
  },
  async "a crash before the reply"(host, options) {
    const s = await opened(host, options);
    s.fate = (frame) => (methodOf(frame) === "turn/start" ? "mute" : "deliver");
    await s.act({ do: "send", text: "hi there" });
    await s.kill("a", "crash");
    s.fate = () => "deliver";
    await s.pass(1000);
    await s.boot("a", "p", PANE);
    await s.pass(5000);
    onceOnly(s, "hi there");
    assert.deepEqual(places(await s.view(), "hi there"), ["transcript"]);
    return s;
  },
  async "a draft kept across an orderly close"(host, options) {
    const s = await opened(host, options);
    await s.act({ do: "draft", text: "unsent words" });
    await s.kill("a", "close");
    await s.boot("a", "p", PANE);
    await s.pass(3000);
    assert.deepEqual(places(await s.view(), "unsent words"), ["draft"]);
    return s;
  },
  async "two tabs of one browser"(host, options) {
    const s = await opened(host, options);
    await s.boot("b", "p", PANE);
    await s.pass(3000);
    let fate = "lose";
    s.fate = (frame) => (methodOf(frame) === "turn/start" ? fate : "deliver");
    await s.act({ do: "send", text: "hi there" });
    await s.kill("a", "crash");
    fate = "deliver";
    await s.pass(60_000);
    onceOnly(s, "hi there");
    assert.deepEqual(places(await s.view("b"), "hi there"), ["transcript"]);
    return s;
  },
  async "everything two clients show"(host, options) {
    const s = await opened(host, options);
    return survey(s, ["sessions", "session", "transcript", "session menu", "overview about", "overview tasks", "schedules", "settings hosts"]);
  },
  "pages left open": async (host, options) => visits(await opened(host, options), ["overview about", "session notes", "settings hosts"]),
  "a shared note": async (host, options) => notes(await opened(host, options), "session notes"),
  "a picture": async (host, options) => pictures(await opened(host, options), reopen),
  "what a person sets": async (host, options) => settings(await opened(host, options), true),
  "a session from a message": async (host, options) => forks(await opened(host, options)),
  async "order in the list"(host, options) {
    const s = await opened(host, options);
    return organize(s, () => s.act({ do: "visit", page: "sessions" }));
  },
  async "full storage"(host, options) {
    const s = await opened(host, options);
    const struck = async (fault, ms) => (await s.raw({ op: "storage", profile: "p", fault, ms })).result.struck;
    assert.deepEqual([await struck("slow", 50), await struck("quota")], [false, false]);
    await s.act({ do: "send", text: "hi there" });
    assert.deepEqual([await struck("quota"), await struck("quota")], [true, false]);
    await s.pass(5000);
    const seen = places(await s.view(), "hi there");
    assert.ok(seen.length > 0, "the message is still visible somewhere");
    return s;
  },
};

await selftest({
  kind: "web",
  scenarios: SCENARIOS,
  variants: [{ width: 1280 }, { width: 430 }],
  reopen,
  resets: resetsAsked(),
  async launch(s, deep) {
    await s.boot("a", "p", deep ? PANE : "/");
    await s.pass(deep ? 1500 : 400);
  },
});
