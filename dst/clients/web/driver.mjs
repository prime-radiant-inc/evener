// A minimal simulator for the selftest and the benchmark: one client host, one fake hub, one clock.

import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));

// Speaks the protocol to a host process.
export class HostProcess {
  constructor(command = path.join(here, "run.sh"), args = []) {
    this.child = spawn(command, args, { stdio: ["pipe", "pipe", "inherit"] });
    this.waiting = [];
    this.parts = [];
    this.child.stdout.on("data", (chunk) => {
      let from = 0;
      for (let at = chunk.indexOf(10); at >= 0; at = chunk.indexOf(10, from)) {
        this.parts.push(chunk.subarray(from, at));
        from = at + 1;
        const line = Buffer.concat(this.parts).toString("utf8");
        this.parts = [];
        this.waiting.shift()(line);
      }
      if (from < chunk.length) this.parts.push(chunk.subarray(from));
    });
    this.child.on("exit", (code) => {
      if (this.waiting.length > 0) throw new Error(`the host exited with ${code}`);
    });
  }
  send(request) {
    return new Promise((resolve) => {
      this.waiting.push(resolve);
      this.child.stdin.write(`${JSON.stringify(request)}\n`);
    });
  }
  close() {
    this.child.stdin.end();
    return new Promise((resolve) => this.child.on("exit", resolve));
  }
}

export const EPOCH = Date.UTC(2026, 0, 1);
export const TOKEN = "t0ken";

export class Sim {
  constructor(host, { hub = null, seed = 1, options = { width: 1280 } } = {}) {
    this.host = host;
    this.hub = hub;
    this.seed = seed;
    this.options = options;
    this.now = EPOCH;
    this.digest = createHash("sha256");
    this.timers = new Map();
    this.links = new Map();
    this.crashed = new Set();
    this.uncaught = [];
    this.effects = [];
    // Ends of actions that had answered `pending`, by `<client> <act>`.
    this.ended = new Map();
    this.requests = 0;
    // Decides what becomes of a frame the client sends: "deliver", "lose" (hub never sees it) or "mute" (hub
    // acts on it but the connection dies before the answer gets back).
    this.fate = () => "deliver";
    this.lines = null;
  }
  async raw(request) {
    this.requests++;
    const line = await this.host.send(request);
    this.digest.update(line);
    this.lines?.push(line);
    const response = JSON.parse(line);
    if (!response.ok) throw new Error(`${request.op}: ${response.error}`);
    this.uncaught.push(...response.uncaught);
    return response;
  }
  // One request to a client, then everything the hub answers at the same instant.
  async op(request) {
    const { client } = request;
    const response = await this.raw({ ...request, now: this.now });
    for (const end of response.acts ?? []) this.ended.set(`${client} ${end.act}`, end);
    if (response.crashed) this.lost(client);
    if (response.crashed || response.nextTimer === null) this.timers.delete(client);
    else this.timers.set(client, response.nextTimer);
    const work = [];
    for (const e of response.effects) {
      this.effects.push(e);
      const conn = e.conn;
      const to = e.client ?? client;
      if (e.t === "http") work.push({ client: to, op: "http", req: e.req, ...(this.refuse ? { error: "network" } : (this.hub?.http?.(e) ?? { status: 404, headers: {}, body: "" })) });
      else if (e.t === "ws.connect") {
        this.links.set(conn, { client: to, up: !this.refuse });
        work.push(this.refuse ? { client: to, conn, event: "close", code: 1006, reason: "" } : { client: to, conn, event: "open" });
      } else if (e.t === "ws.close") {
        this.links.delete(conn);
        work.push({ client: to, conn, event: "close", code: e.code ?? 1000, reason: e.reason ?? "" });
      } else if (e.t === "ws.send") {
        if (this.links.get(conn)?.up !== true) continue;
        const fate = this.fate(e.data);
        const frames = fate === "lose" ? [] : this.hub.receive(e.data);
        if (fate === "deliver") for (const f of frames) work.push({ client: to, conn, event: "message", data: JSON.stringify(f) });
        else {
          this.links.get(conn).up = false;
          work.push({ client: to, conn, event: "close", code: 1006, reason: "" });
        }
      }
    }
    for (const event of work) {
      if (event.event === "message" && this.links.get(event.conn)?.up !== true) continue;
      if (this.crashed.has(event.client)) continue;
      await this.op({ op: "ws", ...event });
    }
    for (const other of Object.keys(response.wake ?? {})) await this.op({ op: "advance", client: other });
    return response;
  }
  lost(client) {
    this.crashed.add(client);
    this.timers.delete(client);
    for (const [conn, link] of this.links) if (link.client === client) this.links.delete(conn);
  }
  async reset() {
    this.now = EPOCH;
    this.timers.clear();
    this.links.clear();
    this.crashed.clear();
    if (this.hub !== null) this.hub.now = this.now;
    await this.raw({ op: "reset", seed: String(this.seed) });
  }
  async boot(client = "a", profile = "p", at = "/") {
    this.crashed.delete(client);
    const r = await this.op({ op: "boot", client, profile, url: "https://hub.test/", token: TOKEN, options: { ...this.options, path: at } });
    return r;
  }
  async kill(client = "a", mode = "crash") {
    const r = await this.raw({ op: "kill", client, mode });
    this.effects.push(...r.effects);
    this.lost(client);
    return r;
  }
  // Moves the clock on by `ms`, running every client timer at its own time.
  async pass(ms) {
    const end = this.now + ms;
    for (;;) {
      let next = null;
      for (const [client, at] of this.timers) if (at <= end && (next === null || at < next.at)) next = { client, at };
      if (next === null) break;
      this.now = Math.max(this.now, next.at);
      this.hub.now = this.now;
      await this.op({ op: "advance", client: next.client });
    }
    this.now = end;
    this.hub.now = end;
  }
  async act(action, client = "a") {
    const { result } = await this.op({ op: "act", client, action });
    return result;
  }
  async view(client = "a") {
    return (await this.op({ op: "view", client })).result;
  }
  // Frames the hub publishes on its own, to every connected client.
  async publish(...frames) {
    for (const f of frames)
      for (const [conn, { client }] of [...this.links]) if (this.links.get(conn)?.up) await this.op({ op: "ws", client, conn, event: "message", data: JSON.stringify(f) });
  }
  async drop(client = "a") {
    for (const [conn, link] of [...this.links]) {
      if (link.client !== client) continue;
      this.links.delete(conn);
      await this.op({ op: "ws", client, conn, event: "close", code: 1006, reason: "" });
    }
  }
}
