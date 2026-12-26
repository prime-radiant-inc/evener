// The scripted model of ../sim/provider.go as an ordinary HTTP server. A user message says what the model does with
// it, one bracket per model round: `m7 [run 300][ask][say 3 200]`. Keep the two in step.

import { createServer } from "node:http";

const M64 = (1n << 64n) - 1n;
export function mix(x) {
  x = (BigInt(x) + 0x9e3779b97f4a7c15n) & M64;
  x = ((x ^ (x >> 30n)) * 0xbf58476d1ce4e5b9n) & M64;
  x = ((x ^ (x >> 27n)) * 0x94d049bb133111ebn) & M64;
  return x ^ (x >> 31n);
}

const MESSAGE = /\b([md][0-9]+)((?: ?\[[a-z][^\]]*\])+)/g;
const BRACKET = /\[([a-z][^\]]*)\]/g;

// The markers of the user messages that a text consists of.
export const markersIn = (text) => [...text.matchAll(MESSAGE)].map((m) => m[1]);
export const answerMark = (c) => `<${c.marker}.${c.round}#${c.try}>`;

const script = (s) =>
  [...s.matchAll(BRACKET)].map((b) => {
    const [verb, n, m] = b[1].trim().split(/\s+/);
    return { verb, n: Number.parseInt(n, 10) || 0, m: Number.parseInt(m, 10) || 0 };
  });
const VERBS = ["say", "run", "many", "job", "write", "ask", "delegate", "tell", "limit", "broken", "wait", "cut"];
// The first bracket of a message that this model does not know, and would answer as if it were "say".
export const unknownVerb = (text) => [...text.matchAll(MESSAGE)].flatMap((m) => script(m[2])).find((d) => !VERBS.includes(d.verb))?.verb;
const textOf = (content) => (typeof content === "string" ? content : Array.isArray(content) ? content.map((p) => `${p.text ?? ""}\n`).join("") : "");

export class Provider {
  constructor({ seed, think, workDir, now }) {
    Object.assign(this, { seed: BigInt(seed ?? 0), think, workDir, now, calls: [], asked: new Map(), active: 0, named: 0 });
    this.server = createServer((req, res) => {
      if (req.url.startsWith("/v1/models")) return json(res, 200, { object: "list", data: [{ id: "sim-1", object: "model", context_length: 200000 }] });
      if (!req.url.startsWith("/v1/chat/completions")) return json(res, 404, {});
      const parts = [];
      req.on("data", (b) => parts.push(b));
      req.on("end", () => this.chat(req, res, JSON.parse(Buffer.concat(parts).toString("utf8"))).catch((e) => res.destroy(e)));
    });
  }

  listen(port) {
    return new Promise((ok, fail) => this.server.once("error", fail).listen(port, "127.0.0.1", ok));
  }
  close() {
    this.server.close();
    this.server.closeAllConnections();
  }

  async chat(req, res, body) {
    const c = { at: this.now(), session: req.headers.session_id ?? "", marker: "", round: 0, try: 0, users: [], did: "", done: false, side: false };
    this.calls.push(c);
    this.active++;
    res.gone = new Promise((r) => res.once("close", r)).then(() => (c.ended ??= this.now()));
    try {
      if ((body.tools ?? []).length === 0) return await this.side(res, body.stream, c);
      let steps = [];
      let asker = true; // the last word is a user's message, not a notice
      for (const m of body.messages) {
        if (m.role === "assistant") c.round++;
        if (m.role !== "user") continue;
        for (const [, marker, brackets] of textOf(m.content).matchAll(MESSAGE)) {
          if (marker[0] === "d" && c.marker[0] === "m") continue; // a notice about a delegate quotes its brief
          c.users.push(marker);
          c.marker = marker;
          c.round = 0;
          steps = script(brackets);
          asker = true;
        }
        if (c.round > 0) asker = false;
      }
      const key = `${c.session}/${c.marker}.${c.round}`;
      this.asked.set(key, (this.asked.get(key) ?? 0) + 1);
      c.try = this.asked.get(key);
      const d = steps[c.round] ?? { verb: "say", n: 0, m: 0 };
      c.bare = asker && mix(this.seed ^ BigInt(this.calls.length)) % 4n === 0n;
      c.did = d.verb;
      if (this.think && !(await pause(res, this.think ** (Number(mix(this.seed ^ (BigInt(this.calls.length) << 20n)) % 1000n) / 1000)))) return;
      await this.answer(res, c, d);
    } finally {
      this.active--;
      c.ended ??= this.now();
    }
  }

  // A request that belongs to no conversation, such as naming a session.
  async side(res, stream, c) {
    c.did = "side";
    c.side = true;
    const n = ++this.named;
    if (!(await pause(res, Number(mix(this.seed + BigInt(n)) % 1500n)))) return;
    const content = `{"name":"Title ${n}"}`;
    if (stream) {
      const s = new Stream(res);
      s.delta({ role: "assistant", content });
      s.finish("stop");
    } else json(res, 200, { id: "c", model: "sim-1", choices: [{ index: 0, message: { role: "assistant", content }, finish_reason: "stop" }], usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 } });
    c.done = true;
  }

  async answer(res, c, d) {
    if (d.verb === "limit" || d.verb === "broken") {
      // refused n times, then an ordinary answer
      if (c.try <= Math.max(d.n, 1)) {
        const [status, kind] = d.verb === "limit" ? [429, "rate_limit_exceeded"] : [500, "server_error"];
        return json(res, status, { error: { message: kind, type: kind, code: kind } }, status === 429 ? { "Retry-After": "1" } : {});
      }
      d = { verb: "say", n: 0, m: 0 };
    } else if (d.verb === "wait") {
      // thinks for n ms before the first word
      if (!(await pause(res, d.n))) return;
      d = { verb: "say", n: 0, m: 0 };
    }
    const s = new Stream(res);
    const mark = answerMark(c);
    const callId = (i) => `call_${c.marker}_${c.round}_${c.try}_${i}`;
    const tool = (i, name, args) => s.delta({ tool_calls: [{ index: i, id: callId(i), type: "function", function: { name, arguments: JSON.stringify(args) } }] });
    const command = (i, ms) => {
      const id = `${c.marker}.${c.round}.${i}#${c.try}`;
      return `mark ${id}; sleep ${(ms / 1000).toFixed(3)}; echo done-${id}`;
    };
    let why = "tool_calls";
    switch (d.verb) {
      case "run": // one command that takes n ms
        s.delta({ role: "assistant", content: `${mark} running. ` });
        tool(0, "shell", { command: command(0, d.n) });
        break;
      case "many": // n commands at once
        for (let i = 0; i < Math.max(d.n, 2); i++) tool(i, "shell", { command: command(i, (i + 1) * Math.max(d.m, 10)) });
        break;
      case "job": // a background command that takes n ms
        tool(0, "shell", { mode: "background", command: command(0, d.n) });
        break;
      case "write":
        tool(0, "write_file", { file_path: `${this.workDir}/${c.marker}.txt`, content: `${mark}\n` });
        break;
      case "ask":
        tool(0, "ask_user", { questions: [{ header: `Q ${c.marker}`, question: `which way for ${mark}?`, options: [{ label: "left", description: "go left" }, { label: "right", description: "go right" }] }] });
        break;
      case "delegate":
        tool(0, "delegate", { prompt: `d${1000 + d.n} [run ${Math.max(d.m, 20)}][say]`, name: `helper-${d.n}` });
        break;
      case "tell": // a progress report in the middle of the work
        tool(0, "communicate", { content: `${mark} so far`, next: "send_and_continue" });
        break;
      default: {
        // say: n pieces, m ms apart; cut breaks off part way
        const pieces = Math.max(d.n, 1);
        const gap = Math.max(d.m, 1);
        if (!c.bare && d.verb !== "cut") {
          const call = (fn) => s.delta({ tool_calls: [{ index: 0, id: callId(0), type: "function", function: fn }] });
          call({ name: "communicate", arguments: `{"content":"${mark}` });
          for (let i = 1; i < pieces; i++) {
            if (!(await pause(res, gap))) return;
            call({ arguments: ` part${i}` });
          }
          call({ arguments: '","next":"send_and_end_turn"}' });
          break;
        }
        why = "stop";
        for (let i = 0; i < pieces; i++) {
          s.delta({ role: "assistant", content: i > 0 ? ` part${i}` : mark });
          if (d.verb === "cut" && c.try <= 1 && i === Math.floor(pieces / 2)) return void res.destroy();
          if (i + 1 < pieces && !(await pause(res, gap))) return;
        }
      }
    }
    s.finish(why);
    c.done = !res.destroyed;
  }
}

class Stream {
  constructor(res) {
    this.res = res;
    res.socket?.setNoDelay(true);
    res.writeHead(200, { "Content-Type": "text/event-stream" });
  }
  send(v) {
    this.res.write(`data: ${JSON.stringify(v)}\n\n`);
  }
  delta(delta) {
    this.send({ id: "c", model: "sim-1", choices: [{ index: 0, delta, finish_reason: null }] });
  }
  finish(why) {
    this.send({ id: "c", model: "sim-1", choices: [{ index: 0, delta: {}, finish_reason: why }], usage: { prompt_tokens: 100, completion_tokens: 10, total_tokens: 110 } });
    this.res.end("data: [DONE]\n\n");
  }
}

function json(res, status, body, headers = {}) {
  res.writeHead(status, { "Content-Type": "application/json", ...headers });
  res.end(JSON.stringify(body));
}

// Waits unless the caller goes away.
function pause(res, ms) {
  return new Promise((resolve) => {
    const timer = setTimeout(() => resolve(!res.destroyed), ms);
    res.gone.then(() => {
      clearTimeout(timer);
      resolve(false);
    });
  });
}
