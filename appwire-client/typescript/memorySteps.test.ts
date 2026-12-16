// @vitest-environment node

import { expect, test } from "vitest";
import {
  type MemoryStep,
  memoryDeleteSummary,
  memoryEditSummary,
  memoryFileTarget,
  memoryMutation,
  memoryProgress,
  memoryReadSummary,
  memorySearchSummary,
  memoryWritePage,
  memoryWriteSummary,
} from "./memorySteps";

const step = (args: Record<string, unknown>, output?: string): MemoryStep => ({
  argumentsJSON: JSON.stringify(args),
  ...(output === undefined ? {} : { output }),
});

test.each<[string, string, (step: MemoryStep) => string, MemoryStep, string]>([
  [
    "write",
    "Writing memory personal/implementation-delegation.md",
    memoryWriteSummary,
    step({ scope: "personal", file_path: "implementation-delegation.md" }),
    "Wrote memory personal/implementation-delegation.md",
  ],
  [
    "edit",
    "Editing memory project/MEMORY.md",
    memoryEditSummary,
    step({ scope: "project", file_path: "MEMORY.md", old_string: "old", new_string: "new" }),
    "Edited memory project/MEMORY.md · +1 -1",
  ],
  [
    "read",
    "Reading memory session/notes.md",
    memoryReadSummary,
    // A legacy scope: transcripts from earlier builds still record "session".
    step({ scope: "session", file_path: "notes.md", offset: 1, limit: 40 }, "line 1\nline 2"),
    "Read memory session/notes.md · lines 1-40",
  ],
  [
    "search",
    'Searching memory for "pattern" in personal/guides',
    memorySearchSummary,
    step({ scope: "personal", pattern: "pattern", path: "guides" }, "one\ntwo\nthree\n"),
    'Searched memory for "pattern" in personal/guides · 3 hits',
  ],
  [
    "delete",
    "Removing memory project/old.md",
    memoryDeleteSummary,
    step({ scope: "project", file_path: "old.md" }),
    "Removed memory project/old.md",
  ],
])("words a memory %s step and its progress", (tool, progress, summary, memoryStep, settled) => {
  expect(summary(memoryStep)).toBe(settled);
  expect(memoryProgress(`memory_${tool}`, memoryStep)).toBe(progress);
});

test.each<[string, (step: MemoryStep) => string, string]>([
  ["personal", memoryWriteSummary, "Wrote memory personal/page.md"],
  ["project", memoryWriteSummary, "Wrote memory project/page.md"],
  // A legacy scope: transcripts from earlier builds still record "session".
  ["session", memoryWriteSummary, "Wrote memory session/page.md"],
])("writes a memory page in the %s scope", (scope, summary, settled) => {
  expect(summary(step({ scope, file_path: "page.md" }))).toBe(settled);
});

test.each<[string, (step: MemoryStep) => string, string, string]>([
  ["write", memoryWriteSummary, "Wrote memory bare.md", "Writing memory bare.md"],
  ["edit", memoryEditSummary, "Edited memory bare.md · +1 -1", "Editing memory bare.md"],
  ["read", memoryReadSummary, "Read memory bare.md", "Reading memory bare.md"],
  ["delete", memoryDeleteSummary, "Removed memory bare.md", "Removing memory bare.md"],
])("uses the bare path when a memory %s call has no scope", (tool, summary, settled, progress) => {
  const memoryStep = step({ file_path: "bare.md", old_string: "old", new_string: "new" });
  expect(summary(memoryStep)).toBe(settled);
  expect(memoryProgress(`memory_${tool}`, memoryStep)).toBe(progress);
});

test.each<[string, (step: MemoryStep) => string, string, string]>([
  ["write", memoryWriteSummary, "Wrote memory", "Writing memory"],
  ["edit", memoryEditSummary, "Edited memory", "Editing memory"],
  ["read", memoryReadSummary, "Read memory", "Reading memory"],
  ["delete", memoryDeleteSummary, "Removed memory", "Removing memory"],
])("uses a bare-verb fallback when a memory %s call has no path", (tool, summary, settled, progress) => {
  const memoryStep = step({ scope: "personal" });
  expect(summary(memoryStep)).toBe(settled);
  expect(memoryProgress(`memory_${tool}`, memoryStep)).toBe(progress);
});

test("uses the scope alone for an omitted or dot search path and falls back without a pattern", () => {
  for (const path of [undefined, "."]) {
    expect(memorySearchSummary(step({ scope: "personal", pattern: "needle", ...(path ? { path } : {}) }))).toBe(
      'Searched memory for "needle" in personal',
    );
    expect(
      memoryProgress("memory_search", step({ scope: "personal", pattern: "needle", ...(path ? { path } : {}) })),
    ).toBe('Searching memory for "needle" in personal');
  }
  expect(memorySearchSummary(step({ scope: "personal", path: "." }))).toBe("Searched memory");
  expect(memoryProgress("memory_search", step({ scope: "personal", path: "." }))).toBe("Searching memory");
});

test("uses the bare path when a memory search has no scope", () => {
  const memoryStep = step({ pattern: "needle", path: "guides" });
  expect(memorySearchSummary(memoryStep)).toBe('Searched memory for "needle" in guides');
  expect(memoryProgress("memory_search", memoryStep)).toBe('Searching memory for "needle" in guides');
});

test("classifies the memory mutators and only them", () => {
  for (const tool of ["memory_write", "memory_edit", "memory_delete"]) {
    expect(memoryMutation(tool)).toBe(true);
  }
  for (const tool of ["memory_read", "memory_search", "read_file", "grep", "shell"]) {
    expect(memoryMutation(tool)).toBe(false);
  }
});

test("targets a memory step's scope and path from parsed arguments", () => {
  expect(memoryFileTarget({ scope: "personal", file_path: "page.md" })).toBe("personal/page.md");
  expect(memoryFileTarget({ file_path: "bare.md" })).toBe("bare.md");
  expect(memoryFileTarget({ scope: "personal" })).toBeUndefined();
});

test("a written page shows its content under its when line, and nothing without content", () => {
  expect(memoryWritePage({ when: "When pricing", content: "# Cart\nfact" })).toBe(
    "**When:** When pricing\n\n# Cart\nfact",
  );
  expect(memoryWritePage({ content: "# Cart" })).toBe("# Cart");
  expect(memoryWritePage({ when: "When pricing", content: "" })).toBeUndefined();
  // Older transcripts carry the page under `body`.
  expect(memoryWritePage({ when: "When pricing", body: "# Cart\nfact" })).toBe(
    "**When:** When pricing\n\n# Cart\nfact",
  );
  expect(memoryWritePage({ body: "# Cart" })).toBe("# Cart");
  expect(memoryWritePage({ when: "When pricing" })).toBeUndefined();
  expect(memoryWritePage({ when: "When pricing", body: "" })).toBeUndefined();
});

test("counts logical lines when a read without a limit returns unterminated output", () => {
  expect(memoryReadSummary(step({ scope: "personal", file_path: "page.md" }, "line 1\nline 2"))).toBe(
    "Read memory personal/page.md · lines 1-2",
  );
  expect(memoryReadSummary(step({ scope: "personal", file_path: "page.md" }, "line 1\nline 2\n"))).toBe(
    "Read memory personal/page.md · lines 1-2",
  );
  expect(
    memoryReadSummary(
      step({ scope: "personal", file_path: "page.md" }, "   1\tline 1\n   2\tline 2\n\nThis page is long (5 KB)."),
    ),
  ).toBe("Read memory personal/page.md · lines 1-2");
  expect(
    memoryReadSummary(
      step(
        { scope: "personal", file_path: "page.md" },
        "   1\tline 1\n   2\tline 2\n[Unchanged since your earlier read: same file, same range.]",
      ),
    ),
  ).toBe("Read memory personal/page.md · lines 1-2");
  expect(
    memoryReadSummary(
      step(
        { scope: "personal", file_path: "large.txt" },
        "   1\thead-1\n   2\thead-2\n   8\thead-8\n\n[Output truncated: 1616 characters removed from the middle.]\n\n33-tail-fragment\n  34\ttail-34\n  40\ttail-40\n\n[Tool output was truncated.]\n[Lines 8-33 were cut; memory_read with offset=8 limit=26 returns them.]",
      ),
    ),
  ).toBe("Read memory personal/large.txt · lines 1-40");
});

test("an edit with neither old nor new string has no diff detail", () => {
  expect(memoryEditSummary(step({ scope: "project", file_path: "MEMORY.md" }))).toBe("Edited memory project/MEMORY.md");
});

test("a binary memory read omits the line range, like a read_file of the same bytes", () => {
  const memoryStep = step(
    { scope: "personal", file_path: "pic.png" },
    "[image: png, 12345 bytes, base64 data follows]",
  );
  expect(memoryReadSummary(memoryStep)).toBe("Read memory personal/pic.png");
});

test("memoryEditSummary aggregates multi-edit and legacy calls and omits detail when malformed", () => {
  expect(
    memoryEditSummary(
      step({
        scope: "project",
        file_path: "MEMORY.md",
        edits: [
          { old_string: "one\ntwo", new_string: "uno" },
          { old_string: "-- old", new_string: "++ new\nsecond" },
        ],
      }),
    ),
  ).toBe("Edited memory project/MEMORY.md · +3 -3");

  expect(memoryEditSummary(step({ scope: "project", file_path: "MEMORY.md", edits: [null] }))).toBe(
    "Edited memory project/MEMORY.md",
  );
  expect(memoryEditSummary(step({ scope: "project", file_path: "MEMORY.md", edits: "not-json" }))).toBe(
    "Edited memory project/MEMORY.md",
  );
  expect(
    memoryEditSummary(
      step({
        scope: "project",
        file_path: "MEMORY.md",
        edits: [{ old_str: "a", new_str: "b" }],
      }),
    ),
  ).toBe("Edited memory project/MEMORY.md");
});
