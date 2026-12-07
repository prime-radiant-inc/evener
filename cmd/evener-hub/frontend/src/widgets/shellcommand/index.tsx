import type { JSX } from "react";
import { Fragment } from "react";
import { CodeBlock, CodeBlockPre } from "../codeblock";
import { formatShellCommand, type ShellCommandToken, tokenizeShellCommand } from "./shellCommand";
import styles from "./shellcommand.module.css";

export { excerptShellCommand } from "./shellCommand";

export interface ShellCommandBlockProps {
  command: string;
  // copyText overrides what "Copy command" places on the clipboard, for a
  // caller that displays a modified command but must still copy the
  // original — shellTool.tsx's cd-prefix strip (display-only: the reader
  // can always recover the exact command they ran). Defaults to `command`.
  copyText?: string;
  // Drops the CodeBlock chrome (copy control, fold) for hosts that are
  // themselves non-interactive — a hover-card bubble whose pointer-events
  // none surface would leave a dead, keyboard-reachable button in a
  // tooltip. The pretty-printed lines and token styling stay.
  chromeless?: boolean;
}

function CommandLineSpan({
  indent,
  lineTokens,
  keyPrefix,
}: {
  indent: number;
  lineTokens: ShellCommandToken[];
  keyPrefix: string;
}): JSX.Element {
  let tokenStart = 0;
  return (
    <span style={{ paddingInlineStart: `${indent}ch` }}>
      {lineTokens.map((part) => {
        const key = `${keyPrefix}-${tokenStart}`;
        tokenStart += part.text.length;
        return (
          <span
            key={key}
            className={part.kind === "plain" ? undefined : styles[part.kind]}
            data-shell-token-kind={part.kind}
          >
            {part.text}
          </span>
        );
      })}
    </span>
  );
}

export function ShellCommandBlock({ command, copyText, chromeless }: ShellCommandBlockProps): JSX.Element {
  const lines = formatShellCommand(command);
  const tokens = tokenizeShellCommand(lines);
  const displayText = lines.map((line) => line.text).join("\n");

  // The chromeless host clips the lines itself (the --codeblock-* host
  // seams), so no fold and no copy control render here. A literal newline
  // between the line spans keeps each formatted line on its own row, like
  // the ordinary block's per-line rows.
  if (chromeless) {
    return (
      <CodeBlockPre>
        {lines.map((line, index) => (
          <Fragment key={index}>
            {index > 0 ? "\n" : null}
            <CommandLineSpan
              // biome-ignore lint/suspicious/noArrayIndexKey: formatted command lines have no durable identity and stay in source order
              indent={line.indent}
              lineTokens={tokens[index] ?? [{ text: line.text, kind: "plain" }]}
              keyPrefix={`${index}`}
            />
          </Fragment>
        ))}
      </CodeBlockPre>
    );
  }

  return (
    <CodeBlock
      text={displayText}
      copyText={copyText ?? command}
      copyLabel="Copy command"
      // The command is the PRIMARY content of an expanded shell row, not a
      // supporting dump: render every formatted line, never a tail fold.
      fold={false}
      renderLine={(line, lineNumber) => (
        <CommandLineSpan
          indent={lines[lineNumber]?.indent ?? 0}
          lineTokens={tokens[lineNumber] ?? [{ text: line, kind: "plain" }]}
          keyPrefix={`${lineNumber}`}
        />
      )}
    />
  );
}
