#!/usr/bin/env node
// Replays a simulator plan (../sim/plan.go) against the real product: the ordinary evener binary, its hub and
// daemons, and Chromium. Linux; needs the packages of cmd/evener-hub/frontend and Playwright's Chromium
// (npm ci and npx playwright install chromium there) or another one named by EVENER_CHROMIUM_PATH, an evener with the
// web app built in (make build), strace for crashes at a write and a slow disk, and root for a full disk.

import { copyFileSync, cpSync, existsSync, globSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import { parseArgs } from "node:util";
import { Client } from "./browser.mjs";
import { check, KINDS } from "./check.mjs";
import { hasStrace, Machine, TOKEN } from "./machine.mjs";
import { Link, Proxy } from "./net.mjs";
import { markersIn, Provider, unknownVerb } from "./provider.mjs";

const USAGE = `node dst/real/run.mjs --bin <evener> --plan <plan.json> [options]

  --out DIR         result.json, screenshots, logs and the saved state (default: ./real-out)
  --crash-when 'GLOB:TEXT'
                    A crash step counts writes, and the real product does not make them in the simulator's order. With
                    this, the process of the plan's crash step (or, without one, the daemon of chat 1 from its birth)
                    is killed with SIGKILL as soon as a file matching GLOB contains TEXT. GLOB is matched against the
                    end of the path, e.g. 'mutations/*.json:"applied"' or 'work/.ran:m1.0.0#1' (the moment the first
                    command runs). The simulator's -v prints the writes of a run. A crash step may carry this as "once".
  --gap MS          cut longer waits between steps to this (default: keep them)
  --calm MS         how long nothing may happen before the run counts as settled (default: 20000, as simulated)
  --headed          show the browser
  --keep            keep the private home (it is made in $TMPDIR)

Beyond the simulator's steps, {"do":"look","text":"name"} records what every client shows at that moment,
{"do":"press","on":"web-1","text":"[data-testid=x] [role=y]"} clicks a control of the open conversation, and {"do":"settle"} waits until the installation
is quiet, answering no questions.
EVENER_CHROMIUM_PATH names a Chromium or Chrome to use in place of Playwright's own.
One process has one tracer at most, so a crash, a full disk and a slow disk may follow each other but not overlap.
A problem of the kind "missed" says that a step was not carried out, or that the moment it waits for did not come. The
checks here are fewer than the simulator's; the first line of a run names the kinds they can find.
Exit code: 0 clean, 1 problems, 2 the harness failed: also when the plan cannot be played as it is written, when a page
is not the web app or cannot be read, or when the plan's first Start began no conversation although nothing disturbed it.`;

// Nobody may be reading what is printed any more; result.json has all of it.
for (const to of [process.stdout, process.stderr]) to.on("error", () => {});
// Whatever fails before main has begun, or outside of it, is a failure of the harness too.
process.on("uncaughtException", (e) => {
  console.error(`harness: ${e.stack}`);
  machine?.close(opt?.keep).finally(() => process.exit(2)) ?? process.exit(2);
});
let machine;
const { values: opt } = parseArgs({
  options: { bin: { type: "string" }, plan: { type: "string" }, out: { type: "string", default: "real-out" }, "crash-when": { type: "string" }, gap: { type: "string" }, calm: { type: "string", default: "20000" }, headed: { type: "boolean" }, keep: { type: "boolean" }, help: { type: "boolean" } },
});
if (opt.help || !opt.bin || !opt.plan) {
  console.error(USAGE);
  process.exit(opt.help ? 0 : 2);
}

const plan = JSON.parse(readFileSync(opt.plan, "utf8"), (key, v, { source }) => (key === "seed" && typeof v === "number" ? JSON.rawJSON(source) : v)); // a seed has 64 bits
const out = path.resolve(opt.out);
const calm = Number(opt.calm);
for (const name of ["calm", "gap"]) {
  if (opt[name] !== undefined && !(Number(opt[name]) > 0)) {
    console.error(`--${name} is a number of ms above 0, not ${opt[name]}`);
    process.exit(2);
  }
}
// The names of files are matched against patterns, stand in PATH, and are read from what strace prints.
if (!/^[\w./ ,=~+-]+$/.test(os.tmpdir())) {
  console.error(`TMPDIR has characters in its path that nothing here copes with: ${os.tmpdir()}`);
  process.exit(2);
}
mkdirSync(out, { recursive: true });
rmSync(path.join(out, "result.json"), { force: true }); // whatever ends this run early, nobody takes the last one's for its own
const began = performance.now();
const now = () => Math.round(performance.now() - began);
const log = [];
const note = (who, what, detail = "") => {
  log.push({ at: now(), who, what, detail });
  console.log(`${(now() / 1000).toFixed(3).padStart(9)}s ${who.padEnd(9)} ${what.padEnd(8)} ${detail}`);
};
const sleep = (ms) => new Promise((r) => setTimeout(r, Math.max(0, ms)));

machine = new Machine({ root: mkdtempSync(path.join(os.tmpdir(), "real-")), bin: opt.bin, note, failed: (detail) => problems.push({ kind: "broken", detail }) });
const provider = new Provider({ seed: plan.seed?.rawJSON, think: plan.think, workDir: machine.path("work"), now });
const clients = new Map();
const profiles = new Map();
const chats = new Map(); // slot -> {slot, first, id, file, daemon, instead}
const finished = []; // starts for which a person first finished an earlier one: {step, why, chat, earlier}
const sent = [];
const ends = [];
const looks = {}; // name -> client -> {view, words}
const undo = []; // faults that have yet to end
const awaited = new Map(); // step -> what it still waits for
const problems = [];
let browser;

// ---- clients ----

async function profileOf(name) {
  if (!profiles.has(name)) {
    const proxy = await new Proxy(machine.hubPort).listen();
    const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, deviceScaleFactor: 2 });
    profiles.set(name, { name, proxy, context, origin: `http://127.0.0.1:${proxy.port}`, login: `/auth/${TOKEN}` });
  }
  return profiles.get(name);
}
async function addClient({ id, profile }) {
  const p = await profileOf(profile || `p-${id}`);
  const link = new Link(id, plan.slow);
  p.proxy.links.push(link);
  const c = new Client({ id, profile: p, link, note });
  clients.set(id, c);
  await c.start();
  return c;
}
// Waits, on a slow machine for up to a minute, until every page is connected and as it should be. Names those that are not.
async function ready(test = () => true) {
  const late = [];
  for (const c of [...clients.values()].filter((c) => c.running)) {
    if (!(await until(60000, async () => c.answer >= 400 || ((v) => v?.connected && test(v))(await c.view()), 250)) || c.answer >= 400) late.push(c);
  }
  return late;
}
async function act(c, action) {
  const r = c === undefined ? { taken: false, why: "no such client" } : await c.act(action);
  note(c?.id ?? "?", "act", `${action.do} taken=${r.taken} ${r.why ?? ""}`);
  return r;
}
async function submit(c, step, action) {
  const s = { marker: step.text.split(" ")[0], client: step.on, chat: step.chat, mode: step.mode ?? "", at: now(), text: step.text };
  const holds = (text) => markersIn(text).find((m) => m !== s.marker && sent.some((x) => x.marker === m && x.taken && !x.withdrawn));
  sent.push(s);
  let r = await act(c, { ...action, holds });
  if (r.again) {
    for (const x of sent) if (x.marker === r.held) x.again = true;
    await sleep(100);
    r = { ...(await act(c, { ...action, holds, pressed: true })), again: true };
  }
  if (action.do === "send") s.chat = onScreen(c, s.chat); // it may have changed while the box was cleared
  Object.assign(s, { taken: r.taken, ...(r.why ? { why: r.why } : {}) });
  if (r.covered) problems.push({ kind: "stuck", detail: `${step.on} cannot send ${s.marker}: ${r.why}` });
  return r;
}

// Records what every client shows: the view the checks use, the words on the screen (twice, to see what moves by
// itself) and a picture.
async function look(name) {
  const seen = {};
  const all = [...clients.values()].filter((c) => c.running);
  for (const c of all) seen[c.id] = { view: await c.view(), words: await c.read("words") };
  await sleep(2500);
  for (const c of all) {
    const later = await c.read("words");
    if (later === null) continue;
    seen[c.id].changes = later.rows.map((r, i) => [seen[c.id].words?.rows[i]?.says, r.says]).filter(([a, b]) => a !== b);
    if (later.header !== seen[c.id].words?.header) seen[c.id].changes.push([seen[c.id].words?.header, later.header]);
    await c.shot(path.join(out, `${name}-${c.id}.png`));
  }
  looks[name] = seen;
  note("look", name);
}

// ---- conversations ----

// Finds out which session and daemon belong to each conversation.
function identify() {
  for (const file of machine.transcripts()) {
    const id = path.basename(file, ".transcript.jsonl");
    if ([...chats.values()].some((c) => c.id === id)) continue;
    const text = readFileSync(file, "utf8");
    const c = [...chats.values()].find((c) => c.id === "" && text.includes(`${c.first} [`));
    if (c !== undefined) {
      Object.assign(c, { id, file });
      note("plan", "chat", `${c.slot} is ${id}`);
    }
  }
  for (const f of finished) if (f.earlier.id !== "") f.chat.instead = f.earlier.slot;
  for (const c of chats.values()) {
    if (c.daemon && !machine.alive(c.daemon)) {
      ends.push({ session: c.id, at: now(), why: "died" });
      note("daemon", "exit", `pid ${c.daemon} of chat ${c.slot}`);
      c.daemon = 0;
    }
    c.daemon ||= machine.daemonOf(c.id);
  }
}
async function until(ms, test, pause = 20) {
  for (const end = now() + ms; now() < end; await sleep(pause)) if (await test()) return true;
  return false;
}
// The daemon of a conversation; one that is still being born is waited for.
async function daemonOf(chat) {
  if (chat === undefined) return 0;
  if (chat.id === "") await until(10000, () => (identify(), chat.daemon));
  identify();
  return chat.daemon;
}
const refOf = (c) => `local:${c.id}`;
// The conversation that a client shows, or else `slot`.
function onScreen(c, slot) {
  if (!c?.running) return slot;
  identify();
  return [...chats.values()].find((x) => x.id && refOf(x) === c.ref())?.slot ?? slot;
}

// ---- the plan ----

// Undoes a fault after `ms`, or when the run settles.
function later(name, ms, f) {
  const x = { name, f: async () => undo.includes(x) && (undo.splice(undo.indexOf(x), 1), note("plan", "heal", name), await f()) };
  undo.push(x);
  setTimeout(() => x.f().catch(harness), ms ?? 0).unref();
}
// The same for a fault that several steps may bring about at a time: `off` ends it when the last of them is over.
const going = new Map();
function lasts(fault, name, ms, over, off) {
  going.set(fault, (going.get(fault) ?? 0) + 1);
  later(name, ms, async () => {
    over();
    going.set(fault, going.get(fault) - 1);
    if (going.get(fault) === 0) await off();
  });
}
// A step that found nobody, or was refused, leaves nothing known about what the plan is kept for.
const missed = (step, why) => problems.push({ kind: "missed", detail: `a step of this plan was not carried out: ${step.do} ${step.on ?? ""}: ${why}` });
async function stopHub(step, stop) {
  const { hub } = machine;
  if (hub === null) return missed(step, "no hub runs");
  if (step.do !== "crash") awaited.set(step, "the hub did not end"); // a crash is watched by its tracer
  hub.once("exit", () => {
    awaited.delete(step);
    later("start hub", step.for, () => machine.hub === null && machine.startHub());
  });
  await stop(hub.pid);
}
// Waits for an effect of a link on somebody, until the function that it returns is called.
function strikes(step, link, effect, otherwise) {
  awaited.set(step, otherwise);
  return link.onStrike(effect, () => awaited.delete(step));
}
// When each step comes, as if no hand took any time.
function times() {
  let [base, last, t] = [0, 0, 0];
  return plan.steps.map((s) => {
    const at = s.at ?? last;
    if (opt.gap && at - last > opt.gap) base -= at - last - opt.gap;
    last = at;
    return (t = Math.max(t, base + at));
  });
}
// Two steps that would have strace follow one process at the same time, or undefined. Nobody knows beforehand when a
// crash comes, so only the second is counted for which its tracer stays at least; one that is still there when the next
// wants in ends the run as a failure of the harness.
function clash() {
  const when = times();
  const spans = plan.steps.flatMap((s, i) => (TRACED.includes(s.do) ? [{ ...s, name: `step ${i + 1} (${s.do})`, from: when[i], to: when[i] + (s.do === "crash" ? 1000 : (s.for ?? 0)) }] : []));
  const born = plan.steps.findIndex((s) => s.do === "start" && s.chat === 1);
  if (opt["crash-when"] && born >= 0 && !spans.some((x) => x.do === "crash")) spans.push({ do: "crash", on: "daemon", chat: 1, name: "--crash-when", from: when[born], to: when[born] + 1000 });
  spans.sort((a, b) => a.from - b.from);
  const same = (a, b) => a.do !== "crash" || b.do !== "crash" || (a.on === b.on && (a.on === "hub" || a.chat === b.chat));
  return spans.flatMap((b, i) => spans.slice(0, i).filter((a) => b.from <= a.to && same(a, b)).map((a) => [a.name, b.name]))[0];
}
const TRACED = ["crash", "full", "slowdisk"];
const crashAt = (step) => ({ n: Math.max(step.n ?? 1, 1), when: step.once ?? opt["crash-when"] });

// Says why a plan cannot be replayed as it is written, or "" if it can. A plan that aims a step at one write of the
// simulated machine is a different plan without the aim: a clean result would prove nothing. So every step, mode and
// field is either done here as in ../sim/run.go or refused. Only "seed" and "yield" mean less: the machine orders the
// goroutines itself. "guards" does not hide other problems here. A step that was tried and did not happen is a problem.
//
// A plan is data, and may come from anybody. What of it reaches a file, a page or a program is taken only in the few
// forms below, before anything starts: no command, no path, no setting that could name one.
function unsupported() {
  if (![plan.clients, plan.steps].every((x) => Array.isArray(x) && x.length > 0)) return "a plan needs clients and steps";
  const named = plan.clients.find((c) => !["id", "kind"].every((k) => typeof c[k] === "string") || !NAME.test(c.profile ?? "-") || typeof (c.profile ?? "") !== "string");
  if (named) return `a client cannot be ${JSON.stringify(named)}`;
  const wild = ["slow", "think"].find((k) => !COUNT(plan[k] ?? 0));
  if (wild) return `"${wild}" is ${JSON.stringify(plan[wild])}, and no number of ms`;
  if (typeof (plan.settings ?? "") !== "string") return "the settings are no text";
  const set = plan.settings?.split("\n").find((line) => !SETTINGS.test(line));
  if (set !== undefined) return `the plan sets ${JSON.stringify(set)}, which a plan may not; what it may is in dst/sim/settings.json`;
  const other = plan.clients.find((c) => c.kind !== "web");
  if (other) return `${other.id} is a ${other.kind} client; only web clients run here`;
  // Names become parts of file names, and the proxy finds a client by its name.
  const ids = plan.clients.map((c) => c.id);
  const bad = ids.find((id, i) => !NAME.test(id) || id.startsWith("fresh") || ids.indexOf(id) !== i);
  if (bad !== undefined) return `a client cannot be named ${JSON.stringify(bad)}`;
  const odd = Object.keys(plan).find((k) => !PLAN.includes(k));
  if (odd) return `the plan has "${odd}", which nothing here follows`;
  if (plan.wake) return 'the plan has somebody go on in every conversation at the end ("wake"), which nobody does here';
  const lacks = plan.uses?.find((name) => !ONLY_STEPS.includes(name));
  if (lacks) return `the plan needs "${lacks}", which cannot be set up or checked here`;
  const crashes = plan.steps.filter((s) => s.do === "crash");
  if (opt["crash-when"] && crashes.length > 0 && crashes.every((s) => s.once)) return 'the crash of this plan says "once", so --crash-when would change nothing';
  const begun = new Set();
  for (const [i, s] of plan.steps.entries()) {
    const strange = Object.keys(s).find((k) => !STEP.includes(k));
    if (strange) return `step ${i + 1} has "${strange}", which nothing here follows`;
    const wrong = Object.keys(s).find((k) => k !== "when" && !(["at", "chat", "n", "for"].includes(k) ? COUNT(s[k]) : typeof s[k] === "string"));
    if (wrong) return `step ${i + 1} has ${JSON.stringify(s[wrong])} as "${wrong}"`;
    const aim = s.when ? "when" : s.do === "crash" && s.text && !s.once ? "text" : "";
    const hint = s.do === "crash" ? '; give the step "once" in its place, or use --crash-when' : "; take it out and give the step a time";
    if (aim && !(aim === "text" && opt["crash-when"])) return `step ${i + 1} (${s.do}) waits for a write ("${aim}"), which cannot be aimed at here${hint}`;
    if (!Object.hasOwn(DO, s.do)) return `step ${i + 1} is "${s.do}", which cannot be done here`;
    const aimed = s.do === "crash" && (s.once || opt["crash-when"]);
    if (s.do === "crash" && !aimed && s.mode !== "after") return `step ${i + 1} is a crash "${s.mode || "before"}" a write that has a number, and nobody can tell beforehand which write that will be: use "after", or "once"`;
    if (aimed && !/^[^:]+:./.test(s.once ?? opt["crash-when"])) return `step ${i + 1} waits for ${JSON.stringify(s.once ?? opt["crash-when"])}, which is not 'GLOB:TEXT'`;
    if (TRACED.includes(s.do) && !hasStrace) return `step ${i + 1} (${s.do}) needs strace`;
    if (aimed ? s.once && (s.mode || s.n || s.text) : s.mode ? !MODES[s.do]?.includes(s.mode) : s.do === "hide") return `step ${i + 1} (${s.do}) has the mode "${s.mode ?? ""}"${aimed ? ', "n" or "text" beside "once"' : ""}, which cannot be done here`;
    if (s.do === "full" && (s.n ?? 0) % 4096 !== 0) return `step ${i + 1} leaves ${s.n} bytes of the disk, and a real one is filled by blocks of 4096`;
    if (s.do === "slowdisk" && !(s.n > 0)) return `step ${i + 1} does not say in "n" how slow the disk is`;
    if (Object.hasOwn(TEXT, s.do) && !TEXT[s.do].test(s.text ?? "")) return `step ${i + 1} (${s.do}) has the text ${JSON.stringify(s.text ?? "")}, which does not have the form ${TEXT[s.do]}`;
    if (s.host) return `step ${i + 1} starts a conversation on "${s.host}", and there is one machine here`;
    if (s.do === "look" && !NAME.test(s.text)) return `step ${i + 1} looks under the name ${JSON.stringify(s.text)}, which cannot be one of a file`;
    if (s.do === "start" && begun.has(s.chat)) return `step ${i + 1} starts conversation ${s.chat} a second time, and nothing would look at the first any more`;
    if (s.do === "start") begun.add(s.chat);
    if (s.chat !== undefined ? !Number.isInteger(s.chat) || !begun.has(s.chat) : ["start", "open", "rename", "archive"].includes(s.do) || s.on === "daemon") return `step ${i + 1} (${s.do}) names no conversation that a step has begun: ${s.chat}`;
    if (![...ids, ...(ON[s.do] ?? [])].includes(s.on)) return `step ${i + 1} (${s.do}) is on ${JSON.stringify(s.on)}, which is not here`;
    const verb = ["start", "send", "edit"].includes(s.do) && unknownVerb(s.text);
    if (verb) return `step ${i + 1} has the model do "${verb}", which it cannot do here`;
  }
  const two = clash();
  if (two) return `${two.join(" and ")} overlap, and each needs a tracer on the same process, which has one at most`;
  return "";
}
const NAME = /^[\w-]+$/;
const COUNT = (n) => Number.isSafeInteger(n) && n >= 0;
// The lines that settings may have, the same as in the simulator.
const SETTINGS = new RegExp(`^(?:${JSON.parse(readFileSync(new URL("../sim/settings.json", import.meta.url), "utf8")).join("|")})?$`);
// What a step types or looks for. A message is a marker and brackets, so it is never a command of the composer, and a
// control is found by its attributes alone.
const MESSAGES = /^m[0-9]+ \[[a-z]+(?: [0-9]+){0,2}\](?: ?\[[a-z]+(?: [0-9]+){0,2}\])*$/;
const TEXT = { start: MESSAGES, send: MESSAGES, edit: MESSAGES, rename: /^title [0-9]+$/, press: /^\[[a-z-]+(?:=[\w-]+)?\](?: ?\[[a-z-]+(?:=[\w-]+)?\])*$/ };
const PLAN = ["name", "seed", "yield", "slow", "think", "clients", "steps", "uses", "settings", "guards", "undo", "drawn"];
const STEP = ["at", "do", "on", "chat", "host", "text", "mode", "n", "for", "when", "once"];
const MODES = { send: ["queue", "steer"], crash: ["after"], cut: ["reset", "silent"], reload: ["close", "crash"], hide: ["hidden", "offline"] }; // Chromium does not freeze a page on demand
// The features that bring nothing but steps and brackets, each of which is looked at by itself. The others change the
// installation or bring a check.
const ONLY_STEPS = ["compact", "crowd", "disk", "failures", "long", "moment", "observe", "pages", "pause", "pocket", "program", "quiet", "shutdown", "storage", "turns"];
// Whom a step can hit beside the clients.
const processes = ["hub", "daemon"];
const ON = { kill: processes, crash: processes, term: ["hub"], restart: ["hub"], full: [undefined], slowdisk: [undefined], look: [undefined], settle: [undefined] };

const DO = {
  async start(c, s) {
    const chat = { slot: s.chat, first: s.text.split(" ")[0], id: "", file: "", daemon: 0, instead: 0 };
    chats.set(s.chat, chat);
    const r = await submit(c, s, { do: "start", text: s.text, cwd: machine.path("work") });
    // The person starts first what the form still held, and the plan goes on with that conversation, once it is there.
    const earlier = r.again && r.held && [...chats.values()].find((x) => x.first === r.held);
    if (earlier) finished.push({ step: s, why: r.why, chat, earlier });
    else did(s, r);
  },
  send: async (c, s) => did(s, await submit(c, s, { do: "send", text: s.text, mode: s.mode })),
  // Nobody opens a conversation that is not there yet, so one that is being started is waited for.
  open: async (c, s, chat) => did(s, (await until(30000, () => (identify(), chat.id))) ? await act(c, { do: "open", session: refOf(chat) }) : UNBORN),
  leave: async (c, s) => did(s, await act(c, { do: "leave" })),
  async stop(c, s, chat) {
    const r = await act(c, { do: "stop" });
    if (r.taken && chat) ends.push({ session: chat.id, at: now(), why: "stopped" });
    did(s, r);
  },
  rename: async (c, s, chat) => did(s, chat.id ? await act(c, { do: "rename", session: refOf(chat), title: s.text }) : UNBORN),
  archive: async (c, s, chat) => did(s, chat.id ? await act(c, { do: "archive", session: refOf(chat) }) : UNBORN),
  press: async (c, s) => did(s, await act(c, { do: "press", selector: s.text })),
  answer: async (c, s) => (await until(1000, () => answer(c, s.n ?? 0), 50)) || missed(s, "no question was there to be answered"),
  remove: (c, s) => pending(c, s),
  edit: (c, s) => pending(c, s),
  async kill(_, s, chat) {
    if (s.on === "hub") return stopHub(s, (pid) => machine.kill(pid));
    const pid = await daemonOf(chat);
    if (!pid || !machine.kill(pid)) missed(s, "no daemon runs");
  },
  term: (_, s) => stopHub(s, (pid) => machine.kill(pid, "SIGTERM")),
  async crash(_, s, chat) {
    if (s.on === "hub") return stopHub(s, (pid) => machine.crash(pid, crashAt(s)));
    const pid = await daemonOf(chat);
    if (pid) return machine.crash(pid, crashAt(s));
    missed(s, "no daemon runs");
  },
  restart(_, s) {
    awaited.set(s, "the command did not end");
    machine.restartHub().then((code) => (code === 0 ? awaited.delete(s) : awaited.set(s, `the command ended with ${code}`)));
  },
  cut(c, s) {
    const over = strikes(s, c.link, "refused", "there was no connection to break, and none was refused");
    c.link.refuse = true;
    if (c.link.reset(s.mode === "silent") > 0) awaited.delete(s);
    lasts(`refuse ${s.on}`, `cut ${s.on}`, s.for, over, () => (c.link.refuse = false));
  },
  stall(c, s) {
    const over = strikes(s, c.link, "held", "nothing was to be held back");
    c.link.down = true;
    lasts(`down ${s.on}`, `stall ${s.on}`, s.for, () => (c.link.due(), over()), () => c.link.heal());
  },
  async reload(c, s) {
    if (!c.running) return missed(s, "the page was closed");
    await c.stop(s.mode === "crash");
    later(`reload ${s.on}`, s.for, () => c.start());
  },
  async hide(c, s) {
    if (!c.running) return missed(s, "the page was closed");
    await c.show(s.mode);
    if (s.mode === "offline") {
      c.link.refuse = true;
      c.link.reset(true);
      lasts(`refuse ${s.on}`, `hide ${s.on}`, s.for, () => {}, () => (c.link.refuse = false));
    }
    const back = { hidden: "visible", offline: "online" }[s.mode];
    lasts(`${back} ${s.on}`, `hide ${s.on}`, s.for, () => {}, () => c.running && c.show(back));
  },
  async full(_, s) {
    awaited.set(s, "nobody missed the room");
    later("full disk", s.for, await machine.fill(s.n ?? 0, () => awaited.delete(s)));
  },
  async slowdisk(_, s) {
    awaited.set(s, "nobody waited for the disk");
    later("slow disk", s.for, await machine.slowDisk(s.n, () => awaited.delete(s)));
  },
  look: (_, s) => look(s.text),
  settle: async (_, s) => (await quiet(calm, false)) || missed(s, "the installation did not come to rest"),
};
const UNBORN = { taken: false, why: "the conversation is not there yet" };
const did = (s, r) => r.taken || missed(s, r.why);

// The plan's first Start, unless something stood in its way before it or in the seconds in which its session is made.
// Only then may it leave no conversation; otherwise a run without one has shown nothing.
function healthyStart() {
  const at = plan.steps.findIndex((s) => s.do === "start");
  if (at < 0) return undefined;
  const start = plan.steps[at];
  const when = times();
  const blocks = (s) => s.on === "hub" || ["full", "slowdisk"].includes(s.do) || (["cut", "stall", "reload", "hide"].includes(s.do) && s.on === start.on);
  return plan.steps.some((s, i) => blocks(s) && (i < at || when[i] - when[at] < 3000)) ? undefined : start;
}

async function answer(c, pick) {
  const batch = (await c?.view())?.open?.questions[0];
  if (!batch) return false;
  return (await act(c, { do: "answer", answers: batch.questions.map(() => ["left", "right"][pick % 2]) })).taken;
}
async function pending(c, s) {
  const row = (await c?.view())?.open?.pending.at(-1);
  if (!row) return missed(s, "no message waits");
  const withdraw = (how) => sent.filter((x) => markersIn(row.text).includes(x.marker)).forEach((x) => (x.withdrawn = how));
  const r = await act(c, { do: `${s.do}-pending`, key: row.key });
  if (r.taken) withdraw(s.do === "remove" ? "removed" : "edited");
  did(s, r.taken && s.do === "edit" ? await submit(c, s, { do: "send", text: s.text }) : r);
}

async function play() {
  let base = now();
  let last = 0;
  if (opt["crash-when"] && !plan.steps.some((s) => s.do === "crash")) {
    const step = { do: "crash", on: "daemon" };
    awaited.set(step, "chat 1 had none in time");
    until(60000, () => (identify(), chats.get(1)?.daemon)).then((up) => up && awaited.delete(step) && machine.crash(chats.get(1).daemon, crashAt({})));
  }
  for (const s of plan.steps) {
    const at = s.at ?? last;
    if (opt.gap && at - last > opt.gap) base -= at - last - opt.gap;
    last = at;
    while (now() < base + at) {
      await sleep(Math.min(100, base + at - now()));
      identify();
    }
    const from = now();
    note("plan", "step", JSON.stringify(s));
    const c = clients.get(s.on);
    // Messages, Stop and pending rows go to whatever is on the screen.
    if (["send", "stop", "edit", "remove"].includes(s.do) && c?.running) s.chat = onScreen(c, chats.get(s.chat)?.instead || s.chat);
    await DO[s.do](c, s, chats.get(s.chat));
    base += now() - from; // a hand takes time; the plan's pauses are counted from when it is done
  }
  await sleep(1000);
}

// ---- the end ----

// Waits until nothing has happened for `still` ms. Questions are answered on the way.
async function quiet(still, answering = true) {
  let was = "";
  let since = now();
  for (const end = now() + 300000; now() < end; await sleep(250)) {
    identify();
    const is = [...machine.transcripts().map((f) => machine.size(f)), provider.calls.length, machine.ran().length].join();
    if (is !== was || provider.active > 0 || machine.processes().some((p) => ["sh", "bash", "sleep"].includes(p.name))) {
      was = is;
      since = now();
    }
    if (now() - since < still) continue;
    let asked = false;
    if (answering) for (const c of clients.values()) if (c.running && (await answer(c, 0))) asked = true;
    if (!asked) return true;
    since = now();
  }
  return false;
}

// Whoever left the form of a conversation that never began, because nobody could say whether the hub had heard, finds the
// text there and presses Start again.
async function startAgain(c) {
  const start = sent.findLast((s) => s.client === c.id && s.taken && !s.withdrawn && chats.get(s.chat)?.first === s.marker);
  if (start === undefined || chats.get(start.chat).id !== "") return false;
  const { again } = await act(c, { do: "finish", holds: (text) => markersIn(text).find((m) => m === start.marker) });
  if (again) start.again = true;
  return again === true;
}

async function settle() {
  note("plan", "settle");
  for (const x of [...undo]) await x.f();
  for (const t of machine.tracers) {
    if (t.missed) problems.push({ kind: "missed", detail: `a crash of this plan did not happen: ${t.missed}` });
    t.stop();
  }
  for (const [s, why] of awaited) missed(s, why);
  awaited.clear();
  if (machine.hub === null) await machine.startHub();
  for (const c of clients.values()) if (!c.running) await c.start();
  await sleep(5000);
  let calmed = await quiet(calm);
  let pressed = false;
  for (const c of clients.values()) if (c.running) pressed = (await startAgain(c)) || pressed;
  if (pressed) calmed = await quiet(calm);
  for (const { step, why, chat } of finished) if (!chat.instead) missed(step, `${why}, which began no conversation when it was pressed again`);
  // A start that is pressed twice makes one conversation.
  for (const file of machine.transcripts().filter((file) => ![...chats.values()].some((c) => c.file === file))) {
    const twice = [...chats.values()].find((c) => readFileSync(file, "utf8").includes(`${c.first} [`));
    if (twice) problems.push({ kind: "repeated", detail: `chat ${twice.slot} was started twice: ${path.basename(file)}` });
  }
  return calmed;
}

async function harness(e) {
  for (const p of problems) console.error(`  ${p.kind}: ${p.detail}`);
  console.error(`harness: ${e.stack}`);
  writeFileSync(path.join(out, "result.json"), `${JSON.stringify({ plan, error: e.message, problems, sent, looks, log }, null, 1)}\n`);
  await close();
  process.exit(2);
}
async function close() {
  machine.note = () => {};
  await browser?.close().catch(() => {});
  for (const p of profiles.values()) p.proxy.close();
  provider.close();
  await machine.close(opt.keep);
}

async function main() {
  const why = unsupported();
  if (why) {
    console.error(why);
    await machine.close(opt.keep);
    process.exit(2);
  }
  await machine.layOut({ smallDisk: plan.steps.some((s) => s.do === "full"), settings: plan.settings });
  note("plan", "checks", KINDS.join(" "));
  note("machine", "root", machine.root);
  await provider.listen(machine.providerPort);
  await machine.startHub();
  machine.watchDaemons();
  const { chromium } = createRequire(new URL("../../cmd/evener-hub/frontend/package.json", import.meta.url))("playwright");
  browser = await chromium.launch({ headless: !opt.headed, executablePath: process.env.EVENER_CHROMIUM_PATH || undefined });
  for (const c of plan.clients) {
    await addClient(c);
  }
  for (const c of await ready()) throw new Error(`${c.id} did not reach the web app: status ${c.answer}, and the page says ${JSON.stringify(await c.says())}`);
  await sleep(2000);
  await play();
  if (!(await settle())) problems.push({ kind: "busy", detail: "still working 5 minutes after the last disturbance" });
  const start = healthyStart();
  if (start && chats.get(start.chat).id === "") {
    const s = sent.find((s) => s.text === start.text && s.chat === start.chat);
    throw new Error(`the first Start began no conversation, though nothing disturbed it: ${s.taken ? "it was pressed" : s.why}`);
  }
  await look("end");
  // The message of a start that was never confirmed stays in the form, which has to be opened to show it.
  for (const s of sent) {
    const c = clients.get(s.client);
    if (!s.taken || chats.get(s.chat)?.first !== s.marker || chats.get(s.chat).id !== "" || !c?.running) continue;
    if ((await act(c, { do: "form" })).taken) await look(`form${s.chat}`);
  }
  await addClient({ id: "fresh" });
  await ready();
  await sleep(2000);
  const shown = {};
  for (const chat of [...chats.values()].filter((c) => c.id)) {
    for (const c of clients.values()) {
      const r = await act(c, { do: "open", session: refOf(chat) });
      if (!r.taken) problems.push({ kind: "open", detail: `${c.id} cannot open chat ${chat.slot}: ${r.why}` });
    }
    await ready((v) => v.open?.loading === false);
    await sleep(1000);
    await look(`chat${chat.slot}`);
    shown[chat.slot] = {};
    for (const id of ["fresh", ...clients.keys()]) shown[chat.slot][id] ??= await clients.get(id).view();
  }
  const uncaught = Object.fromEntries([...clients.values()].map((c) => [c.id, c.uncaught]));
  const { problems: found, records } = check({ chats, sent, shown, looks: Object.entries(looks).filter(([name]) => name === "end" || /^form\d+$/.test(name)).flatMap(([, seen]) => Object.values(seen).map((x) => x.view)), provider, ran: machine.ran(), ends, uncaught, stateDir: machine.state, began: Date.now() - now() });
  problems.push(...found);
  problems.sort((a, b) => (a.kind === "missed") - (b.kind === "missed"));
  save(problems, records);
  for (const p of problems) console.log(`  ${p.kind}: ${p.detail}`);
  console.log(`${problems.length} problems in ${[...chats.values()].filter((c) => c.id).length} of ${chats.size} conversations; ${path.join(out, "result.json")}`);
  await close();
  process.exit(problems.length > 0 ? 1 : 0);
}

function save(problems, records) {
  const result = { plan, problems, sent, chats: [...chats.values()].map((c) => ({ ...c, record: records.get(c.slot) })), looks, ran: machine.ran(), calls: provider.calls, ends, log };
  writeFileSync(path.join(out, "result.json"), `${JSON.stringify(result, null, 1)}\n`);
  copyFileSync(machine.path("log/hub.log"), path.join(out, "hub.log"));
  if (existsSync(`${machine.state}/run/logs`)) cpSync(`${machine.state}/run/logs`, path.join(out, "daemons"), { recursive: true });
  for (const dir of globSync(`${machine.state}/projects/*/{sessions,mutations}`)) if (existsSync(dir)) cpSync(dir, path.join(out, "state", path.basename(dir)), { recursive: true });
}

process.on("SIGINT", () => harness(new Error("interrupted")));
process.on("SIGTERM", () => harness(new Error("terminated")));
setTimeout(() => harness(new Error("the run took more than 15 minutes")), 900000).unref();
main().catch(harness);
