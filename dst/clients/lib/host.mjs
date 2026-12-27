// The protocol loop shared by the browser-hosted client kinds. See ../PROTOCOL.md.
//
// One request runs to quiescence: every microtask, task, due timer and frame of the client it addresses. Other
// clients only move when a request addresses them; `wake` in the response says which of them have work.

import fs from "node:fs";
import v8 from "node:v8";
import vm from "node:vm";
import { Profile } from "./profile.mjs";
import { Realm } from "./realm.mjs";

const TASK_LIMIT = 200_000;
const settled = Promise.resolve();
let collect;

export class World {
  // `kind` supplies { name, capabilities, pages, start(realm, request), act(realm, action), view(realm, only), close(realm), visibility(realm, state) }.
  constructor(kind) {
    this.kind = kind;
    this.debug = process.env.DST_CLIENT_DEBUG === "1";
    this.clear("0");
  }
  clear(seed) {
    for (const realm of this.realms?.values() ?? []) realm.drop();
    this.seed = seed;
    this.realms = new Map();
    this.boots = new Map();
    this.profiles = new Map();
    this.current = null;
    this.effects = [];
    this.uncaughtList = [];
    this.finished = [];
    this.armed = null;
    this.hits = {};
  }
  effect(realm, e) {
    this.effects.push(realm === this.current ? e : { ...e, client: realm.id });
  }
  uncaught(realm, text, error) {
    this.uncaughtList.push(realm === this.current ? text : `${realm.id}: ${text}`);
    if (this.debug) process.stderr.write(`uncaught in ${realm.id}: ${error?.stack ?? text}\n`);
  }
  log(realm, level, args) {
    if (this.debug) process.stderr.write(`[${realm.id}] ${level}: ${args.map((a) => (a instanceof Error ? a.stack : typeof a === "string" ? a : JSON.stringify(a))).join(" ")}\n`);
  }
  profile(name) {
    let profile = this.profiles.get(name);
    if (profile === undefined) this.profiles.set(name, (profile = new Profile(name, this.seed)));
    return profile;
  }
  realm(id) {
    const realm = this.realms.get(id);
    if (realm === undefined) throw new Error(`no client ${id}`);
    return realm;
  }

  // Runs `realm` until nothing is due now. `done(crashed, tasks)` is called once its last microtask has run.
  pump(realm, done) {
    let ran = 0;
    const armed = this.armed?.client === realm.id ? this.armed : null;
    const crashAfter = armed?.tasks ?? -1;
    realm.steps = 0;
    realm.stepLimit = armed?.steps ?? Infinity;
    const turn = () => {
      realm.afterTask();
      if (crashAfter === ran || realm.halted) {
        this.armed = null;
        done(true, ran);
        return;
      }
      const task = realm.next();
      if (task === null) {
        realm.settle();
        done(false, ran);
        return;
      }
      if (++ran > TASK_LIMIT) {
        this.uncaughtList.push(`livelock: more than ${TASK_LIMIT} tasks at one instant`);
        done(false, ran);
        return;
      }
      // Running as a microtask makes the next tick wait for every microtask this task leaves behind.
      settled.then(() => {
        try {
          task();
        } catch (error) {
          realm.reportError(error);
        }
        process.nextTick(turn);
      });
    };
    process.nextTick(turn);
  }

  handle(request, respond) {
    this.effects = [];
    this.uncaughtList = [];
    this.finished = [];
    this.current = null;
    let run = null;
    let result;
    try {
      const op = OPS[request.op];
      if (op === undefined) throw new Error(`unknown op ${request.op}`);
      if (request.client !== undefined && request.op !== "boot") {
        const realm = this.realm(request.client);
        this.current = realm;
        if (request.now !== undefined) this.clock(realm, request.now);
      }
      run = op.call(this, request) ?? null;
    } catch (error) {
      respond({ ok: false, error: this.debug ? error.stack : `${error.name}: ${error.message}`, effects: this.effects, nextTimer: null, uncaught: this.uncaughtList });
      return;
    }
    if (run === null || run.realm === undefined) {
      respond({ ok: true, ...(run?.result === undefined ? {} : { result: run.result }), effects: this.effects, nextTimer: this.current?.nextDue() ?? null, uncaught: this.uncaughtList, ...this.wake() });
      return;
    }
    const { realm, after } = run;
    this.current = realm;
    this.pump(realm, (crashed, tasks) => {
      // A rejection nobody handled is only reported once the tick queue is empty.
      setImmediate(() => {
        const response = { ok: true };
        if (crashed) {
          response.crashed = true;
          this.remove(realm);
        } else if (after !== undefined) {
          try {
            result = after();
          } catch (error) {
            response.ok = false;
            response.error = this.debug ? error.stack : `${error.name}: ${error.message}`;
          }
          if (result !== undefined) response.result = result;
        }
        response.effects = this.effects;
        response.nextTimer = realm.nextDue();
        response.uncaught = this.uncaughtList;
        response.tasks = tasks;
        response.steps = realm.steps;
        if (this.finished.length > 0) response.acts = this.finished;
        Object.assign(response, this.wake());
        respond(response);
      });
    });
  }
  // The conversation on screen as a late action ends: by the time the caller hears of the end, the next action may
  // have opened another one.
  shown(realm) {
    const ref = this.kind.view(realm)?.open?.ref;
    return ref === undefined ? {} : { ref };
  }
  // Clients other than the addressed one that have something to do, with the time it is due.
  wake() {
    let wake;
    for (const realm of this.realms.values()) {
      if (realm === this.current || realm.taskHead >= realm.tasks.length || realm.frozen) continue;
      wake ??= {};
      wake[realm.id] = realm.now;
    }
    return wake === undefined ? {} : { wake };
  }
  clock(realm, now) {
    if (now < realm.now) throw new Error(`time runs backwards for ${realm.id}: ${now} < ${realm.now}`);
    realm.now = now;
  }
  remove(realm) {
    realm.drop();
    if (this.realms.get(realm.id) === realm) this.realms.delete(realm.id);
  }
  rejection(reason) {
    const realm = this.current;
    if (realm === null || realm.dead || realm.halted) return;
    const text = reason instanceof Error || typeof reason?.stack === "string" ? `${reason.name}: ${reason.message}` : String(reason);
    this.uncaught(realm, `unhandled rejection: ${text}`, reason);
  }
}

const OPS = {
  hello() {
    return { result: { kind: this.kind.name, version: 1, code: this.kind.code, capabilities: this.kind.capabilities, pages: this.kind.pages } };
  },
  reset(request) {
    if (typeof request.seed !== "string") throw new Error("the seed is a string, because a JSON number holds only 53 bits of it");
    this.clear(request.seed);
  },
  // How often the places ran that dstbuild -marks has marked in the clients.
  hits() {
    return { result: this.hits };
  },
  debug(request) {
    this.debug = request.on !== false;
  },
  // Diagnostics: the only answer that differs between identical runs.
  memory() {
    collect ??= (v8.setFlagsFromString("--expose-gc"), vm.runInNewContext("gc"));
    collect();
    const { heapUsed, rss } = process.memoryUsage();
    return { result: { heap: Math.round(heapUsed / 1e6), rss: Math.round(rss / 1e6) } };
  },
  boot(request) {
    const old = this.realms.get(request.client);
    if (old !== undefined) throw new Error(`client ${request.client} is running; kill it first`);
    const boot = (this.boots.get(request.client) ?? 0) + 1;
    this.boots.set(request.client, boot);
    const profile = this.profile(request.profile ?? request.client);
    const realm = new Realm(this, { id: request.client, boot, profile, now: request.now ?? 0, seed: this.seed });
    profile.clients.add(realm);
    this.realms.set(realm.id, realm);
    this.current = realm;
    this.kind.start(realm, request);
    return { realm };
  },
  kill(request) {
    const realm = this.realm(request.client);
    if (request.mode === "close" && !realm.frozen) {
      // An unloading page gets its events and their microtasks, and nothing after them.
      realm.tasks = [];
      realm.taskHead = 0;
      realm.timers.heap.length = 0;
      realm.timers.byId.clear();
      realm.frames.clear();
      realm.idle = [];
      realm.closing = true;
      realm.task(() => {
        this.kind.close(realm);
        realm.tasks = [];
        realm.taskHead = 0;
        realm.unloading = true;
      });
      this.armed = { client: realm.id, tasks: 1 };
      return { realm };
    }
    this.remove(realm);
  },
  arm(request) {
    this.realm(request.client);
    const { client, crashAfterTasks: tasks, crashAfterSteps: steps } = request;
    this.armed = tasks === undefined && steps === undefined ? null : { client, tasks, steps };
  },
  advance(request) {
    const realm = this.realm(request.client);
    return { realm };
  },
  visibility(request) {
    const realm = this.realm(request.client);
    const settle = this.kind.visibility(realm, request.state);
    return { realm, after: settle && (() => void settle()) };
  },
  ws(request) {
    const realm = this.realm(request.client);
    const socket = realm.sockets.get(request.conn);
    // The page may already have dropped the socket; the network does not know that.
    if (socket === undefined) return { realm, after: () => ({ delivered: false }) };
    realm.task(() => socket._event(request.event, request));
    return { realm };
  },
  http(request) {
    const realm = this.realm(request.client);
    const pending = realm.requests.get(request.req);
    if (pending === undefined) return { realm, after: () => ({ delivered: false }) };
    realm.requests.delete(request.req);
    realm.task(() => {
      if (request.error) pending.reject(new TypeError("Failed to fetch"));
      else {
        const body = request.body ? new Uint8Array(Buffer.from(request.body, "base64")) : null;
        pending.resolve(new realm.window.Response(body, { status: request.status ?? 200, headers: request.headers, url: pending.url }));
      }
    });
    return { realm };
  },
  storage(request) {
    return { result: { struck: this.profile(request.profile).setFault(request.fault, request.ms, request.after) } };
  },
  // An action that has to wait for the hub answers `pending` and reports its end in `acts` of a later response.
  // Starting another one abandons it, as a person moving on would.
  act(request) {
    const realm = this.realm(request.client);
    const id = `${realm.id}/${realm.boot}/${++realm.serial}`;
    if (realm.action !== null) {
      this.finished.push({ act: realm.action, taken: false, reason: "abandoned", ...this.shown(realm) });
      realm.waiters = [];
    }
    realm.action = id;
    let outcome = null;
    let answered = false;
    const end = (result) => {
      if (realm.action !== id) return;
      realm.action = null;
      if (answered) this.finished.push({ act: id, ...result, ...this.shown(realm) });
      else outcome = result;
    };
    realm.task(() => {
      this.kind.act(realm, request.action).then(end, (error) => {
        this.uncaught(realm, `harness: ${error.message}`, error);
        end({ taken: false, reason: `harness: ${error.message}` });
      });
    });
    const after = () => {
      answered = true;
      return outcome ?? { taken: false, pending: true, act: id };
    };
    return { realm, after };
  },
  view(request) {
    const realm = this.realm(request.client);
    this.current = realm;
    return { realm, after: () => this.kind.view(realm, request.only) };
  },
  screen(request) {
    const realm = this.realm(request.client);
    return { realm, after: () => this.kind.screen(realm) };
  },
};

// ---- stdin/stdout ----
export function serve(world) {
  process.on("unhandledRejection", (reason) => world.rejection(reason));
  let buffer = Buffer.alloc(1 << 16);
  let filled = 0;
  let scanned = 0;
  const readLine = () => {
    for (;;) {
      const end = buffer.subarray(0, filled).indexOf(10, scanned);
      if (end >= 0) {
        const line = buffer.toString("utf8", 0, end);
        buffer.copyWithin(0, end + 1, filled);
        filled -= end + 1;
        scanned = 0;
        return line;
      }
      scanned = filled;
      if (filled === buffer.length) {
        const larger = Buffer.allocUnsafe(buffer.length * 2);
        buffer.copy(larger, 0, 0, filled);
        buffer = larger;
      }
      let n;
      try {
        n = fs.readSync(0, buffer, filled, buffer.length - filled, null);
      } catch (error) {
        if (error.code === "EOF") return null;
        if (error.code !== "EAGAIN") throw error;
        Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 1);
        continue;
      }
      if (n === 0) return null;
      filled += n;
    }
  };
  const write = (text) => {
    const bytes = Buffer.from(text);
    let at = 0;
    while (at < bytes.length) {
      try {
        at += fs.writeSync(1, bytes, at);
      } catch (error) {
        if (error.code !== "EAGAIN") throw error;
      }
    }
  };
  const turn = () => {
    const line = readLine();
    if (line === null) process.exit(0);
    if (line.trim() === "") {
      setImmediate(turn);
      return;
    }
    let request;
    try {
      request = JSON.parse(line);
    } catch {
      write('{"ok":false,"error":"bad request line","effects":[],"nextTimer":null,"uncaught":[]}\n');
      setImmediate(turn);
      return;
    }
    world.handle(request, (response) => {
      write(`${JSON.stringify(response)}\n`);
      setImmediate(turn);
    });
  };
  turn();
}
