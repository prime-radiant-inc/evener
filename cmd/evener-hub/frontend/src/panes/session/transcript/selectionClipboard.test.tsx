import { render } from "@testing-library/react";
import { expect, test } from "vitest";
import { Markdown } from "../../../widgets";
import { SpeakerHeader } from "./messages/SpeakerHeader";
import { selectionFormatsForMessageRanges } from "./selectionClipboard";
import type { MessageContentRange } from "./selectionQuoteLogic";

function selectionFormatsForRanges(ranges: Range[], messageRoot: Element, selectedText?: string) {
  const [first, ...rest] = ranges;
  if (!first) throw new Error("test requires at least one range");
  const fragments: [MessageContentRange, ...MessageContentRange[]] = [
    { range: first, messageRoot },
    ...rest.map((range) => ({ range, messageRoot })),
  ];
  return selectionFormatsForMessageRanges(fragments, selectedText);
}

function withFixture(markup: string, run: (root: Element, messageRoot: Element) => void): void {
  const host = document.createElement("div");
  host.setAttribute("data-message-body", "");
  host.innerHTML = `<div class="markdown-root">${markup}</div>`;
  document.body.appendChild(host);
  try {
    const root = host.querySelector(".markdown-root");
    if (!root) throw new Error("fixture has no markdown root");
    run(root, host);
  } finally {
    host.remove();
  }
}

function selectRange(startNode: Node, startOffset: number, endNode: Node, endOffset: number): Range {
  const range = document.createRange();
  range.setStart(startNode, startOffset);
  range.setEnd(endNode, endOffset);
  return range;
}

function textNode(root: ParentNode, selector: string): Text {
  const element = root.querySelector(selector);
  const text = element?.firstChild;
  if (!text) throw new Error(`fixture has no text for ${selector}`);
  return text as Text;
}

test("keeps inline formatting around a selection inside bold text", () => {
  withFixture("<p>Hello <strong>bold world</strong></p>", (root, messageRoot) => {
    const bold = root.querySelector("strong");
    if (!bold?.firstChild) throw new Error("fixture has no bold text");
    const formats = selectionFormatsForRanges([selectRange(bold.firstChild, 0, bold.firstChild, 4)], messageRoot);
    expect(formats).toEqual({
      text: "bold",
      html: "<p><strong>bold</strong></p>",
      markdown: "**bold**",
    });
  });
});

test("converts links and emphasis spanning one paragraph", () => {
  withFixture('<p><strong>bold</strong> and <a href="https://example.com">link</a></p>', (root, messageRoot) => {
    const bold = root.querySelector("strong")?.firstChild;
    const link = root.querySelector("a")?.firstChild;
    if (!bold || !link) throw new Error("fixture has no inline nodes");
    const formats = selectionFormatsForRanges([selectRange(bold, 0, link, 4)], messageRoot);
    expect(formats.markdown).toBe("**bold** and [link](https://example.com)");
    expect(formats.html).toBe('<p><strong>bold</strong> and <a href="https://example.com">link</a></p>');
  });
});

test("restores a list wrapper and ordered start when the selection is list contents", () => {
  withFixture('<ol start="3"><li>three</li><li>four</li></ol>', (root, messageRoot) => {
    const first = textNode(root, "li");
    const items = root.querySelectorAll("li");
    const last = items[items.length - 1]?.firstChild;
    if (!last) throw new Error("fixture has no last list item");
    const formats = selectionFormatsForRanges([selectRange(first, 0, last, 4)], messageRoot);
    expect(formats.markdown).toBe("3. three\n4. four");
    expect(formats.html).toBe('<ol start="3"><li>three</li><li>four</li></ol>');
  });
});

test("serializes a rendered heading, paragraph, code span, and link", () => {
  const { container } = render(
    <div data-message-body="">
      <Markdown source={"## Plan\n\nUse **bold**, *italic*, `code`, and [docs](https://example.com)."} />
    </div>,
  );
  const messageRoot = container.querySelector("[data-message-body]");
  const heading = messageRoot?.querySelector("h2")?.firstChild;
  const link = messageRoot?.querySelector("a")?.firstChild;
  const paragraph = messageRoot?.querySelector("p");
  const finalPeriod = paragraph?.lastChild;
  if (!messageRoot || !heading || !link || !finalPeriod) throw new Error("fixture has no rendered markdown");
  const formats = selectionFormatsForRanges(
    [selectRange(heading, 0, finalPeriod, finalPeriod.textContent?.length ?? 0)],
    messageRoot,
  );
  expect(formats.markdown).toBe("## Plan\n\nUse **bold**, *italic*, `code`, and [docs](https://example.com).");
  expect(formats.html).toContain("<h2>Plan</h2>");
  expect(formats.html).toContain("<strong>bold</strong>");
  expect(formats.html).toContain("<em>italic</em>");
  expect(formats.html).toContain("<code>code</code>");
  expect(formats.html).toContain('<a href="https://example.com">docs</a>');
});

test.each([
  { tag: "h1", underline: "===========" },
  { tag: "h2", underline: "-----------" },
])("uses Setext syntax for a multi-line $tag heading with a hard break", ({ tag, underline }) => {
  const source = `First line  \nSecond line\n${underline}`;
  const { container } = render(
    <div data-message-body="">
      <Markdown source={source} />
    </div>,
  );
  const messageRoot = container.querySelector("[data-message-body]");
  const heading = messageRoot?.querySelector(tag);
  const first = heading?.firstChild;
  const last = heading?.lastChild;
  if (!messageRoot || !heading || !first || !last) throw new Error("fixture has no multi-line heading");
  const formats = selectionFormatsForRanges([selectRange(first, 0, last, last.textContent?.length ?? 0)], messageRoot);
  expect(formats.markdown).toBe(source);
  const rendered = render(<Markdown source={formats.markdown} />);
  const headings = rendered.container.querySelectorAll(tag);
  expect(headings).toHaveLength(1);
  expect(rendered.container.querySelector("p")).toBeNull();
  expect(headings[0]?.querySelector("br")).toBeTruthy();
  expect(headings[0]?.textContent).toContain("First line");
  expect(headings[0]?.textContent).toContain("Second line");
});

test("fences a selected rendered code block with its language and no chrome", () => {
  const { container } = render(
    <div data-message-body="">
      <Markdown source={"```go\nfunc main() {}\n```"} />
    </div>,
  );
  const messageRoot = container.querySelector("[data-message-body]");
  const code = messageRoot?.querySelector("code");
  if (!messageRoot || !code?.firstChild) throw new Error("fixture has no code block");
  const formats = selectionFormatsForRanges(
    [selectRange(code.firstChild, 0, code.firstChild, code.textContent?.length ?? 0)],
    messageRoot,
  );
  expect(formats.markdown).toBe("```go\nfunc main() {}\n```");
  expect(formats.html).toBe("<pre><code>func main() {}</code></pre>");
  expect(formats.html).not.toContain("go");
});

test("serializes a selected table as GFM and a semantic HTML table", () => {
  withFixture(
    '<div class="table-wrap"><table><thead><tr><th>A</th><th align="center">B</th></tr></thead>' +
      "<tbody><tr><td>1</td><td>2</td></tr></tbody></table></div>",
    (root, messageRoot) => {
      const header = textNode(root, "th");
      const cells = root.querySelectorAll("td");
      const last = cells[cells.length - 1]?.firstChild;
      if (!last) throw new Error("fixture has no body cell");
      const formats = selectionFormatsForRanges([selectRange(header, 0, last, 1)], messageRoot);
      expect(formats.markdown).toBe("| A |  B  |\n| - | :-: |\n| 1 |  2  |");
      expect(formats.html).toContain("<table>");
      expect(formats.html).toContain('<th align="center">B</th>');
      expect(formats.html).toContain("<td>2</td>");
    },
  );
});

test("skips action buttons, hidden glyphs, and code-block chrome", () => {
  withFixture(
    '<p>See <a data-entity-link="job" href="evener://job/abc">' +
      '<span role="img" aria-hidden="true"><svg></svg></span><span>job abc</span></a>' +
      '<span data-file-action=""><button>Open</button></span> here</p>',
    (root, messageRoot) => {
      const paragraph = root.querySelector("p");
      if (!paragraph) throw new Error("fixture has no paragraph");
      const formats = selectionFormatsForRanges(
        [selectRange(paragraph, 0, paragraph, paragraph.childNodes.length)],
        messageRoot,
      );
      expect(formats.markdown).toBe("See [job abc](evener://job/abc) here");
      expect(formats.html).toBe('<p>See <a href="evener://job/abc">job abc</a> here</p>');
      expect(formats.html).not.toContain("Open");
      expect(formats.html).not.toContain("svg");
    },
  );
});

test("keeps the original number of a partially selected ordered list", () => {
  withFixture("<ol><li>one</li><li>two</li><li>three</li></ol>", (root, messageRoot) => {
    const second = root.querySelectorAll("li")[1]?.firstChild;
    if (!second) throw new Error("fixture has no second item");
    const formats = selectionFormatsForRanges([selectRange(second, 0, second, 3)], messageRoot);
    expect(formats.markdown).toBe("2. two");
    expect(formats.html).toBe('<ol start="2"><li>two</li></ol>');
  });
});

test("keeps the original number when selecting a later item of a started list", () => {
  withFixture('<ol start="3"><li>three</li><li>four</li></ol>', (root, messageRoot) => {
    const second = root.querySelectorAll("li")[1]?.firstChild;
    if (!second) throw new Error("fixture has no second item");
    const formats = selectionFormatsForRanges([selectRange(second, 0, second, 4)], messageRoot);
    expect(formats.markdown).toBe("4. four");
    expect(formats.html).toBe('<ol start="4"><li>four</li></ol>');
  });
});

test("renumbers an ordered list when the selection continues past its end", () => {
  withFixture("<ol><li>one</li><li>two</li><li>three</li></ol><p>after list</p>", (root, messageRoot) => {
    const second = root.querySelectorAll("li")[1]?.firstChild;
    const after = root.querySelector("p")?.firstChild;
    if (!second || !after) throw new Error("fixture has no selection endpoints");
    const formats = selectionFormatsForRanges([selectRange(second, 0, after, 5)], messageRoot);
    expect(formats.markdown).toBe("2. two\n3. three\n\nafter");
  });
});

test("does not prepend an outer marker when only nested list items are selected", () => {
  withFixture("<ul><li>outer<ul><li>one</li><li>two</li></ul></li></ul>", (root, messageRoot) => {
    const items = root.querySelectorAll("li");
    const first = items[1]?.firstChild;
    const last = items[2]?.firstChild;
    if (!first || !last) throw new Error("fixture has no nested items");
    const formats = selectionFormatsForRanges([selectRange(first, 0, last, 3)], messageRoot);
    expect(formats.markdown).toBe("- one\n- two");
    expect(formats.html).toBe("<ul><li>one</li><li>two</li></ul>");
  });
});

test("preserves blank lines inside a selected code fence", () => {
  const { container } = render(
    <div data-message-body="">
      <Markdown source={"```js\na\n\n\nb\n```"} />
    </div>,
  );
  const messageRoot = container.querySelector("[data-message-body]");
  const code = messageRoot?.querySelector("code");
  if (!messageRoot || !code?.firstChild) throw new Error("fixture has no code block");
  const formats = selectionFormatsForRanges(
    [selectRange(code.firstChild, 0, code.firstChild, code.textContent?.length ?? 0)],
    messageRoot,
  );
  expect(formats.markdown).toBe("```js\na\n\n\nb\n```");
});

test("escapes literal Markdown characters and link labels", () => {
  withFixture(
    '<p>Use **bold** and &lt;tag&gt; and <a href="https://example.com">a ] b</a></p>',
    (root, messageRoot) => {
      const paragraph = root.querySelector("p");
      if (!paragraph) throw new Error("fixture has no paragraph");
      const formats = selectionFormatsForRanges(
        [selectRange(paragraph, 0, paragraph, paragraph.childNodes.length)],
        messageRoot,
      );
      expect(formats.markdown).toBe("Use \\*\\*bold\\*\\* and \\<tag> and [a \\] b](https://example.com)");
    },
  );
});

test("does not invent a table header when only body cells are selected", () => {
  withFixture(
    "<table><thead><tr><th>A</th><th>B</th></tr></thead><tbody><tr><td>1</td><td>2</td></tr></tbody></table>",
    (root, messageRoot) => {
      const cell = root.querySelector("td")?.firstChild;
      if (!cell) throw new Error("fixture has no body cell");
      const formats = selectionFormatsForRanges([selectRange(cell, 0, cell, 1)], messageRoot);
      expect(formats.markdown).toBe("1");
    },
  );
});

test("keeps table columns aligned when the selection starts inside a later header cell", () => {
  withFixture(
    "<table><thead><tr><th>Name</th><th>Status</th></tr></thead>" +
      "<tbody><tr><td>Alpha</td><td>Active</td></tr></tbody></table>",
    (root, messageRoot) => {
      const statusHeader = root.querySelectorAll("th")[1]?.firstChild;
      const active = root.querySelectorAll("td")[1]?.firstChild;
      if (!statusHeader || !active) throw new Error("fixture has no selected status cells");
      const formats = selectionFormatsForRanges([selectRange(statusHeader, 0, active, 6)], messageRoot);
      expect(formats.markdown).toBe("|       | Status |\n| ----- | ------ |\n| Alpha | Active |");
      expect(formats.html).toContain("<th></th><th>Status</th>");
      expect(formats.html).toContain("<td>Alpha</td><td>Active</td>");
      expect(formats.markdown).not.toContain("Name");
      expect(formats.html).not.toContain("Name");
    },
  );
});

test("preserves blank lines in a selected code fence nested in a list", () => {
  withFixture(
    '<ul><li><div data-code-block=""><pre data-code-language="js"><code>a\n\n\nb</code></pre></div></li></ul>',
    (root, messageRoot) => {
      const item = root.querySelector("li");
      if (!item) throw new Error("fixture has no list item");
      const formats = selectionFormatsForRanges([selectRange(item, 0, item, item.childNodes.length)], messageRoot);
      expect(formats.markdown).toBe("- ```js\n  a\n\n\n  b\n  ```");
    },
  );
});

test("escapes a literal ordered-list marker at the start of copied prose", () => {
  withFixture("<p>Steps: 2. Verify the result</p>", (root, messageRoot) => {
    const paragraph = root.querySelector("p")?.firstChild;
    if (!paragraph) throw new Error("fixture has no paragraph text");
    const text = paragraph.textContent ?? "";
    const start = text.indexOf("2.");
    const formats = selectionFormatsForRanges([selectRange(paragraph, start, paragraph, text.length)], messageRoot);
    expect(formats.markdown).toBe("2\\. Verify the result");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("ol")).toBeNull();
    expect(container.querySelector("p")?.textContent).toBe("2. Verify the result");
  });
});

test("escapes a literal unordered-list marker at the start of copied prose", () => {
  withFixture("<p>Note: - still prose</p>", (root, messageRoot) => {
    const paragraph = root.querySelector("p")?.firstChild;
    if (!paragraph) throw new Error("fixture has no paragraph text");
    const text = paragraph.textContent ?? "";
    const start = text.indexOf("-");
    const formats = selectionFormatsForRanges([selectRange(paragraph, start, paragraph, text.length)], messageRoot);
    expect(formats.markdown).toBe("\\- still prose");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("ul")).toBeNull();
    expect(container.querySelector("p")?.textContent).toBe("- still prose");
  });
});

test("keeps block separators to one blank line around a horizontal rule", () => {
  withFixture("<p>before</p><hr><p>after</p>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("before\n\n***\n\nafter");
  });
});

test("aligns a multi-row body selection to its original columns", () => {
  withFixture(
    '<table><thead><tr><th>Name</th><th align="center">Status</th></tr></thead><tbody>' +
      '<tr><td>Alpha</td><td align="center">Active</td></tr>' +
      '<tr><td>Beta</td><td align="center">Inactive</td></tr></tbody></table>',
    (root, messageRoot) => {
      const rows = root.querySelectorAll("tbody tr");
      const active = rows[0]?.querySelectorAll("td")[1]?.firstChild;
      const inactive = rows[1]?.querySelectorAll("td")[1]?.firstChild;
      if (!active || !inactive) throw new Error("fixture has no selected body cells");
      const formats = selectionFormatsForRanges([selectRange(active, 0, inactive, 8)], messageRoot);
      expect(formats.markdown).toBe(
        "|      |          |\n| ---- | :------: |\n|      |  Active  |\n| Beta | Inactive |",
      );
      expect(formats.html).toContain('<tr><td></td><td align="center">Active</td></tr>');
      expect(formats.html).toContain('<tr><td>Beta</td><td align="center">Inactive</td></tr>');
      expect(formats.markdown).not.toContain("Name");
      expect(formats.markdown).not.toContain("Status");
    },
  );
});

test("includes Mermaid fallback source without its status text", () => {
  withFixture(
    '<p>Before</p><div data-mermaid-diagram=""><div><div data-code-header=""><span>mermaid</span></div>' +
      "<pre><code>graph TD\nA--&gt;B</code></pre><p>Couldn't render this diagram.</p></div></div><p>After</p>",
    (root, messageRoot) => {
      const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
      expect(formats.markdown).toBe("Before\n\n```mermaid\ngraph TD\nA-->B\n```\n\nAfter");
      expect(formats.html).toContain("<pre><code>graph TD\nA--&gt;B</code></pre>");
      expect(formats.markdown).not.toContain("Couldn't render this diagram.");
      expect(formats.html).not.toContain("Couldn't render this diagram.");
    },
  );
});

test("omits a rendered Mermaid diagram while keeping surrounding prose", () => {
  withFixture(
    '<p>Before</p><div data-mermaid-diagram=""><button aria-label="Open diagram fullscreen"><div aria-hidden="true"><svg></svg></div></button></div><p>After</p>',
    (root, messageRoot) => {
      const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
      expect(formats.markdown).toBe("Before\n\nAfter");
      expect(formats.html).toBe("<p>Before</p><p>After</p>");
    },
  );
});

test("escapes a literal thematic-break dash run at the start of copied prose", () => {
  withFixture("<p>Separator: ---</p>", (root, messageRoot) => {
    const paragraph = root.querySelector("p")?.firstChild;
    if (!paragraph) throw new Error("fixture has no paragraph text");
    const text = paragraph.textContent ?? "";
    const start = text.indexOf("---");
    const formats = selectionFormatsForRanges([selectRange(paragraph, start, paragraph, text.length)], messageRoot);
    expect(formats.markdown).toBe("\\---");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("hr")).toBeNull();
    expect(container.querySelector("p")?.textContent).toBe("---");
  });
});

test("keeps a parent paragraph separate from a nested list", () => {
  withFixture("<ul><li><p>Parent</p><ul><li>Nested</li></ul><p>After</p></li></ul>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("- Parent\n  - Nested\n\n  After");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("ul ul li")?.textContent).toBe("Nested");
    const parentParagraphs = Array.from(container.querySelectorAll("ul > li > p")).map((p) => p.textContent);
    expect(parentParagraphs).toEqual(["Parent", "After"]);
  });
});

test("does not invent a link label when the selection stops at a link boundary", () => {
  withFixture('<p>Read <a href="https://example.com">docs</a> now</p>', (root, messageRoot) => {
    const paragraph = root.querySelector("p");
    const prose = paragraph?.firstChild;
    const linkText = paragraph?.querySelector("a")?.firstChild;
    if (!paragraph || !prose || !linkText) throw new Error("fixture has no paragraph and link");
    const emptyLabel = selectionFormatsForRanges([selectRange(prose, 0, linkText, 0)], messageRoot);
    expect(emptyLabel.markdown).toBe("Read");
    expect(emptyLabel.markdown).not.toContain("example.com");
    const partialLabel = selectionFormatsForRanges([selectRange(prose, 0, linkText, 1)], messageRoot);
    expect(partialLabel.markdown).toBe("Read [d](https://example.com)");
  });
});

test("keeps the parent list marker when a nested selection also includes a parent sibling", () => {
  withFixture(
    "<ol><li>Parent one<ul><li>Nested a</li><li>Nested b</li></ul></li><li>Parent two</li></ol>",
    (root, messageRoot) => {
      const nested = root.querySelectorAll("ul li")[0]?.firstChild;
      const sibling = root.querySelectorAll("ol > li")[1]?.firstChild;
      if (!nested || !sibling) throw new Error("fixture has no list selection endpoints");
      const formats = selectionFormatsForRanges([selectRange(nested, 0, sibling, 10)], messageRoot);
      expect(formats.markdown).toBe("1. - Nested a\n   - Nested b\n2. Parent two");
      const { container } = render(<Markdown source={formats.markdown} />);
      expect(container.querySelectorAll("ol")).toHaveLength(1);
      expect(container.querySelectorAll("ol > li")).toHaveLength(2);
      expect(container.querySelector("ol > li ul")?.textContent).toContain("Nested a");
    },
  );
});

test("uses an empty-header GFM table for one row with multiple selected cells", () => {
  withFixture(
    '<table><thead><tr><th>Name</th><th align="center">Status</th><th align="right">Score</th></tr></thead>' +
      '<tbody><tr><td>Alpha</td><td align="center">Active</td><td align="right">7</td></tr></tbody></table>',
    (root, messageRoot) => {
      const cells = root.querySelectorAll("tbody td");
      const active = cells[1]?.firstChild;
      const score = cells[2]?.firstChild;
      if (!active || !score) throw new Error("fixture has no selected body cells");
      const formats = selectionFormatsForRanges([selectRange(active, 0, score, 1)], messageRoot);
      expect(formats.markdown).toBe("|   |        |    |\n| - | :----: | -: |\n|   | Active |  7 |");
      expect(formats.html).toContain('<tr><td></td><td align="center">Active</td><td align="right">7</td></tr>');
    },
  );
});

test("omits a code block only touched at its text boundary", () => {
  withFixture('<p>Before</p><pre data-code-language="go"><code>func main() {}</code></pre>', (root, messageRoot) => {
    const prose = root.querySelector("p")?.firstChild;
    const code = root.querySelector("code")?.firstChild;
    if (!prose || !code) throw new Error("fixture has no prose and code text");
    const boundary = selectionFormatsForRanges([selectRange(prose, 0, code, 0)], messageRoot);
    expect(boundary.markdown).toBe("Before");
    expect(boundary.html).toBe("<p>Before</p>");
    const partial = selectionFormatsForRanges([selectRange(prose, 0, code, 1)], messageRoot);
    expect(partial.markdown).toBe("Before\n\n```go\nf\n```");
    expect(partial.html).toContain("<pre><code>f</code></pre>");
  });
});

test("preserves an intentionally selected empty code block", () => {
  withFixture('<p>Before</p><pre data-code-language="go"><code></code></pre>', (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("Before\n\n```go\n```");
    expect(formats.html).toBe("<p>Before</p><pre><code></code></pre>");
  });
});

test("preserves a trailing newline in a selected code fence", () => {
  withFixture('<pre data-code-language="go"><code>line\n</code></pre>', (root, messageRoot) => {
    const code = root.querySelector("code")?.firstChild;
    if (!code) throw new Error("fixture has no code text");
    const formats = selectionFormatsForRanges(
      [selectRange(code, 0, code, (code.textContent ?? "").length)],
      messageRoot,
    );
    expect(formats.markdown).toBe("```go\nline\n\n```");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("code")?.textContent).toBe("line\n");
  });
});

test("returns no clipboard payload for a selection wholly inside skipped chrome", () => {
  withFixture(
    '<ul><li><div data-code-block=""><div data-code-header=""><span>go</span></div>' +
      '<pre data-code-language="go"><code>func main() {}</code></pre></div></li></ul>',
    (root, messageRoot) => {
      const label = root.querySelector("[data-code-header] span")?.firstChild;
      if (!label) throw new Error("fixture has no code header label");
      const formats = selectionFormatsForRanges([selectRange(label, 0, label, 2)], messageRoot);
      expect(formats.text).toBe("");
      expect(formats.html).toBe("");
      expect(formats.markdown).toBe("");
    },
  );
});

test("preserves verbatim spaces inside inline code plain text", () => {
  withFixture("<p>Run <code>printf 'a  b'</code></p>", (root, messageRoot) => {
    const code = root.querySelector("code")?.firstChild;
    if (!code) throw new Error("fixture has no inline code text");
    const formats = selectionFormatsForRanges(
      [selectRange(code, 0, code, (code.textContent ?? "").length)],
      messageRoot,
    );
    expect(formats.text).toBe("printf 'a  b'");
  });
});

test("preserves literal U+E000 alongside block breaks", () => {
  withFixture("<p>Before \uE000</p><p>After</p>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.text).toBe("Before \uE000\nAfter");
  });
  withFixture("<table><tbody><tr><td>A \uE000</td><td>B</td></tr></tbody></table>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.text).toBe("A \uE000\tB");
  });
});

test("joins plain-text table cells with tabs and keeps rows on separate lines", () => {
  withFixture(
    "<table><thead><tr><th>Name</th><th>Status</th></tr></thead>" +
      "<tbody><tr><td>Alpha</td><td>Active</td></tr></tbody></table>",
    (root, messageRoot) => {
      const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
      expect(formats.text).toBe("Name\tStatus\nAlpha\tActive");
    },
  );
});

test("retains empty table positions in clipped plain-text rows", () => {
  withFixture(
    "<table><thead><tr><th>Name</th><th>Status</th></tr></thead>" +
      "<tbody><tr><td>Alpha</td><td>Active</td></tr></tbody></table>",
    (root, messageRoot) => {
      const statusHeader = root.querySelectorAll("th")[1]?.firstChild;
      const active = root.querySelectorAll("td")[1]?.firstChild;
      if (!statusHeader || !active) throw new Error("fixture has no selected status cells");
      const formats = selectionFormatsForRanges([selectRange(statusHeader, 0, active, 6)], messageRoot);
      expect(formats.text).toBe("\tStatus\nAlpha\tActive");
    },
  );
});

test("preserves a selected code line ending", () => {
  withFixture('<pre data-code-language="go"><code>line one\nline two</code></pre>', (root, messageRoot) => {
    const code = root.querySelector("code")?.firstChild;
    if (!code) throw new Error("fixture has no code text");
    const text = code.textContent ?? "";
    const end = text.indexOf("\n") + 1;
    const formats = selectionFormatsForRanges([selectRange(code, 0, code, end)], messageRoot);
    expect(formats.text).toBe("line one\n");
  });
});

test("does not escape a pipe in a standalone table cell code span", () => {
  withFixture("<table><tbody><tr><td><code>ls | sort</code></td></tr></tbody></table>", (root, messageRoot) => {
    const code = root.querySelector("code")?.firstChild;
    if (!code) throw new Error("fixture has no cell code text");
    const text = code.textContent ?? "";
    const formats = selectionFormatsForRanges([selectRange(code, 0, code, text.length)], messageRoot);
    expect(formats.markdown).toBe("`ls | sort`");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("code")?.textContent).toBe("ls | sort");
  });
});

test("preserves a space between inline words before a nested list", () => {
  withFixture(
    "<ul><li><strong>bold</strong> <em>italic</em><ul><li>nested</li></ul></li></ul>",
    (root, messageRoot) => {
      const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
      expect(formats.markdown).toBe("- **bold** *italic*\n  - nested");
      expect(formats.html).toBe("<ul><li><strong>bold</strong> <em>italic</em><ul><li>nested</li></ul></li></ul>");
    },
  );
});

test("starts a selected code fence on its own line after list item prose", () => {
  withFixture(
    '<ul><li>Intro<div data-code-block=""><div data-code-header=""><span>go</span></div>' +
      '<pre data-code-language="go"><code>code</code></pre></div></li></ul>',
    (root, messageRoot) => {
      const item = root.querySelector("li");
      if (!item) throw new Error("fixture has no list item");
      const formats = selectionFormatsForRanges([selectRange(item, 0, item, item.childNodes.length)], messageRoot);
      expect(formats.markdown).toBe("- Intro\n  ```go\n  code\n  ```");
      const { container } = render(<Markdown source={formats.markdown} />);
      expect(container.querySelector("li pre code")?.textContent?.trim()).toBe("code");
    },
  );
});

test("preserves a file link inside a selected inline code span", () => {
  withFixture(
    '<p>Open <code><a href="https://hub.example/file?path=src%2Fretry.go">src/retry.go</a></code></p>',
    (root, messageRoot) => {
      const label = root.querySelector("code a")?.firstChild;
      if (!label) throw new Error("fixture has no linked code text");
      const text = label.textContent ?? "";
      const formats = selectionFormatsForRanges([selectRange(label, 0, label, text.length)], messageRoot);
      expect(formats.markdown).toBe("[`src/retry.go`](https://hub.example/file?path=src%2Fretry.go)");
      expect(formats.html).toBe(
        '<p><code><a href="https://hub.example/file?path=src%2Fretry.go">src/retry.go</a></code></p>',
      );
    },
  );
});

test("drops an empty heading wrapper touched only at its boundary", () => {
  withFixture("<p>Before</p><h2>Heading</h2>", (root, messageRoot) => {
    const prose = root.querySelector("p")?.firstChild;
    const heading = root.querySelector("h2")?.firstChild;
    if (!prose || !heading) throw new Error("fixture has no prose and heading");
    const formats = selectionFormatsForRanges([selectRange(prose, 0, heading, 0)], messageRoot);
    expect(formats.markdown).toBe("Before");
    expect(formats.html).toBe("<p>Before</p>");
  });
});

test("drops an empty list wrapper touched only at its boundary", () => {
  withFixture("<p>Before</p><ul><li>item</li></ul>", (root, messageRoot) => {
    const prose = root.querySelector("p")?.firstChild;
    const item = root.querySelector("li")?.firstChild;
    if (!prose || !item) throw new Error("fixture has no prose and list item");
    const formats = selectionFormatsForRanges([selectRange(prose, 0, item, 0)], messageRoot);
    expect(formats.markdown).toBe("Before");
    expect(formats.html).toBe("<p>Before</p>");
  });
});

test("keeps ordered-list numbering after dropping an empty boundary item", () => {
  withFixture('<ol start="3"><li>three</li><li>four</li></ol>', (root, messageRoot) => {
    const items = root.querySelectorAll("li");
    const first = items[0]?.firstChild;
    const second = items[1]?.firstChild;
    if (!first || !second) throw new Error("fixture has no list item text");
    const formats = selectionFormatsForRanges([selectRange(first, 5, second, 4)], messageRoot);
    expect(formats.markdown).toBe("4. four");
    expect(formats.html).toBe('<ol start="4"><li>four</li></ol>');
  });
});

test("keeps an indented blockquote on its own line inside a list item", () => {
  withFixture("<ul><li>Intro<blockquote><p>quote</p></blockquote></li></ul>", (root, messageRoot) => {
    const item = root.querySelector("li");
    if (!item) throw new Error("fixture has no list item");
    const formats = selectionFormatsForRanges([selectRange(item, 0, item, item.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("- Intro\n  > quote");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("li > blockquote")?.textContent?.trim()).toBe("quote");
  });
});

test("escapes a literal exclamation mark before a link", () => {
  withFixture('<p>!<a href="https://example.com">docs</a></p>', (root, messageRoot) => {
    const paragraph = root.querySelector("p");
    if (!paragraph) throw new Error("fixture has no paragraph");
    const formats = selectionFormatsForRanges(
      [selectRange(paragraph, 0, paragraph, paragraph.childNodes.length)],
      messageRoot,
    );
    expect(formats.markdown).toBe("\\![docs](https://example.com)");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("img")).toBeNull();
    expect(container.querySelector("a")?.textContent).toBe("docs");
  });
});

test("emits a bare marker for an empty ordered-list item", () => {
  withFixture("<ol><li>one</li><li></li><li>three</li></ol>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("1. one\n2.\n3. three");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelectorAll("ol > li")).toHaveLength(3);
    expect(container.querySelectorAll("ol > li")[1]?.textContent).toBe("");
  });
});

test("moves link label whitespace outside the generated link", () => {
  withFixture('<p>See <a href="https://example.com">the docs </a>for details</p>', (root, messageRoot) => {
    const paragraph = root.querySelector("p");
    if (!paragraph) throw new Error("fixture has no paragraph");
    const formats = selectionFormatsForRanges(
      [selectRange(paragraph, 0, paragraph, paragraph.childNodes.length)],
      messageRoot,
    );
    expect(formats.markdown).toBe("See [the docs](https://example.com) for details");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("p")?.textContent).toBe("See the docs for details");
  });
});

test("resolves root-relative link destinations against the document base URL", () => {
  const resolved = new URL("/doc/file?path=src%2Fretry.go", document.baseURI).href;
  withFixture('<p>Open <a href="/doc/file?path=src%2Fretry.go">src/retry.go</a></p>', (root, messageRoot) => {
    const paragraph = root.querySelector("p");
    if (!paragraph) throw new Error("fixture has no paragraph");
    const formats = selectionFormatsForRanges(
      [selectRange(paragraph, 0, paragraph, paragraph.childNodes.length)],
      messageRoot,
    );
    expect(formats.markdown).toBe(`Open [src/retry.go](${resolved})`);
    expect(formats.html).toBe(`<p>Open <a href="${resolved}">src/retry.go</a></p>`);
  });
});

test("preserves nonbreaking spaces in prose", () => {
  withFixture("<p>10\u202f000 and\u00a0more</p>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("10\u202f000 and\u00a0more");
    expect(formats.html).toBe("<p>10\u202f000 and\u00a0more</p>");
  });
});

test("omits attachment-only list wrappers while preserving authored empty items", () => {
  withFixture(
    '<p>Before</p><ul data-file-attachment-list=""><li><button type="button">report.pdf</button></li></ul><p>After</p>',
    (root, messageRoot) => {
      const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
      expect(formats.text).toBe("Before\nAfter");
      expect(formats.markdown).toBe("Before\n\nAfter");
      expect(formats.html).toBe("<p>Before</p><p>After</p>");
    },
  );
  withFixture(
    '<p>Before</p><ul data-file-attachment-list=""><li><span>inherited report.pdf</span></li></ul><p>After</p>',
    (root, messageRoot) => {
      const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
      expect(formats.markdown).toBe("Before\n\nAfter");
      expect(formats.html).toBe("<p>Before</p><p>After</p>");
    },
  );
  withFixture("<ol><li>one</li><li></li><li>three</li></ol>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("1. one\n2.\n3. three");
    expect(formats.html).toBe("<ol><li>one</li><li></li><li>three</li></ol>");
  });
});

test("preserves a thematic break inside a list item", () => {
  withFixture("<ul><li>Intro<hr>Details</li></ul>", (root, messageRoot) => {
    const item = root.querySelector("li");
    if (!item) throw new Error("fixture has no list item");
    const formats = selectionFormatsForRanges([selectRange(item, 0, item, item.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("- Intro\n  ***\n  Details");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("li hr")).not.toBeNull();
    expect(container.querySelector("li h2")).toBeNull();
  });
});

test("alternates ordered-list markers so adjacent lists stay separate", () => {
  withFixture(
    '<ol start="3"><li>three</li><li>four</li></ol><ol start="7"><li>seven</li></ol>',
    (root, messageRoot) => {
      const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
      expect(formats.markdown).toBe("3. three\n4. four\n\n7) seven");
      const { container } = render(<Markdown source={formats.markdown} />);
      const lists = container.querySelectorAll("ol");
      expect(lists).toHaveLength(2);
      expect(lists[0]?.getAttribute("start")).toBe("3");
      expect(lists[1]?.getAttribute("start")).toBe("7");
    },
  );
});

test("alternates bullet-list markers so adjacent lists stay separate", () => {
  withFixture("<ul><li>a</li></ul><ul><li>b</li></ul>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("- a\n\n+ b");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelectorAll("ul")).toHaveLength(2);
  });
});

test("keeps a blank line before a nested ordered list starting above one", () => {
  withFixture('<ul><li><p>Parent</p><ol start="3"><li>three</li><li>four</li></ol></li></ul>', (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("- Parent\n\n  3. three\n  4. four");
    const { container } = render(<Markdown source={formats.markdown} />);
    const nested = container.querySelector("ul > li > ol");
    expect(nested?.getAttribute("start")).toBe("3");
    expect(Array.from(nested?.querySelectorAll(":scope > li") ?? []).map((item) => item.textContent)).toEqual([
      "three",
      "four",
    ]);
  });
});

test("escapes literal setext underline runs after a hard break", () => {
  withFixture("<p>Status<br>--</p>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("Status  \n\\--");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("h2")).toBeNull();
    expect(container.querySelector("p")?.textContent).toContain("--");
  });
  withFixture("<p>Status<br>==</p>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("Status  \n\\==");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("h1")).toBeNull();
    expect(container.querySelector("p")?.textContent).toContain("==");
  });
});

test("serializes multiple selected ranges in document order", () => {
  withFixture("<p>first <strong>bold</strong></p><p><em>italic</em> last</p>", (root, messageRoot) => {
    const bold = root.querySelector("strong")?.firstChild;
    const italic = root.querySelector("em")?.firstChild;
    if (!bold || !italic) throw new Error("fixture has no selected inline text");
    const formats = selectionFormatsForRanges(
      [selectRange(italic, 0, italic, 6), selectRange(bold, 0, bold, 4)],
      messageRoot,
      "bold\nitalic",
    );
    expect(formats.text).toBe("bold\nitalic");
    expect(formats.markdown).toBe("**bold**\n\n*italic*");
    expect(formats.html).toBe("<p><strong>bold</strong></p>\n<p><em>italic</em></p>");
  });
});

test("merges adjacent emphasis spans of the same kind", () => {
  withFixture("<p><em>one</em><em>two</em> and <strong>a</strong><strong>b</strong></p>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("*onetwo* and **ab**");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("em")?.textContent).toBe("onetwo");
    expect(container.querySelector("strong")?.textContent).toBe("ab");
    expect(container.querySelector("p")?.textContent).toBe("onetwo and ab");
  });
});

test("keeps a blank line before a nested ordered list starting at zero", () => {
  withFixture('<ul><li><p>Parent</p><ol start="0"><li>zero</li><li>one</li></ol></li></ul>', (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("- Parent\n\n  0. zero\n  1. one");
    const { container } = render(<Markdown source={formats.markdown} />);
    const nested = container.querySelector("ul > li > ol");
    expect(nested?.getAttribute("start")).toBe("0");
    expect(Array.from(nested?.querySelectorAll(":scope > li") ?? []).map((item) => item.textContent)).toEqual([
      "zero",
      "one",
    ]);
  });
});

test("separates a selected speaker header from the following markdown heading", () => {
  const { container } = render(
    <div data-message-body="">
      <div>
        <SpeakerHeader name="Agent" meta="10:00" />
        <h1>Heading</h1>
      </div>
    </div>,
  );
  const messageRoot = container.querySelector("[data-message-body]");
  if (!messageRoot) throw new Error("fixture has no message root");
  const formats = selectionFormatsForRanges(
    [selectRange(messageRoot, 0, messageRoot, messageRoot.childNodes.length)],
    messageRoot,
  );
  expect(formats.html).toContain("Agent 10:00");
  expect(formats.markdown).toBe("Agent 10:00\n\n# Heading");
  const rendered = render(<Markdown source={formats.markdown} />);
  expect(rendered.container.querySelector("h1")?.textContent).toBe("Heading");
});

test("merges adjacent emphasis runs inside list items and table cells", () => {
  withFixture("<ul><li><strong>one</strong><strong>two</strong></li></ul>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("- **onetwo**");
  });
  withFixture(
    "<table><tbody><tr><td><strong>one</strong><strong>two</strong></td></tr></tbody></table>",
    (root, messageRoot) => {
      const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
      expect(formats.markdown).toBe("**onetwo**");
    },
  );
});

test("uses a tilde fence when a code language label contains a backtick", () => {
  withFixture('<pre data-code-language="foo`bar"><code>a~~~b</code></pre>', (root, messageRoot) => {
    const code = root.querySelector("code")?.firstChild;
    if (!code) throw new Error("fixture has no code text");
    const formats = selectionFormatsForRanges(
      [selectRange(code, 0, code, (code.textContent ?? "").length)],
      messageRoot,
    );
    expect(formats.markdown).toBe("~~~~foo`bar\na~~~b\n~~~~");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("code")?.textContent).toContain("a~~~b");
  });
});

test("keeps the numbered parent marker when selection covers a list with only a sublist", () => {
  withFixture("<ol><li><ul><li>Run tests</li></ul></li></ol>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("1. - Run tests");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("ol > li > ul > li")?.textContent).toBe("Run tests");
  });
});

test("keeps blank lines between selected loose list items", () => {
  withFixture("<ul><li><p>one</p></li><li><p>two</p></li></ul>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("- one\n\n- two");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(Array.from(container.querySelectorAll("ul > li > p")).map((item) => item.textContent)).toEqual([
      "one",
      "two",
    ]);
  });
});

test("keeps the list item marker when selecting inline text inside it", () => {
  withFixture('<ol start="7"><li><strong>Retry</strong> after a timeout</li></ol>', (root, messageRoot) => {
    const bold = root.querySelector("strong")?.firstChild;
    if (!bold) throw new Error("fixture has no bold list text");
    const text = bold.textContent ?? "";
    const formats = selectionFormatsForRanges([selectRange(bold, 0, bold, text.length)], messageRoot);
    expect(formats.markdown).toBe("7. **Retry**");
    expect(formats.html).toBe('<ol start="7"><li><strong>Retry</strong></li></ol>');
  });
});

test("builds cross-message plain text with block and br line breaks", () => {
  const firstMessage = document.createElement("div");
  firstMessage.setAttribute("data-view-anchor-message", "true");
  firstMessage.innerHTML = "<p>First<br>Second</p>";
  const secondMessage = document.createElement("div");
  secondMessage.setAttribute("data-view-anchor-message", "true");
  secondMessage.innerHTML = "<p>Third</p>";
  document.body.append(firstMessage, secondMessage);
  try {
    const firstParagraph = firstMessage.querySelector("p");
    const firstStart = firstParagraph?.firstChild;
    const firstEnd = firstParagraph?.lastChild;
    const secondText = secondMessage.querySelector("p")?.firstChild;
    if (!firstStart || !firstEnd || !secondText) throw new Error("fixture has no cross-message text");
    const formats = selectionFormatsForMessageRanges([
      { range: selectRange(firstStart, 0, firstEnd, firstEnd.textContent?.length ?? 0), messageRoot: firstMessage },
      { range: selectRange(secondText, 0, secondText, 5), messageRoot: secondMessage },
    ]);
    expect(formats.text).toBe("First\nSecond\nThird");
  } finally {
    firstMessage.remove();
    secondMessage.remove();
  }
});

test("preserves adjacent numbered list boundaries across message fragments", () => {
  const firstMessage = document.createElement("div");
  firstMessage.setAttribute("data-view-anchor-message", "true");
  firstMessage.innerHTML = '<ol start="3"><li>three</li><li>four</li></ol>';
  const secondMessage = document.createElement("div");
  secondMessage.setAttribute("data-view-anchor-message", "true");
  secondMessage.innerHTML = '<ol start="7"><li>seven</li></ol>';
  document.body.append(firstMessage, secondMessage);
  try {
    const formats = selectionFormatsForMessageRanges([
      {
        range: selectRange(firstMessage, 0, firstMessage, firstMessage.childNodes.length),
        messageRoot: firstMessage,
      },
      {
        range: selectRange(secondMessage, 0, secondMessage, secondMessage.childNodes.length),
        messageRoot: secondMessage,
      },
    ]);
    expect(formats.markdown).toBe("3. three\n4. four\n\n7) seven");
    const { container } = render(<Markdown source={formats.markdown} />);
    const lists = container.querySelectorAll("ol");
    expect(lists).toHaveLength(2);
    expect(lists[1]?.getAttribute("start")).toBe("7");
  } finally {
    firstMessage.remove();
    secondMessage.remove();
  }
});

test("breaks plain text before a nested list after inline text", () => {
  const firstMessage = document.createElement("div");
  firstMessage.setAttribute("data-view-anchor-message", "true");
  firstMessage.innerHTML = "<ul><li>Intro<ul><li>Details</li></ul></li></ul>";
  const secondMessage = document.createElement("div");
  secondMessage.setAttribute("data-view-anchor-message", "true");
  secondMessage.innerHTML = "<p>Next</p>";
  document.body.append(firstMessage, secondMessage);
  try {
    const formats = selectionFormatsForMessageRanges([
      {
        range: selectRange(firstMessage, 0, firstMessage, firstMessage.childNodes.length),
        messageRoot: firstMessage,
      },
      {
        range: selectRange(secondMessage, 0, secondMessage, secondMessage.childNodes.length),
        messageRoot: secondMessage,
      },
    ]);
    expect(formats.text).toBe("Intro\nDetails\nNext");
  } finally {
    firstMessage.remove();
    secondMessage.remove();
  }
});

test("adds block boundaries around cross-message inline HTML fragments", () => {
  const firstMessage = document.createElement("div");
  firstMessage.setAttribute("data-view-anchor-message", "true");
  firstMessage.innerHTML = "<span>10:00</span>";
  const secondMessage = document.createElement("div");
  secondMessage.setAttribute("data-view-anchor-message", "true");
  secondMessage.innerHTML = "<span>Agent</span>";
  document.body.append(firstMessage, secondMessage);
  try {
    const formats = selectionFormatsForMessageRanges([
      {
        range: selectRange(firstMessage, 0, firstMessage, firstMessage.childNodes.length),
        messageRoot: firstMessage,
      },
      {
        range: selectRange(secondMessage, 0, secondMessage, secondMessage.childNodes.length),
        messageRoot: secondMessage,
      },
    ]);
    expect(formats.html).toBe("<div>10:00</div>\n<div>Agent</div>");
  } finally {
    firstMessage.remove();
    secondMessage.remove();
  }
});

test("escapes literal pipe-table syntax in prose", () => {
  withFixture("<p>| Name | Status |<br>| --- | --- |</p>", (root, messageRoot) => {
    const formats = selectionFormatsForRanges([selectRange(root, 0, root, root.childNodes.length)], messageRoot);
    expect(formats.markdown).toBe("\\| Name | Status |  \n\\| --- | --- |");
    const { container } = render(<Markdown source={formats.markdown} />);
    expect(container.querySelector("table")).toBeNull();
    expect(container.querySelector("p")?.textContent).toContain("| Name | Status |");
    expect(container.querySelector("p")?.textContent).toContain("| --- | --- |");
  });
});
