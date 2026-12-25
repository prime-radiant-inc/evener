// Pins the vitest stall watchdog (scripts/stallWatchdog.mjs): a test file that
// stops reporting progress fails the run, naming the file and its phase, once
// Vitest's own deadline for that phase and the watchdog's grace have passed.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";
import { StallWatchdog, stallWatchdog } from "./stallWatchdog.mjs";

const frontend = fileURLToPath(new URL("../", import.meta.url));
const GRACE = 1_000;
const SUBPROCESS_GRACE = 3_000;
const HOOK_TIMEOUT = 60_000;

function watchdog() {
  const clock = { at: 0 };
  const stalls = [];
  const dog = new StallWatchdog({
    graceMs: GRACE,
    hookTimeoutMs: HOOK_TIMEOUT,
    onStall: (report) => stalls.push(report),
    now: () => clock.at,
    checkEveryMs: 0,
  });
  return {
    dog,
    stalls,
    advance: (ms) => {
      clock.at += ms;
    },
  };
}

function fakeModule(name) {
  return { type: "module", id: `mod:${name}`, moduleId: `/repo/${name}`, relativeModuleId: name };
}

function fakeTest(module, name, timeout) {
  return { type: "test", id: `${module.id}:${name}`, module, fullName: name, options: { timeout } };
}

test("a file that stops while importing stalls once the grace has passed", async () => {
  const { dog, stalls, advance } = watchdog();
  const file = fakeModule("a.test.ts");
  await dog.onTestRunStart([{ moduleId: file.moduleId }]);
  dog.onTestModuleQueued(file);
  advance(GRACE - 1);
  assert.equal(dog.check(), undefined);
  advance(1);
  const report = dog.check();
  assert.deepEqual(
    report.stalled.map(({ file: name, phase }) => ({ file: name, phase })),
    [{ file: "a.test.ts", phase: "import" }],
  );
  assert.equal(stalls.length, 1);
  assert.equal(dog.check(), undefined, "a run is reported at most once");
});

test("a running test has its own timeout before the grace starts, including concurrent tests and unbounded timeouts", async () => {
  const { dog, advance } = watchdog();
  const file = fakeModule("a.test.ts");
  await dog.onTestRunStart([{ moduleId: file.moduleId }]);
  dog.onTestModuleQueued(file);
  dog.onTestModuleCollected(file);
  const slow = fakeTest(file, "suite > slow case", 30_000);
  const fast = fakeTest(file, "suite > fast concurrent case", 5_000);
  dog.onTestCaseReady(slow);
  dog.onTestCaseReady(fast);
  dog.onTestCaseResult(fast);
  advance(30_000 + GRACE - 1);
  assert.equal(dog.check(), undefined);
  advance(1);
  const [stalled] = dog.check().stalled;
  assert.equal(stalled.phase, "test");
  assert.equal(stalled.name, "suite > slow case");

  // Vitest treats timeout: 0 as unbounded; the watchdog must not shrink it to graceMs.
  const unbounded = watchdog();
  await unbounded.dog.onTestRunStart([{ moduleId: file.moduleId }]);
  unbounded.dog.onTestModuleQueued(file);
  unbounded.dog.onTestModuleCollected(file);
  unbounded.dog.onTestCaseReady(fakeTest(file, "suite > unbounded", 0));
  unbounded.advance(10 * GRACE);
  assert.equal(unbounded.dog.check(), undefined);
});

test("a running hook has hookTimeout before the grace starts", async () => {
  const { dog, advance } = watchdog();
  const file = fakeModule("a.test.ts");
  await dog.onTestRunStart([{ moduleId: file.moduleId }]);
  dog.onTestModuleQueued(file);
  dog.onTestModuleCollected(file);
  dog.onHookStart({ name: "beforeAll", entity: file });
  advance(HOOK_TIMEOUT + GRACE - 1);
  assert.equal(dog.check(), undefined);
  advance(1);
  const [stalled] = dog.check().stalled;
  assert.equal(stalled.phase, "hook");
  assert.equal(stalled.name, "beforeAll");
});

test("progress restarts a file's allowance, and a finished file never stalls", async () => {
  const { dog, advance } = watchdog();
  const file = fakeModule("a.test.ts");
  const other = fakeModule("b.test.ts");
  await dog.onTestRunStart([{ moduleId: file.moduleId }, { moduleId: other.moduleId }]);
  dog.onTestModuleQueued(file);
  dog.onTestModuleQueued(other);
  dog.onTestModuleCollected(other);
  for (let step = 0; step < 5; step++) {
    advance(GRACE - 1);
    const testCase = fakeTest(file, `case ${step}`, 5_000);
    dog.onTestCaseReady(testCase);
    dog.onTestCaseResult(testCase);
    if (step === 0) dog.onTestModuleEnd(other);
    assert.equal(dog.check(), undefined);
  }
});

test("a run with files left and none running stalls once the grace has passed unless cancelling", async () => {
  const { dog, advance } = watchdog();
  await dog.onTestRunStart([{ moduleId: "/repo/a.test.ts" }, { moduleId: "/repo/b.test.ts" }]);
  advance(GRACE);
  const report = dog.check();
  assert.deepEqual(report.stalled, []);
  assert.equal(report.unstarted, 2);

  const bailed = watchdog();
  bailed.dog.onInit({ isCancelling: true, config: { hookTimeout: HOOK_TIMEOUT } });
  await bailed.dog.onTestRunStart([{ moduleId: "/repo/a.test.ts" }]);
  bailed.advance(10 * GRACE);
  assert.equal(bailed.dog.check(), undefined);
});

test("a shard waits only on its own files", async () => {
  const { dog, advance } = watchdog();
  const mine = fakeModule("a.test.ts");
  const sequencer = class {
    shard(specifications) {
      return specifications.filter((specification) => specification.moduleId === mine.moduleId);
    }
  };
  dog.onInit({ config: { shard: { index: 1, count: 2 }, sequence: { sequencer }, hookTimeout: HOOK_TIMEOUT } });
  await dog.onTestRunStart([{ moduleId: mine.moduleId }, { moduleId: "/repo/other-shard.test.ts" }]);
  dog.onTestModuleQueued(mine);
  dog.onTestModuleEnd(mine);
  advance(GRACE);
  assert.equal(dog.check(), undefined);
});

test("nothing stalls once coverage or the run has ended, and inspector sessions skip installation", async () => {
  const { dog, advance } = watchdog();
  const file = fakeModule("a.test.ts");
  await dog.onTestRunStart([{ moduleId: file.moduleId }, { moduleId: "/repo/never-run.test.ts" }]);
  dog.onTestModuleQueued(file);
  dog.onCoverage();
  advance(10 * GRACE);
  assert.equal(dog.check(), undefined);

  const plugin = stallWatchdog({ graceMs: GRACE });
  const inspected = { config: { inspector: { enabled: true }, reporters: [] }, onClose: () => {} };
  plugin.configureVitest({ vitest: inspected });
  assert.equal(inspected.config.reporters.length, 0);

  const normal = { config: { hookTimeout: HOOK_TIMEOUT, reporters: [] }, onClose: () => {} };
  plugin.configureVitest({ vitest: normal });
  plugin.configureVitest({ vitest: normal });
  assert.equal(normal.config.reporters.length, 1);
});

// A worker thread that opens a FIFO nobody writes blocks inside the kernel, the
// way a stuck filesystem metadata call does: no timer on that thread can fire,
// and process.exit would wait on it. The plugin is loaded by a config the way
// vite.config.ts loads it, and the run is the real Vitest CLI.
test("a run with a worker blocked in a filesystem call fails, naming the file", { timeout: 60_000 }, async (t) => {
  const dir = mkdtempSync(path.join(os.tmpdir(), "stall-watchdog-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const fifo = path.join(dir, "never-written");
  execFileSync("mkfifo", [fifo]);
  writeFileSync(
    path.join(dir, "vitest.config.mjs"),
    `import { stallWatchdog } from ${JSON.stringify(pathToFileURL(path.join(frontend, "scripts", "stallWatchdog.mjs")).href)};
export default { plugins: [stallWatchdog({ graceMs: ${SUBPROCESS_GRACE} })], test: { include: ["*.test.mjs"], pool: "vmThreads", maxWorkers: 2 } };
`,
  );
  writeFileSync(
    path.join(dir, "blocked.test.mjs"),
    `import { openSync } from "node:fs";
import { test } from "vitest";
openSync(${JSON.stringify(fifo)}, "r");
test("never collected", () => {});
`,
  );

  const vitest = spawn(
    process.execPath,
    [path.join(frontend, "node_modules", "vitest", "vitest.mjs"), "run", "--root", dir, "--configLoader", "runner"],
    { cwd: dir, stdio: ["ignore", "pipe", "pipe"] },
  );
  t.after(() => vitest.kill("SIGKILL"));
  let stderr = "";
  vitest.stderr.on("data", (chunk) => {
    stderr += chunk;
  });
  vitest.stdout.resume();
  const [status, signal] = await new Promise((resolve) => vitest.on("exit", (...exit) => resolve(exit)));

  assert.deepEqual({ status, signal }, { status: null, signal: "SIGKILL" });
  assert.match(stderr, /blocked\.test\.mjs/);
});
