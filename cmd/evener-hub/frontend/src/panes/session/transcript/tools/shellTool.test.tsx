import type { ActivityJob, ActivityTree } from "@evener/appwire-client";
import { buildEntityView, stripRedundantCd, TOOL_BODY_MAX_CHARS, tailFold, toolExitCode } from "@evener/appwire-client";
import { connectJobOutputPeer } from "@evener/appwire-client/testing/jobOutputPeer";
import { activityChangedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { afterEach, beforeAll, beforeEach, describe, expect, test, vi } from "vitest";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../../../stores/connection";
import { useSessionActivity } from "../../../../stores/sessionActivity";
import {
  activityClient,
  activityContext,
  activityJob,
  activitySummary,
} from "../../../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "../../../../stores/threads";
import { EntityViewsProvider } from "../../../../transcriptDisplay/entityViews";
import { NOW_TICK_MS, SessionNowContext, useNowTick } from "../../liveness";
import { SUMMARY_ENTITY_JOB, summaryEntityView } from "../entityView.testFixture";
import { toolRendererFor } from "../toolRenderers";
import { useEntityView } from "../useEntityView";
import "./shellTool";
import type { ItemModel, ThreadModel } from "@evener/appwire-client";

// The pane registry registers on import, so opening a pane in a test needs
// the session index loaded first (EntityRef.test.tsx's own pattern).
beforeAll(async () => {
  await import("../../");
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  resetConnectionStoreForTests();
  resetWorkspaceStoreForTests();
});

beforeEach(() => {
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
});

// Mirrors fileOpenBeside.test.tsx's own seedThreadCwd - the by-ref threads
// store selector ShellBody and ToolCallItem's summary() call site both read.
function seedThreadCwd(ref: string, cwd: string): void {
  const model = { ref, cwd, turns: [] } as unknown as ThreadModel;
  threadsStore.setState({ threads: new Map([[ref, model]]) });
}

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

function withCommand(command: string, overrides: Partial<ItemModel> = {}): ItemModel {
  return item({ toolName: "shell", argumentsJSON: JSON.stringify({ command }), ...overrides });
}

function outputCode(container: HTMLElement): HTMLElement | null {
  const codes = container.querySelectorAll("code");
  return codes.item(codes.length - 1);
}

// --- summary ----------------------------------------------------------

// The summary leads with its verb and ends with the command, verbatim, with
// nothing after it: no result or exit-code suffix.
function expectSummaryEndsWithCommand(summary: string, command: string) {
  expect(summary.endsWith(` ${command}`)).toBe(true);
  expect(summary.length).toBeGreaterThan(command.length + 1);
}

test("summary: leads with the command, no result suffix on a clean run", () => {
  const d = toolRendererFor("shell");
  // agent/session_tools_shell.go formatShellResult's own footer shape.
  const out = "ok  \tagent/... 0.4s\n[exit 0]";
  expectSummaryEndsWithCommand(d.summary(withCommand("go test ./...", { output: out })), "go test ./...");
  // A typed clean exit adds no suffix either.
  expectSummaryEndsWithCommand(d.summary(withCommand("go test ./...", { exitCode: 0 })), "go test ./...");
});

// A2: the exit code stops being the summary's headline. The row's small inline
// exit mark (exitCode(), via the shared isExitOnly rule) announces a nonzero
// exit; the number's one home is the real text at the tail of the expanded body
// (the captured output's own "[exit N]" footer, per
// agent/session_tools_shell.go's formatShellResult).

test("summary: a nonzero exit is NOT in the summary text - the inline mark carries that signal", () => {
  const d = toolRendererFor("shell");
  const out = "some output\n[exit 1]";
  expectSummaryEndsWithCommand(d.summary(withCommand("false", { output: out })), "false");
});

test("toolExitCode: a nonzero exit parsed from the output footer", () => {
  expect(toolExitCode(withCommand("false", { output: "some output\n[exit 1]" }))).toBe(1);
});

test("toolExitCode: a clean exit", () => {
  expect(toolExitCode(withCommand("true", { output: "x\n[exit 0]" }))).toBe(0);
});

test("toolExitCode: undefined when no exit code is detectable at all (still running/backgrounded)", () => {
  expect(toolExitCode(withCommand("sleep 10", { output: "still going" }))).toBeUndefined();
});

test("summary: no footer at all (still running, or backgrounded) shows no exit suffix", () => {
  const d = toolRendererFor("shell");
  expectSummaryEndsWithCommand(d.summary(withCommand("sleep 10", { output: "partial output so far" })), "sleep 10");
});

test("toolExitCode: also recognizes the buffered-execenv fallback's differently-shaped trailer (no brackets)", () => {
  // agent/session_tools_shell.go's runBufferedShell path (used when the
  // execution environment doesn't support streaming) has no StateResult/
  // bracketed footer at all - it ends in a bare
  // "exit_code=N duration_ms=N timed_out=bool" line instead.
  const out = "stdout here\nexit_code=2 duration_ms=15 timed_out=false";
  expect(toolExitCode(withCommand("false", { output: out }))).toBe(2);
});

// The shell family gate: a non-shell tool that echoes an "[exit N]" footer in
// its OWN output is not a shell call, so the resolver does not read it as an
// exit. (The typed field wins regardless of family.)
test("toolExitCode: a non-shell tool's echoed footer is not an exit", () => {
  expect(toolExitCode(item({ toolName: "grep", output: "matches\n[exit 3]" }))).toBeUndefined();
});

// The descriptor declares NO failure on its own (Jesse, 2026-10-16): a nonzero
// exit is the inline mark's signal, never a failure.
test("failed: the shell descriptor declares no failure hook - the exit is the inline mark, not a failure", () => {
  const d = toolRendererFor("shell");
  expect(d.failed).toBeUndefined();
});

// Truncation is the ROW's presentation job, not the descriptor's: the row
// middle-truncates when collapsed, and expanded shell rows drop the summary
// entirely (the body renders the command pretty-printed), so the summary
// hands over the whole command (Jesse's review call - an 80-char descriptor
// clip made the full command unreachable).
test("summary: a long command passes through UNCLIPPED - truncation is the row's job", () => {
  const d = toolRendererFor("shell");
  const longCmd = "x".repeat(100);
  expectSummaryEndsWithCommand(d.summary(withCommand(longCmd)), longCmd);
});

test("summary: falls back to the `cmd` arg key when `command` is absent", () => {
  const d = toolRendererFor("shell");
  const args = JSON.stringify({ cmd: "ls" });
  expectSummaryEndsWithCommand(d.summary(item({ toolName: "shell", argumentsJSON: args })), "ls");
});

test("summary: strips the redundant cd-cwd prefix when a ToolSummaryContext cwd is given", () => {
  const d = toolRendererFor("shell");
  const summary = d.summary(withCommand("cd /Users/jesse/work && make test"), { cwd: "/Users/jesse/work" });
  expectSummaryEndsWithCommand(summary, "make test");
  expect(summary).not.toContain("/Users/jesse/work");
});

test("summary: with no context (or no cwd), the prefix passes through unstripped", () => {
  const d = toolRendererFor("shell");
  expectSummaryEndsWithCommand(
    d.summary(withCommand("cd /Users/jesse/work && make test")),
    "cd /Users/jesse/work && make test",
  );
});

test("exec_command and run_shell_command alias to the same descriptor as shell", () => {
  const shell = toolRendererFor("shell");
  expect(toolRendererFor("exec_command")).toBe(shell);
  expect(toolRendererFor("run_shell_command")).toBe(shell);
});

// --- autoExpand: none ---------------------------------------------------
// An exit-only command does not auto-open its row: the exit earns the small
// inline mark, and the reader opens the row to read the output. The shell
// descriptor therefore carries no autoExpand at all.

test("autoExpand: the shell descriptor never auto-opens a row, clean or failed", () => {
  const d = toolRendererFor("shell");
  expect(d.autoExpand).toBeUndefined();
});

// --- typed exitCode (wire-honesty spec Part A) ----------------------------
// The daemon now promotes a shell call's process exit code onto the settled
// item as ItemModel.exitCode. That typed number is the primary signal; the
// output-footer text heuristic above stays only as the old-daemon fallback
// (every test above carries no exitCode, so those now exercise that fallback).

test("toolExitCode: the typed exitCode wins over a conflicting output footer", () => {
  // Typed 0 (clean) must not be overridden by a stray bracketed "[exit 5]" in
  // the command's own output text — the structured field is authoritative.
  const clean = withCommand("make test", { exitCode: 0, output: "done\n[exit 5]" });
  expect(toolExitCode(clean)).toBe(0);
});

test("toolExitCode: a typed nonzero exitCode with no footer text", () => {
  expect(toolExitCode(withCommand("make test", { exitCode: 2, output: "boom" }))).toBe(2);
});

// --- body -----------------------------------------------------------------

test("the command reads straight from a settled item's own argumentsJSON (the model preserves it through item/completed - see R2)", () => {
  const d = toolRendererFor("shell");
  const settled = item({
    toolName: "shell",
    argumentsJSON: JSON.stringify({ command: "echo settled" }),
    output: "settled\n[exit 0]",
  });
  expectSummaryEndsWithCommand(d.summary(settled), "echo settled");
});

test("body renders the raw formatted command above the existing output block", () => {
  const Body = toolRendererFor("shell").body!;
  const raw = "cd /tmp && printf '%s\\n' \"$HOME\"";
  const { container } = render(<Body item={withCommand(raw, { output: "ok\n[exit 0]" })} live={false} />);
  const codes = Array.from(container.querySelectorAll("code"));
  expect(codes).toHaveLength(2);
  expect(codes[0]?.textContent).toContain("cd /tmp &&");
  expect(codes[0]?.textContent).toContain("printf '%s\\n' \"$HOME\"");
  expect(codes[1]?.textContent).toContain("ok");
  expect(container.textContent).not.toContain("$ ");
});

// The typed exit code's one home is the captured output's trailing footer — but
// the wire carries the two independently, and an output can exist with NO exit
// trailer of either shape while the typed ItemModel.exitCode is present (a
// stored transcript predating footer-baking replayed by a newer daemon, a
// buffered path that lost its line). With the row's hover title retired, the
// body is the number's only home, so it synthesizes the daemon's own footer
// shape for exactly that gap.
test("body appends the daemon's exit footer when the typed exit code has no trailer in the output", () => {
  const Body = toolRendererFor("shell").body!;
  const { container } = render(<Body item={withCommand("false", { output: "boom", exitCode: 2 })} live={false} />);
  expect(container.textContent).toContain("boom");
  expect(container.textContent).toContain("[exit 2]");
});

test("body never duplicates the exit footer the output already carries", () => {
  const Body = toolRendererFor("shell").body!;
  const { container } = render(
    <Body item={withCommand("false", { output: "done\n[exit 5]", exitCode: 5 })} live={false} />,
  );
  expect(container.textContent?.match(/\[exit 5\]/g)).toHaveLength(1);
});

test("body's synthesized exit footer is display-only - Copy output keeps the raw evidence", async () => {
  const user = userEvent.setup();
  const writeText = vi.spyOn(navigator.clipboard, "writeText");
  const Body = toolRendererFor("shell").body!;
  render(<Body item={withCommand("false", { output: "boom", exitCode: 2 })} live={false} />);

  await user.click(screen.getByRole("button", { name: "Copy output" }));
  expect(writeText).toHaveBeenCalledExactlyOnceWith("boom");
});

// job-control.md:1012 - a signalled job (cancelled/stopped/run_timeout) carries
// exit_code -1 as a SENTINEL, "not a shell code", and formatShellResult
// deliberately omits it from the footer for exactly that reason. The synthesis
// must respect the same line: a runtime-limited stop is told by its own footer
// words, never fabricated as an ordinary exit.
test("body never fabricates a footer for the -1 sentinel of a signalled job", () => {
  const Body = toolRendererFor("shell").body!;
  const { container } = render(
    <Body item={withCommand("make build", { output: "partial output", exitCode: -1 })} live={false} />,
  );
  expect(container.textContent).toContain("partial output");
  expect(container.textContent).not.toContain("exit -1");
});

// A command's own stdout can print "exit_code=N" mid-stream (a test runner
// echoing its result token, say); that is not a trailer, and the shape-aware
// gate must not let it suppress the authoritative typed footer.
test("body still synthesizes when a bare exit_code= token is only echoed mid-stream", () => {
  const Body = toolRendererFor("shell").body!;
  const { container } = render(
    <Body item={withCommand("false", { output: "checking exit_code=0 ok\nboom", exitCode: 2 })} live={false} />,
  );
  expect(container.textContent).toContain("exit_code=0");
  expect(container.textContent).toContain("[exit 2]");
});

// The buffered-env trailer counts only as the output's FINAL line. When a
// genuine one disagrees with the typed code, the raw text stays verbatim AND
// the authoritative typed footer is synthesized beside it; when they agree,
// nothing is added.
test("body treats a genuine buffered trailer on the final line as authoritative only when it matches the typed code", () => {
  const Body = toolRendererFor("shell").body!;
  const disagree = render(
    <Body
      item={withCommand("false", {
        output: "stdout here\nexit_code=0 duration_ms=15 timed_out=false",
        exitCode: 2,
      })}
      live={false}
    />,
  );
  expect(disagree.container.textContent).toContain("exit_code=0");
  expect(disagree.container.textContent).toContain("[exit 2]");
  disagree.unmount();

  const agree = render(
    <Body
      item={withCommand("false", {
        output: "stdout here\nexit_code=2 duration_ms=15 timed_out=false",
        exitCode: 2,
      })}
      live={false}
    />,
  );
  expect(agree.container.textContent).toContain("exit_code=2");
  expect(agree.container.textContent).not.toContain("[exit 2]");
});

test("body copies the exact raw command", async () => {
  const user = userEvent.setup();
  const writeText = vi.spyOn(navigator.clipboard, "writeText");
  const Body = toolRendererFor("shell").body!;
  const raw = "cd /tmp &&  printf '%s\\n' \"$HOME\"";
  render(<Body item={withCommand(raw, { output: "ok" })} live={false} />);

  await user.click(screen.getByRole("button", { name: "Copy command" }));
  expect(writeText).toHaveBeenCalledExactlyOnceWith(raw);
});

test("body strips the redundant cd-cwd prefix from the rendered command block", () => {
  seedThreadCwd("ref_a", "/Users/jesse/work");
  const Body = toolRendererFor("shell").body!;
  const { container } = render(
    <Body item={withCommand("cd /Users/jesse/work && make test", { output: "" })} live={false} sessionRef="ref_a" />,
  );
  expect(container.querySelector("code")?.textContent).toBe("make test");
});

test("body's Copy command affordance still copies the ORIGINAL command (display-only strip)", async () => {
  seedThreadCwd("ref_a", "/Users/jesse/work");
  const user = userEvent.setup();
  const writeText = vi.spyOn(navigator.clipboard, "writeText");
  const Body = toolRendererFor("shell").body!;
  const raw = "cd /Users/jesse/work && make test";
  render(<Body item={withCommand(raw, { output: "" })} live={false} sessionRef="ref_a" />);

  await user.click(screen.getByRole("button", { name: "Copy command" }));
  expect(writeText).toHaveBeenCalledExactlyOnceWith(raw);
});

test("all bash-family tool bodies render ANSI SGR output as styled text", () => {
  for (const toolName of ["shell", "exec_command", "run_shell_command"]) {
    const Body = toolRendererFor(toolName).body!;
    const { container, unmount } = render(
      <Body item={item({ toolName, output: "\u001b[32mPASS\u001b[0m" })} live={false} />,
    );

    expect(container.querySelector("code")?.textContent).toBe("PASS");
    expect(container.querySelector('[data-ansi-fg="green"]')?.textContent).toBe("PASS");
    unmount();
  }
});

test("a live shell tail never starts inside an ANSI sequence", () => {
  const Body = toolRendererFor("shell").body!;
  // The naive 8,000-code-unit cut lands on the "3" in ESC[32m.
  const output = `${"p".repeat(50)}\u001b[32m${"K".repeat(7_997)}`;
  const { container } = render(<Body item={withCommand("long-running", { output })} live />);

  expect(outputCode(container)?.textContent).toBe("K".repeat(7_997));
  expect(container.querySelector('[data-ansi-fg="green"]')?.textContent).toBe("K".repeat(7_997));
  expect(container.textContent).not.toContain("[32m");
});

test("a settled shell tail restores styling that began before the retained output", () => {
  const Body = toolRendererFor("shell").body!;
  const output = `plain\u001b[32m${"x".repeat(8_100)}KEPT\u001b[0m`;
  const { container } = render(<Body item={withCommand("long-run", { output })} live={false} />);

  expect(outputCode(container)?.textContent).toBe(
    `earlier output not retained — showing the last 8,000 chars\n${"x".repeat(7_992)}KEPT`,
  );
  expect(container.querySelector('[data-ansi-fg="green"]')?.textContent).toBe(`${"x".repeat(7_992)}KEPT`);
});

// The settled truncation note has ONE owner. This compares the shell body's
// rendered text with tailFold's output for the same plain-text, over-budget
// input, so a re-inlined note that changes on one side drifts the two apart.
// The fixture stays one line: CodeBlock folds past 100 lines, which would hide
// the note from the rendered <code>.
test("a settled truncated body's note matches tailFold's shared output", () => {
  const Body = toolRendererFor("shell").body!;
  const output = "x".repeat(TOOL_BODY_MAX_CHARS + 100);
  const { container } = render(<Body item={withCommand("long-run", { output })} live={false} />);
  expect(outputCode(container)?.textContent).toBe(tailFold(output, TOOL_BODY_MAX_CHARS));
});

test("a retained tail preserves inverse semantics for later color changes", () => {
  const Body = toolRendererFor("shell").body!;
  const output = `\u001b[7m${"x".repeat(8_100)}\u001b[31mAFTER`;
  render(<Body item={withCommand("long-run", { output })} live={false} />);

  expect(screen.getByText("AFTER").closest('[data-ansi-bg="red"]')).toBeTruthy();
});

test("rolling ANSI state is isolated when an item ID repeats in another session", () => {
  const Body = toolRendererFor("shell").body!;
  const view = render(<Body item={withCommand("first", { output: "ONE1" })} live sessionRef="local:session-one" />);

  view.rerender(<Body item={withCommand("second", { output: "TWO2" })} live sessionRef="local:session-two" />);
  expect(outputCode(view.container)?.textContent).toBe("TWO2");
});

test("authoritative completed output replaces a non-prefix live snapshot", () => {
  const Body = toolRendererFor("shell").body!;
  const view = render(<Body item={withCommand("run", { output: "live" })} live sessionRef="local:session-one" />);

  view.rerender(
    <Body item={withCommand("run", { output: "settled output" })} live={false} sessionRef="local:session-one" />,
  );
  expect(outputCode(view.container)?.textContent).toBe("settled output");
});

test("an ESC intermediate before the raw boundary makes a retained bracket a final byte", () => {
  const Body = toolRendererFor("shell").body!;
  const output = `${"p".repeat(50)}\u001b(${"["}${"V".repeat(7_999)}`;
  const { container } = render(<Body item={withCommand("long-run", { output })} live={false} />);

  expect(outputCode(container)?.textContent).toBe(
    `earlier output not retained — showing the last 8,000 chars\n${"V".repeat(7_999)}`,
  );
});

test("SGR 21 resets inherited bold without suppressing a later re-enable", () => {
  const Body = toolRendererFor("shell").body!;
  const output = `\u001b[1m${"x".repeat(8_100)}\u001b[21mplain\u001b[1mAFTER`;
  const { container } = render(<Body item={withCommand("long-run", { output })} live={false} />);

  expect(
    Array.from(container.querySelectorAll("[data-ansi-bold]")).some((node) => node.textContent?.endsWith("AFTER")),
  ).toBe(true);
});

test("a malformed extended color does not replace inherited valid color state", () => {
  const Body = toolRendererFor("shell").body!;
  const output = `\u001b[31m\u001b[38;2;999;0;0m${"x".repeat(8_100)}AFTER`;
  const { container } = render(<Body item={withCommand("long-run", { output })} live={false} />);

  expect(
    Array.from(container.querySelectorAll('[data-ansi-fg="red"]')).some((node) => node.textContent?.endsWith("AFTER")),
  ).toBe(true);
});

test("incomplete truecolor parameters retain Anser reset and bold semantics at the boundary", () => {
  const Body = toolRendererFor("shell").body!;
  const output = `\u001b[31m\u001b[38;2;0;1m${"x".repeat(8_100)}AFTER`;
  const { container } = render(<Body item={withCommand("long-run", { output })} live={false} />);

  expect(
    Array.from(container.querySelectorAll("[data-ansi-bold]")).some((node) => node.textContent?.endsWith("AFTER")),
  ).toBe(true);
  expect(container.querySelector('[data-ansi-fg="red"]')).toBeNull();
});

test("an empty palette field does not replace inherited color at the boundary", () => {
  const Body = toolRendererFor("shell").body!;
  const output = `\u001b[31m\u001b[38;5;m${"x".repeat(8_100)}AFTER`;
  const { container } = render(<Body item={withCommand("long-run", { output })} live={false} />);

  expect(
    Array.from(container.querySelectorAll('[data-ansi-fg="red"]')).some((node) => node.textContent?.endsWith("AFTER")),
  ).toBe(true);
});

test("display and copy share the same raw boundary across a large OSC payload", async () => {
  const user = userEvent.setup();
  const writeText = vi.spyOn(navigator.clipboard, "writeText");
  const Body = toolRendererFor("shell").body!;
  const output = `OLD\u001b]${"p".repeat(9_000)}\u0007NEW`;
  const { container } = render(<Body item={withCommand("long-run", { output })} live={false} />);

  expect(outputCode(container)?.textContent).toBe("earlier output not retained — showing the last 8,000 chars\nNEW");
  await user.click(screen.getByRole("button", { name: "Copy output" }));
  expect(writeText).toHaveBeenCalledExactlyOnceWith(output.slice(-8_000));
});

test("copying a bounded shell result preserves the original retained bytes", async () => {
  const user = userEvent.setup();
  const writeText = vi.spyOn(navigator.clipboard, "writeText");
  const Body = toolRendererFor("shell").body!;
  const output = `plain\u001b[32m${"x".repeat(8_100)}KEPT\u001b[0m`;
  render(<Body item={withCommand("long-run", { output })} live={false} />);

  await user.click(screen.getByRole("button", { name: "Copy output" }));
  expect(writeText).toHaveBeenCalledExactlyOnceWith(output.slice(-8_000));
});

test("a live shell tail carries presentation state forward using only appended output", () => {
  const Body = toolRendererFor("shell").body!;
  const firstOutput = `plain\u001b[32m${"x".repeat(8_100)}`;
  const view = render(<Body item={withCommand("long-run", { output: firstOutput })} live />);

  view.rerender(<Body item={withCommand("long-run", { output: `${firstOutput}KEPT` })} live />);
  expect(view.container.querySelector('[data-ansi-fg="green"]')?.textContent).toContain("KEPT");
});

test("a live shell tail carries an incomplete terminal control across output deltas", () => {
  const Body = toolRendererFor("shell").body!;
  const firstOutput = `${"x".repeat(8_100)}\u001b]split ti`;
  const view = render(<Body item={withCommand("long-run", { output: firstOutput })} live />);

  const completedOutput = `${firstOutput}tle\u0007after`;
  view.rerender(<Body item={withCommand("long-run", { output: completedOutput })} live />);
  expect(outputCode(view.container)?.textContent).toBe(`${"x".repeat(7_981)}after`);
  expect(view.container.textContent).not.toContain("title");
});

test("unterminated control payloads remain bounded across many live deltas", () => {
  const Body = toolRendererFor("shell").body!;
  let output = `${"x".repeat(8_100)}\u001b]`;
  const view = render(<Body item={withCommand("long-run", { output })} live />);

  for (let index = 0; index < 64; index += 1) {
    output += "payload".repeat(80);
    view.rerender(<Body item={withCommand("long-run", { output })} live />);
  }
  expect(outputCode(view.container)?.textContent).toBe("");

  output += "\u0007done";
  view.rerender(<Body item={withCommand("long-run", { output })} live />);
  expect(outputCode(view.container)?.textContent).toBe("done");
});

test("body renders a command block for a command with no output", () => {
  const d = toolRendererFor("shell");
  const Body = d.body!;
  const { container } = render(<Body item={withCommand("true", { output: "" })} live={false} />);
  const codes = container.querySelectorAll("code");
  expect(codes).toHaveLength(1);
  expect(codes[0]?.textContent).toBe("true");
});

test("body renders nothing with no command and no output", () => {
  const Body = toolRendererFor("shell").body!;
  const { container } = render(<Body item={item({ toolName: "shell", output: "" })} live={false} />);
  expect(container.textContent).toBe("");
});

// The pretty-printed command is the PRIMARY content of an expanded shell
// row, so the command block never tail-folds: every formatted line renders,
// with no "Show N earlier lines" control (CodeBlock's fold={false}).
test("body renders a LONG command in full - the command block never folds", () => {
  const Body = toolRendererFor("shell").body!;
  const segments = Array.from({ length: 20 }, (_, i) => `echo step-${i + 1}`);
  const { container } = render(<Body item={withCommand(segments.join(" && "), { output: "" })} live={false} />);
  expect(container.querySelector("code")?.textContent).toContain("echo step-1");
  expect(container.querySelector("code")?.textContent).toContain("echo step-20");
  expect(screen.queryByRole("button", { name: /earlier lines/ })).toBeNull();
});

// The summary carries the command, and only the command - the exit code lives
// in the expanded body's captured output, never duplicated into the summary
// (which would put a second copy of the call on an open row).
test("summary does NOT repeat the exit code", () => {
  const d = toolRendererFor("shell");
  const longCmd = "x".repeat(100);
  expectSummaryEndsWithCommand(d.summary(withCommand(longCmd)), longCmd);
  expectSummaryEndsWithCommand(d.summary(withCommand(longCmd, { exitCode: 0 })), longCmd);
});

describe("stripRedundantCd", () => {
  const cwd = "/Users/jesse/work";
  test("strips the exact cd-cwd prefix", () => {
    expect(stripRedundantCd("cd /Users/jesse/work && make test", cwd)).toBe("make test");
  });
  test("different directory is untouched", () => {
    expect(stripRedundantCd("cd /elsewhere && make test", cwd)).toBe("cd /elsewhere && make test");
  });
  test("quoted cwd is untouched (literal match only)", () => {
    expect(stripRedundantCd('cd "/Users/jesse/work" && make', cwd)).toBe('cd "/Users/jesse/work" && make');
  });
  test("trailing slash variant is untouched", () => {
    expect(stripRedundantCd("cd /Users/jesse/work/ && make", cwd)).toBe("cd /Users/jesse/work/ && make");
  });
  test("semicolon join is untouched", () => {
    expect(stripRedundantCd("cd /Users/jesse/work ; make", cwd)).toBe("cd /Users/jesse/work ; make");
  });
  test("cd mid-command is untouched", () => {
    expect(stripRedundantCd("make && cd /Users/jesse/work && ls", cwd)).toBe("make && cd /Users/jesse/work && ls");
  });
  test("undefined or empty cwd never strips", () => {
    expect(stripRedundantCd("cd /Users/jesse/work && make", undefined)).toBe("cd /Users/jesse/work && make");
    expect(stripRedundantCd("cd /Users/jesse/work && make", "")).toBe("cd /Users/jesse/work && make");
  });
  test("prefix-only command (nothing after &&) is untouched", () => {
    expect(stripRedundantCd("cd /Users/jesse/work && ", cwd)).toBe("cd /Users/jesse/work && ");
  });
});

// --- backgrounded rows ------------------------------------------------

const BG_OWNER = "03596RDbbLd3edN0mLdwAG";
const BG_JOB_ID = `job_${BG_OWNER}_MVM479l0rYd5`;

function backgroundedItem(overrides: Partial<ItemModel> = {}): ItemModel {
  return withCommand("while ! test -e done; do sleep 2; done", {
    id: "item_bg",
    status: "completed",
    // The daemon's baked receipt: the footer the registry stamps when a
    // command moves to the background.
    output: `system-reminder: shell moved to the background\n[running in background as ${BG_JOB_ID}]\n13132 bytes`,
    ...overrides,
  });
}

function singleShellJobEntityView(job: ActivityJob, sessionId: string) {
  const tree: ActivityTree = {
    revision: 1,
    root: {
      kind: "session",
      sessionId,
      ref: "local:s",
      label: "root",
      aggregate: "running",
      counts: { active: 1, failed: 0, completed: 0, complete: false },
      entries: [{ kind: "shell", job }],
      branch: {},
    },
  };
  return {
    tree,
    entities: buildEntityView({ sessionRef: "local:s", tree, turns: [], stale: false, ended: false }),
  };
}

const TAIL_DATA =
  "LANE 1/3: codex-jesse-fsck.com/gpt-6.2-sol (30 trials)\n[trial 1/5] arm=A task=git-bisect PASS (38s)\n[trial 2/5] arm=B task=git-bisect PASS (41s)\n[trial 3/5] arm=A task=git-bisect running…\n";

async function connectedPeer() {
  const { client, peer } = await connectJobOutputPeer();
  connectionStore.setState({ state: "ready", client });
  return peer;
}

test("a backgrounded row's body shows the pretty command, the fetched tail, and an open-log affordance", async () => {
  const peer = await connectedPeer();
  const d = toolRendererFor("shell");
  const Body = d.body;
  if (Body === undefined) throw new Error("shell descriptor has no body");
  const view = render(<Body item={backgroundedItem()} live={false} sessionRef="local:s" />);

  // The raw baked dump never renders: no receipt line, no byte footer, no
  // system-reminder narration.
  const text = view.container.textContent ?? "";
  expect(text).not.toContain("running in background as");
  expect(text).not.toContain("13132 bytes");
  expect(text).not.toContain("system-reminder");
  // The full pretty-printed command is the body's lead, broken at its own
  // shell operators like any expanded row's command.
  expect(text).toContain("while ! test -e done;");
  expect(text).toContain("do sleep 2;");

  const output = await peer.request("evener/jobs/output");
  peer.reply(output, {
    offsetBytes: 0,
    bytesReturned: 190,
    totalBytes: 190,
    retainedStartBytes: 0,
    encoding: "utf8",
    data: TAIL_DATA,
    job: undefined,
  });
  await act(async () => {});

  // The fetched tail is auto-visible with the body: the last lines, not the
  // first.
  expect(view.container.textContent).toContain("[trial 3/5] arm=A task=git-bisect running…");
  expect(view.container.textContent).not.toContain("LANE 1/3");

  fireEvent.click(screen.getByRole("button", { name: "Open job log" }));
  // Opening the log opens the owning session beside it (openTranscript's own
  // placement rule); the job log pane is the transcript one of the two.
  const transcriptPanes = workspaceStore.getState().panes.filter((pane) => pane.type === "transcript");
  expect(transcriptPanes).toEqual([
    expect.objectContaining({ type: "transcript", params: { ref: `job:${BG_JOB_ID}`, parentRef: "local:s" } }),
  ]);
});

test("a collapsed job with a completed activity row shows status without another request", async () => {
  const peer = await connectedPeer();
  const StatusLine = toolRendererFor("shell").statusLine;
  if (!StatusLine) throw new Error("shell descriptor has no status line");
  const item = backgroundedItem({ output: `[running in background as ${SUMMARY_ENTITY_JOB}]` });
  const before = peer.sent.length;
  const view = render(
    <EntityViewsProvider entities={summaryEntityView()} ownerRef="local:s">
      <StatusLine item={item} live={false} sessionRef="local:s" expanded={false} />
    </EntityViewsProvider>,
  );
  await act(async () => {});
  expect(view.container.querySelector("[data-shell-status]")).not.toBeNull();
  expect(peer.sent.length - before).toBe(0);
});

const routingRef = "local:workspace";
const ownerRef = `local:${BG_OWNER}`;
const context = { ...activityContext(ownerRef), sessionId: BG_OWNER };

function CollapsedJobs({ ids }: { ids: string[] }) {
  const projection = useEntityView(routingRef, {
    ref: routingRef,
    threadId: BG_OWNER,
    turns: [],
  } as unknown as ThreadModel);
  useSessionActivity(routingRef, "session", "jobs"); // The open Jobs tab shares this list.
  const StatusLine = toolRendererFor("shell").statusLine;
  if (!StatusLine) throw new Error("shell descriptor has no status line");
  return (
    <EntityViewsProvider {...projection} routingRef={routingRef}>
      <PaneClock>
        {ids.map((id) => (
          <StatusLine
            key={id}
            item={backgroundedItem({ id, output: `[running in background as ${id}]` })}
            live={false}
            sessionRef={routingRef}
            expanded={false}
          />
        ))}
      </PaneClock>
    </EntityViewsProvider>
  );
}

function jobListClient() {
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ scope }) => ({ ...activitySummary(ownerRef, scope), context }));
  client.on("evener/thread/delegates/list", () => ({
    context,
    scope: "subtree",
    delegates: [],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  return client;
}

function PaneClock({ children }: { children: ReactNode }) {
  const now = useNowTick(NOW_TICK_MS);
  return <SessionNowContext.Provider value={now}>{children}</SessionNowContext.Provider>;
}

test("66 collapsed jobs share the Jobs tab's pages and stop at the last requested row", async () => {
  const client = jobListClient();
  const ids = Array.from({ length: 66 }, (_, i) => `job_${BG_OWNER}_${String(i).padStart(12, "0")}`);
  const cursors: Array<string | undefined> = [];
  client.on("evener/thread/jobs/list", ({ cursor, scope = "session" }) => {
    cursors.push(cursor);
    if (cursor === "unused") return { context, scope, jobs: [], page: { complete: true, issues: [] } };
    const page = cursor ? ids.slice(50) : ids.slice(0, 50);
    return {
      context,
      scope,
      jobs: page.map((jobId) =>
        activityJob({ jobId, ownerSessionId: BG_OWNER, ownerRef, status: "completed", terminal: true }),
      ),
      page: { complete: false, nextCursor: cursor ? "unused" : "older", issues: [] },
    };
  });
  const view = render(<CollapsedJobs ids={[...ids, SUMMARY_ENTITY_JOB]} />);
  await act(async () => {});
  expect(client.calls.filter((c) => c.method === "evener/jobs/output" || c.method === "evener/jobs/get")).toHaveLength(
    0,
  );
  expect(cursors).toEqual([undefined, "older"]);
  expect(view.container.querySelectorAll("[data-shell-status]")).toHaveLength(ids.length);
});

test("sampling a live job leaves loaded history and its cursor alone", async () => {
  vi.useFakeTimers();
  try {
    const client = jobListClient();
    const id = (i: number) => `job_${BG_OWNER}_${String(i).padStart(12, "0")}`;
    const jobs = Array.from({ length: 551 }, (_, i) =>
      activityJob({
        jobId: id(i),
        ownerSessionId: BG_OWNER,
        ownerRef,
        status: i === 0 || i === 50 ? "running" : "completed",
        terminal: i !== 0 && i !== 50,
      }),
    );
    const offsets: number[] = [];
    client.on("evener/thread/jobs/list", ({ cursor, scope = "session" }) => {
      const start = Number(cursor ?? 0);
      offsets.push(start);
      const end = start + 50;
      const complete = end >= jobs.length;
      return {
        context,
        scope,
        jobs: jobs.slice(start, end),
        page: { complete, nextCursor: complete ? undefined : String(end), issues: [] },
      };
    });
    const view = render(<CollapsedJobs ids={[id(0), id(500)]} />);
    await act(async () => {});
    expect(view.container.querySelectorAll("[data-shell-status]")).toHaveLength(2);
    expect(offsets).toHaveLength(11);
    view.rerender(<CollapsedJobs ids={[id(0)]} />);
    offsets.length = 0;
    await act(async () => vi.advanceTimersByTimeAsync(32_000));
    expect(offsets).toEqual([0]);
    view.rerender(<CollapsedJobs ids={[id(50), id(500)]} />);
    expect(view.container.querySelectorAll("[data-shell-status]")).toHaveLength(2);
    await act(async () => vi.advanceTimersByTimeAsync(30_000));
    expect(offsets).toEqual([0, 50]);
    view.rerender(<CollapsedJobs ids={[id(550)]} />);
    await act(async () => {});
    expect(offsets).toEqual([0, 50, 550]);
    expect(view.container.querySelectorAll("[data-shell-status]")).toHaveLength(1);
  } finally {
    vi.useRealTimers();
  }
});

test.each([true, false])("live jobs share one refresh and stop on settlement (complete: %s)", async (complete) => {
  vi.useFakeTimers();
  try {
    const client = jobListClient();
    const ids = [BG_JOB_ID, `job_${BG_OWNER}_000000000002`];
    const minutesAgo = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();
    let jobs = ids.map((jobId) =>
      activityJob({ jobId, ownerSessionId: BG_OWNER, ownerRef, startedAt: minutesAgo(8), lastOutputAt: minutesAgo(5) }),
    );
    client.on("evener/thread/jobs/list", () => ({
      context,
      scope: "session",
      jobs,
      page: { complete, nextCursor: complete ? undefined : "older", issues: [] },
    }));
    const reads = () => client.calls.filter((c) => c.method === "evener/thread/jobs/list").length;
    const view = render(<CollapsedJobs ids={ids} />);
    await act(async () => {});
    const numbers = () =>
      Array.from(view.container.querySelectorAll("[data-shell-status]"), (node) =>
        node.textContent?.match(/\d+/g)?.map(Number),
      );
    expect(numbers()).toEqual([
      [8, 0, 5],
      [8, 0, 5],
    ]);
    expect(reads()).toBe(1);
    jobs = jobs.map((job) => ({ ...job, lastOutputAt: minutesAgo(3) }));
    await act(async () => vi.advanceTimersByTimeAsync(30_000));
    expect(reads()).toBe(2);
    expect(numbers()).toEqual([
      [8, 30, 3],
      [8, 30, 3],
    ]);
    jobs = jobs.map((job) => ({
      ...job,
      status: "command_exited_nonzero",
      terminal: true,
      startedAt: minutesAgo(20),
      endedAt: minutesAgo(8),
      exitCode: 1,
    }));
    await act(async () =>
      client.emitNotification(activityChangedNotification({ ref: routingRef, threadId: BG_OWNER }, ["jobs"])),
    );
    expect(numbers()).toEqual([
      [12, 0, 1],
      [12, 0, 1],
    ]);
    await act(async () => vi.advanceTimersByTimeAsync(60_000));
    expect(reads()).toBe(3);
    expect(client.calls.filter((c) => c.method === "evener/jobs/output")).toHaveLength(0);
  } finally {
    vi.useRealTimers();
  }
});

test("a collapsed running strip follows the pane clock when the job list does not resample", () => {
  vi.useFakeTimers();
  try {
    vi.setSystemTime(new Date("2026-12-20T09:00:00Z"));
    const StatusLine = toolRendererFor("shell").statusLine;
    if (!StatusLine) throw new Error("shell descriptor has no status line");
    const now = Date.now();
    const job = activityJob({
      jobId: BG_JOB_ID,
      ownerSessionId: BG_OWNER,
      ownerRef: "local:s",
      description: "long build",
      command: "sleep 999",
      startedAt: new Date(now - 8 * 60_000).toISOString(),
      lastOutputAt: new Date(now - 5 * 60_000).toISOString(),
      outputBytes: 10,
    });
    const { entities } = singleShellJobEntityView(job, BG_OWNER);
    const view = render(
      <EntityViewsProvider entities={entities} ownerRef="local:s">
        <PaneClock>
          <StatusLine item={backgroundedItem()} live={false} sessionRef="local:s" expanded={false} />
        </PaneClock>
      </EntityViewsProvider>,
    );
    const strip = () => view.container.querySelector("[data-shell-status]")?.textContent ?? "";
    expect(strip()).toBe("running 8m00s · quiet 5m");
    act(() => {
      vi.advanceTimersByTime(30_000);
    });
    expect(strip()).toBe("running 8m30s · quiet 5m");
  } finally {
    vi.useRealTimers();
  }
});

test("an expanded read without a rider leaves the strip stating the entity row's status", async () => {
  const peer = await connectedPeer();
  const d = toolRendererFor("shell");
  const Body = d.body;
  if (Body === undefined) throw new Error("shell descriptor has no body");
  const startedAt = new Date(Date.now() - 8 * 60_000).toISOString();
  const lastOutputAt = new Date(Date.now() - 5 * 60_000).toISOString();
  // An older daemon's output pages carry no job rider; the entity projection is
  // the row's only statement of state.
  const entityJob = activityJob({
    jobId: BG_JOB_ID,
    ownerSessionId: "s",
    ownerRef: "local:s",
    description: "run the lane",
    command: "while ! test -e done; do sleep 2; done",
    startedAt,
    lastOutputAt,
    outputBytes: 190,
  });
  const { tree, entities } = singleShellJobEntityView(entityJob, "s");
  const view = render(
    <EntityViewsProvider entities={entities} ownerRef="local:s">
      <Body item={backgroundedItem()} live={false} sessionRef="local:s" />
    </EntityViewsProvider>,
  );
  const output = await peer.request("evener/jobs/output");
  await act(async () => {
    peer.reply(output, {
      offsetBytes: 0,
      bytesReturned: 190,
      totalBytes: 190,
      retainedStartBytes: 0,
      encoding: "utf8",
      data: TAIL_DATA,
      job: undefined,
    });
  });
  // The strip still states the run: the entity projection's elapsed and
  // quietness, never a blank line.
  const strip = view.container.querySelector("[data-shell-status]");
  expect(strip?.textContent?.match(/\d+/g)?.map(Number)).toEqual([8, 0, 5]);

  // Another row's quietness refresh also republishes this job.
  const job = { ...entityJob, lastOutputAt: new Date(Date.parse(lastOutputAt) + 2 * 60_000).toISOString() };
  const refreshed = { ...tree, root: { ...tree.root, entries: [{ kind: "shell" as const, job }] } };
  view.rerender(
    <EntityViewsProvider
      entities={buildEntityView({ sessionRef: "local:s", tree: refreshed, turns: [], stale: false, ended: false })}
      ownerRef="local:s"
    >
      <Body item={backgroundedItem()} live={false} sessionRef="local:s" />
    </EntityViewsProvider>,
  );
  await act(async () => {});
  expect(strip?.textContent?.match(/\d+/g)?.map(Number)).toEqual([8, 0, 3]);
  expect(peer.requests("evener/jobs/output")).toHaveLength(1);
});

test("a live expanded row outside the entity map re-reads on the tick, and settlement freezes the reads", async () => {
  vi.useFakeTimers();
  try {
    const peer = await connectedPeer();
    const d = toolRendererFor("shell");
    const Body = d.body;
    if (Body === undefined) throw new Error("shell descriptor has no body");
    const startedAt = new Date(Date.now() - 8 * 60_000).toISOString();
    const lastOutputAt = new Date(Date.now() - 5 * 60_000).toISOString();
    const endedAt = new Date().toISOString();
    const view = render(<Body item={backgroundedItem()} live={false} sessionRef="local:s" />);

    const first = await peer.request("evener/jobs/output");
    peer.reply(first, {
      offsetBytes: 0,
      bytesReturned: 190,
      totalBytes: 190,
      retainedStartBytes: 0,
      encoding: "utf8",
      data: TAIL_DATA,
      job: {
        jobId: BG_JOB_ID,
        ownerSessionId: "s",
        ownerRef: "local:s",
        type: "shell",
        status: "running",
        terminal: false,
        background: true,
        hasOutput: true,
        description: "run the lane",
        command: "while ! test -e done; do sleep 2; done",
        startedAt,
        lastOutputAt,
        outputBytes: 190,
      },
    });
    await act(async () => {});

    // No entity projection will arrive for this row (none is installed), yet
    // the live tail still re-reads on the shared clock's cadence.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    const second = await peer.request("evener/jobs/output", 1);
    peer.reply(second, {
      offsetBytes: 0,
      bytesReturned: 190,
      totalBytes: 190,
      retainedStartBytes: 0,
      encoding: "utf8",
      data: TAIL_DATA,
      job: {
        jobId: BG_JOB_ID,
        ownerSessionId: "s",
        ownerRef: "local:s",
        type: "shell",
        status: "command_exited_nonzero",
        terminal: true,
        background: true,
        hasOutput: true,
        description: "run the lane",
        command: "while ! test -e done; do sleep 2; done",
        startedAt,
        endedAt,
        exitCode: 1,
        outputBytes: 190,
      },
    });
    await act(async () => {});
    const strip = view.container.querySelector("[data-shell-status]");
    expect(strip?.textContent?.match(/\d+/g)?.map(Number)).toEqual([8, 0, 1]);

    // A settled row reads nothing further: the clock can keep ticking.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    expect(peer.requests("evener/jobs/output")).toHaveLength(2);
  } finally {
    vi.useRealTimers();
  }
});

test("a body opened after settlement still shows the final tail", async () => {
  const peer = await connectedPeer();
  const d = toolRendererFor("shell");
  const Body = d.body;
  if (Body === undefined) throw new Error("shell descriptor has no body");
  const startedAt = new Date(Date.now() - 20 * 60_000).toISOString();
  const endedAt = new Date(Date.now() - 8 * 60_000).toISOString();
  const entityJob = {
    jobId: BG_JOB_ID,
    ownerSessionId: "s",
    ownerRef: "local:s",
    type: "shell",
    status: "command_exited_nonzero",
    terminal: true,
    background: true,
    hasOutput: true,
    description: "run the lane",
    command: "while ! test -e done; do sleep 2; done",
    startedAt,
    endedAt,
    exitCode: 1,
    outputBytes: 190,
  };
  const tree: ActivityTree = {
    revision: 1,
    root: {
      kind: "session",
      sessionId: "s",
      ref: "local:s",
      label: "root",
      aggregate: "failed",
      counts: { active: 0, failed: 1, completed: 0, complete: true },
      entries: [{ kind: "shell", job: entityJob }],
      branch: {},
    },
  };
  const entities = buildEntityView({ sessionRef: "local:s", tree, turns: [], stale: false, ended: false });
  const view = render(
    <EntityViewsProvider entities={entities} ownerRef="local:s">
      <Body item={backgroundedItem()} live={false} sessionRef="local:s" />
    </EntityViewsProvider>,
  );

  // The activity map already states settlement; the body still makes its
  // one tail read rather than skipping it.
  const output = await peer.request("evener/jobs/output");
  peer.reply(output, {
    offsetBytes: 0,
    bytesReturned: 190,
    totalBytes: 190,
    retainedStartBytes: 0,
    encoding: "utf8",
    data: TAIL_DATA,
    job: entityJob,
  });
  await act(async () => {});
  expect(view.container.textContent).toContain("[trial 3/5] arm=A task=git-bisect running…");
  expect(screen.getByRole("button", { name: "Open job log" })).toBeTruthy();
});

// Opens the body of a job the activity list already states as settled, so no
// live tick can repeat its read.
async function openSettledBody() {
  const peer = await connectedPeer();
  const Body = toolRendererFor("shell").body;
  if (Body === undefined) throw new Error("shell descriptor has no body");
  const job: ActivityJob = {
    jobId: BG_JOB_ID,
    ownerSessionId: "s",
    ownerRef: "local:s",
    type: "shell",
    status: "completed",
    terminal: true,
    background: true,
    hasOutput: true,
    description: "run the lane",
    startedAt: new Date(Date.now() - 60_000).toISOString(),
    endedAt: new Date().toISOString(),
    exitCode: 0,
    outputBytes: 190,
  };
  const { entities } = singleShellJobEntityView(job, "s");
  const view = render(
    <EntityViewsProvider entities={entities} ownerRef="local:s">
      <Body item={backgroundedItem()} live={false} sessionRef="local:s" />
    </EntityViewsProvider>,
  );
  const reads = () => peer.requests("evener/jobs/output");
  // Advances the clock until the read after the current ones goes out, and
  // returns how long that took.
  const pauseBeforeNextRead = async () => {
    const before = reads().length;
    const from = Date.now();
    while (reads().length === before && Date.now() - from < 60_000) {
      await act(() => vi.advanceTimersByTimeAsync(100));
    }
    expect(reads()).toHaveLength(before + 1);
    return Date.now() - from;
  };
  const failLatest = async (code: number, data: unknown) => {
    const request = reads().at(-1);
    if (request === undefined) throw new Error("no output read to fail");
    peer.fail(request, "refused", data, code);
    await act(() => vi.advanceTimersByTimeAsync(0));
  };
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(reads()).toHaveLength(1);
  return { peer, view, job, reads, pauseBeforeNextRead, failLatest };
}

const QUEUE_FULL = {
  evenerErrorInfo: "connectionBackpressure",
  cause: "queueSaturated",
  mutationOutcome: "notAccepted",
  retryDisposition: "none",
};

test("a settled row's failed output read repeats with growing pauses until it lands", async () => {
  vi.useFakeTimers();
  try {
    const { peer, view, job, reads, pauseBeforeNextRead, failLatest } = await openSettledBody();
    await failLatest(-32014, QUEUE_FULL);
    const firstPause = await pauseBeforeNextRead();
    await failLatest(-32014, QUEUE_FULL);
    const secondPause = await pauseBeforeNextRead();
    expect(firstPause).toBeGreaterThan(0);
    expect(secondPause).toBeGreaterThan(firstPause);

    const landed = reads().at(-1);
    if (landed === undefined) throw new Error("no output read to answer");
    peer.reply(landed, {
      offsetBytes: 0,
      bytesReturned: 190,
      totalBytes: 190,
      retainedStartBytes: 0,
      encoding: "utf8",
      data: TAIL_DATA,
      job,
    });
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(view.container.textContent).toContain("[trial 3/5] arm=A task=git-bisect running…");

    await act(() => vi.advanceTimersByTimeAsync(10 * 60_000));
    expect(reads()).toHaveLength(3);
  } finally {
    vi.useRealTimers();
  }
});

test("closing a settled row stops repeating its failed output read", async () => {
  vi.useFakeTimers();
  try {
    const { view, reads, failLatest } = await openSettledBody();
    await failLatest(-32014, QUEUE_FULL);
    view.unmount();
    await vi.advanceTimersByTimeAsync(10 * 60_000);
    expect(reads()).toHaveLength(1);
  } finally {
    vi.useRealTimers();
  }
});

test.each([
  ["an unknown job", -32602, { evenerErrorInfo: "invalidParams" }],
  ["a hub without the method", -32601, { evenerErrorInfo: "methodNotFound" }],
  ["a deleted session", -32014, { evenerErrorInfo: "actionUnavailable", mutationOutcome: "targetDeleted" }],
])("a settled row does not repeat an output read refused for %s", async (_name, code, data) => {
  vi.useFakeTimers();
  try {
    const { reads, failLatest } = await openSettledBody();
    await failLatest(code, data);
    await act(() => vi.advanceTimersByTimeAsync(10 * 60_000));
    expect(reads()).toHaveLength(1);
  } finally {
    vi.useRealTimers();
  }
});

test("a foreground row renders no standalone status line", () => {
  const d = toolRendererFor("shell");
  const StatusLine = d.statusLine;
  if (StatusLine === undefined) throw new Error("shell descriptor has no status line");
  const view = render(
    <StatusLine
      item={withCommand("go test ./...", { output: "ok\n[exit 0]" })}
      live={false}
      sessionRef="local:s"
      expanded={false}
    />,
  );
  expect(view.container.querySelector("[data-shell-status]")).toBeNull();
});
