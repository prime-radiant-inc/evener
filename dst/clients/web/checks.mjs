// What the selftests of both client kinds share: getting to an open session, where a message shows, and crashing a
// client at every point of one action.

import assert from "node:assert/strict";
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

// Everything `client` can show, by region. `of` names the regions wanted.
async function endOfSurvey(s, client, of) {
  const { act } = await s.act({ do: "survey", ...(of === undefined ? {} : { of }) }, client);
  for (let waited = 0; s.ended.get(`${client} ${act}`) === undefined; waited += 200) {
    assert.ok(waited < 300_000, "the survey ends");
    await s.pass(200);
  }
  return s.ended.get(`${client} ${act}`);
}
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

// Two clients on the same data show the same everywhere, whatever this one has folded, drafted or left open. One that
// missed a change of title differs in the lines with that title and in no other.
export async function survey(s, regions) {
  await s.act({ do: "draft", text: "unsent words" });
  const start = async (client) => {
    await s.boot(client, `profile ${client}`);
    await s.pass(1500);
    assert.equal((await s.act({ do: "open", session: REF }, client)).taken, true);
    await s.pass(500);
  };
  await start("b");
  const before = await s.view();
  const old = await surveyed(s);
  assert.deepEqual(await s.view(), before);
  for (const region of regions) assert.ok(old[region]?.length > 0, region);
  assert.deepEqual(differences(old, await surveyed(s, "b")), []);
  const frames = s.hub.rename("another name");
  for (const [conn, { client }] of [...s.links]) if (client === "b") for (const f of frames) await s.op({ op: "ws", client, conn, event: "message", data: JSON.stringify(f) });
  await s.pass(500);
  const [stale, told] = [await surveyed(s, "a", ["sessions", "session"]), await surveyed(s, "b", ["sessions", "session"])];
  await start("c");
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
