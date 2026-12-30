import { parseAnsiLines } from "@evener/appwire-client";
import { Fragment, type ReactNode, useMemo, useState } from "react";
import { Button } from "../button";
import { CopyButton } from "../copybutton";
import { requireClass } from "../internal/requireClass";
import { AnsiLineContent } from "./ansiLine";
import styles from "./codeblock.module.css";

export interface CodeBlockProps {
  text: string;
  /** Text written by the copy control when display preparation changed the
   * rendered source. Defaults to text. */
  copyText?: string;
  language?: string;
  /** Interpret ANSI Select Graphic Rendition sequences as styled text. Other
   * terminal controls are consumed; this remains a log block, not a terminal. */
  ansi?: boolean;
  /** Shows a right-aligned line-number column ahead of each line. */
  showLineNumbers?: boolean;
  /** The copy control's accessible name. Defaults to "Copy"; a caller whose
   * block holds something more specific (a tool's output) should say so. */
  copyLabel?: string;
  /** Display-only decoration for plain source lines. The callback receives a
   * source line without its separator and its zero-based source line index. */
  renderLine?: (line: string, lineNumber: number) => ReactNode;
  /** Fold long content to its tail behind a "Show N earlier lines" control
   * (the default: a 100-line tail window, Jesse's 2026-10-11 call). A caller
   * whose content is the PRIMARY thing the reader opened - not a supporting
   * dump - opts out: the block always renders every line, with no fold
   * control at all. */
  fold?: boolean;
}

const CLASS = {
  root: requireClass(styles.root, "codeblock.module.css", "root"),
  codeArea: requireClass(styles.codeArea, "codeblock.module.css", "codeArea"),
  header: requireClass(styles.header, "codeblock.module.css", "header"),
  language: requireClass(styles.language, "codeblock.module.css", "language"),
  copy: requireClass(styles.copy, "codeblock.module.css", "copy"),
  pre: requireClass(styles.pre, "codeblock.module.css", "pre"),
  preNoWrap: requireClass(styles.preNoWrap, "codeblock.module.css", "preNoWrap"),
  code: requireClass(styles.code, "codeblock.module.css", "code"),
  line: requireClass(styles.line, "codeblock.module.css", "line"),
  gutter: requireClass(styles.gutter, "codeblock.module.css", "gutter"),
  fold: requireClass(styles.fold, "codeblock.module.css", "fold"),
};

export const CODEBLOCK_CLASS = CLASS;

/** The inset top-right chrome shared by every code/diff block (A4). */
export function CodeBlockHeader({ language, action }: { language?: string; action?: ReactNode }) {
  if (language === undefined && action === undefined) return null;
  return (
    <div className={CLASS.header}>
      {language !== undefined && <span className={CLASS.language}>{language}</span>}
      {action !== undefined && <span className={CLASS.copy}>{action}</span>}
    </div>
  );
}

/** The shared `<pre><code>` body; wrap=false keeps one source line per row. */
export function CodeBlockPre({
  wrap = true,
  className,
  children,
}: {
  wrap?: boolean;
  className?: string;
  children?: ReactNode;
}) {
  const preClass = wrap ? CLASS.pre : `${CLASS.pre} ${CLASS.preNoWrap}`;
  return (
    <pre className={className === undefined ? preClass : `${preClass} ${className}`}>
      <code className={CLASS.code}>{children}</code>
    </pre>
  );
}

/** The same chassis as HTML for dangerouslySetInnerHTML consumers; the caller escapes. */
export function codeBlockHtml({ text, language }: { text: string; language?: string }): string {
  const header = language
    ? `<div class="${CLASS.header}"><span class="${CLASS.language}">${language}</span></div>`
    : "";
  return (
    `<div class="${CLASS.root}"><div class="${CLASS.codeArea}">${header}` +
    `<pre class="${CLASS.pre}"><code class="${CLASS.code}">${text}</code></pre></div></div>`
  );
}

// The reader expanded this tool result on purpose, so the window before any
// fold is a substantial read - 100 lines, Jesse's 2026-10-11 call - not a
// viewport-height teaser. Past TAIL_VISIBLE_LINES lines, the block folds to
// its tail by default - mirroring protocol/toolCallText.ts's tailFold,
// used project-wide for the exact same content (settled shell/read output):
// keep the tail, elide the head, and say honestly how much was elided. The
// tail, not the head, is kept because the informative part of a long dump
// (pytest's FAILURES section, a command's final error) is almost always at
// the end - a fold that hid the tail instead would hide the one thing a
// reader who scrolled this far actually came for.
const TAIL_VISIBLE_LINES = 100;

/** The text mounted by a plain foldable block before Show more is used. */
export function codeBlockPreviewText(text: string): string {
  const lines = text.split("\n");
  return lines.length <= TAIL_VISIBLE_LINES ? text : lines.slice(-TAIL_VISIBLE_LINES).join("\n");
}

/**
 * A block of source/tool-output text: mono font, an optional language label
 * and line-number gutter, and a copy control inset into the block's top-right
 * corner. No syntax highlighting - YAGNI this wave; add a highlighter only when
 * a real consumer needs one.
 */
export function CodeBlock({
  text,
  copyText,
  language,
  ansi = false,
  showLineNumbers = false,
  copyLabel = "Copy",
  renderLine,
  fold = true,
}: CodeBlockProps) {
  const allLines = useMemo(() => (ansi ? parseAnsiLines(text) : text.split("\n")), [ansi, text]);
  const isLong = fold && allLines.length > TAIL_VISIBLE_LINES;
  // "revealed" lifts the fold - once the reader has asked to see everything,
  // re-folding is their own explicit "Show fewer lines" click below, not
  // something a re-render should silently undo out from under them.
  const [revealed, setRevealed] = useState(false);
  const folded = isLong && !revealed;
  // The real line number the tail STARTS at (1-based) - needed so a folded
  // gutter reads e.g. "15, 16, 17…", the lines' actual position in the
  // output, never renumbered from 1 as if the head had never existed.
  const tailStart = folded ? allLines.length - TAIL_VISIBLE_LINES : 0;
  const visibleLines = folded ? allLines.slice(tailStart) : allLines;
  const hiddenCount = tailStart;
  return (
    <div className={CLASS.root} data-code-block="">
      {/* The banner sits ABOVE the tail it's folding away: the hidden lines
          would render here if revealed, so this is where "reveal them" belongs -
          not a footer, which would put the control past the content it's about. */}
      {folded && (
        <div className={CLASS.fold}>
          <Button variant="quiet" size="sm" onClick={() => setRevealed(true)}>
            Show {hiddenCount} earlier line{hiddenCount === 1 ? "" : "s"}
          </Button>
        </div>
      )}
      <div className={CLASS.codeArea}>
        <CodeBlockHeader language={language} action={<CopyButton text={copyText ?? text} label={copyLabel} />} />
        <CodeBlockPre>
          {showLineNumbers
            ? visibleLines.map((line, i) => (
                // tailStart + i is this line's actual displayed line number
                // (the gutter below), not an arbitrary position - visibleLines
                // is derived fresh from the text prop every render, in the
                // same fixed order text.split gives it.
                // biome-ignore lint/suspicious/noArrayIndexKey: tailStart + i is the displayed line number itself, see above
                <span key={i} className={CLASS.line}>
                  <span className={CLASS.gutter} aria-hidden="true">
                    {tailStart + i + 1}
                  </span>
                  <span>
                    {ansi ? (
                      typeof line === "string" ? (
                        line
                      ) : (
                        <AnsiLineContent line={line} />
                      )
                    ) : (
                      (renderLine?.(line as string, tailStart + i) ?? (line as string))
                    )}
                  </span>
                </span>
              ))
            : ansi
              ? visibleLines.map((line, index) => (
                  // biome-ignore lint/suspicious/noArrayIndexKey: tailStart + index is the stable displayed source line number
                  <Fragment key={tailStart + index}>
                    {index > 0 ? "\n" : null}
                    {typeof line === "string" ? line : <AnsiLineContent line={line} />}
                  </Fragment>
                ))
              : (visibleLines as string[]).map((line, index) => {
                  const rendered = renderLine?.(line, tailStart + index) ?? line;
                  return (
                    // biome-ignore lint/suspicious/noArrayIndexKey: tailStart + index is the stable displayed source line number
                    <Fragment key={tailStart + index}>
                      {index > 0 ? "\n" : null}
                      <span>{rendered}</span>
                    </Fragment>
                  );
                })}
        </CodeBlockPre>
      </div>
      {/* isLong (not just `folded`) - once revealed, the way back to the tail
          view has to keep showing even though `folded` itself just went false. */}
      {isLong && revealed && (
        <div className={CLASS.fold}>
          <Button variant="quiet" size="sm" onClick={() => setRevealed(false)}>
            Show fewer lines
          </Button>
        </div>
      )}
    </div>
  );
}
