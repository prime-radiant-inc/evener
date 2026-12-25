// Pins vite.config.ts's default maxWorkers (scripts/defaultMaxWorkers.mjs):
// direct Vitest runs size their worker pool from spare host capacity the same
// way vitest_run_args in scripts/lib/gate-budgets.sh does, never dropping
// below the vmThreads pool's two-worker context-isolation floor.
import assert from "node:assert/strict";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { createVitest } from "vitest/node";
import { defaultMaxWorkers } from "./defaultMaxWorkers.mjs";

const root = fileURLToPath(new URL("../", import.meta.url));

test("idle hosts cap at four workers and loaded hosts back off to two", () => {
  assert.equal(defaultMaxWorkers({ cores: 18, load1: 0, env: {} }), 4);
  assert.equal(defaultMaxWorkers({ cores: 16, load1: 12.1, env: {} }), 3);
  assert.equal(defaultMaxWorkers({ cores: 16, load1: 13.5, env: {} }), 2);
  assert.equal(defaultMaxWorkers({ cores: 18, load1: 60, env: {} }), 2);
});

test("single-core containers still keep the two-worker vmThreads floor", () => {
  assert.equal(defaultMaxWorkers({ cores: 1, load1: 0, env: {} }), 2);
});

test("LOAD_AWARE_LOAD1 overrides the host load average, and malformed inputs fall back to the cap", () => {
  assert.equal(defaultMaxWorkers({ cores: 16, load1: 40, env: { LOAD_AWARE_LOAD1: "0" } }), 4);
  assert.equal(defaultMaxWorkers({ cores: 16, load1: 0, env: { LOAD_AWARE_LOAD1: "14.2" } }), 2);
  // Unknown load must not masquerade as zero: on a 3-core host, zero load
  // yields 3 workers while unknown load falls back to the ceiling of 4.
  assert.equal(defaultMaxWorkers({ cores: 3, load1: 0, env: { LOAD_AWARE_LOAD1: "" } }), 4);
  assert.equal(defaultMaxWorkers({ cores: 3, load1: 0, env: { LOAD_AWARE_LOAD1: "." } }), 4);
  assert.equal(defaultMaxWorkers({ cores: 3, load1: 0, env: { LOAD_AWARE_LOAD1: "1.2.3" } }), 4);
  assert.equal(defaultMaxWorkers({ cores: 3, load1: 0, env: { LOAD_AWARE_LOAD1: "-1" } }), 4);
  assert.equal(defaultMaxWorkers({ cores: 0, load1: 0, env: {} }), 4);
});

async function configuredMaxWorkers(loadOverride) {
  const previous = process.env.LOAD_AWARE_LOAD1;
  process.env.LOAD_AWARE_LOAD1 = loadOverride;
  try {
    const vitest = await createVitest("test", { root, watch: false, reporters: [] }, { configLoader: "runner" });
    try {
      return vitest.config.maxWorkers;
    } finally {
      await vitest.close();
    }
  } finally {
    if (previous === undefined) delete process.env.LOAD_AWARE_LOAD1;
    else process.env.LOAD_AWARE_LOAD1 = previous;
  }
}

test("vite.config.ts wires test.maxWorkers through defaultMaxWorkers", async () => {
  assert.equal(await configuredMaxWorkers("1000"), 2);
  const idle = await configuredMaxWorkers("0");
  assert.ok(idle >= 2 && idle <= 4, `expected idle maxWorkers in [2, 4], got ${idle}`);
});
