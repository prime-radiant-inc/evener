// What must hold at the end of a run: ../sim/check.go, in the same words. Keep the two in step.

import { readdirSync, readFileSync } from "node:fs";
import { answerMark, markersIn } from "./provider.mjs";

const ANSWER = /<([md][0-9]+)\.([0-9]+)#([0-9]+)>/g;
const answersIn = (text) => text.match(ANSWER) ?? [];
const q = JSON.stringify;
// The kinds of problems that a run can find here.
export const KINDS = ["lost", "repeated", "order", "misplaced", "rewritten", "stuck", "unanswered", "disagree", "broken", "open", "busy", "missed"];

// A conversation as saved on disk.
export function readRecord(file) {
  const entries = [];
  const lines = readFileSync(file, "utf8").split("\n");
  for (const [i, line] of lines.entries()) {
    if (line === "") continue;
    let e;
    try {
      e = JSON.parse(line);
    } catch {
      if (i === lines.length - 1) continue; // cut short
      throw new Error(`line ${i + 1} of ${file} is damaged: ${q(line.slice(0, 200))}`);
    }
    if (e.kind !== "entry") continue;
    const x = { seq: e.seq, kind: e.turn.kind, text: [], calls: [] };
    for (const c of e.turn.message?.content ?? []) {
      if (c.text) x.text.push(c.text);
      if (c.tool_call) {
        x.calls.push({ id: c.tool_call.id, name: c.tool_call.name });
        if (c.tool_call.name === "communicate") x.text.push(c.tool_call.arguments?.content ?? ""); // how a model speaks to the user
      }
      if (c.tool_result) x.calls.push({ id: c.tool_result.tool_call_id, result: true });
    }
    entries.push({ ...x, text: x.text.join("\n"), at: Date.parse(e.turn.timestamp) });
  }
  return entries;
}

const isInput = (e) => e.kind === "USER_INPUT" || e.kind === "STEERING";
const marksOf = (e) => {
  const calls = e.calls.filter((c) => !c.result).map((c) => /^call_([md][0-9]+)_([0-9]+)_([0-9]+)_([0-9]+)/.exec(c.id));
  return [...new Set([...answersIn(e.text), ...calls.filter(Boolean).map((m) => `<${m[1]}.${m[2]}#${m[3]}>`)])];
};

// `shown` is {chat: {client: view}} once every client has opened every conversation; `at` is that moment.
// `began` is the time of day from which all others count.
export function check({ chats, sent, shown, looks, provider, ran, ends, uncaught, stateDir, began }) {
  const problems = [];
  const fault = (kind, detail) => problems.push({ kind, detail });
  const chat = [...chats.values()].filter((c) => c.id !== "").sort((a, b) => a.slot - b.slot);
  const records = new Map();
  for (const c of chat) {
    try {
      records.set(c.slot, readRecord(c.file));
    } catch (e) {
      fault("rewritten", `chat ${c.slot}: ${e.message}`);
    }
  }
  for (const [id, list] of Object.entries(uncaught)) for (const u of list) fault("broken", `${id} threw ${u}`);
  for (const name of readdirSync(stateDir, { recursive: true })) if (name.includes(".corrupt")) fault("rewritten", `the product found a damaged file: /${name}`);

  // What the clients show.
  for (const c of chat) {
    const views = shown[c.slot];
    const fresh = views.fresh?.open;
    for (const [id, v] of Object.entries(views)) {
      const p = v?.open;
      if (!p || p.ref !== `local:${c.id}`) {
        fault("disagree", `${id} does not show chat ${c.slot} after opening it`);
        continue;
      }
      if (!v.connected) fault("stuck", `${id} is not connected (${v.phase})`);
      if (p.loading) fault("stuck", `${id} is still loading chat ${c.slot}`);
      if (p.error) fault("stuck", `${id} shows an error for chat ${c.slot}: ${p.error}`);
      if (p.canStop || ["active", "running", "working"].includes(p.status)) fault("stuck", `${id} shows chat ${c.slot} as ${p.status}, but nothing is running`);
      for (const x of p.pending) if (x.state === "sending" || x.state === "queued") fault("stuck", `${id}: message ${q(x.text)} in chat ${c.slot} is ${x.state} for ever`);
      for (const x of p.rows) if (["running", "inProgress", "in_progress"].includes(x.status)) fault("stuck", `${id}: row ${q(x.text)} (${x.kind}) in chat ${c.slot} is ${x.status} for ever`);
      if (id === "fresh") {
        compareRecord(fault, c, records.get(c.slot), p);
        continue;
      }
      if (fresh === undefined || fresh === null) continue;
      if (p.title !== fresh.title) fault("disagree", `chat ${c.slot} is called ${q(fresh.title)} in a fresh client and ${q(p.title)} in ${id}`);
      const d = diffRows(fresh.rows, p.rows);
      if (d !== "") fault("disagree", `chat ${c.slot} in a fresh client and in ${id} (${fresh.rows.length} and ${p.rows.length} rows): ${d}`);
    }
  }

  // The records themselves.
  const owner = new Map(sent.map((s) => [s.marker, s.chat]));
  const where = new Map();
  const saved = new Map();
  // How often a person wrote a message, and how often it is saved. The same words may be typed again.
  const written = (m, among = sent) => among.filter((s) => s.marker === m).length;
  const times = new Map();
  for (const c of chat) {
    let seq = -1;
    for (const [i, e] of (records.get(c.slot) ?? []).entries()) {
      if (e.seq <= seq) fault("order", `chat ${c.slot}: entry ${e.seq} follows entry ${seq} on disk`);
      seq = e.seq;
      if (!isInput(e)) continue;
      for (const m of markersIn(e.text)) {
        times.set(m, (times.get(m) ?? 0) + 1);
        if (times.get(m) > Math.max(1, written(m))) fault("repeated", `message ${m} is saved twice (chats ${where.get(m)} and ${c.slot})`);
        where.set(m, c.slot);
        saved.set(m, i + 1);
        if (owner.has(m) && owner.get(m) !== c.slot) fault("misplaced", `message ${m} for chat ${owner.get(m)} is saved in chat ${c.slot}`);
      }
    }
  }

  // Every message is saved, or still in front of the person who wrote it.
  const kept = new Set();
  const keep = (text) => markersIn(text ?? "").forEach((m) => kept.add(m));
  for (const v of [...looks, ...Object.values(shown).flatMap((x) => Object.values(x))]) {
    keep(v?.starting?.draft.text);
    keep(v?.open?.draft.text);
    for (const x of v?.open?.pending ?? []) keep(x.text);
  }
  const last = new Map();
  for (const s of sent) {
    const due = written(s.marker, sent.filter((x) => x.taken && !x.withdrawn));
    if (s.taken && !s.withdrawn && (times.get(s.marker) ?? 0) < due && !kept.has(s.marker)) fault("lost", `message ${s.marker}, taken by ${s.client} for chat ${s.chat}, is neither saved nor shown`);
    if (s.mode === "" && s.taken && !s.again && saved.has(s.marker)) {
      const p = last.get(`${s.client} ${s.chat}`);
      if (p !== undefined && saved.get(p.marker) > saved.get(s.marker)) fault("order", `${s.client} sent ${p.marker} before ${s.marker} in chat ${s.chat}, but they are saved the other way round`);
      last.set(`${s.client} ${s.chat}`, s);
    }
  }

  // What the model said.
  const count = new Map();
  for (const c of chat) {
    const entries = records.get(c.slot) ?? [];
    const calls = new Map();
    const results = new Map();
    for (const e of entries) {
      if (e.kind === "ASSISTANT") for (const m of marksOf(e)) count.set(m, (count.get(m) ?? 0) + 1);
      for (const x of e.calls) {
        if (x.result) results.set(x.id, (results.get(x.id) ?? 0) + 1);
        else {
          if (calls.has(x.id)) fault("repeated", `tool call ${x.id} is saved twice in chat ${c.slot}`);
          calls.set(x.id, x.name);
        }
      }
    }
    for (const [id, name] of calls) {
      const n = results.get(id) ?? 0;
      if (n !== 1) fault(n > 1 ? "repeated" : "lost", `tool call ${id} (${name}) in chat ${c.slot} has ${n} results`);
    }
  }
  for (const [m, n] of count) if (n > 1) fault("repeated", `answer ${m} is saved ${n} times`);
  const disturbed = (c) => ends.some((d) => d.session === c.session && d.at >= c.at && d.at <= c.ended + 2000);
  for (const c of provider.calls) if (!c.side && c.done && c.marker[0] === "m" && !count.has(answerMark(c)) && !disturbed(c)) fault("lost", `answer ${answerMark(c)}, given at ${(c.at / 1000).toFixed(3)}s, is not saved`);
  for (const m of new Set(ran)) if (ran.filter((x) => x === m).length > 1) fault("repeated", `command ${m} ran twice`);

  // What the model was shown.
  const asked = new Set();
  for (const c of provider.calls) {
    const seen = new Map();
    for (const m of c.users) {
      seen.set(m, (seen.get(m) ?? 0) + 1);
      if (seen.get(m) > Math.max(1, written(m))) fault("repeated", `the model was shown message ${m} twice in one request at ${(c.at / 1000).toFixed(3)}s`);
      asked.add(m);
    }
  }
  for (const c of chat) {
    for (const e of (records.get(c.slot) ?? []).filter((e) => isInput(e) && !ends.some((d) => d.session === c.id && d.at >= e.at - began))) for (const m of markersIn(e.text)) if (!asked.has(m)) fault("unanswered", `message ${m} in chat ${c.slot} never reached the model`);
  }
  return { problems, records };
}

// A client shows the messages and answers of the saved record, in the record's order.
function compareRecord(fault, c, entries, p) {
  if (entries === undefined) return;
  const onDisk = entries.flatMap((e) => (isInput(e) ? markersIn(e.text) : e.kind === "ASSISTANT" ? answersIn(e.text) : []));
  const seen = p.rows.flatMap((x) => (x.kind === "user" || x.kind === "steering" ? markersIn(x.text ?? "") : x.kind === "assistant" ? answersIn(x.text ?? "") : []));
  // A page shows the end of a long conversation, and the rest when somebody asks for it.
  if (p.hasOlder) onDisk.splice(0, onDisk.length - seen.length);
  const d = diff(onDisk, seen);
  if (d !== "") fault("disagree", `chat ${c.slot} on disk and in a fresh client: ${d}\n disk [${onDisk.join(" ")}]\n shown [${seen.join(" ")}]`);
}

// Compares two lists of rows. A body that only one side has loaded is no difference.
function diffRows(a, b) {
  const partial = new Set([...a, ...b].filter((x) => x.partial).map((x) => x.key));
  const lines = (rows) =>
    rows
      .filter((x) => x.kind !== "seenDivider") // where this reader stopped reading
      .map((x) => {
        const open = !partial.has(x.key);
        return [x.kind, x.tool ?? "", open ? x.text : (x.text ?? "").slice(0, 200), x.status, open ? (x.output ?? "") : "", x.error ?? "", `[${(x.images ?? []).join(" ")}]`].join("|");
      });
  return diff(lines(a), lines(b));
}

function diff(a, b) {
  let i = 0;
  while (i < a.length && i < b.length && a[i] === b[i]) i++;
  if (i === a.length && i === b.length) return "";
  const at = (s) => (i < s.length ? q(s[i].slice(0, 200)) : "nothing");
  return `row ${i + 1} is ${at(a)} and ${at(b)}`;
}
