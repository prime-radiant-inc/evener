// The read_transcript / read_session_transcript descriptor.
//
// Ground truth (read directly from the Go, not assumed):
//   - The tool name is read_transcript (agent/internal/tool/definitions.go's
//     DefReadTranscript). Args: transcript_ref, format ("outline"|"markdown"|
//     "jsonl", markdown default), range, expand_turn, offset_bytes, max_bytes.
//     A "job:<job_id>" ref reads a shell job's output log instead of a
//     conversation, and then range/expand_turn/offset_bytes/max_bytes are
//     rejected outright (agent/session_tools_transcript.go's
//     execReadTranscript).
//   - Its result is a struct, so the tool registry JSON-marshals it
//     (agent/internal/tool/registry.go's toolValueToString) - item.output is
//     real, parseable JSON, unlike most tools here. Three envelope shapes:
//       markdown/job -> readMarkdownEnvelope {transcript_ref, format,
//           content_type, content, meta{turns_total, range, turns_rendered,
//           truncated, elided_turns, ...}, expansion?, continuation?}
//       outline      -> readOutlineEnvelope, FLAT (no meta block):
//           {transcript_ref, format, turns_total, content, truncated,
//            elided_turns, hint}
//       jsonl        -> readRawEnvelope {..., content, meta{lines_returned,
//           truncated, ...}}
//
// read_session_transcript SHARES this descriptor: it is the same reader with
// the archive-only arguments (source=api_log, attempt_id, body) and returns the
// same three envelopes (agent/session_tools_transcript.go routes both through
// execReadSessionTranscript). find_session_transcripts does NOT: it returns a
// findSessionsEnvelope of match RECORDS (agent/session_tools_find.go), a list,
// not a transcript - a different renderer's job. It has its own descriptor
// (worktreeTool.tsx's findSessionsSummary registration), not this one.

import {
  clip,
  type ItemModel,
  readTranscriptEnvelope,
  readTranscriptSummary,
  TOOL_BODY_MAX_CHARS,
  toolJSONResult,
} from "@evener/appwire-client";
import { useState } from "react";
import { Button, CodeBlock, codeBlockPreviewText, Markdown } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { markdownAsRead } from "../../find/messageText";
import { MCPToolArguments } from "../MCPToolArguments";
import type { ToolRenderProps } from "../toolRenderers";
import { outputAsShown, registerToolRenderer } from "../toolRenderers";
import styles from "./readtranscript.module.css";

const CLASS = {
  elision: requireClass(styles.elision, "readtranscript.module.css", "elision"),
};

function markdownResult(output: string) {
  const result = toolJSONResult(output);
  return result?.format === "markdown" && result.content_type === "text/markdown";
}

function excerpt(text: string) {
  if (text.length <= 1000) return text;
  const end = text.lastIndexOf("\n\n", 550);
  return end > 160 ? text.slice(0, end) : clip(text, 500);
}

function transcriptTexts(item: ItemModel, preview: boolean) {
  const output = item.output ?? "";
  const content = readTranscriptEnvelope(item)?.content;
  if (!content) return preview ? [] : [outputAsShown(output)];
  const text = clip(content, TOOL_BODY_MAX_CHARS);
  const markdown = markdownResult(output);
  if (preview) return [markdown ? markdownAsRead(excerpt(text)) : codeBlockPreviewText(text)];
  const texts = [content, outputAsShown(output)];
  if (markdown) texts.unshift(markdownAsRead(text));
  return texts;
}

function TranscriptExcerpt({ text }: { text: string }) {
  const [expanded, setExpanded] = useState(false);
  const preview = excerpt(text);
  return (
    <div className={styles.prose}>
      <Markdown source={expanded ? text : preview} />
      {preview !== text && (
        <Button variant="quiet" size="sm" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>
          {expanded ? "Show less" : "Show more"}
        </Button>
      )}
    </div>
  );
}

function ReadTranscriptBody(props: ToolRenderProps) {
  const { item } = props;
  const output = item.output ?? "";
  if (output === "") return null;
  const envelope = readTranscriptEnvelope(item);
  // Not parseable JSON: show what actually came back rather than an empty
  // block - the envelope shape is documented, not guaranteed by this client.
  if (!envelope?.content)
    return (
      <>
        <MCPToolArguments {...props} />
        <CodeBlock text={output} copyLabel="Copy output" />
      </>
    );
  const markdown = markdownResult(output);
  const text = clip(envelope.content, TOOL_BODY_MAX_CHARS);
  const elided = envelope.elidedTurns ?? 0;
  return (
    <div>
      {item.argumentsJSON?.trim() && (
        <details className={styles.details}>
          <summary>Arguments</summary>
          <MCPToolArguments {...props} />
        </details>
      )}
      {elided > 0 && (
        <div className={CLASS.elision} data-testid="read-transcript-elision">
          {elided} turn{elided === 1 ? "" : "s"} elided by the read's own budget
        </div>
      )}
      {markdown ? (
        <>
          <TranscriptExcerpt text={text} />
          <details className={styles.details}>
            <summary>Transcript source</summary>
            <CodeBlock
              text={text}
              copyText={envelope.content}
              copyLabel={elided > 0 ? "Copy excerpt" : "Copy transcript"}
            />
          </details>
        </>
      ) : (
        <CodeBlock
          text={text}
          copyText={envelope.content}
          copyLabel={elided > 0 ? "Copy excerpt" : "Copy transcript"}
        />
      )}
    </div>
  );
}

registerToolRenderer({
  match: (name) => name === "read_transcript" || name === "read_session_transcript",
  icon: "transcript",
  fold: "quiet",
  // Says what was read and how much, never a dump of the call.
  summary: readTranscriptSummary,
  body: ReadTranscriptBody,
  bodyTexts: (item) => transcriptTexts(item, false),
  bodyPreviewTexts: (item) => transcriptTexts(item, true),
});
