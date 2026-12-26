// The installation under test: a private home, the real hub, the daemons it starts, their disk, and the ways to
// break them. Mirrors ../sim/world.go.

import { execFileSync, spawn, spawnSync } from "node:child_process";
import { closeSync, existsSync, globSync, mkdirSync, openSync, readdirSync, readFileSync, rmSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import path from "node:path";
import { freePort } from "./net.mjs";

export const TOKEN = "simulated-hub-token-simulated-hub-token-0001";
const FILE_CALLS = "openat,write,pwrite64,writev,fsync,fdatasync,ftruncate,rename,renameat,renameat2,unlink,unlinkat,mkdir,mkdirat,linkat,symlinkat";
const hasStrace = spawnSync("strace", ["-V"]).status === 0;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const read = (file) => {
  try {
    return readFileSync(file, "utf8");
  } catch {
    return "";
  }
};
const signal = (pid, name) => {
  try {
    return process.kill(pid, name);
  } catch {
    return false;
  }
};

export class Machine {
  constructor({ root, bin, note }) {
    Object.assign(this, { root, bin, note, hub: null, tracers: new Set(), hubWanted: false });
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
    writeFileSync(this.path("bin/mark"), `#!/bin/sh\necho "$1" >> ${this.path("work/.ran")}\n`, { mode: 0o755 });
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
    if (this.slow) this.slow.push(this.slowed(child.pid));
    child.once("exit", (code, by) => {
      this.note("hub", "exit", `${by ?? code}`);
      if (this.hub === child) this.hub = null;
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
    spawn(this.path("bin/evener"), ["hub", "restart"], { env: this.env(), cwd: this.path("home"), stdio: ["ignore", log, log] }).once("exit", (code) => this.note("hub", "restart", `exit ${code}`));
    closeSync(log);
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
  // Every process of this installation, recognised by its private home.
  processes() {
    const mine = `HOME=${this.path("home")}`;
    return readdirSync("/proc")
      .filter((d) => /^\d+$/.test(d) && read(`/proc/${d}/environ`).split("\0").includes(mine))
      .map((d) => ({ pid: Number(d), name: read(`/proc/${d}/comm`).trim() }));
  }
  kill(pid, name = "SIGKILL") {
    this.note("machine", name, `pid ${pid} (${read(`/proc/${pid}/comm`).trim()})`);
    signal(pid, name);
  }

  // ---- crashes at a write ----

  // Kills `pid` at a write of its own choosing: at the `n`-th from now, or as soon as a file that matches `glob`
  // contains `text`. strace holds every thread for a few ms after each file operation, so nothing that the same
  // thread does next can slip through before the kill.
  crash(pid, { n = 0, mode = "before", when }) {
    const [glob, text] = when ? [when.slice(0, when.indexOf(":")), when.slice(when.indexOf(":") + 1)] : [];
    const kill = (why) => {
      t.done = true;
      signal(pid, "SIGKILL");
      this.note("machine", "crash", `pid ${pid} ${why}`);
    };
    const holds = (file) => file !== undefined && read(file).includes(text);
    const matches = when && new RegExp(`(^|/)${glob.replace(/[.+^${}()|[\]\\]/g, "\\$&").replace(/\*\*\/?/g, "\u0001").replace(/\*/g, "[^/]*").replace(/\u0001/g, "(.*/)?")}$`);
    const t = { done: false, stop: () => {} };
    this.tracers.add(t);
    const found = (file) => file !== undefined && !t.done && kill(`once ${path.relative(this.root, file)} held ${text}`);
    if (when) {
      // The text may be there already, or come from a process that strace does not follow.
      const scan = () => (t.done ? clearInterval(timer) : found(this.files().find((f) => matches.test(f) && holds(f))));
      const timer = setInterval(scan, hasStrace ? 100 : 2);
      t.stop = () => clearInterval(timer);
      scan();
    }
    if (!hasStrace && !when) throw new Error("counting writes needs strace");
    if (!when && mode === "before" && --n === 0) kill("before its next write");
    if (t.done || !hasStrace) return;
    const tracer = this.trace(pid, "delay_exit=5000", (line, files, tid) => {
      if (when) found(files.find((f) => matches.test(f) && holds(f)));
      else if (!t.done && existsSync(`/proc/${pid}/task/${tid}`) && --n <= 0) kill(`right after ${line.replaceAll(`${this.root}/`, "")}`);
    });
    const { stop } = t;
    t.stop = () => (stop(), tracer.kill("SIGINT"));
  }
  // Holds every fsync of the installation for `ms`.
  slowDisk(ms) {
    this.slowed = (pid) => this.trace(pid, `delay_enter=${ms * 1000}`, () => {}, "fsync,fdatasync");
    const all = this.processes().filter((p) => p.name === "evener").map((p) => this.slowed(p.pid));
    this.slow = all; // a hub that starts meanwhile joins them
    return () => {
      if (this.slow === all) this.slow = null;
      for (const s of all) s.kill("SIGINT");
    };
  }
  trace(pid, inject, onCall, calls = FILE_CALLS) {
    const child = spawn("strace", ["-f", "-y", "-qq", "-s", "0", "-e", `trace=${calls}`, "-e", `inject=${calls}:${inject}`, "-p", String(pid)], { stdio: ["ignore", "ignore", "pipe"] });
    const begun = new Map(); // calls that another thread's line interrupted
    let rest = "";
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
        if (files.length === 0 || / = -1 /.test(line) || (line.startsWith("openat") && !/O_CREAT|O_TRUNC/.test(line))) continue;
        onCall(line, files, tid);
      }
    });
    return child;
  }

  // ---- disk ----

  // Leaves room for `spare` more bytes.
  fill(spare) {
    const file = path.join(this.state, ".ballast");
    spawnSync("dd", ["if=/dev/zero", `of=${file}`, "bs=64k"], { stdio: "ignore" });
    spawnSync("dd", ["if=/dev/zero", `of=${file}`, "bs=4k", "oflag=append", "conv=notrunc"], { stdio: "ignore" });
    if (spare >= 4096) execFileSync("truncate", ["-s", `-${spare - (spare % 4096)}`, file]);
    return () => rmSync(file, { force: true });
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
