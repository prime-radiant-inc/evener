// @vitest-environment node

import { expect, test } from "vitest";
import memoryCalls from "../../agent/testdata/toolwire/memory.json?raw";
import type { ItemModel } from "./model";
import { wireThread } from "./testing/notifications";
import { toolWireStep } from "./testing/toolWireFixtures";
import {
  backgroundJobIdOf,
  codeCallCounts,
  codeCallEvidence,
  MAX_OUTPUT_TAIL_CUTS,
  OUTPUT_TAIL_WINDOW,
  outputTails,
  prettyJSON,
  shellOutput,
  skillContext,
  webFetchResult,
} from "./toolEvidence";
import { hydrateThread } from "./transcriptHistory";
import type { ThreadItem } from "./types.gen";

// Every case reads what the daemon actually sends (agent/testdata/toolwire).

test.each(["memory_read", "memory_search"])(
  "keeps real %s output and artifact recovery in generic evidence",
  (name) => {
    // TestMemoryGenericDelivery records real session rounds in the toolwire format.
    const fixture = JSON.parse(memoryCalls) as { cwd: string; items: ThreadItem[] };
    const model = hydrateThread(
      {
        thread: wireThread("ref-memory", {
          cwd: fixture.cwd,
          turns: [{ id: "turn_1", itemsView: "full", status: "completed", items: fixture.items }],
        }),
      },
      "ref-memory",
      0,
    );
    const steps = model.turns.flatMap((turn) => turn.items);
    const step = steps.find((item) => item.callId === `call_${name}`);
    const recovery = steps.find((item) => item.callId === `call_${name}_recovery`);
    expect(step?.toolName).toBe(name);
    expect(step?.output).toContain("opaque-delivery-001-");
    expect(step?.output).not.toContain("opaque-delivery-020-");
    const ref = step?.output?.match(/artifact:[a-zA-Z0-9]+/)?.[0];
    expect(ref).toBeDefined();
    expect(JSON.parse(recovery?.argumentsJSON ?? "{}").transcript_ref).toBe(ref);
    expect(recovery?.output).toContain("opaque-delivery-020-");
    expect(prettyJSON(step?.output ?? "")).toBeUndefined();
  },
);

test("splits a command's output from the exit footer the shell tool ends it with", () => {
  expect(shellOutput(toolWireStep("call_shell").output ?? "")).toEqual({ text: "package agent", exitCode: 0 });
  expect(shellOutput(toolWireStep("call_shell_failed").output ?? "")).toEqual({ text: "", exitCode: 1 });
  expect(shellOutput("no footer here\n")).toEqual({ text: "no footer here" });
});

test("reads a windowed output's multi-part footer", () => {
  const windowed = shellOutput(toolWireStep("call_shell_windowed").output ?? "");
  expect(windowed.exitCode).toBe(0);
  expect(windowed.text.endsWith("3000")).toBe(true);
  expect(windowed.text).not.toContain("output windowed");
});

test("reads a command whose foreground wait timed out, still running in the background", () => {
  const promoted = shellOutput(toolWireStep("call_shell_timeout").output ?? "");
  expect(promoted).toEqual({ text: "started", timedOut: true, stillRunning: true });
});

test("leaves out what the registry appends after the footer", () => {
  const nudged = "ok\n[exit 0]\n\nYou have now made this same call and received the identical result 3 times in a row.";
  expect(shellOutput(nudged)).toEqual({ text: "ok", exitCode: 0 });
});

test("reads a footer after CRLF line endings, and mixed stdout and stderr", () => {
  expect(shellOutput("out\r\nerr\r\n[exit 3]\r\n")).toEqual({ text: "out\nerr", exitCode: 3 });
  expect(shellOutput("out\nwarning: deprecated [x]\nerr\n[exit 2 · timed out]")).toEqual({
    text: "out\nwarning: deprecated [x]\nerr",
    exitCode: 2,
    timedOut: true,
  });
});

test("strips only the final [ERROR: …] block, never one the command printed", () => {
  expect(
    shellOutput(
      "x\n[ERROR: mine]\nmiddle\n[ERROR: Command timed out after 300ms. Partial output is shown above.]\nexit_code=-1 duration_ms=1 timed_out=true\n",
    ),
  ).toEqual({ text: "x\n[ERROR: mine]\nmiddle", exitCode: -1, timedOut: true });
});

test("reads a footer's windowed output and a runtime-limit stop as what they are", () => {
  expect(shellOutput(toolWireStep("call_shell_windowed").output ?? "").windowed).toBe(true);
  expect(
    shellOutput(
      "[stopped by evener's runtime limit (max_runtime_ms) — not a command failure · no output before the limit — it may still have been working, e.g. compiling]",
    ),
  ).toEqual({ text: "", timedOut: true });
  expect(shellOutput("[no output before the limit — it may still have been working]")).toEqual({
    text: "",
    timedOut: true,
  });
});

test("keeps an [ERROR: …] line the command printed at its end", () => {
  expect(shellOutput("app out\n[ERROR: real application error]\nexit_code=1 duration_ms=5 timed_out=false\n")).toEqual({
    text: "app out\n[ERROR: real application error]",
    exitCode: 1,
  });
  // The environment's own cancel block is its own.
  expect(
    shellOutput(
      "part\n[ERROR: Command was canceled before completion. Partial output is shown above.]\nexit_code=-1 duration_ms=5 timed_out=false\n",
    ),
  ).toEqual({ text: "part", exitCode: -1 });
});

test("leaves out an appended intervention that holds blank lines of its own", () => {
  const nudged = "ok\n[exit 0]\n\nYou keep making this call.\n\nChange your approach.";
  expect(shellOutput(nudged)).toEqual({ text: "ok", exitCode: 0 });
});

test("reads a directly backgrounded command as still running, not timed out", () => {
  expect(shellOutput("started\n[running in background as job_x]")).toEqual({ text: "started", stillRunning: true });
});

// A running command has no footer yet, and the web reads its tail on every
// render, so the cuts tried are bounded: only within the output's last
// OUTPUT_TAIL_WINDOW characters, and at most MAX_OUTPUT_TAIL_CUTS of them.
test("tries a bounded number of cuts, only near the end, however many blank lines", () => {
  const blank = "x\n\n".repeat(16_000);
  const tails = outputTails(blank);
  expect(tails.length).toBeLessThanOrEqual(MAX_OUTPUT_TAIL_CUTS + 1);
  for (const tail of tails.slice(1)) expect(tail.length).toBeGreaterThanOrEqual(blank.length - OUTPUT_TAIL_WINDOW);
  expect(shellOutput(blank).text).toBe(blank.replace(/\n+$/, ""));
});

// The footer ends the output, so it is looked for only within the last
// OUTPUT_TAIL_WINDOW characters, however long a running command's output
// grows. Spaces pad after the footer here because a blank line would give
// the search a shorter tail that ends at the footer.
test("finds a footer that starts exactly OUTPUT_TAIL_WINDOW characters from the end", () => {
  const output = `out\n[exit 0]${" ".repeat(OUTPUT_TAIL_WINDOW - "[exit 0]".length)}`;
  expect(output.length - output.indexOf("[exit 0]")).toBe(OUTPUT_TAIL_WINDOW);
  expect(shellOutput(output)).toEqual({ text: "out", exitCode: 0 });
});

test("reads a footer one character further back as output, the whole text its body", () => {
  const output = `out\n[exit 0]${" ".repeat(OUTPUT_TAIL_WINDOW - "[exit 0]".length + 1)}`;
  expect(output.length - output.indexOf("[exit 0]")).toBe(OUTPUT_TAIL_WINDOW + 1);
  expect(shellOutput(output)).toEqual({ text: output });
});

test("strips only the environment's whole block, anchored at the end", () => {
  // Not the environment's block (the Go block says "after <N>ms. Partial
  // output is shown above."), so all of it is the command's output.
  expect(
    shellOutput("[ERROR: Command timed out after 5s]\nfoo [1]\nexit_code=0 duration_ms=5 timed_out=false\n"),
  ).toEqual({
    text: "[ERROR: Command timed out after 5s]\nfoo [1]",
    exitCode: 0,
  });
});

test("reads the buffered environment's trailer and its timeout error", () => {
  expect(shellOutput("built\nexit_code=2 duration_ms=40 timed_out=false\n")).toEqual({ text: "built", exitCode: 2 });
  expect(
    shellOutput(
      "partial\n[ERROR: Command timed out after 300ms. Partial output is shown above.\nYou can retry with a longer timeout by setting the max_runtime_ms parameter.]\nexit_code=-1 duration_ms=301 timed_out=true\n",
    ),
  ).toEqual({ text: "partial", exitCode: -1, timedOut: true });
  // A command's own "exit_code=" line mid-output is output, not a trailer.
  expect(shellOutput("exit_code=5 duration_ms=1 timed_out=false\nmore\n")).toEqual({
    text: "exit_code=5 duration_ms=1 timed_out=false\nmore",
  });
});

test("reads a fetched page's answer, where it came from and its size", () => {
  expect(webFetchResult(toolWireStep("call_web_fetch").output ?? "")).toEqual({
    text: "The release notes list three fixes to the tree settle pass.",
    url: "https://example.com/release-notes",
    bytes: 48213,
  });
  // When both models refused, the raw content stands in for the answer.
  expect(
    webFetchResult(JSON.stringify({ fallback: "raw", content: "# Notes", url: "https://x.test", size_bytes: 7 })),
  ).toEqual({ text: "# Notes", url: "https://x.test", bytes: 7 });
  expect(webFetchResult("not json")).toBeUndefined();
  // JSON that isn't web_fetch's result.
  expect(webFetchResult('{"foo":1}')).toBeUndefined();
});

test("reads the skill an activation loaded", () => {
  expect(skillContext(toolWireStep("call_use_skill").output ?? "")).toEqual({
    name: "systematic-debugging",
    description: "Find the root cause first",
    instructions: "# Systematic debugging\n\nFind the root cause first.\n",
  });
  expect(skillContext("# Just markdown")).toBeUndefined();
  // An intervention the registry appended after a blank line is not the skill.
  const nudged = `${toolWireStep("call_use_skill").output ?? ""}\n\nYou have now made this same call and received the identical result 2 times in a row.`;
  expect(skillContext(nudged)?.name).toBe("systematic-debugging");
});

test("reads a skill companion doc, not its <skill-doc> JSON", () => {
  const doc = `<skill-doc>\n${JSON.stringify({
    skill: "using-code-mode",
    doc: "references/api-reference.md",
    source: "bundled:using-code-mode/references/api-reference.md",
    content: "# API reference\n\nCall a script through codemode.\n",
  })}\n</skill-doc>`;
  expect(skillContext(doc)).toEqual({
    name: "using-code-mode/references/api-reference.md",
    instructions: "# API reference\n\nCall a script through codemode.\n",
  });
  // An intervention the registry appended after a blank line is not the doc.
  const nudged = `${doc}\n\nYou have now made this same call and received the identical result 2 times in a row.`;
  expect(skillContext(nudged)?.name).toBe("using-code-mode/references/api-reference.md");
  // Optional window/truncation notice rides separately from instructions.
  const windowed = `<skill-doc>\n${JSON.stringify({
    skill: "using-code-mode",
    doc: "references/api-reference.md",
    source: "/repo/.agents/skills/using-code-mode/references/api-reference.md",
    content: "# API reference\n",
    notice: "[lines 1-1/40; offset=2]",
  })}\n</skill-doc>`;
  expect(skillContext(windowed)).toEqual({
    name: "using-code-mode/references/api-reference.md",
    instructions: "# API reference\n",
    notice: "[lines 1-1/40; offset=2]",
  });
  // Malformed JSON inside the envelope is not a doc.
  expect(skillContext("<skill-doc>\n{not json}\n</skill-doc>")).toBeUndefined();
});

test("pretty-prints JSON, and nothing else", () => {
  expect(prettyJSON(toolWireStep("call_mcp").argumentsJSON ?? "")).toBe(
    '{\n  "body": "Seen in go test -race.",\n  "title": "Tree settle races the drain"\n}',
  );
  expect(prettyJSON('{"issues":[]}')).toBe('{\n  "issues": []\n}');
  expect(prettyJSON("compacted")).toBeUndefined();
  expect(prettyJSON("42")).toBeUndefined();
});

test("extracts the job id from the baked background receipt", () => {
  const id = "job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5";
  const receipt = `system-reminder: shell backgrounded\n[running in background as ${id}]\n13132 bytes`;
  expect(backgroundJobIdOf({ output: receipt } as ItemModel)).toBe(id);
  expect(backgroundJobIdOf({ output: "ok\n[exit 0]" } as ItemModel)).toBeUndefined();
  expect(backgroundJobIdOf({} as ItemModel)).toBeUndefined();
});

test("extracts the id from both receipt wordings the daemon stamps", () => {
  // A promoted foreground wait: the receipt says "still running as".
  const promoted =
    'waited\n[the foreground wait ended after 2s · read_transcript(transcript_ref="job:a") · completion arrives by notification — do not relaunch or poll · still running as job_prom_wait]';
  expect(backgroundJobIdOf({ output: promoted } as ItemModel)).toBe("job_prom_wait");
  // A direct background start: retention details precede the receipt so the
  // id stays at the footer's tail.
  const retained = "[4096 bytes dropped (retention cap) · running in background as job_direct_bg]";
  expect(backgroundJobIdOf({ output: retained } as ItemModel)).toBe("job_direct_bg");
});

test("only the last footer-shaped bracket names the job", () => {
  // A command's own stdout quoting a receipt earlier in the output loses to
  // the daemon's later footer.
  const decoyThenReal =
    "echo '[running in background as job_decoy]'\n[running in background as job_decoy]\nbuild done\n[exit 0 · running in background as job_real]";
  expect(backgroundJobIdOf({ output: decoyThenReal } as ItemModel)).toBe("job_real");
  // A foreground footer after a decoy states no job at all.
  const decoyThenExit = "[running in background as job_decoy]\nmore\n[exit 0]";
  expect(backgroundJobIdOf({ output: decoyThenExit } as ItemModel)).toBeUndefined();
});

// The shape internal/apptranscript's attachCodeCallEvidence embeds under
// code_call on a run_code tool item's raw state (agent/schema/turn.go's
// CodeCallEvidence; internal/apptranscript/code_calls_test.go projects the
// same fields).
const CODE_CALL_RAW = {
  tool_state: { ok: true },
  code_call: {
    outer_call_id: "call_code_1",
    result_ordinal: 0,
    cell_id: "cell_01",
    workspace_gen_id: "gen_01",
    duration_ms: 140,
    status: "completed",
    workspace_manifest: '[workspace] rows:array=[1,2,3], note:string="hi", fn:function(live-only)',
    phases: [
      { phase: "load", timestamp_ms: 1700000000000 },
      { phase: "summarize", timestamp_ms: 1700000000500 },
    ],
    tool_calls: [
      {
        call_id: "inner-1",
        tool: "read_file",
        intent: "Reading config",
        phase: "load",
        args_preview: '{"file_path":"go.mod"}',
        ok: true,
        duration_ms: 12,
      },
      { call_id: "inner-2", tool: "shell", ok: false, duration_ms: 8, error_code: "exit" },
    ],
    llm_calls: [
      {
        query_id: "q_1",
        intent: "Summarizing chunk",
        actual_route: "openai/gpt-mini",
        input_tokens: 120,
        output_tokens: 45,
        total_tokens: 195,
        status: "ok",
        duration_ms: 25,
      },
    ],
    agent_calls: [
      {
        delegate_id: "dlg_1",
        agent_type: "reviewer",
        intent: "Review the patch",
        status: "completed",
        duration_ms: 900,
      },
    ],
    omitted_calls: 2,
  },
};

test("reads a run_code item's decoded code-call evidence", () => {
  expect(codeCallEvidence({ raw: CODE_CALL_RAW })).toEqual({
    durationMs: 140,
    phases: [{ phase: "load" }, { phase: "summarize" }],
    toolCalls: [
      { tool: "read_file", intent: "Reading config", ok: true, durationMs: 12 },
      { tool: "shell", ok: false, durationMs: 8 },
    ],
    llmCalls: [
      {
        model: "openai/gpt-mini",
        intent: "Summarizing chunk",
        status: "ok",
        tokens: 195,
        durationMs: 25,
      },
    ],
    agentCalls: [
      { delegateId: "dlg_1", agentType: "reviewer", intent: "Review the patch", status: "completed", durationMs: 900 },
    ],
    omittedCalls: 2,
  });
});

test("counts omitted records as records, with or without retained counts", () => {
  const empty = { phases: [], toolCalls: [], llmCalls: [], agentCalls: [] };
  expect(codeCallCounts({ ...empty, omittedCalls: 1 })).toBe("1 record omitted");
  expect(codeCallCounts({ ...empty, omittedCalls: 4 })).toBe("4 records omitted");
  expect(codeCallCounts({ ...empty, toolCalls: [{ tool: "shell", ok: true }], omittedCalls: 2 })).toBe(
    "1 tool, 2 records omitted",
  );
});

test("decodes only a positive omitted-record count", () => {
  for (const omitted_calls of [0, -1, "2", null]) {
    expect(codeCallEvidence({ raw: { code_call: { omitted_calls } } })).toEqual({
      phases: [],
      toolCalls: [],
      llmCalls: [],
      agentCalls: [],
    });
  }
});

test("reads raw state that arrived as its JSON text", () => {
  expect(codeCallEvidence({ raw: JSON.stringify(CODE_CALL_RAW) })?.toolCalls).toEqual([
    { tool: "read_file", intent: "Reading config", ok: true, durationMs: 12 },
    { tool: "shell", ok: false, durationMs: 8 },
  ]);
});

test("degrades cleanly when a step carries no code-call evidence", () => {
  for (const item of [
    undefined,
    {},
    { raw: undefined },
    { raw: null },
    { raw: "not json" },
    { raw: 42 },
    { raw: [] },
    { raw: {} },
    { raw: { code_call: null } },
    { raw: { code_call: "nope" } },
    { raw: { code_call: [] } },
  ]) {
    expect(codeCallEvidence(item)).toBeUndefined();
  }
});

test("ignores malformed fields inside code-call evidence instead of throwing", () => {
  const raw = {
    code_call: {
      phases: "not a list",
      tool_calls: [null, 7, { tool: 5, ok: true }, { tool: "read_file", ok: "yes" }, { tool: "grep", ok: false }],
      llm_calls: [{ status: "ok" }, null],
      agent_calls: [{ intent: "No delegate id", status: "failed" }, "nope"],
      workspace_manifest: 42,
    },
  };
  expect(codeCallEvidence({ raw })).toEqual({
    phases: [],
    toolCalls: [
      { tool: "read_file", ok: false },
      { tool: "grep", ok: false },
    ],
    llmCalls: [{ status: "ok" }],
    agentCalls: [{ delegateId: "", intent: "No delegate id", status: "failed" }],
  });
});
