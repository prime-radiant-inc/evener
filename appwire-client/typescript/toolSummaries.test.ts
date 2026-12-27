// @vitest-environment node

import { expect, test } from "vitest";
import { agentNoteBody, housekeepingAction } from "./housekeepingSteps";
import { type ToolWireCall, toolWireCwd, toolWireStep } from "./testing/toolWireFixtures";
import { intentTextOf, statedIntentOf } from "./toolCallText";
import {
  delegateSummary,
  fallbackToolSummary,
  filePathArg,
  mcpToolParts,
  stripRedundantCd,
  type ToolStep,
  taskListChanges,
  toolExitCode,
  toolFamily,
  toolStepProgress,
  toolStepSummary,
  toolStepWords,
  words,
} from "./toolSummaries";

// Every case reads a settled step the daemon actually sends
// (agent/testdata/toolwire), merged as a client holds it. The core tools'
// words are the web's, lifted unchanged.
test.each<[ToolWireCall, string]>([
  ["call_read_file", "Read agent/tree.go · lines 1-3"],
  ["call_read_file_range", "Read agent/tree.go · lines 2-3"],
  ["call_grep", 'Searched "func settle" in agent (*.go) · 2 hits'],
  // A note after the hits, past a blank line, is not one of them.
  ["call_grep_capped", 'Searched "package|func" in agent/tree.go · 1 hits'],
  ["call_glob", "Matched agent/**/*_test.go · 2 matches"],
  ["call_glob_excluded", "Matched **/plan.md · 0 matches"],
  // The count list_dir states on its last line, not its line count.
  ["call_list_dir", "Listed agent · 3 entries"],
  ["call_list_dir_empty", "Listed empty · 0 entries"],
  ["call_list_dir_page", "Listed agent · 2 entries"],
  ["call_edit_file", "Edited agent/tree.go · +3 -1"],
  ["call_write_file", "Wrote agent/tree_order.go"],
  ["call_apply_patch", "Patched agent/tree.go, agent/tree_drain.go · +2 -0"],
  ["call_shell", "Ran cat agent/tree_order.go"],
  ["call_shell_failed", "Ran test -f agent/missing.go"],
  ["call_web_fetch", "Fetched https://example.com/release-notes · 48213 bytes"],
  ["call_web_search", 'Searched the web for "go race detector settle drain" · 2 results'],
  ["call_use_skill", "Activated skill: systematic-debugging"],
  // A task_list update names its latest touch, read against the task list
  // the call returned: the daemon's own start of the next task is the latest
  // when a completion set one off.
  ["call_task_list_add", "☐ Run the race detector again"],
  ["call_task_list_start", "→ Reproduce the settle race"],
  ["call_task_list_done", "→ Order the drain before settle"],
  ["call_task_list_view", "Checked the task list"],
  // A read says whose transcript and how much of it; a search what it looked
  // for and what it found.
  ["call_read_transcript", "Read transcript 02wMz5Txv5aIxgf9yVdd0N · all 1 turn"],
  ["call_read_transcript_outline", "Read transcript 02wMz5Txv5aIxgf9yVdd0N · outline of 1 turn"],
  ["call_find_sessions", 'Searched sessions for "settle race" · 1 match'],
  ["call_find_sessions_catalog", "Listed recent sessions · 2 sessions"],
  // A worktree step says what the settled result says it did: a switch to
  // the worktree the session is in already changed nothing.
  ["call_worktree_create", "Created worktree settle-fix"],
  ["call_worktree_list", "Listed worktrees · 1 found"],
  [
    "call_worktree_exit",
    "Exited worktree at /home/jesse/.local/state/evener/projects/evener/worktrees/evener/settle-fix",
  ],
  ["call_worktree_switch", "Switched to worktree settle-fix"],
  ["call_worktree_switch_again", "Already in worktree settle-fix"],
  // The registry's repetition nudge follows this exit's JSON.
  [
    "call_worktree_exit_again",
    "Exited worktree at /home/jesse/.local/state/evener/projects/evener/worktrees/evener/settle-fix",
  ],
  ["call_worktree_remove", "Removed worktree settle-fix"],
  ["call_worktree_adopt", "Adopted worktree lane"],
])("says %s as %s", (call, summary) => {
  expect(toolStepSummary(toolWireStep(call), { cwd: toolWireCwd() })).toBe(summary);
});

// A sweep's line carries counts read from its recorded result, so it is checked
// by shape rather than pinned as text.
test("says a sweep as a worktree cleanup, never as an unnamed operation", () => {
  const step = toolWireStep("call_worktree_sweep");
  const ctx = { cwd: toolWireCwd() };
  const settled = toolStepSummary(step, ctx);
  const unnamed = toolStepSummary({ ...step, argumentsJSON: JSON.stringify({ operation: "unheard-of" }) }, ctx).replace(
    "unheard-of",
    "sweep",
  );
  expect(settled).not.toBe(unnamed);
  // A step still running has no counts to report yet.
  const running = toolStepSummary({
    toolName: "manage_worktree",
    argumentsJSON: JSON.stringify({ operation: "sweep" }),
  });
  expect(running).not.toBe(settled);
});

// A refused sweep carries the refusal as error text in place of a result, so
// its line must not read as a cleanup that ran, under the current name or the
// retired one a saved transcript still carries.
test("keeps a refused sweep from reading as a sweep that ran", () => {
  const ctx = { cwd: toolWireCwd() };
  const named = JSON.stringify({ operation: "sweep", name: "one-lane" });
  const call = (extra: { error?: string; output?: string }) => ({
    toolName: "manage_worktree",
    argumentsJSON: named,
    ...extra,
  });
  const refused = toolStepSummary(call({ error: "manage_worktree sweep: name is not accepted" }), ctx);
  // The same call before it settled, and after a sweep that ran.
  expect(refused).not.toBe(toolStepSummary(call({}), ctx));
  const swept = { ...toolWireStep("call_worktree_sweep"), argumentsJSON: named };
  expect(refused).not.toBe(toolStepSummary(swept, ctx));

  const retired = JSON.stringify({ operation: "prune" });
  const recorded = (extra: { error?: string; output?: string }) => ({
    toolName: "manage_worktree",
    argumentsJSON: retired,
    ...extra,
  });
  expect(toolStepSummary(recorded({ error: "manage_worktree prune: name is not accepted" }), ctx)).not.toBe(
    toolStepSummary(recorded({}), ctx),
  );
  // A prune that ran keeps the counts its recorded result carries.
  expect(toolStepSummary(recorded({ output: toolWireStep("call_worktree_sweep").output }), ctx)).not.toBe(
    toolStepSummary(recorded({}), ctx),
  );
});

test("routes memory tool words, summaries, progress and family through the shared table", () => {
  const cases: [
    string,
    Record<string, unknown>,
    string | undefined,
    string,
    string,
    ReturnType<typeof toolStepWords>,
  ][] = [
    [
      "memory_write",
      { scope: "personal", file_path: "implementation-delegation.md" },
      undefined,
      "Wrote memory personal/implementation-delegation.md",
      "Writing memory personal/implementation-delegation.md",
      { verb: "Wrote memory", target: "personal/implementation-delegation.md" },
    ],
    [
      "memory_edit",
      { scope: "project", file_path: "MEMORY.md", old_string: "old", new_string: "new" },
      undefined,
      "Edited memory project/MEMORY.md · +1 -1",
      "Editing memory project/MEMORY.md",
      { verb: "Edited memory", target: "project/MEMORY.md", detail: "+1 -1" },
    ],
    [
      "memory_read",
      // A legacy scope: transcripts from earlier builds still record "session".
      { scope: "session", file_path: "notes.md", offset: 1, limit: 40 },
      "line 1\nline 2",
      "Read memory session/notes.md · lines 1-40",
      "Reading memory session/notes.md",
      { verb: "Read memory", target: "session/notes.md", detail: "lines 1-40" },
    ],
    [
      "memory_search",
      { scope: "personal", pattern: "pattern", path: "guides" },
      "one\ntwo\nthree\n",
      'Searched memory for "pattern" in personal/guides · 3 hits',
      'Searching memory for "pattern" in personal/guides',
      { verb: "Searched memory for", target: '"pattern"', after: "in personal/guides", detail: "3 hits" },
    ],
    [
      "memory_delete",
      { scope: "project", file_path: "old.md" },
      undefined,
      "Removed memory project/old.md",
      "Removing memory project/old.md",
      { verb: "Removed memory", target: "project/old.md" },
    ],
  ];
  for (const [toolName, args, output, settled, progress, structuredWords] of cases) {
    const step = { toolName, argumentsJSON: JSON.stringify(args), output };
    expect(toolFamily(toolName)).toBe("memory");
    expect(toolStepWords(step)).toEqual(structuredWords);
    expect(toolStepSummary(step)).toBe(settled);
    expect(toolStepProgress(step)).toBe(progress);
  }
  expect(toolFamily("memory_write")).toBe("memory");
  expect(
    toolStepWords({
      toolName: "memory_search",
      argumentsJSON: JSON.stringify({ scope: "personal", pattern: "pattern", path: "." }),
      output: "one\ntwo\nthree\n",
    }),
  ).toEqual({ verb: "Searched memory for", target: '"pattern"', after: "in personal", detail: "3 hits" });
});

// A tool no summary covers, an MCP tool among them, never shows its raw name.
test.each<[ToolWireCall, string]>([
  ["call_mcp", "Used github: create issue"],
  ["call_mcp_hyphenated", "Used linear app: list issues"],
  ["call_unknown", "Used reindex workspace"],
])("says %s, which no summary covers, as %s", (call, summary) => {
  expect(toolStepSummary(toolWireStep(call))).toBe(summary);
});

// An update that changed no task's status (a note, a reopen) has no touch
// to name.
test("says a task_list update that changed no status as updating the list", () => {
  const noted = {
    toolName: "task_list",
    argumentsJSON: JSON.stringify({ update: [{ id: 1, notes: "Still flaky." }] }),
  };
  expect(taskListChanges(noted)).toBe(true);
  expect(toolStepSummary(noted)).not.toBe(toolStepSummary({ toolName: "task_list", argumentsJSON: "{}" }));
});

// The historical action form: "append" with tasks, "update" with updates.
test("says a historical task_list action changed the list only when it carried a change", () => {
  const call = (args: Record<string, unknown>) => ({ toolName: "task_list", argumentsJSON: JSON.stringify(args) });
  const checked = toolStepSummary(call({}));
  for (const args of [
    { action: "append", tasks: [] },
    { action: "update", updates: [] },
    { action: "view" },
    { action: "rename" },
  ]) {
    expect(taskListChanges(call(args)), args.action).toBe(false);
    expect(toolStepSummary(call(args)), args.action).toBe(checked);
  }
  const changed = call({ action: "update", updates: [{ id: 1, notes: "Still flaky." }] });
  expect(taskListChanges(changed)).toBe(true);
  expect(toolStepSummary(changed)).not.toBe(checked);
});

test("counts a transcript's turns and a search's finds in their own number", () => {
  const read = (meta: Record<string, unknown>) =>
    toolStepSummary({
      toolName: "read_transcript",
      argumentsJSON: JSON.stringify({ transcript_ref: "local:abc" }),
      output: JSON.stringify({ transcript_ref: "local:abc", format: "markdown", content: "x", meta }),
    });
  expect(read({ turns_total: 5, turns_rendered: 5 })).toBe("Read transcript abc · all 5 turns");
  expect(read({ turns_total: 5, turns_rendered: 2 })).toBe("Read transcript abc · 2 of 5 turns");
  // The registry's repetition nudge after the envelope doesn't hide it.
  expect(
    toolStepSummary({
      toolName: "read_transcript",
      argumentsJSON: JSON.stringify({ transcript_ref: "local:abc" }),
      output: `${JSON.stringify({ transcript_ref: "local:abc", content: "x", meta: { turns_total: 5, turns_rendered: 5 } })}\n\nYou have now made this same call and received the identical result 2 times in a row.`,
    }),
  ).toBe("Read transcript abc · all 5 turns");
  const found = (args: Record<string, unknown>, output: string) =>
    toolStepSummary({ toolName: "find_session_transcripts", argumentsJSON: JSON.stringify(args), output });
  expect(found({ query: "x" }, "…\n\n3 matches (scope: current_project)")).toBe(
    'Searched sessions for "x" · 3 matches',
  );
  expect(found({ query: "x" }, "No matching sessions (scope: current_project).")).toBe(
    'Searched sessions for "x" · 0 matches',
  );
  expect(found({}, "…\n\n1 match (scope: current_project)")).toBe("Listed recent sessions · 1 session");
  expect(found({ children_of: "local:abc" }, "…\n\n2 matches (scope: current_project)")).toBe(
    "Searched sessions spawned by local:abc · 2 matches",
  );
});

// Only the footer, the output's last line, is the count: a session's title
// can read like one, and the registry may append a nudge after it.
test("reads a session search's count only from its footer", () => {
  const output =
    "1. local:abc — 3 matches in the parser\n   root · ~4 turns · updated 2026-09-27 20:00\n\n1 match (scope: current_project, scanned 9)";
  const found = (extra: string) =>
    toolStepSummary({
      toolName: "find_session_transcripts",
      argumentsJSON: JSON.stringify({ query: "parser" }),
      output: output + extra,
    });
  expect(found("")).toBe('Searched sessions for "parser" · 1 match');
  expect(found("\n\nYou have now made this same call and received the identical result 2 times in a row.")).toBe(
    'Searched sessions for "parser" · 1 match',
  );
});

test("says what a worktree adopt or dispose did, and an operation it doesn't know in words", () => {
  const worktree = (args: Record<string, unknown>, result?: Record<string, unknown>) =>
    toolStepSummary({
      toolName: "manage_worktree",
      argumentsJSON: JSON.stringify(args),
      output: result ? JSON.stringify(result) : undefined,
    });
  expect(
    worktree({ operation: "adopt", path: "/src/lane" }, { status: "adopted", name: "lane", path: "/src/lane" }),
  ).toBe("Adopted worktree lane");
  expect(worktree({ operation: "adopt", path: "/src/lane" })).toBe("Adopted worktree /src/lane");
  expect(worktree({ operation: "dispose", id: "dlg_1", force_dirty: true })).toBe(
    "Disposed dlg_1 · discarded uncommitted changes",
  );
  expect(worktree({ operation: "dispose", id: "dlg_1", force_dirty: true }, { status: "already_disposed" })).toBe(
    "Already disposed dlg_1",
  );
  expect(worktree({ operation: "reticulate" })).toBe("Used manage worktree: reticulate");
  // A call that names no worktree says so, with no dangling space.
  expect(worktree({ operation: "dispose" })).toBe("Disposed a worktree");
  expect(worktree({})).toBe("Used manage worktree");
  expect(toolStepProgress({ toolName: "manage_worktree", argumentsJSON: "{}" })).toBe("Using manage worktree");
  expect(worktree({ operation: "create" })).toBe("Created a worktree");
  expect(worktree({ operation: "switch" }, { status: "unchanged" })).toBe("Already in a worktree");
  expect(toolStepProgress({ toolName: "manage_worktree", argumentsJSON: '{"operation":"dispose"}' })).toBe(
    "Disposing a worktree",
  );
  expect(toolStepProgress({ toolName: "manage_worktree", argumentsJSON: '{"operation":"remove"}' })).toBe(
    "Removing a worktree",
  );
});

// A job tool this build has no words for says which one, never its raw name;
// a list filtered by status says the filter.
test("words a job list's filter and a job tool it doesn't know", () => {
  const step = (toolName: string, args: Record<string, unknown>) =>
    toolStepSummary({ toolName, argumentsJSON: JSON.stringify(args) });
  expect(step("job_list", { status: ["running", "failed"] })).toBe("Listed jobs (running, failed)");
  expect(step("job_frobnicate", { operation: "spin" })).toBe("Used job frobnicate: spin");
  expect(step("job_frobnicate", {})).toBe("Used job frobnicate");
  // A stop says the status its footer's first line reports, a subagent's too.
  expect(
    toolStepSummary({
      toolName: "job_stop",
      argumentsJSON: JSON.stringify({ target: "dlg_1" }),
      output: "[delegate dlg_1 · stopped · stop_completed · stopped_by_parent · was running]\nrequested by: parent",
    }),
  ).toBe("Stopped dlg_1 · stopped");
  // The footer's reason, its fourth segment after the outcome, words the
  // status as every other job surface does.
  expect(
    toolStepSummary({
      toolName: "job_stop",
      argumentsJSON: JSON.stringify({ target: "job_x" }),
      output: "[shell job_x · failed · already_terminal · exit_nonzero]",
    }),
  ).toBe("Stopped job_x · Command failed");
  // The legacy name reads as job_status does.
  expect(step("job_read_output", { job_id: "job_x" })).toBe("Checked job_x");
});

// An ask_user line names each question's header; with none that parse it
// says it asked, never "Asked: " with nothing after it.
test("says the headers an ask_user call asked, or that it asked", () => {
  const asked = (questions: unknown) =>
    toolStepSummary({ toolName: "ask_user", argumentsJSON: JSON.stringify({ questions }) });
  const question = (header: string) => ({
    header,
    question: `${header}?`,
    options: [{ label: "Yes", description: "." }],
  });
  expect(asked([question("Deploy"), question("Notify")])).toBe("Asked: [Deploy], [Notify]");
  expect(asked([])).toBe("Asked a question");
  expect(asked(undefined)).toBe("Asked a question");
  expect(asked([{ question: "no options, no header" }])).toBe("Asked a question");
});

test("keeps a shell command's cd when the session is somewhere else", () => {
  expect(toolStepSummary(toolWireStep("call_shell"), { cwd: "/elsewhere" })).toBe(
    "Ran cd /home/jesse/git/evener && cat agent/tree_order.go",
  );
});

// The shell summary strips a leading `cd <cwd> && ` that only repeats the
// session's own directory; nothing else is touched.
test.each<[string, string, string | undefined, string]>([
  ["strips the exact cd-cwd prefix", "cd /Users/jesse/work && make test", "/Users/jesse/work", "make test"],
  ["different directory is untouched", "cd /elsewhere && make test", "/Users/jesse/work", "cd /elsewhere && make test"],
  [
    "quoted cwd is untouched (literal match only)",
    'cd "/Users/jesse/work" && make',
    "/Users/jesse/work",
    'cd "/Users/jesse/work" && make',
  ],
  [
    "trailing slash variant is untouched",
    "cd /Users/jesse/work/ && make",
    "/Users/jesse/work",
    "cd /Users/jesse/work/ && make",
  ],
  ["semicolon join is untouched", "cd /Users/jesse/work ; make", "/Users/jesse/work", "cd /Users/jesse/work ; make"],
  [
    "cd mid-command is untouched",
    "make && cd /Users/jesse/work && ls",
    "/Users/jesse/work",
    "make && cd /Users/jesse/work && ls",
  ],
  ["undefined cwd never strips", "cd /Users/jesse/work && make", undefined, "cd /Users/jesse/work && make"],
  ["empty cwd never strips", "cd /Users/jesse/work && make", "", "cd /Users/jesse/work && make"],
  [
    "prefix-only command (nothing after &&) is untouched",
    "cd /Users/jesse/work && ",
    "/Users/jesse/work",
    "cd /Users/jesse/work && ",
  ],
])("stripRedundantCd: %s", (_, command, cwd, expected) => {
  expect(stripRedundantCd(command, cwd)).toBe(expected);
});

test("sorts each tool into the family a run's summary counts it under", () => {
  expect(toolFamily("read_file")).toBe("read");
  for (const name of ["edit_file", "write_file", "apply_patch"]) expect(toolFamily(name)).toBe("edit");
  for (const name of ["grep", "grep_files", "grep_search", "glob", "list_dir", "list_directory"])
    expect(toolFamily(name)).toBe("search");
  expect(toolFamily("web_fetch")).toBe("fetch");
  expect(toolFamily("web_search")).toBe("webSearch");
  for (const name of ["shell", "exec_command", "run_shell_command"]) expect(toolFamily(name)).toBe("shell");
  expect(toolFamily("use_skill")).toBe("skill");
  expect(toolFamily("task_list")).toBe("tasks");
  for (const name of ["read_transcript", "read_session_transcript"]) expect(toolFamily(name)).toBe("transcript");
  expect(toolFamily("find_session_transcripts")).toBe("sessions");
  expect(toolFamily("manage_worktree")).toBe("worktree");
  expect(toolFamily("ask_user")).toBe("ask");
  for (const name of ["job_status", "job_read_output", "job_list", "job_stop", "job_frobnicate"])
    expect(toolFamily(name)).toBe("jobs");
  // A message to a subagent, under the live name or the retired one, is one
  // family, as the web gives both one descriptor.
  for (const name of ["delegate_send", "job_send_message"]) expect(toolFamily(name)).toBe("message");
  // While it runs, a send says whom it is messaging.
  expect(toolStepProgress({ toolName: "delegate_send", argumentsJSON: '{"to":"dlg_x"}' })).toBe(
    "Sending a message to delegate dlg_x",
  );
  expect(toolStepProgress({ toolName: "job_send_message", argumentsJSON: "{}" })).toBe(
    "Sending a message to a delegate",
  );
  expect(toolFamily("github__create_issue")).toBe("mcp");
  expect(toolFamily("compact_context")).toBe("tool");
});

// toolExitCode is the ONE exit reader both the web row and the phone's step
// line call, so the small inline exit mark lands on exactly the same calls on
// both surfaces (Jesse, 2026-10-16).
test("toolExitCode reads the typed field first, the shell footer as the fallback", () => {
  // The typed wire field is authoritative, even when it disagrees with the
  // footer the command's own output carries.
  expect(toolExitCode({ toolName: "shell", exitCode: 0, output: "done\n[exit 5]" })).toBe(0);
  // A typed nonzero exit with no footer text at all is still the answer.
  expect(toolExitCode({ toolName: "shell", exitCode: 2, output: "boom" })).toBe(2);
  // No typed field (an old daemon): the shell tool's own output footer.
  expect(toolExitCode({ toolName: "shell", output: "boom\n[exit 3]" })).toBe(3);
  // The buffered environment's differently-shaped trailer, too.
  expect(toolExitCode({ toolName: "shell", output: "out\nexit_code=2 duration_ms=1 timed_out=false" })).toBe(2);
});

test("toolExitCode reads no exit for a clean shell, a non-shell, or a footer-less output", () => {
  expect(toolExitCode({ toolName: "shell", output: "ok\n[exit 0]" })).toBe(0);
  expect(toolExitCode({ toolName: "shell", output: "still going" })).toBeUndefined();
  // A non-shell tool that echoes an "[exit N]" footer in its OWN output is not
  // a shell call, so its echoed footer is not read as an exit.
  expect(toolExitCode({ toolName: "grep", output: "matches\n[exit 3]" })).toBeUndefined();
});

test("reads an MCP tool's server and tool in words", () => {
  expect(mcpToolParts("github__create_issue")).toEqual({ server: "github", tool: "create issue" });
  expect(mcpToolParts("linear_app__list_issues")).toEqual({ server: "linear app", tool: "list issues" });
  expect(mcpToolParts("compact_context")).toBeUndefined();
  expect(mcpToolParts("__odd")).toBeUndefined();
});

// A call whose arguments are missing, empty or cut off still reads as a verb,
// and a step whose output hasn't arrived drops what the output would count.
test.each<[string, string]>([
  ["read_file", "Read a file"],
  ["grep", "Searched files"],
  ["glob", "Searched files"],
  ["list_dir", "Listed files"],
  ["edit_file", "Edited a file"],
  ["write_file", "Wrote a file"],
  ["apply_patch", "Patched files"],
  ["shell", "Ran a command"],
  ["web_fetch", "Fetched a page"],
  ["web_search", "Searched the web"],
  ["use_skill", "Activated a skill"],
])("says a %s with no arguments as %s", (toolName, summary) => {
  for (const argumentsJSON of ["", "{", "{}", undefined]) {
    expect(toolStepSummary({ toolName, argumentsJSON, output: "" })).toBe(summary);
  }
});

test.each<[string, Record<string, unknown>, string]>([
  ["read_file", { file_path: "a.go" }, "Read a.go"],
  ["read_file", { file_path: "a.go", offset: 5, limit: 10 }, "Read a.go · lines 5-14"],
  ["grep", { pattern: "x", path: "agent" }, 'Searched "x" in agent'],
  ["glob", { pattern: "*.go" }, "Matched *.go"],
  ["list_dir", { path: "agent" }, "Listed agent"],
  ["web_fetch", { url: "https://example.com" }, "Fetched https://example.com"],
  ["web_search", { query: "evener" }, 'Searched the web for "evener"'],
])("says a %s whose output hasn't arrived without its counts", (toolName, args, summary) => {
  expect(toolStepSummary({ toolName, argumentsJSON: JSON.stringify(args), output: "" })).toBe(summary);
});

// Summary cases whose output or argument shape carries its own behavior: alias
// fallbacks, explicit bounds, binary headers, pattern clipping, and the shell
// command passing through whole.
test.each<[string, string, Record<string, unknown>, string | undefined, string]>([
  ["read_file alone reads path b.ts as Read b.ts", "read_file", { path: "b.ts" }, undefined, "Read b.ts"],
  [
    "read_file offset 10 and limit 5 reads a.ts as lines 10-14 despite one output line",
    "read_file",
    { file_path: "a.ts", offset: 10, limit: 5 },
    "only one line",
    "Read a.ts · lines 10-14",
  ],
  [
    "read_file offset 0 reads a.ts as lines 1-1",
    "read_file",
    { file_path: "a.ts", offset: 0 },
    "x",
    "Read a.ts · lines 1-1",
  ],
  // A binary read's output is only the newline-free "[image: ...]" / "[document:
  // ...]" header - one logical line of metadata, not file content. readLineRange
  // counts logical lines and would report "lines 1-1" for it, so the summary
  // must omit the range entirely rather than render "Read docs/shot.png ·
  // lines 1-1".
  [
    "read_file image header for docs/shot.png reads without a line range",
    "read_file",
    { file_path: "docs/shot.png" },
    "[image: PNG, 123 bytes, base64 data follows]",
    "Read docs/shot.png",
  ],
  [
    "read_file document header for docs/report.pdf reads without a line range",
    "read_file",
    { file_path: "docs/report.pdf" },
    "[document: pdf, 90210 bytes, base64 data follows]",
    "Read docs/report.pdf",
  ],
  ["grep with no path reads in .", "grep", { pattern: "x" }, "", 'Searched "x" in .'],
  [
    "grep clips a 60-char pattern to 50 chars in .",
    "grep",
    { pattern: "x".repeat(60) },
    "",
    `Searched "${"x".repeat(50)}…" in .`,
  ],
  ["list_dir with only pattern *.css reads Listed . (*.css)", "list_dir", { pattern: "*.css" }, "", "Listed . (*.css)"],
  ["glob with only glob *.ts reads Matched *.ts", "glob", { glob: "*.ts" }, "", "Matched *.ts"],
  ["shell with only cmd ls reads Ran ls", "shell", { cmd: "ls" }, undefined, "Ran ls"],
  [
    "shell command cd /Users/jesse/work && make test without context stays unstripped",
    "shell",
    { command: "cd /Users/jesse/work && make test" },
    undefined,
    "Ran cd /Users/jesse/work && make test",
  ],
  // Truncation is the ROW's presentation job, not the descriptor's: the row
  // middle-truncates when collapsed, and expanded shell rows drop the summary
  // entirely (the body renders the command pretty-printed), so the summary
  // hands over the whole command (Jesse's review call - an 80-char descriptor
  // clip made the full command unreachable).
  [
    "shell 100-char command passes through unclipped",
    "shell",
    { command: "x".repeat(100) },
    undefined,
    `Ran ${"x".repeat(100)}`,
  ],
  [
    "shell sleep 10 with partial output shows no exit suffix",
    "shell",
    { command: "sleep 10" },
    "partial output so far",
    "Ran sleep 10",
  ],
])("summarises %s", (_, toolName, args, output, summary) => {
  expect(toolStepSummary({ toolName, argumentsJSON: JSON.stringify(args), output })).toBe(summary);
});

// The tray says what a running step is doing, in the same words' live form.
test.each<[string, Record<string, unknown> | undefined, string]>([
  ["read_file", { file_path: "agent/tree.go" }, "Reading agent/tree.go"],
  ["read_file", undefined, "Reading a file"],
  ["grep", { pattern: "func settle", path: "agent" }, 'Searching "func settle" in agent'],
  ["grep", undefined, "Searching files"],
  ["glob", { pattern: "*.go" }, "Matching *.go"],
  ["list_dir", { path: "agent" }, "Listing agent"],
  ["edit_file", { file_path: "a.go" }, "Editing a.go"],
  ["write_file", { file_path: "a.go" }, "Writing a.go"],
  ["write_file", undefined, "Writing a file"],
  ["apply_patch", { patch: "*** Update File: a.go\n" }, "Patching a.go"],
  ["apply_patch", undefined, "Patching files"],
  ["shell", { command: "go test ./...\ngo vet ./..." }, "Running go test ./..."],
  ["shell", undefined, "Running a command"],
  ["web_fetch", { url: "https://example.com" }, "Fetching https://example.com"],
  ["web_search", { query: "evener" }, 'Searching the web for "evener"'],
  ["use_skill", { skill_name: "brainstorming" }, "Activating skill: brainstorming"],
  ["task_list", { update: [{ id: 1, status: "done" }] }, "Updating the task list"],
  ["task_list", {}, "Checking the task list"],
  ["read_transcript", { transcript_ref: "local:abc" }, "Reading transcript abc"],
  ["read_transcript", {}, "Reading this session's transcript"],
  ["find_session_transcripts", { query: "settle" }, 'Searching sessions for "settle"'],
  ["find_session_transcripts", { children_of: "local:abc" }, "Searching sessions spawned by local:abc"],
  ["find_session_transcripts", {}, "Listing recent sessions"],
  ["manage_worktree", { operation: "create", name: "settle-fix" }, "Creating worktree settle-fix"],
  ["manage_worktree", { operation: "switch", name: "settle-fix" }, "Switching to worktree settle-fix"],
  ["manage_worktree", { operation: "list" }, "Listing worktrees"],
  ["manage_worktree", { operation: "exit" }, "Leaving the worktree"],
  ["manage_worktree", { operation: "remove", name: "settle-fix" }, "Removing worktree settle-fix"],
  ["manage_worktree", { operation: "prune" }, "Pruning worktrees"],
  ["manage_worktree", { operation: "adopt", path: "/src/lane" }, "Adopting worktree /src/lane"],
  ["manage_worktree", { operation: "dispose", id: "dlg_1" }, "Disposing dlg_1"],
  ["manage_worktree", { operation: "reticulate" }, "Using manage worktree: reticulate"],
  [
    "ask_user",
    { questions: [{ header: "Deploy", question: "Ship?", options: [{ label: "Yes", description: "Ship it." }] }] },
    "Asking a question",
  ],
  ["job_status", { target: "job_x" }, "Checking job_x"],
  ["job_list", {}, "Listing jobs"],
  ["job_stop", { target: "job_x" }, "Stopping job_x"],
  ["github__create_issue", {}, "Using github: create issue"],
  ["reindex_workspace", {}, "Using reindex workspace"],
])("says a running %s as %s", (toolName, args, progress) => {
  expect(toolStepProgress({ toolName, argumentsJSON: args ? JSON.stringify(args) : undefined })).toBe(progress);
});

test("says a running sweep as a worktree cleanup, never as an unnamed operation", () => {
  const call = (operation: string) => ({
    toolName: "manage_worktree",
    argumentsJSON: JSON.stringify({ operation }),
  });
  const running = toolStepProgress(call("sweep"));
  expect(running).not.toBe(toolStepProgress(call("unheard-of")).replace("unheard-of", "sweep"));
  // prune is the sweep's retired name; an old call keeps a line of its own.
  expect(running).not.toBe(toolStepProgress(call("prune")));
});

// A companion doc read is not an activation: the row names the doc it read,
// in the same "skill/doc" words the evidence body titles it.
test("reads a use_skill companion doc as reading the doc", () => {
  const args = JSON.stringify({ skill_name: "using-code-mode", doc: "references/api-reference.md" });
  expect(toolStepSummary({ toolName: "use_skill", argumentsJSON: args, output: "" })).toBe(
    "Read skill doc: using-code-mode/references/api-reference.md",
  );
  expect(toolStepProgress({ toolName: "use_skill", argumentsJSON: args })).toBe(
    "Reading skill doc: using-code-mode/references/api-reference.md",
  );
  // Without the skill name the doc path stands alone.
  const docOnly = JSON.stringify({ doc: "references/api-reference.md" });
  expect(toolStepSummary({ toolName: "use_skill", argumentsJSON: docOnly, output: "" })).toBe(
    "Read skill doc: references/api-reference.md",
  );
  expect(toolStepProgress({ toolName: "use_skill", argumentsJSON: docOnly })).toBe(
    "Reading skill doc: references/api-reference.md",
  );
});

test("names the skill or doc an on-demand outline kept after stripping its arguments", () => {
  expect(
    toolStepSummary({
      toolName: "use_skill",
      argumentsJSON: "",
      outlineMeta: { summaryTarget: "using-code-mode", summaryDetail: "references/api-reference.md" },
    }),
  ).toBe("Read skill doc: using-code-mode/references/api-reference.md");
});

test("strips the session's own directory from a running command", () => {
  expect(
    toolStepProgress(
      { toolName: "shell", argumentsJSON: JSON.stringify({ command: "cd /repo && make test" }) },
      { cwd: "/repo" },
    ),
  ).toBe("Running make test");
});

test("reads a tool name in words, hyphens and underscores alike", () => {
  expect(words("compact_context")).toBe("compact context");
  expect(words("foo-bar_baz")).toBe("foo bar baz");
  expect(toolStepSummary({ toolName: "foo-bar" })).toBe("Used foo bar");
});

test("says the count list_dir states, one entry or many", () => {
  const listed = (output: string) =>
    toolStepSummary({ toolName: "list_dir", argumentsJSON: JSON.stringify({ path: "a" }), output });
  expect(listed("b.go\t3\n\n1 entries")).toBe("Listed a · 1 entry");
  expect(listed("b.go\t3\nc.go\t4\n\n2 entries")).toBe("Listed a · 2 entries");
  // An empty directory is the count alone.
  expect(listed("0 entries")).toBe("Listed a · 0 entries");
  // A page of a longer listing counts the entries it returned.
  expect(listed("b.go\t3\nc.go\t4\n\n2 of 5 entries (offset 0) — more with list_dir(offset=2)")).toBe(
    "Listed a · 2 entries",
  );
  expect(listed("0 of 5 entries (offset 5) — more with list_directory(offset=5)")).toBe("Listed a · 0 entries");
  expect(
    listed(
      "b.go\t3\nc.go\t4\n\n0 entries (offset 2) — more with list_directory(offset=2)\nThe walk stopped after 2 entries once this page filled; total count was not enumerated.",
    ),
  ).toBe("Listed a · 0 entries");
  expect(
    listed(
      "b.go\t3\nc.go\t4\n\n2 entries (offset 0) — more with custom_list_dir(offset=2)\nThe walk stopped after 3 entries once this page filled; total count was not enumerated.",
    ),
  ).toBe("Listed a · 2 entries");
  expect(listed("d.go\t3\n\n1 of 5 entries (offset 4)")).toBe("Listed a · 1 entry");
  // An entry named like a count is an entry: only the footer, after the blank
  // line (or alone, for an empty directory), is the count.
  expect(listed("2 entries.md\t9\nb.go\t3\nc.go\t4\n\n3 entries")).toBe("Listed a · 3 entries");
  expect(listed("0 entries.md\t9\n\n1 of 4 entries (offset 3)")).toBe("Listed a · 1 entry");
  // A trailing newline after the footer still leaves it the last line.
  expect(listed("b.go\t3\nc.go\t4\n\n2 entries\n")).toBe("Listed a · 2 entries");
  // An entry named like a count is an entry even as the last line of an
  // output without the footer, which counts its lines.
  expect(listed("2 entries.md\t9\n")).toBe("Listed a · 1 entry");
  expect(listed("b.go\t3\nc.go\t4\n2 entries.md\t9")).toBe("Listed a · 3 entries");
  expect(listed("0 entries\nb.go\nc.go")).toBe("Listed a · 3 entries");
  // Only the whole footer is a count; an entry starting like a page's footer
  // is an entry.
  expect(listed("2 entries (notes)\t9\n")).toBe("Listed a · 1 entry");
  expect(listed("b.go\t3\n2 of 5 entries (draft)\t9")).toBe("Listed a · 2 entries");
  // The registry's repetition nudge, appended after a blank line, is not the
  // listing's last line.
  expect(
    listed(
      "b.go\t3\nc.go\t4\nd.go\t5\n\n3 entries\n\nYou have now made this same call and received the identical result 2 times in a row.",
    ),
  ).toBe("Listed a · 3 entries");
  // Without a footer, a nudge's lines aren't counted as entries.
  expect(
    listed("a.go\nb.go\n\nYou have now made this same call and received the identical result 2 times in a row."),
  ).toBe("Listed a · 2 entries");
  // An output without the count counts its lines.
  expect(listed("b.go\nc.go\n")).toBe("Listed a · 2 entries");
});

// The session's housekeeping tools, each in words of its own: what the call
// did, told from its arguments and, where its arguments can't say, from what
// the tool printed (agent/session_tools_notes.go, session_tools_goal.go,
// session_tools_compact.go). A running call says the same in the present.
const housekeeping = (toolName: string, args: Record<string, unknown>, output?: string) => ({
  toolName,
  argumentsJSON: JSON.stringify(args),
  ...(output === undefined ? {} : { output }),
});

test.each<[string, ToolStep, string, string]>([
  [
    "a note set",
    housekeeping("notes_agent_set", { note: "Drain first." }, "Agent note recorded."),
    "Updated its note",
    "Updating its note",
  ],
  // A note the schema rejected clears nothing: `note` is declared a string, so
  // the call never ran, and a row that cannot say falls back to the tool's
  // usual action while its body shows the offending argument.
  [
    "a note set to a wrong-typed value",
    housekeeping("notes_agent_set", { note: 42 }, "invalid arguments"),
    "Updated its note",
    "Updating its note",
  ],
  // A call that failed after the schema let its arguments through stored
  // nothing, so it reads as the tool's usual action however they look.
  [
    "a note cleared by a call that failed",
    {
      toolName: "notes_agent_set",
      argumentsJSON: JSON.stringify({ note: "", bogus: 1 }),
      error: "invalid arguments: additional properties 'bogus' not allowed",
    },
    "Updated its note",
    "Updating its note",
  ],
  // The cases a change to what a tool prints must break: each reads a real
  // recording (agent/testdata/toolwire/calls.json) rather than hand-built text.
  ["a note cleared", toolWireStep("call_notes_agent_set"), "Cleared its note", "Clearing its note"],
  // A row whose call's arguments were not retained reads the stored note its
  // result carried, the value the Notes panel shows.
  [
    "a result-only note cleared",
    { toolName: "notes_agent_set", output: "Agent note recorded.", raw: { agentNote: "" } },
    "Cleared its note",
    "Clearing its note",
  ],
  [
    "a result-only note set",
    { toolName: "notes_agent_set", output: "Agent note recorded.", raw: { agentNote: "Drain first." } },
    "Updated its note",
    "Updating its note",
  ],
  ["the notes read", toolWireStep("call_notes_read"), "Read the session notes", "Reading the session notes"],
  ["a labelled link added", toolWireStep("call_urls_add"), "Added link CI run", "Adding link CI run"],
  [
    "a link added with no label",
    housekeeping("urls_add", { url: "https://example.com/ci/42" }),
    "Added link https://example.com/ci/42",
    "Adding link https://example.com/ci/42",
  ],
  ["a link removed", toolWireStep("call_urls_remove"), "Removed a link", "Removing a link"],
  [
    "the goal completed",
    housekeeping("update_goal", { status: "complete" }, "Goal marked complete."),
    "Marked the goal complete",
    "Marking the goal complete",
  ],
  [
    "the goal blocked",
    housekeeping("update_goal", { status: "blocked", note: "Needs a credential." }, "Goal marked blocked."),
    "Marked the goal blocked",
    "Marking the goal blocked",
  ],
  [
    "a goal update with no goal set",
    toolWireStep("call_update_goal"),
    "Marked the goal complete · no goal set",
    "Marking the goal complete",
  ],
  [
    "a compaction asked for",
    housekeeping(
      "compact_context",
      { note_to_self: "Next: run the race detector." },
      "Note recorded. A compaction will run at the seam, honoring your instructions; your note will be handed back to you right after.",
    ),
    "Asked for a context compaction",
    "Asking for a context compaction",
  ],
  [
    "a compaction note cleared",
    toolWireStep("call_compact_context"),
    "Cleared its compaction note",
    "Clearing its compaction note",
  ],
  [
    // The tool reads a null reload_skills as no selection, like an absent one.
    "a compaction note cleared with a null reload_skills",
    housekeeping(
      "compact_context",
      { note_to_self: "", reload_skills: null },
      "Note cleared. No compaction requested.",
    ),
    "Cleared its compaction note",
    "Clearing its compaction note",
  ],
  [
    // An explicit null note is the tool's zero value: an empty note.
    "a compaction note cleared with a null note",
    housekeeping("compact_context", { note_to_self: null }, "Note cleared. No compaction requested."),
    "Cleared its compaction note",
    "Clearing its compaction note",
  ],
  [
    "a compaction note cleared with a null instructions",
    housekeeping(
      "compact_context",
      { note_to_self: "", compaction_instructions: null },
      "Note cleared. No compaction requested.",
    ),
    "Cleared its compaction note",
    "Clearing its compaction note",
  ],
  [
    // The tool compares the note with "", not with blank: a whitespace-only
    // note still asks for a compaction (agent/session_tools_compact.go).
    "a whitespace-only note",
    housekeeping("compact_context", { note_to_self: "   " }),
    "Asked for a context compaction",
    "Asking for a context compaction",
  ],
  // The schema declares both notes strings, so a wrong-typed one is a call the
  // registry rejected: it cleared nothing, and a row that cannot say reads as
  // the tool's usual action while its body shows the offending argument.
  [
    "a compaction note set to a wrong-typed value",
    housekeeping("compact_context", { note_to_self: 42 }),
    "Asked for a context compaction",
    "Asking for a context compaction",
  ],
  [
    "wrong-typed compaction instructions",
    housekeeping("compact_context", { note_to_self: "", compaction_instructions: 42 }),
    "Asked for a context compaction",
    "Asking for a context compaction",
  ],
  // A call that failed after the schema let its arguments through cleared
  // nothing, however empty its note looks.
  [
    "a compaction note cleared by a call that failed",
    {
      toolName: "compact_context",
      argumentsJSON: JSON.stringify({ note_to_self: "", bogus: 1 }),
      error: "invalid arguments: additional properties 'bogus' not allowed",
    },
    "Asked for a context compaction",
    "Asking for a context compaction",
  ],
  [
    // The registry's repetition note after a repeated identical call doesn't
    // hide what the call did.
    "a repeated compaction note clear",
    housekeeping(
      "compact_context",
      { note_to_self: "" },
      "Note cleared. No compaction requested.\n\nYou have now made this same call and received the identical result 2 times in a row.",
    ),
    "Cleared its compaction note",
    "Clearing its compaction note",
  ],
  [
    "an empty reload_skills selection, which still compacts",
    housekeeping("compact_context", { note_to_self: "", reload_skills: [] }),
    "Asked for a context compaction",
    "Asking for a context compaction",
  ],
  [
    "a wrong-typed reload_skills selection",
    housekeeping("compact_context", { note_to_self: "", reload_skills: 42 }),
    "Asked for a context compaction",
    "Asking for a context compaction",
  ],
  [
    "an empty note that reloads skills, which still compacts",
    housekeeping("compact_context", { note_to_self: "", reload_skills: ["go-testing"] }),
    "Asked for a context compaction",
    "Asking for a context compaction",
  ],
  [
    "an empty note that still asks for a compaction",
    housekeeping(
      "compact_context",
      { note_to_self: "", compaction_instructions: "Keep the drain analysis." },
      "Note cleared. A compaction will run at the seam, honoring your instructions; your note will be handed back to you right after.",
    ),
    "Asked for a context compaction",
    "Asking for a context compaction",
  ],
  ["the models listed", toolWireStep("call_model_list"), "Listed the available models", "Listing the available models"],
  ["more models listed", toolWireStep("call_model_list_next"), "Listed more models", "Listing more models"],
  [
    "evener's records checked",
    toolWireStep("call_doctor_evener"),
    "Checked evener's records 02wMz5Txv5aIxgf9yVdd0N · transcript",
    "Checking evener's records 02wMz5Txv5aIxgf9yVdd0N",
  ],
  [
    "a report to the parent",
    housekeeping("communicate", { message: "Found it." }),
    "Reported to its parent",
    "Reporting to its parent",
  ],
  [
    "a final report to the parent",
    housekeeping("communicate", { message: "Fixed.", end_turn: true }),
    "Reported to its parent · done",
    "Reporting to its parent",
  ],
])("words %s", (_, step, summary, progress) => {
  expect(toolStepSummary(step)).toBe(summary);
  expect(toolStepProgress(step)).toBe(progress);
});

// A run's line says what each call did, in the phrase its step line starts
// from: a call that only clears a note says so.
test("phrases a housekeeping call as its step line does", () => {
  expect(housekeepingAction("notes_agent_set", housekeeping("notes_agent_set", { note: "Drain first." }))).toBe(
    "updated its note",
  );
  expect(housekeepingAction("notes_agent_set", toolWireStep("call_notes_agent_set"))).toBe("cleared its note");
  // A wrong-typed note is a rejected call, so the run's line says what the tool
  // usually does, as the step's own line does.
  expect(housekeepingAction("notes_agent_set", housekeeping("notes_agent_set", { note: 42 }))).toBe("updated its note");
  expect(housekeepingAction("notes_agent_set", { raw: { agentNote: "" } })).toBe("cleared its note");
  expect(housekeepingAction("notes_agent_set", { raw: { agentNote: "Drain first." } })).toBe("updated its note");
  // A failed call cleared nothing: its step and run lines say the usual action.
  expect(
    housekeepingAction("notes_agent_set", {
      argumentsJSON: JSON.stringify({ note: "" }),
      error: "invalid arguments",
    }),
  ).toBe("updated its note");
  expect(housekeepingAction("compact_context", toolWireStep("call_compact_context"))).toBe(
    "cleared its compaction note",
  );
  // A wrong-typed note is a rejected call, so the run's line says what the tool
  // usually does, as the step's own line does.
  expect(housekeepingAction("compact_context", housekeeping("compact_context", { note_to_self: 42 }))).toBe(
    "asked for a context compaction",
  );
  expect(
    housekeepingAction(
      "compact_context",
      housekeeping("compact_context", { note_to_self: "", compaction_instructions: "Keep it." }),
    ),
  ).toBe("asked for a context compaction");
  expect(housekeepingAction("urls_add", housekeeping("urls_add", { url: "https://x" }))).toBe("added a link");
  expect(housekeepingAction("shell", housekeeping("shell", {}))).toBeUndefined();
  // A step whose arguments and output are gone (a summary-only row) can't
  // tell a clear from a set, so it says what the tool usually does.
  expect(housekeepingAction("notes_agent_set", {})).toBe("updated its note");
  expect(housekeepingAction("compact_context", {})).toBe("asked for a context compaction");
});

// What a notes_agent_set body shows: the note the call left, as written, and
// the tool's confirmation only when the body does not already show the note.
// Both surfaces read this one decision (the web's NotesAgentSetBody and the
// phone's step evidence), so the two bodies cannot tell different stories.
test("decides what a notes_agent_set body shows", () => {
  const note = "Mission.\nNow: working.";
  const nudge = "You have now made this same call and received the identical result 2 times in a row.";

  // The stored whiteboard leads; the argument copy and the routine
  // confirmation fall away.
  expect(
    agentNoteBody({
      argumentsJSON: JSON.stringify({ note: "older argument copy" }),
      output: "Agent note recorded.",
      raw: { agentNote: note },
    }),
  ).toEqual({ known: true, note });
  // A row whose arguments were not retained still shows what the note says.
  expect(agentNoteBody({ output: "Agent note recorded.", raw: { agentNote: note } })).toEqual({ known: true, note });
  // Before the result, the note the call asked to store.
  expect(agentNoteBody({ argumentsJSON: JSON.stringify({ note }) })).toEqual({ known: true, note });
  // A known note hides the routine confirmation, but not the registry's
  // repetition nudge after the blank line.
  expect(
    agentNoteBody({
      argumentsJSON: JSON.stringify({ note }),
      output: `Agent note recorded.\n\n${nudge}`,
      raw: { agentNote: note },
    }),
  ).toEqual({ known: true, note, output: nudge });
  // A cleared note is a known blank: the row's own words say it, and the body
  // shows no note and no confirmation.
  expect(
    agentNoteBody({
      argumentsJSON: JSON.stringify({ note: "" }),
      output: "Agent note recorded.",
      raw: { agentNote: "" },
    }),
  ).toEqual({ known: true });
  // A whitespace-only note is the clearing value the server normalizes to.
  expect(agentNoteBody({ argumentsJSON: JSON.stringify({ note: "  " }), raw: { agentNote: "" } })).toEqual({
    known: true,
  });
  // An unknown note paints the confirmation, and only that: neither arguments
  // nor a stored note says what the note now is.
  expect(agentNoteBody({ output: "Agent note recorded." })).toEqual({
    known: false,
    output: "Agent note recorded.",
  });
  // A failed call stored nothing, so the note it asked to store is not what
  // the note now says; the body paints the call's own arguments, the only
  // place that note survives.
  expect(
    agentNoteBody({ argumentsJSON: JSON.stringify({ note: "Drain first." }), error: "invalid arguments" }),
  ).toEqual({ known: false, rawArguments: JSON.stringify({ note: "Drain first." }) });
  // A confirmation is a body of its own, so a failed call that printed one
  // paints it instead of the arguments.
  expect(
    agentNoteBody({
      argumentsJSON: JSON.stringify({ note: "Drain first." }),
      error: "invalid arguments",
      output: "Bad note.",
    }),
  ).toEqual({ known: false, output: "Bad note." });
  // Argument text that decoded to no fields paints as it was sent, whether or
  // not the note is known: the body never hides the call's only content.
  expect(agentNoteBody({ argumentsJSON: "{", raw: { agentNote: note } })).toEqual({
    known: true,
    note,
    rawArguments: "{",
  });
});

// The rest of a notes_agent_set body: the call's intent when the row's line
// does not already say it, and the arguments the note and intent do not
// consume. Both clients read this one split, so a differing intent and a
// malformed argument reach the phone's evidence as they reach the web's body.
test("separates a notes_agent_set call's intent from the row's line", () => {
  const note = "Mission.";
  // An intent the row already states is consumed, not repeated. The comparison
  // is trimmed, like ToolRow's stated-intent rule.
  expect(
    agentNoteBody({
      argumentsJSON: JSON.stringify({ note, intent: "Why the row says so." }),
      description: "Why the row says so.",
    }),
  ).toEqual({ known: true, note });
  expect(
    agentNoteBody({
      argumentsJSON: JSON.stringify({ note, intent: "  Why the row says so.  " }),
      description: "  Why the row says so.\n",
    }),
  ).toEqual({ known: true, note });
  // An intent that differs from the row's line paints as the call's own.
  expect(
    agentNoteBody({
      argumentsJSON: JSON.stringify({ note, intent: "A different reason." }),
      description: "Row words.",
    }),
  ).toEqual({ known: true, note, intent: "A different reason." });
  // A failed call that paints its intent paints no arguments beside it: the
  // body has something to show, so it does not repeat the call's JSON.
  expect(
    agentNoteBody({
      argumentsJSON: JSON.stringify({ note, intent: "A different reason." }),
      description: "Row words.",
      error: "invalid arguments",
    }),
  ).toEqual({ known: false, intent: "A different reason." });
  // A row with no stated intent has nothing to agree with, so the call's
  // intent shows; a blank one is consumed but never painted.
  expect(agentNoteBody({ argumentsJSON: JSON.stringify({ note, intent: "Only here." }), description: "  " })).toEqual({
    known: true,
    note,
    intent: "Only here.",
  });
  expect(agentNoteBody({ argumentsJSON: JSON.stringify({ note, intent: "  " }) })).toEqual({ known: true, note });
});

// The body intent rule on its own: the call's intent, unless it is blank or
// already the row's stated intent (its description, blank meaning none).
test("shows an intent argument only when the row does not already say it", () => {
  expect(intentTextOf({ description: "Row words." }, "A different reason.")).toBe("A different reason.");
  expect(intentTextOf({}, "Only here.")).toBe("Only here.");
  expect(intentTextOf({ description: "  " }, "Only here.")).toBe("Only here.");
  expect(intentTextOf({ description: "Row words." }, "Row words.")).toBeUndefined();
  expect(intentTextOf({ description: " Row words.\n" }, "  Row words. ")).toBeUndefined();
  expect(intentTextOf({ description: "Row words." }, "  ")).toBeUndefined();
  expect(intentTextOf({}, undefined)).toBeUndefined();
});

// A delegate call's line is its stated intent, read through the one
// stated-intent rule: trimmed, and blank counts as absent, so the call falls
// back to the tool in words. Deriving the expectation from statedIntentOf is
// the point - this reader must move with the rule, not restate it.
test("a delegate call's line follows the one stated-intent rule", () => {
  const step = (description?: string): ToolStep => ({ toolName: "delegate", argumentsJSON: "", description });

  // A stated intent is the line, trimmed.
  expect(delegateSummary(step("Draft the release note."))).toBe("Draft the release note.");
  // Whatever the one rule calls a stated intent is what this reader paints;
  // anything it calls absent falls back to the tool in words.
  for (const description of [undefined, "", "   \n\t", "  Draft  ", "  Draft the release note.\n", "Draft"]) {
    expect(delegateSummary(step(description))).toBe(
      statedIntentOf({ description }) ?? fallbackToolSummary(step(description)),
    );
  }
  // A blank description states no intent at all, so the line reads as the
  // tool rather than as an empty row, exactly like a call with no description.
  expect(delegateSummary(step("   \n\t"))).toBe(delegateSummary(step(undefined)));
  expect(delegateSummary(step("   \n\t")).length).toBeGreaterThan(0);
});

test("keeps a notes_agent_set call's unconsumed arguments as leftovers", () => {
  const note = "Mission.";
  // A wrong-typed note is not the note the call stored, so it survives as
  // evidence instead of vanishing.
  expect(agentNoteBody({ argumentsJSON: JSON.stringify({ note: 42 }) })).toEqual({
    known: false,
    leftovers: { note: 42 },
  });
  // A key the tool does not define at all.
  expect(agentNoteBody({ argumentsJSON: JSON.stringify({ note, stray: true }) })).toEqual({
    known: true,
    note,
    leftovers: { stray: true },
  });
  // The keys the body consumes never land there.
  expect(agentNoteBody({ argumentsJSON: JSON.stringify({ note }) })).toEqual({ known: true, note });
  // A wrong-typed intent is not the intent the row consumes, so it is left over.
  expect(agentNoteBody({ argumentsJSON: JSON.stringify({ note, intent: 7 }) })).toEqual({
    known: true,
    note,
    leftovers: { intent: 7 },
  });
  // A result-only row has no arguments to leave over.
  expect(agentNoteBody({ raw: { agentNote: note } })).toEqual({ known: true, note });
});

test("update_goal produces distinct summaries across active, unconfigured, and terminal states", () => {
  const activeStep = housekeeping("update_goal", { status: "complete" }, "Goal marked complete.");
  const activeComplete = toolStepSummary(activeStep);
  const noGoal = toolStepSummary(
    housekeeping(
      "update_goal",
      { status: "complete" },
      "No goal is active for this session (none was set at launch)...",
    ),
  );
  const alreadyComplete = toolStepSummary(
    housekeeping(
      "update_goal",
      { status: "blocked" },
      "The goal for this session is already terminal (complete); nothing recorded — this tool only updates an active goal.",
    ),
  );
  const alreadyBlockedStep = housekeeping(
    "update_goal",
    { status: "complete" },
    "The goal for this session is already terminal (blocked); nothing recorded — this tool only updates an active goal.",
  );
  const alreadyBlocked = toolStepSummary(alreadyBlockedStep);

  // All 4 summaries must be distinct.
  const summaries = new Set([activeComplete, noGoal, alreadyComplete, alreadyBlocked]);
  expect(summaries.size).toBe(4);

  // An already-blocked goal called with status: "complete" must not report a
  // status it did not set: its verb says the goal was left alone, where an
  // active goal's verb names the status the call recorded.
  expect(toolStepWords(alreadyBlockedStep).verb).not.toBe(toolStepWords(activeStep).verb);
});

// A call whose arguments the hub didn't send can't say it only clears a
// note, so it says what the tool usually does, running and done alike.
test("says notes_agent_set's usual lines when its arguments are missing", () => {
  const missing = { toolName: "notes_agent_set" };
  const set = housekeeping("notes_agent_set", { note: "Drain first." });
  const cleared = toolWireStep("call_notes_agent_set");
  expect(toolStepProgress(missing)).toBe(toolStepProgress(set));
  expect(toolStepSummary(missing)).toBe(toolStepSummary(set));
  expect(toolStepProgress(missing)).not.toBe(toolStepProgress(cleared));
  expect(toolStepSummary(missing)).not.toBe(toolStepSummary(cleared));
});

test("says compact_context's usual lines when its arguments are missing", () => {
  expect(toolStepProgress({ toolName: "compact_context" })).toBe("Asking for a context compaction");
  expect(toolStepSummary({ toolName: "compact_context" })).toBe("Asked for a context compaction");
});

test("editFileSummary aggregates multi-edit and legacy edits and omits detail when malformed", () => {
  const editStep = (args: Record<string, unknown>) =>
    toolStepSummary({ toolName: "edit_file", argumentsJSON: JSON.stringify(args) });

  expect(
    editStep({
      file_path: "a.go",
      edits: [
        { old_string: "one\ntwo", new_string: "uno" },
        { old_string: "alpha", new_string: "beta\ngamma" },
      ],
    }),
  ).toBe("Edited a.go · +3 -3");

  expect(
    editStep({
      file_path: "a.md",
      edits: [{ old_string: "-- heading", new_string: "++ heading" }],
    }),
  ).toBe("Edited a.md · +1 -1");

  expect(
    editStep({
      file_path: "a.go",
      old_string: "one\ntwo",
      new_string: "uno",
    }),
  ).toBe("Edited a.go · +1 -2");

  expect(editStep({ file_path: "a.go" })).toBe("Edited a.go");
  expect(editStep({ file_path: "a.go", edits: [null] })).toBe("Edited a.go");
  expect(editStep({ file_path: "a.go", edits: "not-json" })).toBe("Edited a.go");
  expect(editStep({ file_path: "a.go", edits: [{ old_str: "a", new_str: "b" }] })).toBe("Edited a.go");
});

test("an outlined single-file step falls back to its summary target", () => {
  for (const toolName of ["read_file", "write_file", "edit_file"]) {
    expect(filePathArg({ toolName, argumentsJSON: "", outlineMeta: { summaryTarget: "agent/tree.go" } })).toBe(
      "agent/tree.go",
    );
  }
  // A tool that names no single file keeps reading only its arguments.
  expect(
    filePathArg({ toolName: "grep", argumentsJSON: "", outlineMeta: { summaryTarget: "agent/tree.go" } }),
  ).toBeUndefined();
  // Explicit arguments still win over the indexed target.
  expect(
    filePathArg({
      toolName: "write_file",
      argumentsJSON: JSON.stringify({ file_path: "docs/a.md" }),
      outlineMeta: { summaryTarget: "agent/tree.go" },
    }),
  ).toBe("docs/a.md");
});

test("an outlined step keeps a target only its stripped arguments could have named", () => {
  // A row written before the producer stopped substituting the tool name for a
  // file it could not extract: the surviving arguments name no file, so the
  // target beside them is not a path.
  expect(
    filePathArg({
      toolName: "write_file",
      argumentsJSON: `{"file_path":"agent/tr`,
      outlineMeta: { summaryTarget: "write_file" },
    }),
  ).toBeUndefined();
  // A legacy edit_file names its file inside the patch its arguments carry.
  const patch = "*** Begin Patch\n*** Update File: agent/tree.go\n@@\n-old\n+new\n*** End Patch";
  expect(
    filePathArg({
      toolName: "edit_file",
      argumentsJSON: JSON.stringify({ patch }),
      outlineMeta: { summaryTarget: "agent/tree.go" },
    }),
  ).toBe("agent/tree.go");
});

// A run_code step's line is its stated intent (or the phase the cell last
// entered), followed by what the decoded code-call evidence says it did.
const RUN_CODE_RAW = {
  code_call: {
    outer_call_id: "call_code_1",
    result_ordinal: 0,
    status: "completed",
    duration_ms: 1400,
    phases: [
      { phase: "load", timestamp_ms: 1700000000000 },
      { phase: "verify", timestamp_ms: 1700000000500 },
    ],
    tool_calls: [
      { tool: "read_file", intent: "Reading config", ok: true, duration_ms: 12 },
      { tool: "grep", ok: true, duration_ms: 9 },
      { tool: "shell", ok: false, duration_ms: 8 },
    ],
    llm_calls: [
      { actual_route: "openai/gpt-mini", status: "ok", total_tokens: 195 },
      { intent: "Checking the patch", status: "error" },
    ],
    agent_calls: [{ delegate_id: "dlg_1", agent_type: "reviewer", status: "completed" }],
  },
};

test("counts a run_code step under the code family", () => {
  expect(toolFamily("run_code")).toBe("code");
});

test("says a run_code step as its intent and the work its decoded evidence records", () => {
  const step = {
    toolName: "run_code",
    argumentsJSON: JSON.stringify({ code: "return 1" }),
    description: "Inspect the settle path",
    raw: RUN_CODE_RAW,
  };
  expect(toolStepWords(step)).toEqual({
    verb: "Ran code: Inspect the settle path",
    detail: "3 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent",
  });
  expect(toolStepSummary(step)).toBe(
    "Ran code: Inspect the settle path · 3 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent",
  );
});

test("falls back to the cell's latest phase when a run_code step states no intent", () => {
  const step = { toolName: "run_code", raw: RUN_CODE_RAW };
  expect(toolStepSummary(step)).toBe("Ran code: verify · 3 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent");
  expect(toolStepProgress(step)).toBe("Running code: verify");
});

test("a run_code summary counts omitted records after the retained work", () => {
  const step = {
    toolName: "run_code",
    raw: { code_call: { omitted_calls: 2, tool_calls: [{ tool: "read_file", ok: true }] } },
  };
  expect(toolStepWords(step)).toEqual({ verb: "Ran code", detail: "1 tool, 2 records omitted" });
});

test("says a run_code step with neither intent nor evidence as plain words", () => {
  expect(toolStepSummary({ toolName: "run_code" })).toBe("Ran code");
  expect(toolStepProgress({ toolName: "run_code" })).toBe("Running code");
  // A raw state from a daemon before code-call evidence existed.
  expect(toolStepSummary({ toolName: "run_code", raw: { ok: true } })).toBe("Ran code");
});

test("a stated intent wins over the recorded phase, with no counts before evidence arrives", () => {
  expect(toolStepProgress({ toolName: "run_code", description: "Load the rows" })).toBe("Running code: Load the rows");
  expect(toolStepSummary({ toolName: "run_code", description: "Load the rows" })).toBe("Ran code: Load the rows");
});

test("a stripped run_code row reads the same from its outline summary", () => {
  // An outlined row has no raw state: the indexed summary carries the phase
  // and counts the full row derived from code_call.
  const step = {
    toolName: "run_code",
    outlineMeta: {
      summaryTarget: "verify",
      summaryDetail: "3 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent",
    },
  };
  expect(toolStepSummary(step)).toBe("Ran code: verify · 3 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent");
  expect(toolStepProgress(step)).toBe("Running code: verify");
});

test("an outlined run_code row's legacy tool-name target is not read as a phase", () => {
  // Outlines written before run_code indexed a phase used the tool name as the
  // generic target. That placeholder must not surface as "Ran code: run_code".
  const step = {
    toolName: "run_code",
    outlineMeta: {
      summaryTarget: "run_code",
      summaryDetail: "3 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent",
    },
  };
  expect(toolStepSummary(step)).toBe("Ran code · 3 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent");
  expect(toolStepProgress(step)).toBe("Running code");
});

test("code-call evidence outranks the indexed outline summary", () => {
  const step = {
    toolName: "run_code",
    raw: RUN_CODE_RAW,
    outlineMeta: {
      summaryTarget: "load",
      summaryDetail: "9 tools",
    },
  };
  expect(toolStepSummary(step)).toBe("Ran code: verify · 3 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent");
});

test("a stated intent outranks the outlined phase", () => {
  const step = {
    toolName: "run_code",
    description: "Inspect the settle path",
    outlineMeta: { summaryTarget: "verify" },
  };
  expect(toolStepSummary(step)).toBe("Ran code: Inspect the settle path");
  expect(toolStepProgress(step)).toBe("Running code: Inspect the settle path");
});
