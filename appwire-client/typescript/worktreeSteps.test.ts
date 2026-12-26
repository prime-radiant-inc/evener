// @vitest-environment node

import { expect, test } from "vitest";
import { type WorktreeStep, worktreeProgress, worktreeWords } from "./worktreeSteps";

const step = (args: Record<string, unknown>, output?: string): WorktreeStep => ({
  argumentsJSON: JSON.stringify(args),
  ...(output === undefined ? {} : { output }),
});

test("worktreeWords list operation formats found count from entries or total_entries", () => {
  // Without output / pending
  expect(worktreeWords(step({ operation: "list" }))).toEqual({
    verb: "Listed worktrees",
  });

  // Unpaged listing with entries array
  expect(
    worktreeWords(step({ operation: "list" }, JSON.stringify({ entries: [{ name: "wt1" }, { name: "wt2" }] }))),
  ).toEqual({
    verb: "Listed worktrees",
    detail: "2 found",
  });

  // Paged listing with total_entries preferring total_entries over entries.length
  expect(
    worktreeWords(
      step(
        { operation: "list", limit: 15, offset: 0 },
        JSON.stringify({
          entries: [{ name: "wt1" }],
          total_entries: 42,
          truncated: true,
        }),
      ),
    ),
  ).toEqual({
    verb: "Listed worktrees",
    detail: "42 found",
  });

  // Paged listing with empty entries on current page (e.g. page had only unmanaged entries)
  expect(
    worktreeWords(
      step(
        { operation: "list", offset: 15 },
        JSON.stringify({
          entries: [],
          total_entries: 18,
          unmanaged: [{ path: "/stray" }],
        }),
      ),
    ),
  ).toEqual({
    verb: "Listed worktrees",
    detail: "18 found",
  });
});

// A sweep's result lists the worktrees it removed and those it left in place.
const sweepResult = (removed: number, skipped: number): string =>
  JSON.stringify({
    status: "swept",
    removed: Array.from({ length: removed }, (_, i) => ({ name: `gone-${i}` })),
    skipped: Array.from({ length: skipped }, (_, i) => ({ name: `kept-${i}` })),
    unlocked: [],
  });

test("worktreeWords sweep reports the removed and skipped counts, removed first", () => {
  expect(Object.keys(worktreeWords(step({ operation: "sweep" })))).toEqual(["verb"]);

  const detail = (removed: number, skipped: number) =>
    worktreeWords(step({ operation: "sweep" }, sweepResult(removed, skipped))).detail;
  expect(detail(2, 1)).toMatch(/^2\D+1/);
  expect(detail(0, 3)).toMatch(/^0\D+3/);
  expect(detail(1, 2)).not.toBe(detail(2, 1));
});

test("worktreeWords renders a sweep as a worktree cleanup, in the shape a prune renders", () => {
  const sweep = worktreeWords(step({ operation: "sweep" }, sweepResult(1, 1)));
  const prune = worktreeWords(step({ operation: "prune" }, sweepResult(1, 1)));
  expect(Object.keys(sweep)).toEqual(Object.keys(prune));
  expect(sweep.detail).toBe(prune.detail);
  // Each operation keeps a line of its own.
  expect(sweep.verb).not.toBe(prune.verb);

  // What an operation this build has never heard of draws, written as it would
  // read for a sweep: a sweep must not fall to that line.
  const unnamed = worktreeWords(step({ operation: "unheard-of" }, sweepResult(1, 1))).verb.replace(
    "unheard-of",
    "sweep",
  );
  expect(worktreeWords(step({ operation: "sweep" })).verb).not.toBe(unnamed);
});

test("worktreeProgress names a running sweep as a worktree cleanup, never as an unnamed operation", () => {
  const running = worktreeProgress(step({ operation: "sweep" }));
  const unnamed = worktreeProgress(step({ operation: "unheard-of" })).replace("unheard-of", "sweep");
  expect(running).not.toBe(unnamed);
  expect(running).not.toBe(worktreeProgress(step({ operation: "prune" })));
  // A running step has no result yet; a settled one reports the same progress.
  expect(worktreeProgress(step({ operation: "sweep" }, sweepResult(1, 1)))).toBe(running);
});
