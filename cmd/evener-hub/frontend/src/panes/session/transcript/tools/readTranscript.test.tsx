import { fireEvent, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { toolRendererFor } from "../toolRenderers";
import "./readTranscript";
import { renderToolBody, toolItem } from "./toolTestUtils";

function call(args: Record<string, unknown>, output?: unknown) {
  return toolItem({
    toolName: "read_transcript",
    argumentsJSON: JSON.stringify(args),
    output: output === undefined ? undefined : JSON.stringify(output, null, 2),
  });
}

// Envelope shapes verified against agent/session_tools_transcript.go:
// readMarkdownEnvelope (markdown/job), readOutlineEnvelope (outline, flat - no
// meta block), readRawEnvelope (jsonl).
const MARKDOWN_ENVELOPE = {
  transcript_ref: "local:01KABC",
  format: "markdown",
  content_type: "text/markdown",
  content: "# Session\n\n## Turn 1\nhello\n",
  meta: { turns_total: 120, range: "last:40", turns_rendered: 40, truncated: true, elided_turns: 3 },
};

const OUTLINE_ENVELOPE = {
  transcript_ref: "local:01KABC",
  format: "outline",
  turns_total: 120,
  content: "1. user: hi\n2. assistant: hello\n",
  truncated: false,
  elided_turns: 0,
  hint: "turn numbers here are what range and expand_turn accept",
};

const JOB_ENVELOPE = {
  transcript_ref: "job:01KJOB",
  format: "markdown",
  content_type: "text/markdown",
  content: "# Shell Job 01KJOB\n\n- status: completed\n",
  meta: { turns_total: 1, range: "shell-log", turns_rendered: 1, truncated: false, elided_turns: 0 },
};

// --- registration -------------------------------------------------------

test("read_transcript resolves to its own descriptor, not the raw-output default", () => {
  const d = toolRendererFor("read_transcript");
  expect(d.summary(call({ transcript_ref: "local:01KABC" }, MARKDOWN_ENVELOPE))).toContain("transcript");
});

test("read_session_transcript shares the descriptor - same envelopes, same arguments", () => {
  expect(toolRendererFor("read_session_transcript")).toBe(toolRendererFor("read_transcript"));
});

test("find_session_transcripts does NOT share it - a search result list is a different shape", () => {
  expect(toolRendererFor("find_session_transcripts")).not.toBe(toolRendererFor("read_transcript"));
});

// --- summary: says what was read, and how much --------------------------

test("summary: a session markdown read names the ref and the rendered turn span", () => {
  const d = toolRendererFor("read_transcript");
  expect(d.summary(call({ transcript_ref: "local:01KABC" }, MARKDOWN_ENVELOPE))).toBe(
    "Read transcript 01KABC · 40 of 120 turns",
  );
});

test("summary: an outline read reads off the flat envelope's own turns_total", () => {
  const d = toolRendererFor("read_transcript");
  expect(d.summary(call({ transcript_ref: "local:01KABC", format: "outline" }, OUTLINE_ENVELOPE))).toBe(
    "Read transcript 01KABC · outline of 120 turns",
  );
});

test("summary: a job log read says it read a job's output, not a conversation", () => {
  const d = toolRendererFor("read_transcript");
  expect(d.summary(call({ transcript_ref: "job:01KJOB" }, JOB_ENVELOPE))).toBe("Read job log 01KJOB");
});

test("summary: same-owner job reads retain their complete distinct suffixes", () => {
  const d = toolRendererFor("read_transcript");
  const owner = "02wMz5TxvEMoJEDTDGOTil";
  const first = d.summary(call({ transcript_ref: `job:job_${owner}_000000000001` }));
  const second = d.summary(call({ transcript_ref: `job:job_${owner}_000000000002` }));
  expect(first).toContain("000000000001");
  expect(second).toContain("000000000002");
  expect(first).not.toBe(second);
});

test("summary: a job log read renders the full job id, never a clipped one", () => {
  const d = toolRendererFor("read_transcript");
  const id = "job_02wMz5TxvEMoJEDTDGOTil_000000000123";
  expect(d.summary(call({ transcript_ref: `job:${id}` }))).toBe(`Read job log ${id}`);
});

test("summary: an expand_turn read names the turn it expanded", () => {
  const d = toolRendererFor("read_transcript");
  const envelope = {
    ...MARKDOWN_ENVELOPE,
    expansion: {
      expand_turn: 17,
      offset_bytes: 0,
      bytes_returned: 4096,
      total_bytes: 9000,
      representation: "transcript_v2_jsonl",
      encoding: "utf-8",
      data: "{}",
    },
  };
  expect(d.summary(call({ transcript_ref: "local:01KABC", expand_turn: 17 }, envelope))).toBe(
    "Read transcript 01KABC · turn 17 in full",
  );
});

test("summary: the current session (no ref given) says so rather than showing a blank", () => {
  const d = toolRendererFor("read_transcript");
  expect(d.summary(call({}, { ...MARKDOWN_ENVELOPE, transcript_ref: "" }))).toBe(
    "Read this session's transcript · 40 of 120 turns",
  );
});

test("summary: a live call with no output yet still names its target", () => {
  const d = toolRendererFor("read_transcript");
  expect(d.summary(call({ transcript_ref: "local:01KABC" }))).toBe("Read transcript 01KABC");
});

test("summary: non-JSON output degrades to the bare target rather than inventing a count", () => {
  const d = toolRendererFor("read_transcript");
  const bad = toolItem({
    toolName: "read_transcript",
    argumentsJSON: JSON.stringify({ transcript_ref: "local:01KABC" }),
    output: "not json at all",
  });
  expect(d.summary(bad)).toBe("Read transcript 01KABC");
});

test("summary: an api_log read (read_session_transcript's own source) says which evidence it read", () => {
  const d = toolRendererFor("read_session_transcript");
  const apiLog = toolItem({
    toolName: "read_session_transcript",
    argumentsJSON: JSON.stringify({ transcript_ref: "local:01KABC", source: "api_log" }),
    output: "{}",
  });
  expect(d.summary(apiLog)).toBe("Read API log 01KABC");
});

// --- body: the transcript content, not the envelope ---------------------

test("body renders the envelope's content, not the JSON wrapper", () => {
  const { container } = renderToolBody("read_transcript", call({ transcript_ref: "local:01KABC" }, MARKDOWN_ENVELOPE));
  expect(container.textContent).toContain("## Turn 1");
  expect(container.textContent).not.toContain("content_type");
});

test("body reports an honest truncation from the envelope's own meta", () => {
  renderToolBody("read_transcript", call({ transcript_ref: "local:01KABC" }, MARKDOWN_ENVELOPE));
  expect(screen.getByTestId("read-transcript-elision").textContent).toContain("3");
});

test("body reports no elision when the read was complete", () => {
  renderToolBody("read_transcript", call({ transcript_ref: "x", format: "outline" }, OUTLINE_ENVELOPE));
  expect(screen.queryByTestId("read-transcript-elision")).toBe(null);
});

test("body falls back to the raw output text when the envelope isn't parseable JSON", () => {
  const bad = toolItem({ toolName: "read_transcript", output: "plain text fallback" });
  renderToolBody("read_transcript", bad);
  expect(screen.getByText("plain text fallback")).toBeTruthy();
});

test("body renders nothing when there is no output at all", () => {
  const { container } = renderToolBody("read_transcript");
  expect(container.textContent).toBe("");
});

test("body head-clips the transcript content at the shared 8,000-char budget", () => {
  const start = `# Session start\n\n${"x".repeat(600)}\n\nLater paragraph\n\n`;
  const content = `${start.padEnd(8_000, "y")}outside budget`;
  renderToolBody("read_transcript", call({ transcript_ref: "local:01KABC" }, { ...MARKDOWN_ENVELOPE, content }));
  expect(screen.getByRole("heading", { name: "Session start" })).toBeTruthy();
  expect(screen.queryByText("Later paragraph", { selector: "p" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Show more" }));
  expect(screen.getByText("Later paragraph", { selector: "p" }).tagName).toBe("P");
  expect(screen.getByText(`${"y".repeat(8_000 - start.length)}…`, { selector: "p" }).tagName).toBe("P");
  fireEvent.click(screen.getByText("Transcript source"));
  expect(screen.getByText("Transcript source").closest("details")?.textContent).toContain("# Session start");
  expect(document.body.textContent).not.toContain("outside budget");
});

test("Find keeps a folded outline searchable and limits its visible preview to CodeBlock's tail", () => {
  const tail = Array.from({ length: 100 }, (_, index) => `turn ${index}`).join("\n");
  const item = call({ format: "outline" }, { ...OUTLINE_ENVELOPE, content: `hidden preface\n${tail}` });
  const descriptor = toolRendererFor("read_transcript");
  expect(descriptor.bodyTexts?.(item)?.join(" ")).toContain("hidden preface");
  expect(descriptor.bodyPreviewTexts?.(item)).toEqual([tail]);
});

test("Find indexes visible Markdown and keeps later matches eligible for excerpts", () => {
  const content = `Check **this** first.\n\n${"x".repeat(1100)}\n\nVerify **this** later.`;
  const item = call({}, { ...MARKDOWN_ENVELOPE, content });
  const descriptor = toolRendererFor("read_transcript");
  const body = descriptor.bodyTexts?.(item)?.join(" ");
  expect(body).toContain("Verify this later.");
  expect(body).toContain("Verify **this** later.");
  const preview = descriptor.bodyPreviewTexts?.(item)?.join(" ");
  expect(preview).toContain("Check this first.");
  expect(preview).not.toContain("Verify this later.");
});

// --- body: the request arguments, so "what range/scope was asked for" is answerable ---

test("body shows the pretty-printed request arguments, above the transcript content", () => {
  const { container } = renderToolBody(
    "read_transcript",
    call({ transcript_ref: "local:01KABC", range: "last:40" }, MARKDOWN_ENVELOPE),
  );
  screen.getByText("Arguments").click();
  const section = screen.getByRole("region", { name: "Tool call arguments" });
  expect(section.textContent).toContain('"range": "last:40"');
  const argsIndex = container.textContent!.indexOf('"range"');
  const outputIndex = container.textContent!.indexOf("## Turn 1");
  expect(argsIndex).toBeGreaterThanOrEqual(0);
  expect(argsIndex).toBeLessThan(outputIndex);
});

test("body shows the request arguments above the raw output when the envelope isn't parseable JSON", () => {
  const bad = toolItem({
    toolName: "read_transcript",
    argumentsJSON: JSON.stringify({ transcript_ref: "local:01KABC", range: "last:5" }),
    output: "plain text fallback",
  });
  const { container } = renderToolBody("read_transcript", bad);
  const section = screen.getByRole("region", { name: "Tool call arguments" });
  expect(section.textContent).toContain('"range": "last:5"');
  const argsIndex = container.textContent!.indexOf('"range"');
  const outputIndex = container.textContent!.indexOf("plain text fallback");
  expect(argsIndex).toBeLessThan(outputIndex);
});
