// Pins the vitest stall watchdog (scripts/stallWatchdog.mjs): a test file that
// stops reporting progress for the watchdog's limit fails the run, naming the
// file and where it stopped.
import assert from "node:assert/strict";
import { execFileSync, spawn, spawnSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";
import { StallWatchdog, stallWatchdog } from "./stallWatchdog.mjs";

const frontend = fileURLToPath(new URL("../", import.meta.url));
const LIMIT = 1_000;
const SUBPROCESS_LIMIT = 3_000;

function watchdog() {
  const clock = { at: 0 };
  const stalls = [];
  const dog = new StallWatchdog({
    limitMs: LIMIT,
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

function fakeTest(module, name) {
  return { type: "test", id: `${module.id}:${name}`, module, fullName: name };
}

function fakeVitest(config = {}) {
  return { config: { reporters: [], ...config }, onClose: () => {} };
}

test("a file that stops while importing stalls once the limit has passed", () => {
  const { dog, stalls, advance } = watchdog();
  const file = fakeModule("a.test.ts");
  dog.onTestRunStart();
  dog.onTestModuleQueued(file);
  advance(LIMIT - 1);
  assert.equal(dog.check(), undefined);
  advance(1);
  const report = dog.check();
  assert.deepEqual(
    report.stalled.map(({ file: name, where }) => ({ file: name, where })),
    [{ file: "a.test.ts", where: "importing" }],
  );
  assert.equal(stalls.length, 1);
  assert.equal(dog.check(), undefined, "a run is reported at most once");
});

test("a stall names the test or hook the file stopped in", () => {
  const { dog, advance } = watchdog();
  const file = fakeModule("a.test.ts");
  dog.onTestRunStart();
  dog.onTestModuleQueued(file);
  dog.onTestModuleCollected(file);
  dog.onHookStart({ name: "beforeAll", entity: file });
  assert.equal(dog.running.get(file.moduleId).where, 'in beforeAll of "a.test.ts"');
  dog.onHookEnd({ name: "beforeAll", entity: file });
  const testCase = fakeTest(file, "suite > slow case");
  dog.onTestCaseReady(testCase);
  dog.onHookStart({ name: "beforeEach", entity: testCase });
  dog.onHookEnd({ name: "beforeEach", entity: testCase });
  advance(LIMIT);
  const [stalled] = dog.check().stalled;
  assert.equal(stalled.where, 'in test "suite > slow case"');
});

test("progress restarts a file's allowance, and a finished file never stalls", () => {
  const { dog, advance } = watchdog();
  const file = fakeModule("a.test.ts");
  const other = fakeModule("b.test.ts");
  dog.onTestRunStart();
  dog.onTestModuleQueued(file);
  dog.onTestModuleQueued(other);
  dog.onTestModuleCollected(other);
  for (let step = 0; step < 5; step++) {
    advance(LIMIT - 1);
    const testCase = fakeTest(file, `case ${step}`);
    dog.onTestCaseReady(testCase);
    dog.onTestCaseResult(testCase);
    if (step === 0) dog.onTestModuleEnd(other);
    assert.equal(dog.check(), undefined);
  }
});

test("nothing stalls once coverage or the run has ended", () => {
  const { dog, advance } = watchdog();
  dog.onTestRunStart();
  dog.onTestModuleQueued(fakeModule("a.test.ts"));
  dog.onCoverage();
  advance(10 * LIMIT);
  assert.equal(dog.check(), undefined);
});

test("debugging sessions skip installation, and other runs install it once", () => {
  const inspected = fakeVitest({ inspector: { enabled: true } });
  stallWatchdog({ limitMs: LIMIT, debuggerAttached: () => false }).configureVitest({ vitest: inspected });
  assert.equal(inspected.config.reporters.length, 0);

  const attached = fakeVitest();
  stallWatchdog({ limitMs: LIMIT, debuggerAttached: () => true }).configureVitest({ vitest: attached });
  assert.equal(attached.config.reporters.length, 0);

  const plugin = stallWatchdog({ limitMs: LIMIT, debuggerAttached: () => false });
  const normal = fakeVitest();
  plugin.configureVitest({ vitest: normal });
  plugin.configureVitest({ vitest: normal });
  assert.equal(normal.config.reporters.length, 1);
});

// The default debugger check sees an inspector opened on this process outside
// Vitest's own flags, the way node --inspect-brk or an editor's debug terminal
// opens one.
test("a process with an inspector open skips installation by default", () => {
  const install = `import { stallWatchdog } from ${JSON.stringify(pathToFileURL(path.join(frontend, "scripts", "stallWatchdog.mjs")).href)};
const vitest = { config: { reporters: [] }, onClose: () => {} };
stallWatchdog({ limitMs: 1000 }).configureVitest({ vitest });
console.log(vitest.config.reporters.length);
`;
  const reporters = (...flags) => {
    const env = { ...process.env };
    delete env.NODE_OPTIONS;
    const child = spawnSync(process.execPath, [...flags, "--input-type=module", "-e", install], {
      encoding: "utf8",
      env,
    });
    assert.equal(child.status, 0, child.stderr);
    return child.stdout.trim();
  };
  assert.equal(reporters(), "1");
  assert.equal(reporters("--inspect=127.0.0.1:0"), "0");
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
export default { plugins: [stallWatchdog({ limitMs: ${SUBPROCESS_LIMIT} })], test: { include: ["*.test.mjs"], pool: "vmThreads", maxWorkers: 2 } };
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
