import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, expect, test } from "vitest";
import {
  classifyJobStatus,
  removeSubagentRow,
  resetSubagentModuleStoreForTests,
  resolveRowKey,
  type SubagentRow,
  turnScopeKey,
  upsertSubagentRow,
  useSubagentRow,
} from "./subagentModuleStore";

afterEach(() => {
  cleanup();
  resetSubagentModuleStoreForTests();
});

function makeRow(rowKey: string, overrides: Partial<SubagentRow> = {}): SubagentRow {
  return {
    rowKey,
    resultPreview: "",
    ...overrides,
  };
}

test("removeSubagentRow removes only the requested row", () => {
  const scopeKey = turnScopeKey("session_a", "turn_1");
  const first = renderHook(() => useSubagentRow(scopeKey, "dlg:first"));
  const second = renderHook(() => useSubagentRow(scopeKey, "dlg:second"));

  act(() => {
    upsertSubagentRow(scopeKey, makeRow("dlg:first", { resultPreview: "first" }));
    upsertSubagentRow(scopeKey, makeRow("dlg:second", { resultPreview: "second" }));
  });
  expect(first.result.current?.resultPreview).toBe("first");
  expect(second.result.current?.resultPreview).toBe("second");

  act(() => removeSubagentRow(scopeKey, "dlg:first"));
  expect(first.result.current).toBeUndefined();
  expect(second.result.current).toEqual(makeRow("dlg:second", { resultPreview: "second" }));
});

test("removing an unknown row preserves the existing row", () => {
  const scopeKey = turnScopeKey("session_a", "turn_1");
  const existing = renderHook(() => useSubagentRow(scopeKey, "dlg:existing"));
  const row = makeRow("dlg:existing", { resultPreview: "complete" });

  act(() => upsertSubagentRow(scopeKey, row));
  act(() => removeSubagentRow(scopeKey, "dlg:missing"));

  expect(existing.result.current).toBe(row);
});

// The command-outcome statuses are failures too: the run's supervised
// command broke, so the row must read as failed, never unknown.
// 3zf8: cancelled/stopped must not fold into "done" (nor "failed" - nothing
// broke) - they get their own distinct kind so a deliberately-killed child
// never renders byte-identical to one that finished cleanly.
test.each([
  { label: "failed", status: "failed", kind: "failed" },
  { label: "errored", status: "errored", kind: "failed" },
  { label: "error", status: "error", kind: "failed" },
  { label: "exhausted", status: "exhausted", kind: "failed" },
  { label: "command_exited_nonzero", status: "command_exited_nonzero", kind: "failed" },
  { label: "command_killed", status: "command_killed", kind: "failed" },
  { label: "completed", status: "completed", kind: "done" },
  { label: "done", status: "done", kind: "done" },
  { label: "succeeded", status: "succeeded", kind: "done" },
  { label: "cancelled", status: "cancelled", kind: "stopped" },
  { label: "stopped", status: "stopped", kind: "stopped" },
  { label: "unknown", status: "unknown", kind: "unknown" },
  { label: "unrecognized-status", status: "unrecognized-status", kind: "unknown" },
  { label: "running", status: "running", kind: "running" },
  { label: "undefined", status: undefined, kind: "unknown" },
  { label: "empty string", status: "", kind: "unknown" },
])("classifyJobStatus maps $label to $kind", ({ status, kind }) => {
  expect(classifyJobStatus(status)).toBe(kind);
});

test("resolveRowKey gives durable identities precedence over call identities", () => {
  expect(resolveRowKey("dlg_1", "fallback")).toBe("dlg:dlg_1");
  expect(resolveRowKey(undefined, "call_1")).toBe("call:call_1");
});

test("upsertSubagentRow migrates a call-keyed placeholder to its durable delegate key", () => {
  const scopeKey = turnScopeKey("session_a", "turn_1");
  const placeholder = renderHook(() => useSubagentRow(scopeKey, "call:call_1"));
  const durable = renderHook(() => useSubagentRow(scopeKey, "dlg:dlg_1"));

  act(() => upsertSubagentRow(scopeKey, makeRow("call:call_1", { resultPreview: "starting" })));
  act(() =>
    upsertSubagentRow(scopeKey, makeRow("dlg:dlg_1", { delegateId: "dlg_1", resultPreview: "running" }), "call:call_1"),
  );

  expect(placeholder.result.current).toBeUndefined();
  expect(durable.result.current).toEqual(makeRow("dlg:dlg_1", { delegateId: "dlg_1", resultPreview: "running" }));
});
