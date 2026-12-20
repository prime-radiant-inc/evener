// @vitest-environment node

// Cross-language outline parity: the fixture is produced by Go
// internal/apptranscript.StripToOutline (TestOutlineParityFixture), so these
// assertions decode real daemon-shaped rows rather than a TypeScript-only
// opinion of what a strip looks like.

import { expect, test } from "vitest";
import { parseMemoryContext } from "./memoryContext";
import type { ItemModel } from "./model";
import { outlineParityCase } from "./testing/outlineParityFixtures";
import { backgroundJobIdOf } from "./toolEvidence";
import { filePathArg, toolStepProgress, toolStepSummary, toolStepWords } from "./toolSummaries";
import { wireItemToModel } from "./transcriptItems";

function models(prefix: string): { full: ItemModel; outlined: ItemModel } {
  const entry = outlineParityCase(prefix);
  return { full: wireItemToModel(entry.full), outlined: wireItemToModel(entry.outlined) };
}

test("stripped outline rows decode their omission metadata", () => {
  for (const prefix of [
    "write_file stripped",
    "read_file stripped",
    "edit_file patch form",
    "job_watch keeps",
    "agentMessage keeps",
  ]) {
    const { outlined } = models(prefix);
    expect(outlined.bodyOmitted, prefix).toBe(true);
    expect(outlined.bodyBytes, prefix).toBeGreaterThan(0);
    expect(outlined.outlineMeta, prefix).toBeDefined();
  }
  // A stripped system message carries no display summary of its own; its
  // classifier survives in the essential raw instead.
  const memory = models("systemMessage memory-context").outlined;
  expect(memory.bodyOmitted).toBe(true);
  expect(memory.bodyBytes).toBeGreaterThan(0);
});

test("an outlined file tool reports the same summary target as its full row", () => {
  for (const prefix of ["write_file stripped", "read_file stripped", "small write_file"]) {
    const { full, outlined } = models(prefix);
    const path = filePathArg(full);
    expect(path, prefix).toBeDefined();
    expect(filePathArg(outlined), prefix).toBe(path);
    expect(toolStepWords(outlined).target, prefix).toBe(toolStepWords(full).target);
  }
  // The patch form names its file only inside the patch, so the strip's
  // summary target is what keeps the row's file readable.
  expect(filePathArg(models("edit_file patch form").outlined)).toBe("agent/tree.go");
});

test("an outlined file tool names a file only when its call named one", () => {
  for (const prefix of ["write_file truncated arguments", "write_file stripped truncated arguments"]) {
    const { full, outlined } = models(prefix);
    expect(filePathArg(full), prefix).toBeUndefined();
    expect(filePathArg(outlined), prefix).toBeUndefined();
    expect(toolStepWords(outlined).target, prefix).toBeUndefined();
  }
  // A file whose name is its tool's own stays a path, including once the strip
  // moves that path into the indexed target: the fix must not key on the
  // string.
  for (const prefix of ["write_file named write_file", "write_file stripped named write_file"]) {
    const { full, outlined } = models(prefix);
    expect(filePathArg(full), prefix).toBe("write_file");
    expect(filePathArg(outlined), prefix).toBe("write_file");
  }
});

test("an outlined run_code row keeps the full row's summary, counts and phase", () => {
  const { full, outlined } = models("run_code phase");
  // The strip clears raw; the counts and latest phase survive only in the
  // indexed outline summary.
  expect(outlined.raw).toBeUndefined();
  expect(outlined.outlineMeta?.summaryTarget).toBeDefined();
  expect(outlined.outlineMeta?.summaryDetail).toBeDefined();
  expect(toolStepWords(outlined)).toEqual(toolStepWords(full));
  expect(toolStepSummary(outlined)).toBe(toolStepSummary(full));
  expect(toolStepProgress(outlined)).toBe(toolStepProgress(full));
});

test("a stripped memory context keeps the classifier and empties only its body", () => {
  const { full, outlined } = models("systemMessage memory-context");
  const fullContext = parseMemoryContext(full.raw);
  const outlinedContext = parseMemoryContext(outlined.raw);
  expect(fullContext).toBeDefined();
  expect(outlinedContext).toBeDefined();
  expect(outlinedContext?.scope).toBe(fullContext?.scope);
  expect(outlinedContext?.state).toBe(fullContext?.state);
  expect(outlinedContext?.truncated).toBe(fullContext?.truncated);
  expect(outlinedContext?.content).toBe("");
});

test("a stripped shell row keeps its background job receipt", () => {
  const { full, outlined } = models("shell oversized output keeps its background receipt");
  expect(outlined.bodyOmitted).toBe(true);
  expect(outlined.output).toBe("[running in background as job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5]");
  expect(backgroundJobIdOf(outlined)).toBe(backgroundJobIdOf(full));
});

test("a cleared job watch raw survives as outline watch records", () => {
  const { outlined } = models("job_watch keeps");
  expect(outlined.raw).toBeUndefined();
  expect(outlined.outlineMeta?.watchRecords).toEqual([
    {
      id: "watch_1",
      state: "watching",
      source: "self",
      condition: "output_match: done",
      deliveries: 2,
      note: "wait",
    },
    {
      id: "watch_2",
      state: "ended",
      condition: "after_seconds: 60",
      deliveries: 1,
      endReason: "fired",
    },
  ]);
});

test("a stripped agent message keeps its preview and first substantive line", () => {
  const { full, outlined } = models("agentMessage keeps");
  expect(outlined.text.length).toBeLessThan(full.text.length);
  expect(outlined.outlineMeta?.firstSubstantiveLine).toBe("Opening paragraph.");
});

test("a live flush row decodes its flag without looking stripped", () => {
  const { outlined } = models("ephemeral flush");
  expect(outlined.ephemeralFlush).toBe(true);
  expect(outlined.bodyOmitted).toBeUndefined();
});
