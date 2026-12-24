// CI runs the unit suite as vitest shards on separate runners (make test-web
// WEB_PART=k/n), and `vitest list` ignores --shard, so nothing else would
// notice a file no shard runs. This shards the suite's real files with the
// sequencer the config selects and checks that every file runs in one shard.
// The native suites are sharded the same way (make test-native-unit
// NATIVE_SHARD=k/n), by the same vitest with its default sequencer.
import assert from "node:assert/strict";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { createVitest } from "vitest/node";

const root = fileURLToPath(new URL("../", import.meta.url));

test("the shards of every split partition the suite's files", async (t) => {
  const vitest = await createVitest("test", { root, watch: false, reporters: [] }, { configLoader: "runner" });
  t.after(() => vitest.close());
  const specs = await vitest.globTestSpecifications();
  assert.ok(specs.length > 100, `only ${specs.length} test files collected`);
  const all = specs.map((spec) => spec.moduleId).sort();
  const sequencer = new vitest.config.sequence.sequencer(vitest);
  for (const count of [2, 3, 4, 5, 6]) {
    const run = [];
    for (let index = 1; index <= count; index++) {
      vitest.config.shard = { index, count };
      const shard = await sequencer.shard(specs);
      assert.ok(shard.length > 0, `shard ${index}/${count} runs nothing`);
      run.push(...shard.map((spec) => spec.moduleId));
    }
    assert.deepEqual(run.sort(), all);
  }
});
