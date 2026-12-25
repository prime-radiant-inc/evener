import { writeSync } from "node:fs";
import inspector from "node:inspector";
import os from "node:os";

// Vitest bounds a test body with its timeout and a hook with hookTimeout, but
// nothing bounds a test file's import phase, and neither deadline can fire in a
// worker thread that is blocked in a native call (a filesystem metadata lookup
// that does not return, a worker starved of CPU or memory): the timers that
// enforce them run on that same thread. Such a file reports nothing, the run
// waits on it, and the suite goes silent until something outside it gives up.
// This watchdog runs on Vitest's main thread, which keeps running while a worker
// is stuck, and turns that silence into a failure that names the files and
// where they stopped. A file is stalled once it has reported nothing for
// limitMs, which must exceed every test timeout and hookTimeout in the suite so
// Vitest names an ordinary timeout first.

// stallWatchdog is the Vite plugin that installs the watchdog. It is a plugin
// rather than a config reporter because reporters given on the command line
// (the web gate passes its own) replace the config's, and configureVitest runs
// before Vitest builds its reporter list either way. Debugging sessions opt
// out, whether Vitest's --inspect flags or a debugger attached to this process,
// so pausing on a breakpoint never terminates the process.
export function stallWatchdog({ limitMs, onStall = failTheStalledRun, debuggerAttached = () => !!inspector.url() }) {
  const installed = new WeakSet();
  return {
    name: "vitest-stall-watchdog",
    configureVitest({ vitest }) {
      if (vitest.config.inspector?.enabled || debuggerAttached() || installed.has(vitest)) return;
      installed.add(vitest);
      const dog = new StallWatchdog({ limitMs, onStall });
      vitest.config.reporters.push(dog);
      vitest.onClose(() => dog.stop());
    },
  };
}

// StallWatchdog is the reporter. A positive checkEveryMs checks on an interval
// for the whole run; zero leaves checking to the caller, which with now lets a
// test drive the clock. onStall receives the report of the first stall found.
export class StallWatchdog {
  constructor({ limitMs, onStall, now = () => performance.now(), checkEveryMs = Math.min(limitMs / 4, 5_000) }) {
    this.limitMs = limitMs;
    this.onStall = onStall;
    this.now = now;
    this.checkEveryMs = checkEveryMs;
    this.inRun = false;
    this.running = new Map();
  }

  onTestRunStart() {
    this.inRun = true;
    this.running.clear();
    if (this.checkEveryMs > 0) {
      clearInterval(this.timer);
      this.timer = setInterval(() => this.check(), this.checkEveryMs);
      this.timer.unref();
    }
  }

  onCoverage() {
    this.stop();
  }

  onTestRunEnd() {
    this.stop();
  }

  onTestModuleQueued(testModule) {
    this.progress(testModule);
  }

  onTestModuleStart(testModule) {
    this.progress(testModule);
  }

  onTestModuleCollected(testModule) {
    this.progress(testModule, "between tests");
  }

  onTestModuleEnd(testModule) {
    this.running.delete(testModule.moduleId);
  }

  onTestCaseReady(testCase) {
    this.progress(testCase.module, `in test ${JSON.stringify(testCase.fullName)}`);
  }

  onTestCaseResult(testCase) {
    this.progress(testCase.module, "between tests");
  }

  // A hook runs inside a test or between tests, so its end restores where the
  // file was when it started.
  onHookStart(hook) {
    const file = this.progress(moduleOf(hook.entity));
    file.beforeHook = file.where;
    file.where = `in ${hook.name} of ${JSON.stringify(nameOf(hook.entity))}`;
  }

  onHookEnd(hook) {
    const file = this.progress(moduleOf(hook.entity));
    file.where = file.beforeHook ?? "between tests";
  }

  progress(testModule, where) {
    const at = this.now();
    let file = this.running.get(testModule.moduleId);
    if (!file) {
      file = { name: testModule.relativeModuleId, startedAt: at, where: "importing" };
      this.running.set(testModule.moduleId, file);
    }
    file.lastProgressAt = at;
    if (where) file.where = where;
    return file;
  }

  // check returns the stall report, or undefined while every running file has
  // reported progress within limitMs.
  check() {
    if (!this.inRun) return undefined;
    const at = this.now();
    const running = [...this.running.values()].map((file) => ({
      file: file.name,
      where: file.where,
      silentMs: at - file.lastProgressAt,
      runningMs: at - file.startedAt,
    }));
    const stalled = running.filter((file) => file.silentMs >= this.limitMs);
    if (stalled.length === 0) return undefined;
    this.stop();
    const report = { stalled, running, host: { loadavg: os.loadavg(), cpus: os.availableParallelism() } };
    this.onStall(report);
    return report;
  }

  stop() {
    this.inRun = false;
    clearInterval(this.timer);
    this.timer = undefined;
  }
}

function moduleOf(entity) {
  return entity.type === "module" ? entity : entity.module;
}

function nameOf(entity) {
  return entity.type === "module" ? entity.relativeModuleId : entity.fullName;
}

// failTheStalledRun is the production action. It writes the report
// synchronously, because a stalled run may never return to the event loop that
// would flush an asynchronous write, and then kills this process: a worker
// thread blocked in a native call holds process.exit until that call returns.
export function failTheStalledRun(report) {
  writeSync(2, formatStall(report));
  process.kill(process.pid, "SIGKILL");
}

export function formatStall(report) {
  const seconds = (ms) => `${Math.round(ms / 1000)}s`;
  const line = (label, file) =>
    `  ${label} ${file.file}: ${file.where}, silent ${seconds(file.silentMs)}, running ${seconds(file.runningMs)}`;
  const lines = ["", "vitest stall watchdog: failing the run instead of waiting on it."];
  for (const file of report.stalled) lines.push(line("STALLED", file));
  for (const file of report.running) if (!report.stalled.includes(file)) lines.push(line("running", file));
  const { loadavg, cpus } = report.host;
  lines.push(`  load average ${loadavg.map((load) => load.toFixed(1)).join(" ")} on ${cpus} CPUs`);
  if (report.stalled.some((file) => file.where === "importing")) {
    lines.push("  A file stuck importing with little CPU use is usually waiting on the host's filesystem metadata:");
    lines.push("  see docs/developing-evener/web-testing.md#stalled-test-runs");
  }
  return `${lines.join("\n")}\n`;
}
