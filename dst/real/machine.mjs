// The installation under test: a private home, the real hub, the daemons it starts, their disk, and the ways to
// break them. Mirrors ../sim/world.go.

import { execFileSync, spawn, spawnSync } from "node:child_process";
import { closeSync, existsSync, globSync, mkdirSync, openSync, readdirSync, readFileSync, rmSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import path from "node:path";
import { freePort } from "./net.mjs";

export const TOKEN = "simulated-hub-token-simulated-hub-token-0001";
const FILE_CALLS = "openat,write,pwrite64,writev,fsync,fdatasync,ftruncate,rename,renameat,renameat2,unlink,unlinkat,mkdir,mkdirat,linkat,symlinkat";
export const hasStrace = spawnSync("strace", ["-V"]).status === 0;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const read = (file) => {
  try {
    return readFileSync(file, "utf8");
  } catch {
    return "";
  }
};
const lastLine = (file) => read(file).trimEnd().split("\n").at(-1);
const signal = (pid, name) => {
  try {
    return process.kill(pid, name);
  } catch {
    return false;
  }
};

export class Machine {
  // `failed` is told of a hub or daemon that ended by itself, though it should not have.
  constructor({ root, bin, note, failed }) {
    Object.assign(this, { root, bin, note, failed, hub: null, tracers: new Set(), joiners: new Set(), told: new Set() });
    this.state = path.join(root, "home/.local/state/evener");
  }
  path(name) {
    return path.join(this.root, name);
  }

  async layOut({ smallDisk, settings }) {
    for (const d of ["bin", "home/.config/evener", "home/.local/state/evener", "tmp", "work", "log"]) mkdirSync(this.path(d), { recursive: true, mode: 0o700 });
    if (smallDisk) {
      execFileSync("mount", ["-t", "tmpfs", "-o", "size=64m,mode=700", "dst-real", this.state]);
      this.mounted = true;
    }
    this.hubPort = await freePort();
    this.providerPort = await freePort();
    symlinkSync(path.resolve(this.bin), this.path("bin/evener"));
    // The command that the scripted model runs to leave a trace of its execution.
    writeFileSync(this.path("bin/mark"), '#!/bin/sh\necho "$1" >> "${0%/*}/../work/.ran"\n', { mode: 0o755 });
    const file = (name, text) => writeFileSync(this.path(name), text, { mode: 0o600 });
    file("home/.config/evener/hub.toml", `addr = "127.0.0.1:${this.hubPort}"\nplugin_auto_upgrade = false\n`);
    file("home/.local/state/evener/auth-token", `${TOKEN}\n`);
    file("home/.config/evener/providers.toml", `default = "sim"\n\n[providers.sim]\nbase = "openai-compatible"\nbase_url = "http://127.0.0.1:${this.providerPort}/v1"\napi_key = "sim-key"\nsession_affinity_headers = true\n`);
    if (settings) file("home/.config/evener/launch.toml", settings);
  }
  env() {
    return { HOME: this.path("home"), PATH: `${this.path("bin")}:/usr/local/bin:/usr/bin:/bin`, SHELL: "/bin/sh", TMPDIR: this.path("tmp"), USER: "sim", LOGNAME: "sim", LANG: "C.UTF-8", TERM: "dumb", TZ: "UTC", EVENER_OFFLINE: "1" };
  }

  // ---- processes ----

  async startHub() {
    const log = openSync(this.path("log/hub.log"), "a");
    const child = spawn(this.path("bin/evener"), ["hub"], { env: this.env(), cwd: this.path("home"), stdio: ["ignore", log, log], detached: true });
    closeSync(log);
    this.hub = child;
    await Promise.all([...this.joiners].map((join) => join(child.pid)));
    child.once("exit", (code, by) => {
      this.note("hub", "exit", `${by ?? code}`);
      if (this.hub === child) this.hub = null;
      if (!this.told.has(child.pid)) this.failed(`the hub ended by itself (${by ?? `status ${code}`}): ${lastLine(this.path("log/hub.log"))}`);
    });
    for (let i = 0; i < 150 && this.hub === child; i++) {
      if (await fetch(`http://127.0.0.1:${this.hubPort}/`).then(() => true, () => false)) return this.note("hub", "up", `pid ${child.pid}`);
      await sleep(100);
    }
    throw new Error(`the hub did not start: ${read(this.path("log/hub.log")).slice(-500)}`);
  }
  // The product's own restart: the hub replaces itself under the same pid.
  restartHub() {
    const log = openSync(this.path("log/restart.log"), "a");
    const child = spawn(this.path("bin/evener"), ["hub", "restart"], { env: this.env(), cwd: this.path("home"), stdio: ["ignore", log, log] });
    closeSync(log);
    return new Promise((ended) => child.once("exit", (code) => (this.note("hub", "restart", `exit ${code}`), ended(code))));
  }
  // The daemon of a session, as it announces itself to the hub.
  daemonOf(session) {
    if (!session) return 0;
    for (const file of globSync(`${this.state}/run/*.json`)) {
      try {
        const e = JSON.parse(readFileSync(file, "utf8"));
        if ((e.session_id === session || e.thread_id === session) && this.alive(e.pid)) return e.pid;
      } catch {}
    }
    return 0;
  }
  alive(pid) {
    return existsSync(`/proc/${pid}`) && !/^State:\s+Z/m.test(read(`/proc/${pid}/status`));
  }
  // Looks out for daemons that crash by themselves. One that shuts down takes its announcement back.
  watchDaemons() {
    const seen = new Set();
    this.watcher = setInterval(() => {
      for (const file of globSync(`${this.state}/run/*.json`)) {
        let e;
        try {
          e = JSON.parse(readFileSync(file, "utf8"));
        } catch {
          continue;
        }
        if (seen.has(e.pid) || this.alive(e.pid)) continue;
        if (!read(file).includes(`${e.pid}`)) continue; // it has taken it back since
        seen.add(e.pid);
        const id = e.session_id || e.thread_id;
        if (!this.told.has(e.pid)) this.failed(`the daemon of session ${id} crashed: ${lastLine(`${this.state}/run/logs/daemon-${id}.log`)}`);
      }
    }, 100);
  }
  // Every process of this installation, recognised by its private home.
  processes() {
    const mine = `HOME=${this.path("home")}`;
    return readdirSync("/proc")
      .filter((d) => /^\d+$/.test(d) && read(`/proc/${d}/environ`).split("\0").includes(mine))
      .map((d) => ({ pid: Number(d), name: read(`/proc/${d}/comm`).trim() }));
  }
  kill(pid, name = "SIGKILL") {
    this.note("machine", name, `pid ${pid} (${read(`/proc/${pid}/comm`).trim()})`);
    this.told.add(pid);
    return signal(pid, name);
  }

  // ---- crashes at a write ----

  // Kills `pid` right after its own `n`-th write from now, or as soon as a file that matches the glob of `when` contains
  // its text. strace holds every thread for a few ms after each file operation, so that nothing the same thread does
  // next slips through before the kill. `missed` says why the crash has not happened as asked, as long as it has not.
  async crash(pid, { n, when }) {
    const [glob, text] = when ? [when.slice(0, when.indexOf(":")), when.slice(when.indexOf(":") + 1)] : [];
    const t = { missed: when ? `no file held ${when}` : `the program did not write ${n} times`, done: false, stop: () => {} };
    this.tracers.add(t);
    let by; // the thread whose write it was
    const threads = new Set();
    const own = (tid) => threads.has(tid) || (existsSync(`/proc/${pid}/task/${tid}`) && !!threads.add(tid)); // strace also follows what the program starts
    const kill = (why, tid) => {
      const mine = tid !== undefined && own(tid);
      if (t.done || !this.alive(pid)) return;
      this.told.add(pid);
      if (!signal(pid, "SIGKILL")) return;
      Object.assign(t, { done: true, missed: "" });
      if (mine) by = tid;
      this.note("machine", "crash", `pid ${pid} ${why}`);
      setTimeout(() => t.stop(), 1000).unref(); // it would follow what the program had started for ever
    };
    const holds = (file) => read(file).includes(text);
    const matches = when && new RegExp(`(^|/)${glob.replace(/[.+^${}()|[\]\\]/g, "\\$&").replace(/\*\*\/?/g, "\u0001").replace(/\*/g, "[^/]*").replace(/\u0001/g, "(.*/)?")}$`);
    const found = (file, tid) => file !== undefined && kill(`once ${path.relative(this.root, file)} held ${text}`, tid);
    const tracer = await this.trace(pid, "delay_exit=5000", (line, files, tid) => {
      if (t.done) {
        if (tid === by) t.missed ||= `the program went on to ${line} before it was killed`;
      } else if (when) found(files.find((f) => matches.test(f) && holds(f)), tid);
      else if (own(tid) && --n <= 0) kill(`right after ${line.replaceAll(`${this.root}/`, "")}`, tid);
    });
    t.stop = () => tracer.kill("SIGINT");
    if (!when) return;
    // The text may be there already, or come from a process that strace does not follow.
    const scan = () => found(this.files().find((f) => matches.test(f) && holds(f)));
    const timer = setInterval(() => (t.done ? clearInterval(timer) : scan()), 100);
    t.stop = () => (clearInterval(timer), tracer.kill("SIGINT"));
    scan();
  }
  // Holds every fsync of the installation for `ms`, whatever process makes it. `waited` is called at each.
  slowDisk(ms, waited) {
    return this.watchAll((pid) => this.trace(pid, `delay_enter=${ms * 1000}`, waited, "fsync,fdatasync"));
  }
  // Traces every evener that runs, and a hub that starts meanwhile, until the function that it returns is called.
  async watchAll(trace) {
    const all = await Promise.all(this.processes().filter((p) => p.name === "evener").map((p) => trace(p.pid)));
    const join = async (pid) => all.push(await trace(pid));
    this.joiners.add(join);
    return () => {
      this.joiners.delete(join);
      for (const s of all) s.kill("SIGINT");
    };
  }
  // Attaches strace to a process and everything that it starts. A process has one tracer at most; one that was told to
  // stop needs a moment to let go.
  async trace(pid, inject, onCall, calls = FILE_CALLS, more = []) {
    const followed = () => /^TracerPid:\t[1-9]/m.test(read(`/proc/${pid}/status`));
    for (let i = 0; i < 100 && followed(); i++) await sleep(10);
    if (followed()) throw new Error(`an earlier crash, full or slow disk of this plan still follows pid ${pid}, and a process has one tracer at most`);
    const child = spawn("strace", ["-f", "-y", "-qq", "-s", "0", "-e", `trace=${calls}`, ...(inject ? ["-e", `inject=${calls}:${inject}`] : []), ...more, "-p", String(pid)], { stdio: ["ignore", "ignore", "pipe"] });
    const begun = new Map(); // calls that another thread's line interrupted
    let rest = "";
    let said = "";
    child.stderr.on("data", (b) => (said = (said + b).slice(-300)));
    child.stderr.setEncoding("utf8").on("data", (s) => {
      const lines = (rest + s).split("\n");
      rest = lines.pop();
      for (const raw of lines) {
        const m = /^(?:\[pid +(\d+)\] )?(.*)$/.exec(raw);
        const tid = m[1] ?? String(pid);
        let line = m[2];
        if (line.includes("<unfinished ...>")) {
          begun.set(tid, line.replace(/ *<unfinished \.\.\.>/, ""));
          continue;
        }
        if (line.startsWith("<...")) line = (begun.get(tid) ?? "") + line.replace(/^<\.\.\. \w+ resumed>/, "");
        const files = [...line.matchAll(/[<"](\/[^">]*)[">]/g)].map((x) => x[1]).filter((f) => f.startsWith(`${this.root}/`));
        if (files.length === 0 || / = \?/.test(line) || (inject && / = -1 /.test(line)) || (line.startsWith("openat") && !/O_CREAT|O_TRUNC/.test(line))) continue;
        onCall(line, files, tid);
      }
    });
    const held = () => read(`/proc/${pid}/status`).includes(`TracerPid:\t${child.pid}\n`);
    for (let i = 0; i < 500 && !held(); i++) {
      if (child.exitCode !== null) break;
      await sleep(10);
    }
    if (!held() && this.alive(pid)) throw new Error(`strace does not follow pid ${pid}: ${said}`);
    return child;
  }

  // ---- disk ----

  // Leaves room for `spare` more bytes. `short` is called when any process of the installation did not get the room that it wanted.
  async fill(spare, short) {
    const file = path.join(this.state, ".ballast");
    spawnSync("dd", ["if=/dev/zero", `of=${file}`, "bs=64k"], { stdio: "ignore" });
    spawnSync("dd", ["if=/dev/zero", `of=${file}`, "bs=4k", "oflag=append", "conv=notrunc"], { stdio: "ignore" });
    if (spare >= 4096) execFileSync("truncate", ["-s", `-${spare - (spare % 4096)}`, file]);
    const stop = await this.watchAll((pid) => this.trace(pid, "", (line, files) => / = -1 ENOSPC/.test(line) && files.some((f) => f.startsWith(`${this.state}/`)) && short(), `${FILE_CALLS},fallocate`, ["-e", "status=failed"]));
    return () => (stop(), rmSync(file, { force: true }));
  }
  files() {
    try {
      return readdirSync(this.root, { recursive: true }).map((f) => path.join(this.root, f));
    } catch {
      return []; // something went away while we looked
    }
  }
  transcripts() {
    return globSync(`${this.state}/projects/*/sessions/*.transcript.jsonl`);
  }
  ran() {
    return read(this.path("work/.ran")).split("\n").filter(Boolean);
  }
  size(file) {
    return statSync(file, { throwIfNoEntry: false })?.size ?? 0;
  }

  async close(keep) {
    clearInterval(this.watcher);
    this.failed = () => {};
    for (const t of this.tracers) t.stop();
    for (let i = 0; i < 20; i++) {
      const left = this.processes();
      if (left.length === 0) break;
      for (const p of left) signal(p.pid, "SIGCONT"), signal(p.pid, "SIGKILL");
      await sleep(50);
    }
    if (this.mounted) spawnSync("umount", [this.state]);
    if (!keep) rmSync(this.root, { recursive: true, force: true });
  }
}
