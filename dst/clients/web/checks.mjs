// What the selftests of both client kinds share: getting to an open session, where a message shows, and crashing a
// client at every point of one action.

import assert from "node:assert/strict";
import { sha } from "../lib/pictures.mjs";
import { EPOCH, HostProcess, Sim, TOKEN } from "./driver.mjs";
import { FakeHub, REF } from "./fakehub.mjs";

export const PIXEL = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";
export const methodOf = (frame) => JSON.parse(frame).method;

export async function opened(host, options) {
  const s = new Sim(host, { hub: new FakeHub(EPOCH), ...options });
  await s.reset();
  await s.boot();
  await s.pass(1500);
  const connect = s.effects.find((e) => e.t === "ws.connect");
  assert.deepEqual([connect.url, connect.token], ["wss://hub.test/rpc", TOKEN]);
  const list = await s.view();
  assert.equal(list.connected, true);
  // A narrow page shows no list beside the session, and the phone folds its idle sessions.
  if (s.options.width >= 900) assert.deepEqual(list.sessions.map((r) => r.ref), [REF]);
  await openSession(s);
  const { open } = await s.view();
  assert.equal(open.loading, false);
  assert.deepEqual(open.rows.map((r) => r.kind), ["user", "assistant"]);
  return s;
}
export async function openSession(s) {
  assert.equal((await s.act({ do: "open", session: REF })).taken, true);
  await s.pass(500);
}

// Every place the open session shows `text`: transcript, pending rows and the composer.
export function places(view, text) {
  const { rows, pending, draft } = view.open;
  return [
    ...rows.filter((r) => r.kind === "user" && r.text.includes(text)).map(() => "transcript"),
    ...pending.filter((r) => r.text.includes(text)).map(() => "pending"),
    ...(draft.text.includes(text) ? ["draft"] : []),
  ];
}

export function onceOnly(s, text) {
  const ids = new Set(s.hub.received.filter((r) => r.text?.includes(text)).map((r) => r.clientMutationId));
  assert.equal(ids.size, 1, `one identity for ${text}, got ${[...ids]}`);
  assert.equal(s.hub.applied.filter((id) => ids.has(id)).length, 1);
}

// The end of an action, however long it takes.
export async function acted(s, action, client = "a") {
  const result = await s.act(action, client);
  if (!result.pending) return result;
  const end = () => s.ended.get(`${client} ${result.act}`);
  for (let waited = 0; end() === undefined; waited += 200) {
    assert.ok(waited < 300_000, `${action.do} ends`);
    await s.pass(200);
  }
  return end();
}
// Everything `client` can show, by region. `of` names the regions wanted.
const endOfSurvey = (s, client, of) => acted(s, { do: "survey", ...(of === undefined ? {} : { of }) }, client);
export async function surveyed(s, client = "a", of) {
  const { taken, reason } = await endOfSurvey(s, client, of);
  assert.ok(taken, reason);
  return (await s.op({ op: "screen", client })).result;
}
// The lines only one of two screens has, as [region, line, line of the other].
export function differences(one, other) {
  const found = [];
  for (const region of new Set([...Object.keys(one), ...Object.keys(other)])) {
    const [a, b] = [one[region] ?? [], other[region] ?? []];
    for (let i = 0; i < Math.max(a.length, b.length); i++) if (a[i] !== b[i]) found.push([region, a[i], b[i]]);
  }
  return found;
}

async function start(s, client) {
  await s.boot(client, `profile ${client}`);
  await s.pass(1500);
  assert.equal((await s.act({ do: "open", session: REF }, client)).taken, true);
  await s.pass(500);
}

// Every page opens and stays open, but for the `missing` ones, which this session has nothing for. Each of the `kept`
// ones, left open while the connection was lost and the title changed, says what it says on a client that opens it only
// then.
export async function visits(s, kept, missing = []) {
  const { pages } = JSON.parse(await s.host.send({ op: "hello" })).result;
  for (const page of pages) {
    const { taken, reason } = await acted(s, { do: "visit", page, more: 1 });
    assert.equal(taken, !missing.includes(page), `${page}: ${reason}`);
    if (taken && page !== "sessions") assert.ok((await s.view()).pages?.includes(page), page);
  }
  assert.equal((await acted(s, { do: "draft", text: "unsent words" })).taken, true);
  assert.deepEqual(places(await s.view(), "unsent words"), ["draft"]);
  assert.equal((await acted(s, { do: "visit", page: "overview about it" })).taken, false);
  for (const [i, page] of kept.entries()) {
    assert.equal((await acted(s, { do: "visit", page })).taken, true);
    await s.drop();
    s.hub.rename(`name ${i}`);
    await s.pass(5000);
    const client = `b${i}`;
    await start(s, client);
    assert.equal((await acted(s, { do: "visit", page }, client)).taken, true);
    await s.pass(1000);
    const region = `page ${page}`;
    const [old, fresh] = [await surveyed(s, "a", ["page"]), await surveyed(s, client, ["page"])];
    assert.ok(old[region].length > 0);
    assert.deepEqual(old[region], fresh[region]);
    assert.deepEqual((await surveyed(s, "a", ["page", "corrected", page])).corrected, []);
    assert.ok((await s.view()).pages.includes(page));
    // A survey ends where it began, a second one too.
    const { path } = await s.view();
    for (let n = 0; n < 2; n++) {
      await surveyed(s, "a", ["schedules"]);
      assert.equal((await s.view()).path, path);
    }
    await s.kill(client);
  }
  return s;
}

// A note is saved once, some time after its field was left, and shows on another client.
export async function notes(s, region) {
  assert.equal((await acted(s, { do: "notes", text: "buy milk" })).taken, true);
  await s.pass(15_000);
  const ids = new Set(s.hub.received.filter((r) => r.method === "notes/human/set").map((r) => r.clientMutationId));
  assert.equal(ids.size, 1);
  assert.equal(s.hub.humanNote, "buy milk");
  await start(s, "b");
  for (const client of ["a", "b"]) assert.ok((await surveyed(s, client, [region]))[region].some((line) => line.endsWith("= buy milk")), client);
  return s;
}

// What a person sets about a session reaches the hub and shows, on this client and on one that starts afterwards. What
// is not offered is refused and changes nothing. `unset` says whether the client lets go of a chosen effort.
export async function settings(s, unset) {
  const { hub } = s;
  const done = async (action) => {
    const { taken, reason } = await acted(s, action);
    await s.pass(500);
    assert.equal(taken, true, `${JSON.stringify(action)}: ${reason}`);
  };
  const refused = async (action) => assert.equal((await acted(s, action)).taken, false, JSON.stringify(action));
  const shown = async (client = "a") => {
    const { open } = await s.view(client);
    return { title: open.title, model: open.model, effort: open.effort, goal: open.goal, requests: open.requests.map((r) => r.id) };
  };
  await done({ do: "model", model: "sim-2" });
  await refused({ do: "model", model: "no such model" });
  await done({ do: "effort", level: "low" });
  if (unset) {
    await done({ do: "effort", level: "" });
    assert.equal(hub.effort, "");
  }
  await done({ do: "effort", level: "high" });
  await refused({ do: "effort", level: "no such level" });
  assert.deepEqual([hub.model, hub.effort], ["sim-2", "high"]);
  await refused({ do: "goal", objective: "" });
  await done({ do: "goal", objective: "win it" });
  await done({ do: "goal", objective: "win more" });
  assert.equal(hub.goal.objective, "win more");
  await done({ do: "rename", title: "settled" });
  await done({ do: "compact" });
  assert.equal(hub.compactions, 1);
  await refused({ do: "approve" });
  await s.publish(hub.escalate("e1", "/etc/one"), hub.escalate("e2", "/etc/two"), hub.escalate("e3", "/etc/three"));
  await s.pass(500);
  const [{ choices }] = (await s.view()).open.requests;
  await refused({ do: "approve", choice: "no such choice" });
  await done({ do: "approve", id: "e1", choice: choices[0] });
  await done({ do: "deny" });
  await start(s, "b");
  assert.deepEqual(await shown(), await shown("b"));
  assert.deepEqual(await shown(), { title: "settled", model: "sim/sim-2", effort: "high", goal: { objective: "win more", status: "active" }, requests: ["e3"] });
  await done({ do: "approve", id: "e3" });
  assert.deepEqual(hub.decided, { e1: true, e2: false, e3: true });
  for (const [id, action, option] of [["p1", { do: "approve", choice: "always" }, "opt-always"], ["p2", { do: "approve" }, "opt-yes"], ["p3", { do: "deny" }, "opt-no"]]) {
    await s.publish(hub.ask(id, "Run it?"));
    await s.pass(500);
    assert.deepEqual((await shown()).requests, [id]);
    await done(action);
    assert.equal(hub.decided[id], option);
  }
  assert.deepEqual((await shown()).requests, []);
  await done({ do: "goal", objective: "" });
  assert.equal(hub.goal, null);
  assert.equal((await shown()).goal, undefined);
  return s;
}

// A message becomes the start of another session, as it was or in other words, and this session stays as it is. The
// new one opens beside it on a wide page.
export async function forks(s) {
  const { hub } = s;
  const beside = s.options.width >= 900;
  const last = () => hub.sessions.at(-1);
  const texts = (session) => session.turns.flatMap((turn) => turn.items.map((item) => item.text));
  const shown = async () => {
    const { open, panes = [open] } = await s.view();
    assert.equal(open.ref, beside ? REF : last().ref);
    return panes.find((p) => p.ref === last().ref);
  };
  assert.equal((await acted(s, { do: "send", text: "second question" })).taken, true);
  hub.finishTurn("second answer");
  await s.publish(hub.updated(hub.turns.at(-1), hub.turns.at(-1).items), hub.status());
  await s.pass(500);
  const { key } = (await s.view()).open.rows.find((r) => r.text === "second question");
  const before = texts(hub);
  assert.equal((await acted(s, { do: "fork", key: "no such message" })).taken, false);
  assert.equal(hub.sessions.length, 1);
  assert.equal((await acted(s, { do: "fork", key })).taken, true);
  await s.pass(1500);
  assert.deepEqual([hub.sessions.length, (await shown()).draft.text, texts(last())], [2, "second question", before.slice(0, 2)]);
  for (const text of ["in other words", undefined]) {
    await openSession(s);
    assert.equal((await acted(s, { do: "fork", ...(text === undefined ? {} : { key, text }) })).taken, true);
    await s.pass(1500);
    assert.deepEqual(texts(last()), text === undefined ? before.slice(0, 2) : [...before.slice(0, 2), text]);
    assert.equal((await shown()).draft.text, text === undefined ? "second question" : "");
  }
  assert.equal(hub.sessions.length, 4);
  assert.deepEqual(texts(hub), before);
  return s;
}

// A person orders the list, ends a session and deletes it, from the session itself and from the list, which `list` shows.
export async function organize(s, list) {
  const { hub } = s;
  const project = "work-demo";
  const act = async (action, taken = true) => {
    assert.equal((await acted(s, action)).taken, taken, `${action.do} is ${taken ? "" : "not "}taken`);
    await s.pass(1000);
  };
  const listed = async () => {
    const view = await s.view();
    return { refs: view.sessions.map((r) => r.ref).sort(), pins: view.pins, favorites: view.projects.filter((p) => p.favorite).map((p) => p.key) };
  };
  const members = () => hub.sections.map(({ name, refs }) => [name, ...refs]);
  await act({ do: "pin", section: "First" });
  for (const section of ["Second", "First"]) {
    await act({ do: "unpin" });
    await act({ do: "pin", section });
  }
  assert.deepEqual(members(), [["First", REF], ["Second"]]);
  await act({ do: "delete" }, false);
  await list();
  assert.deepEqual((await listed()).pins, [{ section: "First", sessions: [REF] }]);
  await act({ do: "favorite", project, on: false }, false);
  await act({ do: "favorite", project });
  await act({ do: "favorite", project }, false);
  assert.deepEqual([hub.favorite, (await listed()).favorites], [true, [project]]);
  await act({ do: "favorite", project, on: false });
  assert.deepEqual([hub.favorite, (await listed()).favorites], [false, []]);
  await openSession(s);
  await act({ do: "unpin" });
  assert.deepEqual(members(), [["First"], ["Second"]]);
  await act({ do: "end" });
  assert.deepEqual([hub.ended, (await s.view()).open.status], [true, "notLoaded"]);
  await act({ do: "end" }, false);
  const other = Object.assign(new FakeHub(hub.now, hub), { title: "another" });
  await s.publish(hub.list(other));
  await s.pass(1000);
  await act({ do: "delete" });
  assert.deepEqual([hub.sessions, (await s.view()).open], [[other], undefined]);
  await list();
  await act({ do: "delete", session: other.ref }, false);
  await act({ do: "end", session: other.ref });
  assert.deepEqual([other.ended, (await listed()).pins], [true, undefined]);
  await act({ do: "delete", session: other.ref });
  await list();
  assert.deepEqual([hub.sessions, (await listed()).refs], [[], []]);
  return s;
}

// A picture shows as the bytes that came for it. One that was lost on the way or came as something else is seen, and one
// the server let the device keep is not asked for again.
export async function pictures(s, reopen) {
  const asked = () => s.effects.filter((e) => e.t === "http" && s.hub.pictures.has(new URL(e.url).pathname)).length;
  const shown = async (client) => (await s.view(client)).open.rows.findLast((r) => r.images.length > 0).images;
  assert.equal((await s.act({ do: "send", text: "look", images: [{ name: "a.png", bytes: PIXEL }] })).taken, true);
  await s.pass(3000);
  await finish(s, "seen");
  const [{ body }] = s.hub.pictures.values();
  const name = sha(body);
  assert.deepEqual(await shown("a"), [name]);
  const own = (await surveyed(s, "a", ["transcript"])).transcript;
  assert.ok(own.some((line) => line.includes(name)));
  const before = asked();
  assert.ok(before > 0);
  await s.kill("a", "crash");
  await reopen(s);
  await s.pass(1000);
  assert.deepEqual(await shown("a"), [name]);
  assert.equal(asked(), before);
  const { http } = s.hub;
  const bytes = Buffer.from(body, "base64");
  // The width of the picture.
  bytes[19] = 2;
  const answers = [{ error: "network" }, { status: 200, headers: {}, body: bytes.subarray(0, 8).toString("base64") }, { status: 200, headers: {}, body: bytes.toString("base64") }];
  for (const [i, answer] of answers.entries()) {
    s.hub.http = () => answer;
    await start(s, `c${i}`);
    // A client asks again for a picture that failed, and says that it is broken only once it has given up.
    await s.pass(20000);
    const [found] = await shown(`c${i}`);
    if (i < 2) assert.equal(found, `broken:${name}`);
    else assert.ok(/^[0-9a-f]{16}$/.test(found) && found !== name);
    assert.notDeepEqual((await surveyed(s, `c${i}`, ["transcript"])).transcript, own);
    await s.kill(`c${i}`);
  }
  s.hub.http = http;
  return s;
}

// Two clients on the same data show the same everywhere, whatever this one has folded, drafted or left open. One that
// missed a change of title differs in the lines with that title and in no other.
export async function survey(s, regions) {
  await s.act({ do: "draft", text: "unsent words" });
  await start(s, "b");
  const before = await s.view();
  const old = await surveyed(s);
  assert.deepEqual(await s.view(), before);
  for (const region of regions) assert.ok(old[region]?.length > 0, region);
  assert.deepEqual(differences(old, await surveyed(s, "b")), []);
  const frames = s.hub.rename("another name");
  for (const [conn, { client }] of [...s.links]) if (client === "b") for (const f of frames) await s.op({ op: "ws", client, conn, event: "message", data: JSON.stringify(f) });
  await s.pass(500);
  const [stale, told] = [await surveyed(s, "a", ["sessions", "session"]), await surveyed(s, "b", ["sessions", "session"])];
  await start(s, "c");
  assert.deepEqual(differences(told, await surveyed(s, "c", ["sessions", "session"])), []);
  const missed = differences(stale, told);
  assert.ok(missed.length > 0);
  for (const [region, was, is] of missed) assert.equal(was.replace("hello world", "another name"), is, region);
  // A page whose answer never comes is named, and what it shows meanwhile can be read.
  s.hub.silent.add("evener/host/list");
  const stopped = await endOfSurvey(s, "c", ["settings hosts"]);
  assert.equal(stopped.taken, false);
  assert.match(stopped.reason, /evener\/host\/list/);
  assert.ok((await s.op({ op: "screen", client: "c" })).result["settings hosts"].length > 0);
  return s;
}

// The running turn answers and ends.
export async function finish(s, text) {
  const turn = s.hub.active;
  await s.publish(s.hub.delta(text));
  const item = s.hub.finishTurn(text);
  await s.publish(s.hub.updated(turn, [item]), s.hub.status());
  await s.pass(1000);
}

// Crashes the sending client at every point of one send and starts it again. `unit` is what a point counts: event
// loop tasks, or steps, the writes and frames that leave the client. Where the message is afterwards is the product's
// doing, so it is reported; what the host itself must keep is checked.
async function crashEverywhere(host, options, reopen, unit) {
  const outcomes = {};
  for (let after = 1; ; after++) {
    const s = await opened(host, options);
    await s.raw({ op: "arm", client: "a", [`crashAfter${unit}`]: after });
    const { crashed } = await s.op({ op: "act", client: "a", action: { do: "send", text: "hi there" } });
    if (!crashed) return `${after - 1} ${unit.toLowerCase()}: ${Object.entries(outcomes).map(([k, v]) => `${k} ${v[0]}-${v.at(-1)}`).join(", ")}`;
    await s.pass(500);
    await reopen(s);
    await s.pass(5000);
    const seen = places(await s.view(), "hi there");
    assert.ok(s.hub.applied.length <= 1);
    assert.equal(seen.filter((place) => place === "transcript").length, s.hub.applied.length);
    assert.deepEqual(s.uncaught, []);
    const outcome = seen.join("+") || "gone";
    (outcomes[outcome] ??= []).push(after);
  }
}

async function runAll(host, scenarios, variants) {
  const digests = {};
  for (const options of variants) {
    for (const [name, run] of Object.entries(scenarios)) {
      const label = `${name} ${JSON.stringify(options)}`;
      try {
        const s = await run(host, { options });
        assert.deepEqual(s.uncaught, []);
        digests[label] = s.digest.digest("hex").slice(0, 16);
      } catch (cause) {
        throw new Error(label, { cause });
      }
    }
  }
  return digests;
}

export async function selftest({ kind, command, scenarios, variants, reopen, resets, launch }) {
  const host = new HostProcess(command);
  assert.equal(JSON.parse(await host.send({ op: "hello" })).result.kind, kind);
  const first = await runAll(host, scenarios, variants);
  console.log(`ok   ${Object.keys(first).length} scenarios`);
  assert.deepEqual(await runAll(host, scenarios, variants), first);
  console.log("ok   same bytes from a reused process");
  const other = new HostProcess(command);
  assert.deepEqual(await runAll(other, scenarios, variants), first);
  await other.close();
  console.log("ok   same bytes from a fresh process");
  for (const unit of ["Tasks", "Steps"]) {
    console.log(`ok   where a message is after a crash at each point of its send, ${await crashEverywhere(host, { options: variants[0] }, reopen, unit)}`);
  }
  if (resets > 0) {
    const memory = async () => JSON.parse(await host.send({ op: "memory" })).result;
    const marks = [await memory()];
    for (let i = 1; i <= resets; i++) {
      const s = new Sim(host, { hub: new FakeHub(EPOCH), seed: i, options: variants[i % variants.length] });
      await s.reset();
      await launch(s, i % 8 === 0);
      if (i % Math.ceil(resets / 5) === 0) marks.push(await memory());
    }
    console.log(`ok   ${resets} more launches and resets: heap ${marks.map((m) => m.heap).join(" ")} MB, rss ${marks.map((m) => m.rss).join(" ")} MB`);
  }
  await host.close();
}
export const resetsAsked = () => {
  const at = process.argv.indexOf("--resets");
  return at > 0 ? Number(process.argv[at + 1]) : 0;
};
