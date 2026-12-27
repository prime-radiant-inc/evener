import type { ActivityTree, EvenerDelegateInfo, ItemModel, TurnModel } from "@evener/appwire-client";
import { buildEntityView } from "@evener/appwire-client";
import { subagentWireStep } from "@evener/appwire-client/testing/subagentWireFixtures";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { resetThreadsStoreForTests } from "../../../../stores/threads";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { ToolCallItem } from "../ToolCallItem";
import { toolRendererFor } from "../toolRenderers";
import "./jobTools";
import "./jobWatch";
import "./subagentModule";
import { seedCurrentDelegate } from "./currentDelegate.testFixture";
import { resetSubagentModuleStoreForTests } from "./subagentModuleStore";

beforeEach(() => {
  resetThreadsStoreForTests();
  resetSubagentModuleStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

function jobEntityViews(ids: string[]) {
  const tree: ActivityTree = {
    revision: 1,
    root: {
      kind: "session",
      sessionId: "s",
      ref: "local:s",
      label: "root",
      aggregate: "running",
      counts: { active: ids.length, failed: 0, completed: 0, complete: false },
      entries: ids.map((jobId) => ({
        kind: "shell",
        job: {
          jobId,
          ownerSessionId: "s",
          ownerRef: "local:s",
          type: "shell",
          status: "running",
          terminal: false,
          background: true,
          hasOutput: false,
          description: "Background test job",
          startedAt: "2026-09-14T00:00:00Z",
          outputBytes: 0,
        },
      })),
      branch: {},
    },
  };
  return buildEntityView({ sessionRef: "local:s", tree, turns: [], stale: false, ended: false });
}

function delegateEntityViews(id: string) {
  const delegate: EvenerDelegateInfo = {
    runGeneration: 1,
    delegateId: id,
    ownerSessionId: "s",
    rootSessionId: "s",
    childSessionId: "child",
    transcriptRef: "local:child",
    type: "delegate",
    lifecycle: "running",
    phase: "running",
    status: "running",
    resumable: true,
    needsAttention: false,
    projectionRevision: 1,
  };
  return buildEntityView({
    sessionRef: "local:s",
    delegates: [delegate],
    turns: [],
    stale: false,
    ended: false,
  });
}

// --- job_status (+ legacy job_read_output alias) -------------------------
// Ground truth: agent/session_tools_jobs.go's jobStatusTool is the ONLY
// job_* tool whose Output is genuine whole-string JSON (marshalBoundedJSON)
// - registered as "job_status" (agent/internal/tool/definitions.go:245);
// "job_read_output" has neither a definition nor a registration, so it is
// kept only as a defensive alias for the parity checklist's legacy name and
// for stored transcripts that still carry such calls.

test("job_status: summary reads current target/id and lifecycle status", () => {
  const d = toolRendererFor("job_status");
  const args = JSON.stringify({ target: "dlg_42" });
  const output = JSON.stringify({ id: "dlg_42", type: "delegate", status: "idle" });
  expect(d.summary(item({ toolName: "job_status", argumentsJSON: args, output }))).toBe("Checked dlg_42 · idle");
});

test("job_status: summary states the command-outcome statuses under the card's display words", () => {
  const d = toolRendererFor("job_status");
  const args = JSON.stringify({ target: "job_44" });
  const output = JSON.stringify({ id: "job_44", type: "shell", status: "command_exited_nonzero" });
  expect(d.summary(item({ toolName: "job_status", argumentsJSON: args, output }))).toBe(
    "Checked job_44 · Command failed",
  );
});

test("job_status: summary joins a legacy failed record to the display word by its reason", () => {
  const d = toolRendererFor("job_status");
  const args = JSON.stringify({ target: "job_44" });
  const output = JSON.stringify({ id: "job_44", type: "shell", status: "failed", reason: "exit_nonzero" });
  expect(d.summary(item({ toolName: "job_status", argumentsJSON: args, output }))).toBe(
    "Checked job_44 · Command failed",
  );
});

test("job_status: falls back to the target arg with no status suffix when output isn't parseable yet", () => {
  const d = toolRendererFor("job_status");
  const args = JSON.stringify({ target: "job_43" });
  expect(d.summary(item({ toolName: "job_status", argumentsJSON: args, output: "" }))).toBe("Checked job_43");
});

test("job controls keep same-owner job suffixes distinct in summaries", () => {
  const owner = "02wMz5TxvEMoJEDTDGOTil";
  const first = `job_${owner}_000000000001`;
  const second = `job_${owner}_000000000002`;
  for (const toolName of ["job_status", "job_stop"] as const) {
    const d = toolRendererFor(toolName);
    const summary = (jobID: string) =>
      d.summary(item({ toolName, argumentsJSON: JSON.stringify({ target: jobID }), output: "" }));
    expect(summary(first)).toContain("000000000001");
    expect(summary(second)).toContain("000000000002");
    expect(summary(first)).not.toBe(summary(second));
  }
});

test("job_status: summary renders the full job id, never a clipped one", () => {
  const d = toolRendererFor("job_status");
  const id = "job_02wMz5TxvEMoJEDTDGOTil_000000000123";
  const output = JSON.stringify({ id, type: "shell", status: "running" });
  expect(d.summary(item({ toolName: "job_status", argumentsJSON: JSON.stringify({ target: id }), output }))).toBe(
    `Checked ${id} · running`,
  );
});

test("job_status: body falls back to raw text when item.raw is absent (legacy/stored transcript)", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const output = JSON.stringify({ id: "dlg_42", type: "delegate", status: "idle" });
  render(<Body item={item({ toolName: "job_status", output })} live={false} />);
  expect(screen.getByText(output)).toBeTruthy();
});

test("job_status: body falls back to raw text when item.raw is not a delegate status (shell job)", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const output = JSON.stringify({
    job_id: "job_99",
    kind: "shell",
    status: "completed",
    started_at: "2026-01-01T00:00:00Z",
  });
  render(<Body item={item({ toolName: "job_status", output, raw: JSON.parse(output) })} live={false} />);
  // Shell job output has no id+status delegate shape, so the structured body
  // is bypassed and the raw text renders through HeadClippedOutputBody.
  expect(screen.getByText(output)).toBeTruthy();
});

// --- job_status: structured delegate status body (DelegateStatusBody) ---
// When item.raw carries a delegateStatusResult (the State field of
// tool.StateResult from agent/session_tools_jobs.go's
// delegateStatusTool), the body renders a structured card instead of
// raw JSON.

function delegateStatusRaw(overrides: Record<string, unknown> = {}): unknown {
  return {
    id: "dlg_034HQ2kSDXfKFq1mm3idL1",
    type: "delegate",
    status: "running",
    task: "You are implementing Task 2: Strict resource-schema validation.",
    agent_type: "subagent",
    tools: ["apply_patch", "communicate", "exec_command", "read_file", "write_file"],
    model: "gpt-5.6-sol",
    reasoning_effort: "high",
    resumable: true,
    needs_attention: false,
    transcript_ref: "local:034HzkSDXiDAIUBDoff1h",
    running_for_ms: 103652,
    quiet_for_ms: 617,
    run_started_at: "2026-09-02T19:10:07.136326Z",
    last_outcome: { status: "completed", ended_at: "2026-09-01T14:03:21.048695-07:00" },
    cwd: "/Users/jesse/git/prime-radiant/evener",
    isolation: "worktree",
    sandbox_mode: "workspace-write",
    sandbox_network: true,
    ...overrides,
  };
}

test("job_status: body renders a structured card with the delegate ID", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  const output = JSON.stringify(raw);
  render(<Body item={item({ toolName: "job_status", output, raw })} live={false} />);
  expect(screen.getByText("dlg_034HQ2kSDXfKFq1mm3idL1")).toBeTruthy();
});

test("job_status: delegate ID is a trigger and the footer remains the single Open control", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  const id = (raw as { id: string }).id;
  render(
    <TranscriptRenderProvider sessionRef="local:s" entities={delegateEntityViews(id)}>
      <Body
        item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })}
        live={false}
        sessionRef="local:s"
      />
    </TranscriptRenderProvider>,
  );

  expect(screen.getByTestId("entity-trigger").textContent).toBe(id);
  expect(screen.getAllByRole("button", { name: /Open/ })).toHaveLength(1);
});

test("job_status: body shows a running status pill", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  const { container } = render(
    <Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />,
  );
  const chip = container.querySelector('[data-kind="running"]');
  expect(chip).toBeTruthy();
  expect(chip?.className).toContain("alive");
});

test("job_status: needs_attention stays plumbing - the lifecycle status leads the pill", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({ needs_attention: true });
  const { container } = render(
    <Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />,
  );
  // The chip reports the lifecycle ("running"), never the pending-wake flag
  // (rationale at delegateLifecycleLabel).
  expect(container.querySelector('[data-kind="running"]')).toBeTruthy();
  expect(screen.queryByText("Needs attention")).toBeNull();
});

test("job_status: idle status does not receive the alive/running tone", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({ status: "idle", running_for_ms: undefined, quiet_for_ms: undefined });
  const { container } = render(
    <Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />,
  );
  // The idle lifecycle classifies as done: neutral tone, never alive/running.
  const chip = container.querySelector('[data-kind="done"]');
  expect(chip).toBeTruthy();
  expect(chip?.className).not.toContain("alive");
});

test("job_status: idle delegate with failed last outcome shows danger tone", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({
    status: "idle",
    running_for_ms: undefined,
    quiet_for_ms: undefined,
    last_outcome: { status: "failed", ended_at: "2026-09-01T14:03:21Z" },
  });
  const { container } = render(
    <Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />,
  );
  const chip = container.querySelector('[data-kind="failed"]');
  expect(chip).toBeTruthy();
  expect(chip?.className).toContain("danger");
});

test("job_status: meta line separators are decoration", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  const { container } = render(
    <Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />,
  );
  const separators = [...container.querySelectorAll("[data-separator]")];
  expect(separators.length).toBeGreaterThan(0);
  for (const separator of separators) {
    expect(separator.getAttribute("aria-hidden")).toBe("true");
  }
});

// One delegate status vocabulary: the card's word and kind, the row's
// StatusDot cadence, and this card's Chip all come from the same row. A
// finished delegate is idle with a settled last_outcome, and the settled word
// is asserted directly so a chip stuck on the lifecycle word fails.
test.each([
  {
    label: "running",
    lifecycle: "running",
    outcome: undefined,
    kind: "running",
    cadence: "working",
    tone: "alive",
    word: "Running",
  },
  {
    label: "completed",
    lifecycle: "idle",
    outcome: "completed",
    kind: "done",
    cadence: "ended",
    tone: "neutral",
    word: "Idle · reported",
  },
  {
    label: "idle",
    lifecycle: "idle",
    outcome: undefined,
    kind: "done",
    cadence: "ended",
    tone: "neutral",
    word: "Idle",
  },
  {
    label: "stopped",
    lifecycle: "idle",
    outcome: "stopped",
    kind: "stopped",
    cadence: "ended",
    tone: "neutral",
    word: "Stopped",
  },
  {
    label: "failed",
    lifecycle: "idle",
    outcome: "failed",
    kind: "failed",
    cadence: "failed",
    tone: "danger",
    word: "Failed",
  },
  {
    label: "exhausted",
    lifecycle: "idle",
    outcome: "exhausted",
    kind: "failed",
    cadence: "failed",
    tone: "attention",
    word: "Exhausted",
  },
  {
    label: "unknown",
    lifecycle: "unknown",
    outcome: undefined,
    kind: "unknown",
    cadence: undefined,
    tone: "neutral",
    word: "Status unavailable",
  },
] as const)("the delegate card and job_status share one status vocabulary ($label)", (expected) => {
  const ref = "local:vocabulary";
  const delegateId = "dlg_vocabulary";
  seedCurrentDelegate(ref, delegateId, expected.lifecycle, undefined, { outcome: expected.outcome });
  const turn: TurnModel = { id: "turn_vocabulary", status: "completed", items: [] };
  const card = render(
    <ToolCallItem
      item={item({
        id: "delegate_vocabulary",
        turnId: turn.id,
        toolName: "delegate",
        status: "completed",
        output: JSON.stringify({ delegate_id: delegateId, status: expected.lifecycle }),
      })}
      turn={turn}
      live={false}
      sessionRef={ref}
    />,
  );
  const row = within(card.container).getByTestId("subagent-row");
  const word = within(row).getByTestId("delegate-status-word");
  expect(row.dataset.kind).toBe(expected.kind);
  expect(word.textContent).toBe(expected.word);
  const dot = card.container.querySelector("[data-state]");
  expect(dot?.getAttribute("data-state")).toBe(expected.cadence);

  const Body = toolRendererFor("job_status").body!;
  const raw = delegateStatusRaw({
    id: delegateId,
    status: expected.lifecycle,
    running_for_ms: undefined,
    quiet_for_ms: undefined,
    last_outcome: expected.outcome === undefined ? undefined : { status: expected.outcome },
  });
  const statusCard = render(
    <Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />,
  );
  const chip = statusCard.container.querySelector(`[data-kind="${expected.kind}"]`);
  expect(chip).toBeTruthy();
  expect(chip?.textContent).toBe(expected.word);
  expect(chip?.textContent).toBe(word.textContent);
  expect(chip?.className).toContain(expected.tone);
});

test("job_status: body renders the mandate (first paragraph of task)", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByText(/Strict resource-schema validation/)).toBeTruthy();
});

test("job_status: body shows a disclosure for a multi-paragraph mandate", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({
    task: "First paragraph of the mandate.\n\nSecond paragraph with more detail.\n\nThird paragraph.",
  });
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByText("First paragraph of the mandate.")).toBeTruthy();
  expect(screen.getByTestId("delegate-mandate-rest")).toBeTruthy();
});

test("job_status: body renders available tools as mono chips with a count", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  const { container } = render(
    <Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />,
  );
  expect(screen.getByText("Available tools (5)")).toBeTruthy();
  expect(screen.getByText("apply_patch")).toBeTruthy();
  expect(screen.getByText("write_file")).toBeTruthy();
  const chips = container.querySelectorAll('[data-kind="tool"]');
  expect(chips).toHaveLength(5);
  for (const chip of chips) {
    expect(chip.className).toContain("mono");
  }
});

test("job_status: body renders environment fields (cwd, isolation, sandbox, network)", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByText("/Users/jesse/git/prime-radiant/evener")).toBeTruthy();
  expect(screen.getByText("worktree")).toBeTruthy();
  expect(screen.getByText("workspace-write")).toBeTruthy();
  expect(screen.getByText("enabled")).toBeTruthy();
});

test("job_status: body renders config line with model, agent, reasoning", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByText("gpt-5.6-sol")).toBeTruthy();
  expect(screen.getByText("subagent")).toBeTruthy();
  expect(screen.getByText("high")).toBeTruthy();
});

test("job_status: body renders a copy raw JSON button", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByRole("button", { name: "Copy raw JSON" })).toBeTruthy();
});

test("job_status: copy button writes the normalized structured state, not item.output", async () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw();
  // output carries trailing annotation text after the JSON — the copy button
  // must write the validated state, not this raw string.
  const outputWithJunk = `${JSON.stringify(raw)}\n--- breaker ---`;
  const writeText = vi.fn().mockResolvedValue(undefined);
  const originalClipboard = navigator.clipboard;
  Object.defineProperty(navigator, "clipboard", {
    value: { writeText },
    configurable: true,
  });
  try {
    render(<Body item={item({ toolName: "job_status", output: outputWithJunk, raw })} live={false} />);
    const btn = screen.getByRole("button", { name: "Copy raw JSON" });
    act(() => btn.click());
    expect(writeText).toHaveBeenCalledTimes(1);
    // The copied text must be valid JSON of the structured state, not the
    // raw output string (which has trailing junk). Compare parsed values
    // (key ordering is not significant).
    const copied = writeText.mock.calls[0]![0] as string;
    expect(JSON.parse(copied)).toEqual(raw);
    expect(copied).not.toContain("--- breaker ---");
    await act(async () => {
      const completion = writeText.mock.results[0];
      if (completion?.type !== "return") throw new Error("clipboard write did not return a promise");
      await completion.value;
    });
  } finally {
    Object.defineProperty(navigator, "clipboard", {
      value: originalClipboard,
      configurable: true,
    });
  }
});

test("job_status: body renders not-resumable reason diagnostic", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({ not_resumable_reason: "Delegate was disposed" });
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByTestId("delegate-not-resumable")).toBeTruthy();
  expect(screen.getByText(/Not resumable: Delegate was disposed/)).toBeTruthy();
});

// not_resumable_reason carries its own codes; the card says them in words too
// (#3362). turn_budget_exhausted is a run-ending code the shared table already
// carries; isolation_disposed and working_dir_missing are closure-only codes
// the not-resumable table carries.
test.each([
  ["turn_budget_exhausted", /Not resumable: ran out of turns/],
  ["isolation_disposed", /Not resumable: its isolation was disposed/],
  ["working_dir_missing", /Not resumable: its working directory is missing/],
])("job_status: body says not-resumable code %s in words", (reason, words) => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({ not_resumable_reason: reason });
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByText(words)).toBeTruthy();
  expect(screen.queryByText(new RegExp(reason))).toBeNull();
});

test("job_status: body renders failed outcome reason in danger text", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({
    status: "idle",
    last_outcome: { status: "failed", reason: "exec: command not found" },
  });
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByTestId("delegate-outcome-reason")).toBeTruthy();
  expect(screen.getByText(/Last run failed: exec: command not found/)).toBeTruthy();
});

// A reason is a code; the card says it in words, never as snake_case (#3327).
test.each([
  ["failed", "runtime_lost", /Last run failed: runtime lost/],
  ["exhausted", "tool_round_budget_exhausted", /Last run exhausted: ran out of tool rounds/],
])("job_status: body says a %s outcome's code %s in words", (status, reason, words) => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({ status: "idle", last_outcome: { status, reason } });
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByText(words)).toBeTruthy();
  expect(screen.queryByText(new RegExp(reason))).toBeNull();
});

// last_outcome is the daemon's delegatestore.Outcome, which carries a failed
// run's cause beside its reason code (#3356): the body says the cause.
test("job_status: body says a failed run's recorded cause, not its reason code", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({
    status: "idle",
    last_outcome: { status: "failed", reason: "run_error", error: "provider returned 500" },
  });
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  expect(screen.getByText(/Last run failed: provider returned 500/)).toBeTruthy();
});

test("job_status: body renders exhausted outcome reason without danger text", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({
    status: "idle",
    last_outcome: { status: "exhausted", reason: "budget limit reached" },
  });
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  const diag = screen.getByTestId("delegate-outcome-reason");
  expect(diag).toBeTruthy();
  expect(screen.getByText(/Last run exhausted: budget limit reached/)).toBeTruthy();
  // Soft stops are not errors — the diagnostic must not carry the danger class.
  expect(diag.querySelector("[class]")?.className).not.toMatch(/dangerText/);
});

test("job_status: body renders stopped outcome reason without danger text", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({
    status: "idle",
    last_outcome: { status: "stopped", reason: "stopped_by_parent" },
  });
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  const diag = screen.getByTestId("delegate-outcome-reason");
  expect(diag).toBeTruthy();
  // The reason is a code; the card says it in words (#3327).
  expect(screen.getByText(/Last run stopped: stopped by its coordinator/)).toBeTruthy();
  expect(diag.querySelector("[class]")?.className).not.toMatch(/dangerText/);
});

test("job_status: body renders cancelled outcome with cancelled label", () => {
  const d = toolRendererFor("job_status");
  const Body = d.body!;
  const raw = delegateStatusRaw({
    status: "idle",
    last_outcome: { status: "cancelled", reason: "user requested cancel" },
  });
  render(<Body item={item({ toolName: "job_status", output: JSON.stringify(raw), raw })} live={false} />);
  const diag = screen.getByTestId("delegate-outcome-reason");
  expect(diag).toBeTruthy();
  expect(screen.getByText(/Last run cancelled: user requested cancel/)).toBeTruthy();
  expect(diag.querySelector("[class]")?.className).not.toMatch(/dangerText/);
});

test("job_read_output aliases to the same descriptor as job_status", () => {
  expect(toolRendererFor("job_read_output")).toBe(toolRendererFor("job_status"));
});

test("job_status: target reads straight from a settled item's own argumentsJSON", () => {
  const d = toolRendererFor("job_status");
  const settled = item({ toolName: "job_status", argumentsJSON: JSON.stringify({ target: "job_99" }), output: "" });
  expect(d.summary(settled)).toBe("Checked job_99");
});

// --- job_list ---------------------------------------------------------

test("job_list: summary is a plain label with no filter args", () => {
  const d = toolRendererFor("job_list");
  expect(d.summary(item({ toolName: "job_list", argumentsJSON: "{}", output: "No jobs.\n0 job(s)." }))).toBe(
    "Listed jobs",
  );
});

test("job_list: a status filter is mentioned in the summary", () => {
  const d = toolRendererFor("job_list");
  const args = JSON.stringify({ status: ["running", "failed"] });
  expect(d.summary(item({ toolName: "job_list", argumentsJSON: args, output: "" }))).toBe(
    "Listed jobs (running, failed)",
  );
});

test("job_list: body shows the tool's own formatted listing text", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  render(
    <Body
      item={item({ toolName: "job_list", output: "# id  type  status\njob_1  shell  running\n1 job(s)." })}
      live={false}
    />,
  );
  expect(screen.getByText(/1 job\(s\)\./)).toBeTruthy();
});

test("job_list body with no items or jobs array falls back to raw output", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "job_list",
        argumentsJSON: JSON.stringify({ target: "dlg_1" }),
        output: '{"status":"ok"}',
        raw: { status: "ok" },
      })}
      live={false}
    />,
  );
  // Falls back to HeadClippedOutputBody which shows output
  expect(screen.getByText('{"status":"ok"}')).toBeTruthy();
});

test("job_list body with non-string id in item falls back to raw output", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "job_list",
        argumentsJSON: JSON.stringify({ target: "dlg_1" }),
        output: '{"items":[{"id":123}]}',
        raw: { items: [{ id: 123 }] },
      })}
      live={false}
    />,
  );
  // Falls back to HeadClippedOutputBody
  expect(screen.getByText('{"items":[{"id":123}]}')).toBeTruthy();
});

test("job_list body with item having empty id string renders no row for it", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "job_list",
        argumentsJSON: JSON.stringify({ target: "dlg_1" }),
        output: "",
        raw: {
          items: [
            { id: "job_1", type: "shell" },
            { id: "", description: "no id" },
          ],
          count: 2,
          total: 2,
        },
      })}
      live={false}
    />,
  );
  // Should render one row (the one with non-empty id), not the one with empty id
  const rows = screen.getAllByTestId("job-list-row");
  expect(rows).toHaveLength(1);
  expect(rows[0]?.textContent).toContain("job_1");
});

test("stored job_list raw jobs/job_id state remains readable", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "job_list",
        output: "stored listing text",
        raw: {
          jobs: [{ job_id: "job_stored", type: "shell", status: "completed" }],
          total: 1,
        },
      })}
      live={false}
    />,
  );
  expect(screen.getByText(/job_stored/)).toBeTruthy();
  expect(screen.queryByText("stored listing text")).toBeNull();
});

test("job_list: body renders stable direct raw state when the producer supplies it", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "job_list",
        output: "formatted listing text",
        raw: {
          items: [
            {
              id: "dlg_raw",
              type: "delegate",
              status: "idle",
              phase: "idle",
              description: "inspect the frontend",
            },
          ],
          count: 1,
          total: 1,
        },
      })}
      live={false}
    />,
  );
  expect(screen.getByTestId("job-list-structured")).toBeTruthy();
  expect(screen.getByText(/dlg_raw/)).toBeTruthy();
  expect(screen.getByText(/idle/)).toBeTruthy();
  expect(screen.getByText(/inspect the frontend/)).toBeTruthy();
  expect(screen.queryByText("formatted listing text")).toBeNull();
});

test("job_list: an empty list renders the shared empty state", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "job_list",
        output: "No jobs.\n0 job(s).",
        raw: { items: [], count: 0, total: 0 },
      })}
      live={false}
    />,
  );
  const structured = screen.getByTestId("job-list-structured");
  expect(within(structured).getByTestId("empty-state").dataset.reason).toBe("empty");
});

test("job_list: body falls back to task when description is omitted", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "job_list",
        output: "formatted listing text",
        raw: {
          items: [
            {
              id: "dlg_task_fallback",
              type: "delegate",
              status: "running",
              task: "research task without distinct description",
            },
          ],
          count: 1,
          total: 1,
        },
      })}
      live={false}
    />,
  );
  expect(screen.getByText(/research task without distinct description/)).toBeTruthy();
});

test("job_list: rows render one entity ref and exactly one open control per identity", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  const ids = ["job_02wMz5TxvEMoJEDTDGOTil_000000000123", "job_02wMz5TxvEMoJEDTDGOTil_000000000124"];
  render(
    <TranscriptRenderProvider sessionRef="local:s" entities={jobEntityViews(ids)}>
      <Body
        item={item({
          toolName: "job_list",
          raw: {
            items: ids.map((id) => ({ id, type: "shell", status: "running" })),
            count: ids.length,
            total: ids.length,
          },
        })}
        live={false}
      />
    </TranscriptRenderProvider>,
  );

  const rows = screen.getAllByTestId("job-list-row");
  expect(rows).toHaveLength(ids.length);
  for (const [index, row] of rows.entries()) {
    expect(within(row).getAllByTestId("entity-trigger")).toHaveLength(1);
    expect(within(row).getByTestId("entity-trigger").textContent).toBe(ids[index]);
    expect(within(row).getAllByRole("button", { name: "Open job log" })).toHaveLength(1);
  }
});

test("job_list: rows state the command-outcome statuses under the card's display words", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  const ids = ["job_cen", "job_kil"];
  render(
    <TranscriptRenderProvider sessionRef="local:s" entities={jobEntityViews(ids)}>
      <Body
        item={item({
          toolName: "job_list",
          raw: {
            items: [
              { id: "job_cen", type: "shell", status: "command_exited_nonzero" },
              { id: "job_kil", type: "shell", status: "command_killed" },
            ],
            count: ids.length,
            total: ids.length,
          },
        })}
        live={false}
      />
    </TranscriptRenderProvider>,
  );

  const rows = screen.getAllByTestId("job-list-row");
  expect(rows).toHaveLength(ids.length);
  const [exited, killed] = rows.map((row, index) => (row.textContent ?? "").replace(ids[index] ?? "", ""));
  expect(exited).not.toContain("command_exited_nonzero");
  expect(killed).not.toContain("command_killed");
  // The two endings read as two different words.
  expect(exited).not.toBe(killed);
});

test("job_list: rows join a legacy failed record to the display word by its reason", () => {
  const d = toolRendererFor("job_list");
  const Body = d.body!;
  render(
    <TranscriptRenderProvider sessionRef="local:s" entities={jobEntityViews(["job_l1", "job_l2"])}>
      <Body
        item={item({
          toolName: "job_list",
          raw: {
            items: [
              { id: "job_l1", type: "shell", status: "failed", reason: "exit_nonzero" },
              { id: "job_l2", type: "shell", status: "command_exited_nonzero" },
            ],
            count: 2,
            total: 2,
          },
        })}
        live={false}
      />
    </TranscriptRenderProvider>,
  );
  // The legacy record reads exactly as the current one with the same ending.
  const [legacy, current] = screen
    .getAllByTestId("job-list-row")
    .map((row, index) => (row.textContent ?? "").replace(["job_l1", "job_l2"][index] ?? "", ""));
  expect(legacy).toBe(current);
});

// --- job_stop -----------------------------------------------------------

test("job_stop: summary shows the target job and the status its footer reports", () => {
  const d = toolRendererFor("job_stop");
  const args = JSON.stringify({ target: "job_7" });
  const output = "[job job_7 · cancelled · cancelled_by_request]";
  expect(d.summary(item({ toolName: "job_stop", argumentsJSON: args, output }))).toBe("Stopped job_7 · cancelled");
});

test("job_stop: no footer yet (request in flight) shows just the target", () => {
  const d = toolRendererFor("job_stop");
  const args = JSON.stringify({ target: "job_8" });
  expect(d.summary(item({ toolName: "job_stop", argumentsJSON: args, output: "" }))).toBe("Stopped job_8");
});

test("job_stop: summary renders the full job id, never a clipped one", () => {
  const d = toolRendererFor("job_stop");
  const id = "job_02wMz5TxvEMoJEDTDGOTil_000000000123";
  expect(d.summary(item({ toolName: "job_stop", argumentsJSON: JSON.stringify({ target: id }), output: "" }))).toBe(
    `Stopped ${id}`,
  );
});

// --- delegate_send (+ legacy job_send_message alias) ---------------------

test("delegate_send: summary names the target delegate and a one-word status, not the raw footer", () => {
  const d = toolRendererFor("delegate_send");
  const args = JSON.stringify({ to: "dlg_abc123", message: "status?" });
  const output = "on it\n[delegate_id dlg_abc123 · delivered · running]";
  expect(d.summary(item({ toolName: "delegate_send", argumentsJSON: args, output }))).toBe(
    "Sent a message to delegate dlg_abc123 · running",
  );
});

test("delegate_send: summary omits the status segment when there is no footer yet (in flight)", () => {
  const d = toolRendererFor("delegate_send");
  const args = JSON.stringify({ to: "dlg_abc123", message: "status?" });
  expect(d.summary(item({ toolName: "delegate_send", argumentsJSON: args, output: "" }))).toBe(
    "Sent a message to delegate dlg_abc123",
  );
});

test("delegate_send: summary degrades gracefully with no target arg", () => {
  const d = toolRendererFor("delegate_send");
  expect(d.summary(item({ toolName: "delegate_send", argumentsJSON: "{}", output: "" }))).toBe(
    "Sent a message to a delegate",
  );
});

test("delegate_send: summary renders the full target id, never a clipped one", () => {
  const d = toolRendererFor("delegate_send");
  const target = "job_02wMz5TxvEMoJEDTDGOTil_000000000123";
  const args = JSON.stringify({ to: target, message: "status?" });
  expect(d.summary(item({ toolName: "delegate_send", argumentsJSON: args, output: "" }))).toBe(
    `Sent a message to delegate ${target}`,
  );
});

test("delegate_send: openTranscriptInline anchors the control between the delegate target and the status meta", () => {
  const d = toolRendererFor("delegate_send");
  const args = JSON.stringify({ to: "dlg_abc123", message: "status?" });
  const output = "on it\n[delegate_id dlg_abc123 · delivered · running]";
  const it = item({
    toolName: "delegate_send",
    argumentsJSON: args,
    output,
    raw: { action: "steered", running_in_background: true, transcript_ref: "local:child1" },
  });
  const anchor = d.openTranscriptInline?.(it);
  expect(anchor).toBe("Sent a message to delegate dlg_abc123");
  const summary = d.summary(it);
  expect(summary.startsWith(anchor!)).toBe(true);
});

test("delegate_send: openTranscriptInline falls back to the full summary when there is no transcript to open", () => {
  const d = toolRendererFor("delegate_send");
  const args = JSON.stringify({ to: "dlg_abc123", message: "status?" });
  const it = item({ toolName: "delegate_send", argumentsJSON: args, output: "" });
  expect(d.openTranscriptRef?.(it)).toBeUndefined();
  expect(d.openTranscriptInline?.(it)).toBeUndefined();
});

test("delegate_send: a message to another session opens that session", () => {
  const d = toolRendererFor("delegate_send");
  const it = item({
    toolName: "delegate_send",
    argumentsJSON: JSON.stringify({ to: "local:other", content: "Touching it?" }),
    output: '{"delivery":"woken"}',
  });
  expect(d.openTranscriptRef?.(it)).toBe("local:other");
  expect(d.summary(it).startsWith(d.openTranscriptInline?.(it) ?? "missing")).toBe(true);
});

test("delegate_send: openTranscriptRef reads transcript_ref from valid raw state", () => {
  const d = toolRendererFor("delegate_send");
  const it = item({
    toolName: "delegate_send",
    raw: { action: "steered", running_in_background: true, transcript_ref: "local:child1" },
  });
  expect(d.openTranscriptRef?.(it)).toBe("local:child1");
});

test("delegate_send: openTranscriptRef is undefined for absent, malformed, or blank-ref raw state", () => {
  const d = toolRendererFor("delegate_send");
  expect(d.openTranscriptRef?.(item({ toolName: "delegate_send" }))).toBeUndefined();
  // Missing running_in_background: not a valid isDelegateSendResult state at all.
  expect(
    d.openTranscriptRef?.(item({ toolName: "delegate_send", raw: { action: "steered", transcript_ref: "local:c" } })),
  ).toBeUndefined();
  expect(
    d.openTranscriptRef?.(
      item({
        toolName: "delegate_send",
        raw: { action: "steered", running_in_background: true, transcript_ref: "  " },
      }),
    ),
  ).toBeUndefined();
});

function renderDelegateSendBody({
  toolName = "delegate_send",
  argumentsJSON = JSON.stringify({ to: "dlg_abc123", content: "Inspect the parser.\nReport exact findings." }),
  output = "Found two call sites.\nBoth need coverage.\n[delegate_id dlg_abc123 · delivered · completed]",
  raw,
  startedAt,
}: {
  toolName?: "delegate_send" | "job_send_message";
  argumentsJSON?: string;
  output?: string;
  raw?: unknown;
  startedAt?: string;
} = {}) {
  const Body = toolRendererFor(toolName).body!;
  render(
    <Body
      item={item({
        toolName,
        argumentsJSON,
        output,
        raw,
        ...(startedAt ? { startedAt } : {}),
      })}
      live={false}
    />,
  );
}

test("delegate_send: expanded body renders the sent message as an outgoing chat bubble and the reply as an incoming one", () => {
  renderDelegateSendBody();

  const outgoing = screen.getByTestId("delegate-send-message");
  expect(within(outgoing).getByText("Agent → dlg_abc123")).toBeTruthy();
  expect(within(outgoing).getByTestId("speaker-avatar")).toBeTruthy();
  expect(within(outgoing).getByTestId("user-bubble").textContent).toBe("Inspect the parser.\nReport exact findings.");
  expect(within(outgoing).getByTestId("user-bubble").querySelector("p")).toBeNull();
  expect(within(outgoing).getByRole("button", { name: "Copy message" })).toBeTruthy();

  const reply = screen.getByTestId("delegate-send-response");
  expect(within(reply).getByText("dlg_abc123 (delegate)")).toBeTruthy();
  expect(within(reply).getByTestId("user-bubble").textContent).toBe("Found two call sites.\nBoth need coverage.");
  expect(within(reply).getByTestId("user-bubble").querySelector("p")).toBeNull();
  expect(within(reply).getByRole("button", { name: "Copy response" })).toBeTruthy();

  expect(screen.queryByText(/delegate_id dlg_abc123 · delivered · completed/)).toBeNull();
});

// CopyButton lives in the delegate_send body (UserMessageView actions slot),
// NOT in the job_list body. We render the delegate_send body as JSX with proper
// ToolRenderProps so the component receives { item, live } correctly.

test("delegate_send copy button shows Copied feedback after successful clipboard write", async () => {
  const user = userEvent.setup();
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal("navigator", { clipboard: { writeText } });

  const d = toolRendererFor("delegate_send");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "delegate_send",
        argumentsJSON: JSON.stringify({ message: "hello world" }),
        output: "",
      })}
      live={false}
    />,
  );

  const copyButton = screen.getByRole("button", { name: /copy message/i });
  await user.click(copyButton);

  await waitFor(() => {
    expect(screen.getByRole("button", { name: "Copied" })).toBeTruthy();
  });
  expect(writeText).toHaveBeenCalledTimes(1);
  expect(writeText).toHaveBeenCalledWith("hello world");
});

// --- CopyButton: clipboard guard ---

test("delegate_send copy button is a no-op when clipboard API is unavailable", async () => {
  const user = userEvent.setup();
  vi.stubGlobal("navigator", {});

  const d = toolRendererFor("delegate_send");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "delegate_send",
        argumentsJSON: JSON.stringify({ message: "hello world" }),
        output: "",
      })}
      live={false}
    />,
  );

  const copyButton = screen.getByRole("button", { name: /copy message/i });
  await user.click(copyButton);

  // No "Copied" feedback
  expect(screen.queryByRole("button", { name: "Copied" })).toBeNull();
});

test("delegate_send copy button resets Copied state after timeout", async () => {
  vi.useFakeTimers();
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal("navigator", { clipboard: { writeText } });

  const d = toolRendererFor("delegate_send");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "delegate_send",
        argumentsJSON: JSON.stringify({ message: "hello world" }),
        output: "",
      })}
      live={false}
    />,
  );

  const copyButton = screen.getByRole("button", { name: /copy message/i });
  await act(async () => {
    copyButton.click();
    await Promise.resolve();
  });

  expect(writeText).toHaveBeenCalledWith("hello world");
  expect(screen.getByRole("button", { name: "Copied" })).toBeTruthy();

  await act(async () => {
    await vi.advanceTimersByTimeAsync(1_999);
  });
  expect(screen.getByRole("button", { name: "Copied" })).toBeTruthy();

  await act(async () => {
    await vi.advanceTimersByTimeAsync(1);
  });
  expect(screen.queryByRole("button", { name: "Copied" })).toBeNull();
  expect(screen.getByRole("button", { name: "Copy message" })).toBeTruthy();
});

// A send whose wait carried results its caller had not yet received (#3906)
// shows each as an earlier incoming bubble, oldest first, above the reply: a
// failed one with no text by its reason, its status in the bubble's name.
test("delegate_send: earlier results a wait carried render as incoming bubbles ahead of the reply", () => {
  const entry = (status: string, output: string, reason?: string) => ({
    delegate_id: "dlg_abc123",
    type: "delegate",
    status,
    ...(reason ? { reason } : {}),
    running_in_background: false,
    action: "completed",
    output,
    truncated: false,
  });
  renderDelegateSendBody({
    raw: {
      ...entry("completed", "Third result"),
      earlier_results: [entry("completed", "First result"), entry("failed", "", "the run crashed")],
    },
    startedAt: "2026-10-06T12:00:00Z",
  });

  const earlier = screen.getAllByTestId("delegate-send-earlier-response");
  expect(earlier.map((section) => within(section).getByTestId("user-bubble").textContent)).toEqual([
    "First result",
    "the run crashed",
  ]);
  expect(within(earlier[0]!).getByText("dlg_abc123 (delegate, earlier reply 1 of 2)")).toBeTruthy();
  expect(within(earlier[1]!).getByText("dlg_abc123 (delegate, earlier reply 2 of 2 · failed)")).toBeTruthy();
  expect(within(earlier[1]!).getByRole("button", { name: "Copy earlier reply 2 of 2 · failed" })).toBeTruthy();
  // An earlier result arrived before the send, so its bubble shows no time;
  // the reply keeps the send's.
  expect(earlier.map((section) => section.querySelector("time"))).toEqual([null, null]);
  expect(screen.getByTestId("delegate-send-response").querySelector("time")).not.toBeNull();
  const reply = screen.getByTestId("delegate-send-response");
  expect(within(reply).getByTestId("user-bubble").textContent).toBe("Third result");
  expect(earlier[1]!.compareDocumentPosition(reply) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
});

// An update the wait carried (action "update", no status) is headed as an
// update, never as an earlier reply.
test("delegate_send: an update a wait carried renders as an earlier update", () => {
  renderDelegateSendBody({
    raw: {
      delegate_id: "dlg_abc123",
      type: "delegate",
      status: "completed",
      running_in_background: false,
      action: "completed",
      output: "Third result",
      truncated: false,
      earlier_results: [
        {
          delegate_id: "dlg_abc123",
          type: "delegate",
          running_in_background: false,
          action: "update",
          output: "Which table?",
          truncated: false,
        },
      ],
    },
    startedAt: "2026-10-06T12:00:00Z",
  });

  const [earlier] = screen.getAllByTestId("delegate-send-earlier-response");
  expect(within(earlier!).getByText(/dlg_abc123/)).toBeTruthy();
  expect(within(earlier!).getByTestId("user-bubble").textContent).toBe("Which table?");
});

test("delegate_send: canonical raw output preserves the delegate response when formatted output has trailing metadata", () => {
  renderDelegateSendBody({
    output:
      'Exact response\n[delegate_id dlg_abc123 · delivered · completed]\nstructured_result (valid=true): {"ok":true}',
    raw: { output: "Exact response", status: "completed", action: "delivered" },
  });

  expect(within(screen.getByTestId("delegate-send-response")).getByTestId("user-bubble").textContent).toBe(
    "Exact response",
  );
  expect(screen.queryByText(/structured_result/)).toBeNull();
});

test("delegate_send: malformed raw output falls back to the formatted response", () => {
  renderDelegateSendBody({
    output: "formatted response\n[delegate_id dlg_abc123 · delivered · completed]",
    raw: { output: "raw response" },
  });

  expect(within(screen.getByTestId("delegate-send-response")).getByTestId("user-bubble").textContent).toBe(
    "formatted response",
  );
});

test("delegate_send: whitespace-only canonical output is treated as absent", () => {
  renderDelegateSendBody({
    output: "formatted response\n[delegate_id dlg_abc123 · delivered · completed]",
    raw: { action: "delivered", running_in_background: false, output: " \n\t" },
  });

  expect(within(screen.getByTestId("delegate-send-response")).getByTestId("user-bubble").textContent).toBe(
    "formatted response",
  );
});

test("delegate_send: raw whitespace-only output is omitted when there is no formatted response", () => {
  renderDelegateSendBody({
    output: "",
    raw: { action: "delivered", running_in_background: false, output: " \n\t" },
  });

  expect(screen.queryByTestId("delegate-send-response")).toBeNull();
});

test("delegate_send body with raw state and output renders the raw output as response", () => {
  const d = toolRendererFor("delegate_send");
  const Body = d.body!;
  render(
    <Body
      item={item({
        toolName: "delegate_send",
        argumentsJSON: JSON.stringify({ message: "hello" }),
        output: "",
        raw: {
          action: "test action",
          running_in_background: false,
          output: "delegate reply text",
        },
      })}
      live={false}
    />,
  );
  expect(screen.getByText("delegate reply text")).toBeTruthy();
});

test("delegate_send: footer-only and in-flight calls omit the Response section", () => {
  const Body = toolRendererFor("delegate_send").body!;

  const { rerender } = render(
    <Body
      item={item({
        toolName: "delegate_send",
        argumentsJSON: JSON.stringify({ to: "dlg_abc123", message: "status?" }),
        output: "[delegate_id dlg_abc123 · delivered · running]",
      })}
      live={false}
    />,
  );
  expect(screen.queryByTestId("delegate-send-response")).toBeNull();

  rerender(
    <Body
      item={item({
        toolName: "delegate_send",
        argumentsJSON: JSON.stringify({ to: "dlg_abc123", message: "status?" }),
        output: "",
      })}
      live={true}
    />,
  );
  expect(screen.queryByTestId("delegate-send-response")).toBeNull();
});

test("delegate_send body returns null when no message and no response", () => {
  const d = toolRendererFor("delegate_send");
  const Body = d.body!;
  const { container } = render(
    <Body
      item={item({
        toolName: "delegate_send",
        argumentsJSON: "{}",
        output: "",
      })}
      live={false}
    />,
  );
  expect(container.firstChild).toBeNull();
});

test("delegate_send: unrecognized output remains visible as the response", () => {
  renderDelegateSendBody({ output: "historical result without a recognized footer" });
  expect(within(screen.getByTestId("delegate-send-response")).getByTestId("user-bubble").textContent).toBe(
    "historical result without a recognized footer",
  );
});

test("delegate_send: footer-like response content without separator-delimited fields is preserved", () => {
  renderDelegateSendBody({ output: "[delegate_id this is response text]" });
  expect(within(screen.getByTestId("delegate-send-response")).getByTestId("user-bubble").textContent).toBe(
    "[delegate_id this is response text]",
  );
});

test("delegate_send: a complete delegate footer is stripped from the response text", () => {
  renderDelegateSendBody({ output: "reply from historical data\n[delegate_id dlg_abc123 · delivered · completed]" });
  expect(within(screen.getByTestId("delegate-send-response")).getByTestId("user-bubble").textContent).toBe(
    "reply from historical data",
  );
});

test.each([
  ["missing delegate_id prefix", "not_delegate · some action · running in background"],
  ["empty delegate_id", "delegate_id   · some action · running in background"],
  ["empty action", "delegate_id dlg_1 ·   · running in background"],
  ["empty started_job_id", "delegate_id dlg_1 · some action · started_job_id  · running in background"],
  ["empty wait-ignored reason", "delegate_id dlg_1 · some action · running in background · wait ignored:  "],
  ["unknown extra field", "delegate_id dlg_1 · some action · running in background · unknown_field"],
])("delegate_send output with %s preserves the rejected footer as response text", (_case, footer) => {
  const d = toolRendererFor("delegate_send");
  const output = `Started delegate\n[${footer}]`;
  const toolItem = item({ toolName: "delegate_send", argumentsJSON: "{}", output });

  // The rejected footer names no delegate and no status on the line.
  expect(d.summary(toolItem)).not.toMatch(/dlg_|running/);
  const Body = d.body!;
  render(<Body item={toolItem} live={false} />);
  expect(screen.getByTestId("delegate-send-response").textContent).toContain(`[${footer}]`);
});

test("delegate_send footer with watching field parses correctly", () => {
  const d = toolRendererFor("delegate_send");
  const output = "Started delegate\n[delegate_id dlg_1 · some action · running in background · watching]";
  const toolItem = item({ toolName: "delegate_send", argumentsJSON: "{}", output });
  expect(d.summary(toolItem)).toBe("Sent a message to a delegate · running");

  const Body = d.body!;
  render(<Body item={toolItem} live={false} />);
  const response = screen.getByTestId("delegate-send-response");
  expect(response.textContent).toContain("Started delegate");
  expect(response.textContent).not.toContain("delegate_id dlg_1");
});

test("delegate_send footer with started_job_id and watching and running parses", () => {
  const d = toolRendererFor("delegate_send");
  const output =
    "Started delegate\n[delegate_id dlg_1 · some action · started_job_id job_42 · running in background · watching]";
  const toolItem = item({ toolName: "delegate_send", argumentsJSON: "{}", output });
  expect(d.summary(toolItem)).toBe("Sent a message to a delegate · running");

  const Body = d.body!;
  render(<Body item={toolItem} live={false} />);
  expect(screen.getByTestId("delegate-send-response").textContent).not.toContain("started_job_id job_42");
});

test("delegate_send preserves wait_ignored_reason in result rendering without inventing a delegate job", () => {
  const descriptor = toolRendererFor("delegate_send");
  const settled = item({
    toolName: "delegate_send",
    argumentsJSON: JSON.stringify({ to: "dlg_wait", message: "status?", wait: true }),
    raw: {
      delegate_id: "dlg_wait",
      action: "steered",
      running_in_background: true,
      wait_ignored_reason: "delegate is already running",
      transcript_ref: "local:sess_child",
    },
    output:
      "[delegate_id dlg_wait · steered · running · running in background · wait ignored: delegate is already running]",
  });

  expect(descriptor.summary(settled)).toContain("running");
  const Body = descriptor.body!;
  render(<Body item={settled} live={false} />);
  expect(screen.getByText(/wait ignored: delegate is already running/i)).toBeTruthy();
  expect(screen.queryByText(/started_job_id/i)).toBeNull();
});

test("delegate_send: malformed or missing message arguments omit Message without hiding a response", () => {
  renderDelegateSendBody({ argumentsJSON: "not json", output: "reply from historical data" });
  expect(screen.queryByTestId("delegate-send-message")).toBeNull();
  expect(within(screen.getByTestId("delegate-send-response")).getByTestId("user-bubble").textContent).toBe(
    "reply from historical data",
  );
});

test("job_send_message: expanded body reads the legacy target shape and shows message and response", () => {
  renderDelegateSendBody({
    toolName: "job_send_message",
    argumentsJSON: JSON.stringify({ target: "dlg_legacy", message: "continue" }),
    output: "continuing\n[delegate_id dlg_legacy · delivered · running]",
  });

  expect(within(screen.getByTestId("delegate-send-message")).getByTestId("user-bubble").textContent).toBe("continue");
  expect(within(screen.getByTestId("delegate-send-response")).getByTestId("user-bubble").textContent).toBe(
    "continuing",
  );
});

test("job_send_message aliases to the same descriptor as delegate_send, reading its legacy `target` arg", () => {
  const delegateSend = toolRendererFor("delegate_send");
  const jobSendMessage = toolRendererFor("job_send_message");
  expect(jobSendMessage).toBe(delegateSend);
  const args = JSON.stringify({ target: "dlg_legacy", message: "hi" });
  expect(jobSendMessage.summary(item({ toolName: "job_send_message", argumentsJSON: args, output: "" }))).toBe(
    "Sent a message to delegate dlg_legacy",
  );
});

// --- generic job_* family predicate (job_watch has its own descriptor) ----
// job_watch's exact-match descriptor lives in jobWatch.tsx (mockups
// 23-job-watch §A-D); the family predicate below still covers every OTHER
// unlisted job_* name. These pin the predicate with a name no exact
// descriptor claims, plus the exact-wins-over-predicate precedence rule.

test("an unlisted job_* tool falls to the generic family descriptor, in words with its operation arg when present", () => {
  const d = toolRendererFor("job_zzz_unlisted");
  const args = JSON.stringify({ operation: "frobnicate" });
  expect(d.summary(item({ id: "jw_1", toolName: "job_zzz_unlisted", argumentsJSON: args }))).toBe(
    "Used job zzz unlisted: frobnicate",
  );
});

test("the generic job_* descriptor says the tool in words with no operation arg, never its raw name", () => {
  const d = toolRendererFor("job_zzz_unlisted");
  expect(d.summary(item({ id: "jw_2", toolName: "job_zzz_unlisted", argumentsJSON: "{}" }))).toBe(
    "Used job zzz unlisted",
  );
});

test("the generic job_* descriptor never wins over an exact match", () => {
  expect(toolRendererFor("job_stop")).not.toBe(toolRendererFor("job_zzz_unlisted"));
});

test("job_watch resolves to its own descriptor, not the generic family fallback", () => {
  expect(toolRendererFor("job_watch")).not.toBe(toolRendererFor("job_zzz_unlisted"));
});

// The recorded delegate and delegate_send calls (agent/testdata/subagentwire),
// as their rows' lines: a delegate's is its intent, a send's names the
// delegate and the status its footer reports.
test("says the recorded delegate and delegate_send calls as their rows' lines", () => {
  expect(toolRendererFor("delegate").summary(subagentWireStep("call_delegate_1"))).toBe("Fix race in tree settle");
  expect(toolRendererFor("delegate_send").summary(subagentWireStep("call_send_1"))).toBe(
    "Sent a message to delegate dlg_02wMz5TxvSettleRace001 · running",
  );
});
