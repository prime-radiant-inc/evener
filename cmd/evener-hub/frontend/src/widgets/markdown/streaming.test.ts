// closeOpenMarkdown is a PURE function (no DOM), so these are plain unit
// tests. The Markdown widget's `live` prop integration is covered in
// markdown.test.tsx; the two live call sites (AgentMessageItem, ThinkBlock)
// cover it end-to-end in their own test files.

import { expect, test } from "vitest";
import { closeOpenMarkdown } from "./streaming";

// Every single-assertion closing case: the input source and the exact closed
// form it must produce.
test.each([
  // --- already-balanced sources pass through untouched -------------------------
  [
    "leaves a source with no markdown markers unchanged",
    "plain prose, nothing to close",
    "plain prose, nothing to close",
  ],
  [
    "leaves balanced emphasis, code, and fences unchanged",
    "**bold** and *italic* and `code` and ~~gone~~\n\n```js\nconst x = 1;\n```",
    "**bold** and *italic* and `code` and ~~gone~~\n\n```js\nconst x = 1;\n```",
  ],

  // --- inline emphasis / code at the stream tail -------------------------------
  ["closes an unterminated ** at the end of the stream", "the answer is **bo", "the answer is **bo**"],
  ["closes an unterminated * at the end of the stream", "an *ital", "an *ital*"],
  ["closes an unterminated ~~ at the end of the stream", "~~str", "~~str~~"],
  ["closes an unterminated inline code span at the end of the stream", "run `evener bui", "run `evener bui`"],
  ["a double-backtick code span closes with a matching double backtick", "``code with ` tick", "``code with ` tick``"],
  // "**a *b" opened strong then em; the em closes first.
  ["closes nested opens in reverse order so the result parses as nested emphasis", "**a *b", "**a *b***"],
  ["an opener closed mid-stream is not closed again", "**bold** trailing", "**bold** trailing"],

  // --- markers that are NOT opens must not be closed ---------------------------
  ["a bullet list marker is not emphasis and is left alone", "* first item\n* second", "* first item\n* second"],
  ["a lone * surrounded by whitespace (math, a footnote star) is not emphasis", "2 * 3 and 4 * 5", "2 * 3 and 4 * 5"],
  ["an escaped \\* is literal text, never an opener", "escaped \\* star", "escaped \\* star"],
  ["markers inside a closed code span do not count", "`a ** b` trailing", "`a ** b` trailing"],
  ["markers inside the OPEN code span at the tail do not count - the span closes first", "`a ** b", "`a ** b`"],

  // --- block boundaries ---------------------------------------------------------
  [
    "emphasis left open across a blank line is dead (markdown emphasis cannot span blocks) - nothing closes",
    "**abandoned\n\nnew paragraph",
    "**abandoned\n\nnew paragraph",
  ],
  ["emphasis spanning a soft-wrapped line inside one paragraph still closes", "**bold\ntext", "**bold\ntext**"],

  // --- fenced code blocks --------------------------------------------------------
  [
    "an unterminated fenced code block gets its closing fence on a new line",
    "```js\nconst x = 1;",
    "```js\nconst x = 1;\n```",
  ],
  ["an unterminated tilde fence closes with tildes", "~~~\ncode", "~~~\ncode\n~~~"],
  [
    "markers inside an open fence are code, not markdown - only the fence closes",
    "```\n**not bold**",
    "```\n**not bold**\n```",
  ],
  [
    "emphasis opened before a fence began died at the block boundary - only the fence closes",
    "**before\n```\ncode",
    "**before\n```\ncode\n```",
  ],
  ["a fence closed mid-stream is not closed again", "```\ncode\n```\nafter **bo", "```\ncode\n```\nafter **bo**"],
  ["a closing fence with a non-whitespace suffix remains code content", "```\n````js\ncode", "```\n````js\ncode\n```"],
  ["a fence indented four spaces is not treated as a fenced block", "    ```\ncode", "    ```\ncode"],
  ["an abandoned emphasis opener does not close across a heading", "**abandoned\n# heading", "**abandoned\n# heading"],
  ["an abandoned emphasis opener does not close across a list", "**abandoned\n- item", "**abandoned\n- item"],
  [
    "indented continuation text stays in the active paragraph",
    "**bold\n    continuation",
    "**bold\n    continuation**",
  ],
  ["emphasis continues across consecutive blockquote lines", "> **bold\n> continuation", "> **bold\n> continuation**"],
  [
    "a lazy blockquote continuation keeps the quoted paragraph active",
    "> **bold\ncontinuation\n> end",
    "> **bold\ncontinuation\n> end**",
  ],
  [
    "an indented nested > child block ends the parent list paragraph",
    "- **parent\n    > child",
    "- **parent\n    > child",
  ],
  [
    "an indented nested - child block ends the parent list paragraph",
    "- **parent\n    - child",
    "- **parent\n    - child",
  ],
  ["an indented nested code block ends the parent list paragraph", "- **parent\n    code", "- **parent\n    code"],
  [
    "a quoted fence clears emphasis and closes only with the same quote depth",
    "> **abandoned\n> ```\n> **code**\n> ```",
    "> **abandoned\n> ```\n> **code**\n> ```",
  ],
  ["an open quoted fence receives a quoted closing fence", "> ```\n> code", "> ```\n> code\n> ```"],
  [
    "spaced nested quote markers do not leak emphasis into the parent quote",
    ">   > **nested\n> parent",
    ">   > **nested\n> parent",
  ],
  [
    "a quoted fence ends when its blockquote container ends",
    "> ```\n> code\noutside **bo",
    "> ```\n> code\noutside **bo**",
  ],
  [
    "a shallower quote ends a deeper quoted fence",
    "> > ```\n> > code\n> outside **bo",
    "> > ```\n> > code\n> outside **bo**",
  ],
  [
    "an over-indented quoted fence line remains code content",
    "> ```\n>     ```\n> code",
    "> ```\n>     ```\n> code\n> ```",
  ],
  ["four spaces between quote markers form a nested quote", ">    > **nested\n> parent", ">    > **nested\n> parent"],
  ["tab-indented quote content does not become a nested quote", ">\t\t> **nested", ">\t\t> **nested"],
  [
    "indented quoted continuation text stays in the active paragraph",
    "> **bold\n>     continuation",
    "> **bold\n>     continuation**",
  ],
  [
    "an indented child block ends a quoted list paragraph",
    "> - **parent\n>     > child",
    "> - **parent\n>     > child",
  ],
  [
    "a quoted list paragraph keeps indented continuation text active",
    "> - **parent\n>     continuation",
    "> - **parent\n>     continuation**",
  ],
  [
    "a nested quoted child scans its own inline markers",
    "> - parent\n>     > **child",
    "> - parent\n>     > **child**",
  ],

  // --- Roborev 4581: nested-child block state must carry across lines --------
  [
    "a deindented heading interrupts a quoted list paragraph (Roborev 4581)",
    "> - **parent\n>     # heading",
    "> - **parent\n>     # heading",
  ],
  [
    "a deindented nested list item interrupts a quoted list paragraph (Roborev 4581)",
    "> - **parent\n>     - nested",
    "> - **parent\n>     - nested",
  ],
  [
    "a nested quoted child carries its quote depth across a continuation line (Roborev 4581)",
    "> - parent\n>     > **child\n>     > continuation",
    "> - parent\n>     > **child\n>     > continuation**",
  ],
  // The synthesized closer must preserve the list's own content indent
  // (Roborev 4803) - a bare "> ```" would exit the list item and open an
  // unrelated outer fence instead of closing this one.
  [
    "a fenced child under a quoted list keeps its fence open across lines (Roborev 4581)",
    "> - parent\n>     ```\n>     **code",
    "> - parent\n>     ```\n>     **code\n>   ```",
  ],

  // --- Roborev 4581 review, fix round 1 ---------------------------------------
  [
    "a doubly-nested list item's own continuation stays active at its deeper indent",
    "> - parent\n>     - **nested\n>       continuation",
    "> - parent\n>     - **nested\n>       continuation**",
  ],
  // Documents current behavior (Roborev 4581 review, Low finding): the fence
  // is tracked against the OUTER blockquote depth, not the nested quote's -
  // the nested `>` on later lines becomes literal fence content, same as any
  // other text inside a fence (fenced code is never markdown, blockquote
  // markers included). The synthesized closer must reproduce the FULL
  // container prefix (outer quote + list indent + nested quote marker) -
  // `"> ```"` alone would exit the list item and the nested blockquote,
  // opening a new outer fence instead of closing this one.
  [
    "a fence opened via a nested quote inside a list closes at the outer quote depth",
    "> - parent\n>     > ```\n>     > code",
    "> - parent\n>     > ```\n>     > code\n>     > ```",
  ],

  // --- Roborev 4801 review, fix round 2 ---------------------------------------
  [
    "indented code under a later sibling list item is not over-deindented",
    "> - parent\n>     - first\n>     - second\n>           **code",
    "> - parent\n>     - first\n>     - second\n>           **code",
  ],
  [
    "an abandoned emphasis opener does not close across a setext heading underline",
    "**abandoned\n===",
    "**abandoned\n===",
  ],

  // --- documented non-goals ------------------------------------------------------
  [
    "underscore emphasis is NEVER auto-closed (snake_case would false-positive constantly)",
    "some _under",
    "some _under",
  ],
  [
    "top-level list scans its own emphasis after resetting the prior paragraph",
    "**bold\n- item *emph",
    "**bold\n- item *emph*",
  ],
  ["nested quoted thematic break resets parent list emphasis", "> - text **emph\n> > ---", "> - text **emph\n> > ---"],
  [
    "nested quoted setext underline resets parent list emphasis",
    "> - text **emph\n> > ===",
    "> - text **emph\n> > ===",
  ],

  // --- CRLF line endings ---------------------------------------------------------
  [
    "closes an open CRLF fence with a newline before the closer",
    "```mermaid\r\ngraph LR\r\nA-->B\r\n",
    "```mermaid\r\ngraph LR\r\nA-->B\r\n\n```",
  ],
  [
    "does not append a phantom fence for a CRLF closing fence at EOF",
    "```mermaid\r\ngraph LR\r\nA-->B\r\n```",
    "```mermaid\r\ngraph LR\r\nA-->B\r\n```",
  ],
])("%s", (_name, source, expected) => {
  expect(closeOpenMarkdown(source)).toBe(expected);
});

test("a nested quoted heading resets the parent list emphasis and closes only its own emphasis", () => {
  const source = "> - text **parent\n> > ## heading *child";

  expect(closeOpenMarkdown(source)).toBe(`${source}*`);
  expect(closeOpenMarkdown("> - text **parent")).toBe("> - text **parent**");
});

test("an empty nested quote ends emphasis from the parent quoted list paragraph", () => {
  const source = "> - text **parent\n> > ";

  expect(closeOpenMarkdown(source)).toBe(source);
  expect(closeOpenMarkdown("> - text **parent")).toBe("> - text **parent**");
});

test("a new top-level heading discards prior paragraph emphasis but closes emphasis opened in the heading", () => {
  const source = "**abandoned\n## heading *active";

  expect(closeOpenMarkdown(source)).toBe(`${source}*`);
  expect(closeOpenMarkdown("## heading *active")).toBe("## heading *active*");
});

// --- CRLF line endings ---------------------------------------------------------
//
// Every end-anchored line predicate below anchors at end-of-line, so a CRLF
// stream must close exactly the way its LF control does. Each case compares
// the appended suffix, which is what the closer logic produced.

test.each([
  ["thematic break", "**open\r\n***\r"],
  ["setext underline", "**open\r\n===\r"],
  ["empty ATX heading", "**open\r\n#\r"],
  ["bare list marker", "**open\r\n-\r"],
  ["bare ordered marker", "**open\r\n1.\r"],
  ["quoted thematic break", "> **open\r\n> ---\r"],
])("does not let a CRLF %s kill emphasis closing differently than LF", (_name, crlf) => {
  const lf = crlf.replaceAll("\r", "");
  expect(closeOpenMarkdown(crlf).slice(crlf.length)).toBe(closeOpenMarkdown(lf).slice(lf.length));
});
