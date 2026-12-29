// Reads a transcript text selection into the three clipboard formats the
// selection bar offers: plain text (the browser's own selection), formatted
// HTML (the selected DOM's semantic markup), and Markdown (the same selection
// reconstructed from the rendered Markdown widget's tags).
//
// Range.cloneContents() omits the common ancestor and its ancestors (selecting
// the whole contents of a paragraph returns its children, not the <p>). Those
// missing wrappers are cloned back around the fragment before serializing, so
// a selection inside a bold word, list item, heading, table, or fenced code
// block keeps that structure in both rich and Markdown output.

export interface SelectionFormats {
  text: string;
  html: string;
  markdown: string;
}

const SKIPPED_TAGS = new Set([
  "BUTTON",
  "INPUT",
  "NOSCRIPT",
  "SCRIPT",
  "SELECT",
  "STYLE",
  "SVG",
  "TEMPLATE",
  "TEXTAREA",
]);

const BLOCK_TAGS = new Set([
  "BLOCKQUOTE",
  "H1",
  "H2",
  "H3",
  "H4",
  "H5",
  "H6",
  "HR",
  "LI",
  "OL",
  "P",
  "PRE",
  "TABLE",
  "TBODY",
  "TD",
  "TH",
  "THEAD",
  "TR",
  "UL",
]);

function isElement(node: Node): node is Element {
  return node.nodeType === 1;
}

function tagOf(element: Element): string {
  return element.tagName.toUpperCase();
}

function shouldSkip(element: Element): boolean {
  if (SKIPPED_TAGS.has(tagOf(element))) return true;
  if (
    element.hasAttribute("data-file-action") ||
    element.hasAttribute("data-mermaid-diagram") ||
    element.hasAttribute("data-code-header")
  ) {
    return true;
  }
  return element.getAttribute("aria-hidden") === "true";
}

function escapeHtml(value: string): string {
  return value
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function normalizeInlineText(value: string): string {
  return value.replace(/\s+/g, " ");
}

function whitespaceBetweenBlocks(node: Text): boolean {
  if ((node.nodeValue ?? "").trim() !== "") return false;
  const parent = node.parentElement;
  if (!parent) return false;
  return Array.from(parent.children).some((child) => BLOCK_TAGS.has(tagOf(child)));
}

/** Text inside a node with UI chrome (copy buttons, icon glyphs, gutters)
 * removed. Used for code blocks, whose structure is flattened to one fence. */
function visibleText(node: Node): string {
  if (node.nodeType === 3) return node.nodeValue ?? "";
  if (!isElement(node) || shouldSkip(node)) return "";
  let text = "";
  for (const child of Array.from(node.childNodes)) text += visibleText(child);
  return text;
}

function wrapSelection(fragment: DocumentFragment, range: Range, messageRoot: Element | null): Node {
  const common = range.commonAncestorContainer;
  const commonElement = isElement(common) ? common : common.parentElement;
  const stop =
    messageRoot ?? commonElement?.closest("[data-message-body]") ?? commonElement?.ownerDocument.body ?? null;
  if (!commonElement || !stop) return fragment;
  let current: Node = fragment;
  let element: Element | null = commonElement;
  while (element && element !== stop) {
    const clone = element.cloneNode(false) as Element;
    clone.appendChild(current);
    current = clone;
    element = element.parentElement;
  }
  return current;
}

function htmlFromNode(node: Node): string {
  if (node.nodeType === 3) {
    if (whitespaceBetweenBlocks(node as Text)) return "";
    return escapeHtml(normalizeInlineText(node.nodeValue ?? ""));
  }
  if (!isElement(node) || shouldSkip(node)) return "";
  const tag = tagOf(node);
  const children = () => Array.from(node.childNodes).map(htmlFromNode).join("");

  switch (tag) {
    case "BR":
      return "<br>";
    case "HR":
      return "<hr>";
    case "PRE":
      return `<pre><code>${escapeHtml(visibleText(node))}</code></pre>`;
    case "CODE":
      return `<code>${escapeHtml(node.textContent ?? "")}</code>`;
    case "STRONG":
    case "B":
      return `<strong>${children()}</strong>`;
    case "EM":
    case "I":
      return `<em>${children()}</em>`;
    case "DEL":
    case "S":
      return `<del>${children()}</del>`;
    case "A":
    case "SPAN": {
      const href = node.getAttribute("href") ?? node.getAttribute("data-entity-href");
      if (tag === "A" || href) {
        return href ? `<a href="${escapeHtml(href)}">${children()}</a>` : children();
      }
      return children();
    }
    case "H1":
    case "H2":
    case "H3":
    case "H4":
    case "H5":
    case "H6":
    case "P":
    case "BLOCKQUOTE":
    case "UL":
    case "LI":
    case "TABLE":
    case "THEAD":
    case "TBODY":
    case "TR":
      return `<${tag.toLowerCase()}>${children()}</${tag.toLowerCase()}>`;
    case "OL": {
      const start = node.getAttribute("start");
      const startAttr = start !== null && /^\d+$/.test(start) ? ` start="${start}"` : "";
      return `<ol${startAttr}>${children()}</ol>`;
    }
    case "TH":
    case "TD": {
      const align = node.getAttribute("align");
      const alignAttr = align === "left" || align === "center" || align === "right" ? ` align="${align}"` : "";
      return `<${tag.toLowerCase()}${alignAttr}>${children()}</${tag.toLowerCase()}>`;
    }
    default:
      return children();
  }
}

function wrapInline(marker: string, content: string): string {
  const leading = content.match(/^\s*/)?.[0] ?? "";
  const trailing = content.match(/\s*$/)?.[0] ?? "";
  const inner = content.slice(leading.length, content.length - trailing.length);
  if (inner === "") return content;
  return `${leading}${marker}${inner}${marker}${trailing}`;
}

function inlineCode(content: string): string {
  if (content === "") return "";
  let longestRun = 0;
  for (const run of content.match(/`+/g) ?? []) longestRun = Math.max(longestRun, run.length);
  const fence = `${"`".repeat(longestRun + 1)}`;
  const needsPadding =
    content.startsWith("`") ||
    content.endsWith("`") ||
    (content.startsWith(" ") && content.endsWith(" ") && content.trim() !== "");
  return `${fence}${needsPadding ? " " : ""}${content}${needsPadding ? " " : ""}${fence}`;
}

function markdownLink(label: string, href: string | null, title: string | null): string {
  if (!href) return label;
  const text = label.trim() || href;
  const destination = /[\s()<>]/.test(href) ? `<${href.replace(/>/g, "%3E")}>` : href;
  const titlePart = title ? ` "${title.replace(/"/g, '\\"')}"` : "";
  return `[${text}](${destination}${titlePart})`;
}

function markdownCodeBlock(element: Element): string {
  const content = visibleText(element);
  const language = (element.getAttribute("data-code-language") ?? "").trim();
  let longestRun = 0;
  for (const run of content.match(/`+/g) ?? []) longestRun = Math.max(longestRun, run.length);
  const fence = "`".repeat(Math.max(3, longestRun + 1));
  const body = content.endsWith("\n") ? content : `${content}\n`;
  return `${fence}${language}\n${body}${fence}\n\n`;
}

function tableCellMarkdown(cell: Element): string {
  return Array.from(cell.childNodes).map(markdownFromNode).join("").replace(/\n+/g, " ").replace(/\|/g, "\\|").trim();
}

function tableAlignment(element: Element): string {
  const align = element.getAttribute("align");
  if (align === "center") return ":---:";
  if (align === "right") return "---:";
  if (align === "left") return ":---";
  return "---";
}

function markdownTable(table: Element): string {
  const rows = Array.from(table.querySelectorAll("tr")).filter((row) => !shouldSkip(row));
  if (rows.length === 0) return "";
  const header = table.querySelector("thead tr") ?? rows[0];
  if (!header) return "";
  const headerCells = Array.from(header.children).filter((cell) => {
    const tag = tagOf(cell);
    return tag === "TH" || tag === "TD";
  });
  if (headerCells.length === 0) return "";
  const bodyRows = rows.filter((row) => row !== header);
  const lines = [
    `| ${headerCells.map(tableCellMarkdown).join(" | ")} |`,
    `| ${headerCells.map(tableAlignment).join(" | ")} |`,
  ];
  for (const row of bodyRows) {
    const cells = Array.from(row.children)
      .filter((cell) => {
        const tag = tagOf(cell);
        return tag === "TH" || tag === "TD";
      })
      .map(tableCellMarkdown);
    lines.push(`| ${cells.join(" | ")} |`);
  }
  return `${lines.join("\n")}\n\n`;
}

function renderListItem(item: Element, marker: string, indent: string): string[] {
  const continuation = `${indent}${" ".repeat(marker.length)}`;
  const chunks: string[] = [];
  let inline = "";
  const flushInline = () => {
    const trimmed = inline.trim();
    if (trimmed !== "") chunks.push(trimmed);
    inline = "";
  };
  for (const child of Array.from(item.childNodes)) {
    if (isElement(child) && (tagOf(child) === "UL" || tagOf(child) === "OL")) {
      flushInline();
      chunks.push(renderList(child, ""));
    } else {
      inline += markdownFromNode(child);
    }
  }
  flushInline();
  const content = chunks.join("\n").replace(/^\n+|\n+$/g, "");
  const contentLines = content.split("\n");
  const first = contentLines[0] ?? "";
  const lines = [`${indent}${marker}${first}`];
  for (const line of contentLines.slice(1)) {
    lines.push(line === "" ? "" : `${continuation}${line}`);
  }
  return lines;
}

function renderList(list: Element, indent: string): string {
  const ordered = tagOf(list) === "OL";
  const startAttr = list.getAttribute("start");
  const start = startAttr !== null && /^\d+$/.test(startAttr) ? Number.parseInt(startAttr, 10) : 1;
  const lines: string[] = [];
  let itemIndex = 0;
  for (const child of Array.from(list.children)) {
    if (tagOf(child) !== "LI") continue;
    const marker = ordered ? `${start + itemIndex}. ` : "- ";
    lines.push(...renderListItem(child, marker, indent));
    itemIndex += 1;
  }
  return lines.join("\n");
}

function markdownBlockquote(element: Element): string {
  const inner = Array.from(element.childNodes).map(markdownFromNode).join("").trim();
  const quoted = inner
    .split("\n")
    .map((line) => (line === "" ? ">" : `> ${line}`))
    .join("\n");
  return `${quoted}\n\n`;
}

function markdownFromNode(node: Node): string {
  if (node.nodeType === 3) {
    if (whitespaceBetweenBlocks(node as Text)) return "";
    return normalizeInlineText(node.nodeValue ?? "");
  }
  if (!isElement(node) || shouldSkip(node)) return "";
  const tag = tagOf(node);
  const children = () => Array.from(node.childNodes).map(markdownFromNode).join("");

  switch (tag) {
    case "BR":
      return "  \n";
    case "HR":
      return "\n---\n\n";
    case "PRE":
      return markdownCodeBlock(node);
    case "CODE":
      return inlineCode(node.textContent ?? "");
    case "STRONG":
    case "B":
      return wrapInline("**", children());
    case "EM":
    case "I":
      return wrapInline("*", children());
    case "DEL":
    case "S":
      return wrapInline("~~", children());
    case "A": {
      const href = node.getAttribute("href") ?? node.getAttribute("data-entity-href");
      return markdownLink(children(), href, node.getAttribute("title"));
    }
    case "SPAN": {
      const href = node.getAttribute("data-entity-href");
      return href ? markdownLink(children(), href, node.getAttribute("title")) : children();
    }
    case "H1":
    case "H2":
    case "H3":
    case "H4":
    case "H5":
    case "H6": {
      const level = Number.parseInt(tag.slice(1), 10);
      return `${"#".repeat(level)} ${children().trim()}\n\n`;
    }
    case "P":
      return `${children().trim()}\n\n`;
    case "UL":
    case "OL":
      return `${renderList(node, "")}\n\n`;
    case "LI":
      return children();
    case "BLOCKQUOTE":
      return markdownBlockquote(node);
    case "TABLE":
      return markdownTable(node);
    case "THEAD":
    case "TBODY":
    case "TR":
    case "TD":
    case "TH":
      return children();
    default:
      return children();
  }
}

function tidyMarkdown(value: string): string {
  return value.replace(/\n{3,}/g, "\n\n").trim();
}

/** Reads a live selection range into plain, rich HTML, and Markdown forms.
 * `messageRoot` bounds the cloned ancestor chain to the selected message;
 * `selectedText` lets callers keep the browser's own plain-text selection. */
export function selectionFormats(
  range: Range,
  messageRoot: Element | null = null,
  selectedText?: string,
): SelectionFormats {
  const text = selectedText ?? range.toString();
  const fallback: SelectionFormats = { text, html: escapeHtml(text), markdown: text };
  if (typeof range.cloneContents !== "function") return fallback;
  try {
    const doc = range.startContainer.ownerDocument ?? document;
    const fragment = range.cloneContents();
    const container = doc.createElement("div");
    container.appendChild(wrapSelection(fragment, range, messageRoot));
    const html = htmlFromNode(container) || escapeHtml(text);
    const markdown = tidyMarkdown(markdownFromNode(container)) || text;
    return { text, html, markdown };
  } catch {
    return fallback;
  }
}
