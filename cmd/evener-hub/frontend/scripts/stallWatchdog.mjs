import { writeSync } from "node:fs";
import os from "node:os";

// Vitest bounds a test body with its timeout and a hook with hookTimeout, but
// nothing bounds a test file's import phase, and neither deadline can fire in a
// worker thread that is blocked in a native call (a filesystem metadata lookup
// that does not return, a worker starved of CPU or memory): the timers that
// enforce them run on that same thread. Such a file reports nothing, the run
// waits on it, and the suite goes silent until something outside it gives up.
// This watchdog runs on Vitest's main thread, which keeps running while a worker
// is stuck, and turns that silence into a failure that names the files and the
// phase they stopped in.
//
// A file is stalled once it has reported nothing for the deadline Vitest
// enforces on its current phase (the running test's timeout, hookTimeout for a
// hook, none for an import) plus graceMs. The grace is the watchdog's whole
// budget for an import; on top of a deadline it leaves Vitest room to fire that
// deadline first and name the test itself, so the watchdog reports only what
// Vitest cannot.

// stallWatchdog is the Vite plugin that installs the watchdog. It is a plugin
// rather than a config reporter because reporters given on the command line
// (the web gate passes its own) replace the config's, and configureVitest runs
// before Vitest builds its reporter list either way. Inspector sessions opt out
// so pausing on a breakpoint never terminates the process.
export function stallWatchdog({ graceMs, onStall = failTheStalledRun }) {
  const installed = new WeakSet();
  return {
    name: "vitest-stall-watchdog",
    configureVitest({ vitest }) {
      if (vitest.config.inspector?.enabled || installed.has(vitest)) return;
      installed.add(vitest);
      const dog = new StallWatchdog({ graceMs, hookTimeoutMs: vitest.config.hookTimeout, onStall });
      vitest.config.reporters.push(dog);
      vitest.onClose(() => dog.stop());
    },
  };
}

// StallWatchdog is the reporter. A positive checkEveryMs checks on an interval
// for the whole run; zero leaves checking to the caller, which with now lets a
// test drive the clock. onStall receives the report of the first stall found.
export class StallWatchdog {
  constructor({
    graceMs,
    hookTimeoutMs,
    onStall,
    now = () => performance.now(),
    checkEveryMs = Math.min(graceMs / 4, 5_000),
  }) {
    this.graceMs = graceMs;
    this.hookTimeoutMs = hookTimeoutMs;
    this.onStall = onStall;
    this.now = now;
    this.checkEveryMs = checkEveryMs;
    this.inRun = false;
    this.running = new Map();
    this.unfinished = new Set();
  }

  onInit(vitest) {
    this.vitest = vitest;
    this.hookTimeoutMs ??= vitest.config.hookTimeout;
  }

  // Vitest reports every file it was asked to run here and shards them in its
  // pool afterwards, so a shard's own files are picked with the same sequencer.
  async onTestRunStart(specifications) {
    const shard = this.vitest?.config.shard;
    const files = shard
      ? await new this.vitest.config.sequence.sequencer(this.vitest).shard([...specifications])
      : specifications;
    this.inRun = true;
    this.running.clear();
    this.unfinished = new Set(files.map((specification) => specification.moduleId));
    this.lastProgressAt = this.now();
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
    this.ensureRunning(testModule);
    this.progress(testModule);
  }

  onTestModuleCollected(testModule) {
    const file = this.ensureRunning(testModule);
    file.collected = true;
    this.progress(testModule);
  }

  onTestModuleStart(testModule) {
    this.ensureRunning(testModule);
    this.progress(testModule);
  }

  onTestModuleEnd(testModule) {
    this.progress(testModule);
    this.running.delete(testModule.moduleId);
    this.unfinished.delete(testModule.moduleId);
  }

  onTestCaseReady(testCase) {
    const file = this.progress(testCase.module);
    if (file) file.tests.set(testCaseKey(testCase), testCase);
  }

  onTestCaseResult(testCase) {
    const file = this.progress(testCase.module);
    if (file) file.tests.delete(testCaseKey(testCase));
  }

  onHookStart(hook) {
    const file = this.progress(moduleOf(hook.entity));
    if (file) file.hooks.push({ key: hookKey(hook), hook });
  }

  onHookEnd(hook) {
    const file = this.progress(moduleOf(hook.entity));
    if (!file) return;
    const key = hookKey(hook);
    const index = file.hooks.findLastIndex((entry) => entry.key === key);
    if (index !== -1) file.hooks.splice(index, 1);
  }

  ensureRunning(testModule) {
    let file = this.running.get(testModule.moduleId);
    if (!file) {
      const at = this.now();
      file = {
        testModule,
        startedAt: at,
        lastProgressAt: at,
        collected: false,
        tests: new Map(),
        hooks: [],
      };
      this.running.set(testModule.moduleId, file);
    }
    return file;
  }

  progress(testModule) {
    const at = this.now();
    this.lastProgressAt = at;
    const file = this.running.get(testModule.moduleId);
    if (file) file.lastProgressAt = at;
    return file;
  }

  // check returns the stall report, or undefined while every running file is
  // still within its allowance. With no file running, a non-cancelling run
  // that still has files to start and has reported nothing for graceMs is
  // stalled before any of them reached its import (a worker stuck starting up).
  check() {
    if (!this.inRun) return undefined;
    const at = this.now();
    const running = [...this.running.values()].map((file) => this.snapshot(file, at));
    const stalled = running.filter((file) => file.silentMs >= (file.deadlineMs ?? 0) + this.graceMs);
    const silentMs = at - this.lastProgressAt;
    const stuckStarting =
      running.length === 0 && this.unfinished.size > 0 && !this.vitest?.isCancelling && silentMs >= this.graceMs;
    if (stalled.length === 0 && !stuckStarting) return undefined;
    this.stop();
    const report = { stalled, running, silentMs, unstarted: this.unfinished.size - running.length, host: hostLoad() };
    this.onStall(report);
    return report;
  }

  snapshot(file, at) {
    const timing = {
      file: file.testModule.relativeModuleId,
      silentMs: at - file.lastProgressAt,
      runningMs: at - file.startedAt,
    };
    const activeHook = file.hooks.at(-1)?.hook;
    if (activeHook) {
      return {
        ...timing,
        phase: "hook",
        name: activeHook.name,
        of: nameOf(activeHook.entity),
        deadlineMs: taskDeadline(this.hookTimeoutMs),
      };
    }
    const activeTest = longestDeadlineTest(file.tests);
    if (activeTest) {
      return {
        ...timing,
        phase: "test",
        name: activeTest.fullName,
        deadlineMs: taskDeadline(activeTest.options.timeout),
      };
    }
    return { ...timing, phase: file.collected ? "between-tests" : "import" };
  }

  stop() {
    this.inRun = false;
    clearInterval(this.timer);
    this.timer = undefined;
  }
}

// Vitest treats timeout <= 0 or Infinity as unbounded (see @vitest/runner's
// withTimeout); honor that contract instead of treating 0 as zero milliseconds.
function taskDeadline(timeoutMs) {
  if (timeoutMs === undefined) return 0;
  if (timeoutMs <= 0 || timeoutMs === Number.POSITIVE_INFINITY) return Number.POSITIVE_INFINITY;
  return timeoutMs;
}

function longestDeadlineTest(tests) {
  let chosen;
  let chosenDeadline = -1;
  for (const candidate of tests.values()) {
    const deadline = taskDeadline(candidate.options.timeout);
    if (deadline >= chosenDeadline) {
      chosen = candidate;
      chosenDeadline = deadline;
    }
  }
  return chosen;
}

function testCaseKey(testCase) {
  return testCase.id ?? testCase.fullName;
}

function hookKey(hook) {
  return `${hook.name}:${hook.entity.id ?? hook.entity.moduleId ?? hook.entity.fullName}`;
}

function moduleOf(entity) {
  return entity.type === "module" ? entity : entity.module;
}

function nameOf(entity) {
  return entity.type === "module" ? entity.relativeModuleId : entity.fullName;
}

function hostLoad() {
  return { loadavg: os.loadavg(), cpus: os.availableParallelism() };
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
  const where = (file) => {
    if (file.phase === "import") return "importing";
    if (file.phase === "between-tests") return "between tests";
    if (file.phase === "hook") return `in ${file.name} of ${JSON.stringify(file.of)}`;
    return `in test ${JSON.stringify(file.name)}`;
  };
  const lines = ["", "vitest stall watchdog: failing the run instead of waiting on it."];
  if (report.stalled.length === 0) {
    lines.push(`  no test file started or reported progress for ${seconds(report.silentMs)}`);
  }
  for (const file of report.stalled) {
    lines.push(
      `  STALLED ${file.file}: ${where(file)}, silent ${seconds(file.silentMs)}, running ${seconds(file.runningMs)}`,
    );
  }
  for (const file of report.running) {
    if (report.stalled.includes(file)) continue;
    lines.push(
      `  running ${file.file}: ${where(file)}, silent ${seconds(file.silentMs)}, running ${seconds(file.runningMs)}`,
    );
  }
  const { loadavg, cpus } = report.host;
  lines.push(
    `  ${report.unstarted} file(s) not started; load average ${loadavg.map((load) => load.toFixed(1)).join(" ")} on ${cpus} CPUs`,
  );
  if (report.stalled.some((file) => file.phase === "import")) {
    lines.push("  A file stuck importing with little CPU use is usually waiting on the host's filesystem metadata:");
    lines.push("  see docs/developing-evener/web-testing.md#stalled-test-runs");
  }
  return `${lines.join("\n")}\n`;
}
