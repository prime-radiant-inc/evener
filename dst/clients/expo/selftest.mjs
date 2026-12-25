// End-to-end check of the Expo client host over its real stdin/stdout protocol.
//   node selftest.mjs [--resets 10000]
// The phone's version of ../web/selftest.mjs: the app on SQLite, sent to the background, killed and started again.

import assert from "node:assert/strict";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { acted, finish, forks, methodOf, notes, onceOnly, opened, openSession, organize, pictures, PIXEL, places, resetsAsked, selftest, settings, survey, visits } from "../web/checks.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
async function relaunch(s) {
  await s.boot();
  await s.pass(1500);
  await openSession(s);
}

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
    await s.pass(30_000);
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
    assert.equal((await s.act({ do: "send", text: "hi there", images: [{ name: "a.png", bytes: PIXEL }] })).taken, true);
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
    await relaunch(s);
    await s.pass(5000);
    onceOnly(s, "hi there");
    assert.deepEqual(places(await s.view(), "hi there"), ["transcript"]);
    return s;
  },
  async "a message kept while offline and across a crash"(host, options) {
    const s = await opened(host, options);
    s.refuse = true;
    await s.drop("a");
    await s.pass(500);
    assert.equal((await s.act({ do: "send", text: "hi there" })).taken, true);
    assert.deepEqual(places(await s.view(), "hi there"), ["pending"]);
    await s.kill("a", "crash");
    s.refuse = false;
    await relaunch(s);
    await s.pass(5000);
    onceOnly(s, "hi there");
    assert.deepEqual(places(await s.view(), "hi there"), ["transcript"]);
    return s;
  },
  async "six messages waiting for a connection"(host, options) {
    const s = await opened(host, options);
    s.refuse = true;
    await s.drop("a");
    await s.pass(500);
    const sent = Array.from({ length: 6 }, (_, i) => `message ${i}`);
    for (const text of sent) assert.equal((await s.act({ do: "send", text })).taken, true);
    const { pending, moreQueued } = (await s.view()).open;
    assert.deepEqual(pending.map((p) => p.text), sent);
    assert.ok(moreQueued > 0);
    const folded = pending.filter((p) => p.offScreen);
    assert.deepEqual(folded, pending.slice(-moreQueued));
    assert.equal((await s.act({ do: "latest" })).taken, true);
    // The ones the list only counts can be taken back too.
    assert.equal((await s.act({ do: "remove-pending", key: folded.at(-1).key })).taken, true);
    assert.equal((await s.act({ do: "edit-pending", key: folded.at(-2).key })).taken, true);
    await s.pass(500);
    const { open, path } = await s.view();
    assert.equal(path, "Conversation");
    assert.deepEqual([open.pending.map((p) => p.text), open.draft.text], [sent.slice(0, 4), sent[4]]);
    s.refuse = false;
    await s.pass(60_000);
    for (const text of sent.slice(0, 4)) onceOnly(s, text);
    assert.equal(s.hub.applied.length, 4);
    return s;
  },
  async "the background while a reply is due"(host, options) {
    const s = await opened(host, options);
    s.fate = (frame) => (methodOf(frame) === "turn/start" ? "lose" : "deliver");
    await s.act({ do: "send", text: "hi there" });
    await s.op({ op: "visibility", client: "a", state: "frozen" });
    s.fate = () => "deliver";
    const sent = s.hub.received.length;
    await s.pass(600_000);
    assert.equal(s.hub.received.length, sent);
    await s.op({ op: "visibility", client: "a", state: "visible" });
    await s.pass(30_000);
    onceOnly(s, "hi there");
    assert.deepEqual(places(await s.view(), "hi there"), ["transcript"]);
    return s;
  },
  async "a draft kept across an orderly close"(host, options) {
    const s = await opened(host, options);
    await s.act({ do: "draft", text: "unsent words" });
    await s.kill("a", "close");
    await relaunch(s);
    assert.deepEqual(places(await s.view(), "unsent words"), ["draft"]);
    return s;
  },
  async "everything two clients show"(host, options) {
    const s = await opened(host, options);
    return survey(s, ["sessions", "session", "transcript", "transcript full", "session menu", "overview tasks", "overview session info", "settings hosts"]);
  },
  "pages left open": async (host, options) => visits(await opened(host, options), ["overview session info", "overview notes and links", "settings hosts"], ["overview files"]),
  "a shared note": async (host, options) => notes(await opened(host, options), "overview notes and links"),
  "a picture": async (host, options) => pictures(await opened(host, options), relaunch),
  "what a person sets": async (host, options) => settings(await opened(host, options), false),
  "a session from a message": async (host, options) => forks(await opened(host, options)),
  async "order in the list"(host, options) {
    const s = await opened(host, options);
    return organize(s, async () => {
      while ((await s.view()).path !== "Sessions") await s.act({ do: "leave" });
    });
  },
  async "a failed answer goes on, and a helper stops"(host, options) {
    const s = await opened(host, options);
    const { hub } = s;
    assert.equal((await s.act({ do: "retry-turn" })).taken, false);
    assert.equal((await s.act({ do: "send", text: "first try" })).taken, true);
    const turn = hub.failTurn("the model gave up");
    await s.publish(hub.updated(turn, turn.items), hub.status());
    await s.pass(500);
    assert.equal((await s.act({ do: "retry-turn" })).taken, true);
    await s.pass(500);
    assert.equal(hub.turns.length, 3);
    assert.equal((await s.act({ do: "retry-turn" })).taken, false);
    await s.publish(hub.help("look around"), hub.help("look elsewhere"));
    await s.pass(500);
    const [one, other] = hub.helpers;
    assert.equal((await acted(s, { do: "stop-helper", helper: "local:none" })).taken, false);
    assert.equal((await acted(s, { do: "stop-helper", helper: other.childRef })).taken, true);
    assert.deepEqual([one.terminal, other.terminal], [false, true]);
    assert.equal((await acted(s, { do: "stop-helper" })).taken, true);
    assert.equal(one.terminal, true);
    assert.equal((await acted(s, { do: "stop-helper" })).taken, false);
    assert.equal((await s.view()).open.ref, s.hub.ref);
    return s;
  },
  async "a full disk"(host, options) {
    const s = await opened(host, options);
    await s.raw({ op: "storage", profile: "p", fault: "quota" });
    await s.act({ do: "send", text: "hi there" });
    await s.pass(5000);
    assert.ok(places(await s.view(), "hi there").length > 0, "the message is still visible somewhere");
    return s;
  },
};

await selftest({
  kind: "expo",
  command: path.join(here, "run.sh"),
  scenarios: SCENARIOS,
  variants: [{}, { width: 360, height: 640, fontScale: 1.3 }],
  reopen: relaunch,
  resets: resetsAsked(),
  async launch(s, deep) {
    await s.boot();
    await s.pass(deep ? 1500 : 400);
    if (deep) await openSession(s);
  },
});
