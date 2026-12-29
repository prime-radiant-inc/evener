import { cleanup, render } from "@testing-library/react";
import { afterEach, expect, test } from "vitest";
import { Markdown } from "../../../widgets";
import { selectionFormats } from "./selectionClipboard";

afterEach(cleanup);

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
    const formats = selectionFormats(selectRange(bold.firstChild, 0, bold.firstChild, 4), messageRoot);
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
    const formats = selectionFormats(selectRange(bold, 0, link, 4), messageRoot);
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
    const formats = selectionFormats(selectRange(first, 0, last, 4), messageRoot);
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
  const formats = selectionFormats(
    selectRange(heading, 0, finalPeriod, finalPeriod.textContent?.length ?? 0),
    messageRoot,
  );
  expect(formats.markdown).toBe("## Plan\n\nUse **bold**, *italic*, `code`, and [docs](https://example.com).");
  expect(formats.html).toContain("<h2>Plan</h2>");
  expect(formats.html).toContain("<strong>bold</strong>");
  expect(formats.html).toContain("<em>italic</em>");
  expect(formats.html).toContain("<code>code</code>");
  expect(formats.html).toContain('<a href="https://example.com">docs</a>');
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
  const formats = selectionFormats(
    selectRange(code.firstChild, 0, code.firstChild, code.textContent?.length ?? 0),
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
      const formats = selectionFormats(selectRange(header, 0, last, 1), messageRoot);
      expect(formats.markdown).toBe("| A | B |\n| --- | :---: |\n| 1 | 2 |");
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
      const formats = selectionFormats(selectRange(paragraph, 0, paragraph, paragraph.childNodes.length), messageRoot);
      expect(formats.markdown).toBe("See [job abc](evener://job/abc) here");
      expect(formats.html).toBe('<p>See <a href="evener://job/abc">job abc</a> here</p>');
      expect(formats.html).not.toContain("Open");
      expect(formats.html).not.toContain("svg");
    },
  );
});

test("falls back to the selected text when the range has no DOM fragment", () => {
  const sparseRange = {
    commonAncestorContainer: document.body,
    toString: () => "a < b",
  } as unknown as Range;
  const formats = selectionFormats(sparseRange, null, "a < b");
  expect(formats).toEqual({ text: "a < b", html: "a &lt; b", markdown: "a < b" });
});
