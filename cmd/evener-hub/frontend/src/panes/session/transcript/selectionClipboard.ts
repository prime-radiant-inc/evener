// Reads a transcript text selection into the three clipboard formats the
// selection bar offers: plain text (the browser's own selection), formatted
// HTML (the selected DOM's semantic markup), and Markdown (the same selection
// reconstructed from the rendered Markdown widget's tags).
//
// Range boundaries can cut through wrappers and list or table positions. The
// selected source nodes are copied into one fragment in document order,
// preserving ancestor wrappers, ordered-list starts, and table cell positions,
// while clipping wrappers touched only at a boundary. Both rich HTML and
// Markdown serialize from that same fragment.
import { ownerDocumentOf } from "../../../widgets/internal/documentRealm";
import type { MessageContentRange } from "./selectionQuoteLogic";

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

const PLAIN_TEXT_BLOCK_TAGS = new Set([
  ...BLOCK_TAGS,
  "ADDRESS",
  "ARTICLE",
  "ASIDE",
  "DD",
  "DIV",
  "DL",
  "DT",
  "FIGCAPTION",
  "FIGURE",
  "FOOTER",
  "HEADER",
  "MAIN",
  "NAV",
  "SECTION",
]);

function isElement(node: Node): node is Element {
  return node.nodeType === 1;
}

function tagOf(element: Element): string {
  return element.tagName.toUpperCase();
}

function shouldSkip(element: Element): boolean {
  if (SKIPPED_TAGS.has(tagOf(element))) return true;
  if (element.hasAttribute("data-file-action") || element.hasAttribute("data-code-header")) {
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

function escapeMarkdownText(value: string): string {
  return value
    .replace(/([\\`*_{}[\]<>#~!|])/g, "\\$1")
    .replace(/&(?=#?\w+;)/g, "\\&")
    .replace(/^([ \t\n\f\r]*\d+)([.)])(?=[ \t\n\f\r]|$)/, "$1\\$2")
    .replace(/^([ \t\n\f\r]*)(-)(?=[- \t]*$)/, "$1\\$2")
    .replace(/^([ \t\n\f\r]*)(=)(?=[= \t]*$)/, "$1\\$2")
    .replace(/^([ \t\n\f\r]*)([-+])(?=[ \t\n\f\r]|$)/, "$1\\$2");
}

function normalizeInlineText(value: string): string {
  return value.replace(/[ \t\n\f\r]+/g, " ");
}

function trimCollapsible(value: string): string {
  return value.replace(/^[ \t\n\f\r]+|[ \t\n\f\r]+$/g, "");
}

function linkDestination(element: Element): string | null {
  const href = element.getAttribute("href");
  if (href === null) return element.getAttribute("data-entity-href");
  if (/^[a-z][a-z0-9+.-]*:/i.test(href)) return href;
  try {
    return new URL(href, element.ownerDocument.baseURI).href;
  } catch {
    return href;
  }
}

function isBlockElement(node: Node | null): boolean {
  return node !== null && isElement(node) && BLOCK_TAGS.has(tagOf(node));
}

function whitespaceBetweenBlocks(node: Text): boolean {
  if (trimCollapsible(node.nodeValue ?? "") !== "") return false;
  return isBlockElement(node.previousSibling) || isBlockElement(node.nextSibling);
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

function validListStart(element: Element): string | null {
  const start = element.getAttribute("start");
  return start !== null && /^\d+$/.test(start) ? start : null;
}

function listStartNumber(element: Element): number {
  const start = validListStart(element);
  return start === null ? 1 : Number.parseInt(start, 10);
}

interface ClonedRowSource {
  originalRow: Element;
  firstIndex: number;
}

interface CloneContext {
  rowSources: Map<Element, ClonedRowSource>;
}

const SELECTION_WRAPPER_ATTR = "data-selection-wrapper";

function nodeIsFullyWithinRange(node: Node, range: Range): boolean {
  const doc = node.ownerDocument;
  if (!doc) return false;
  const nodeRange = doc.createRange();
  nodeRange.selectNode(node);
  return (
    range.compareBoundaryPoints(Range.START_TO_START, nodeRange) <= 0 &&
    range.compareBoundaryPoints(Range.END_TO_END, nodeRange) >= 0
  );
}

function cloneSelectedNode(node: Node, range: Range, context: CloneContext): Node | null {
  if (nodeIsFullyWithinRange(node, range)) return node.cloneNode(true);
  if (node.nodeType === 3) {
    const text = node as Text;
    const start = node === range.startContainer ? range.startOffset : 0;
    const end = node === range.endContainer ? range.endOffset : text.data.length;
    const value = text.data.slice(start, end);
    if (value === "") return null;
    return (text.ownerDocument ?? document).createTextNode(value);
  }
  if (!isElement(node)) return null;
  const tag = tagOf(node);
  const clone = node.cloneNode(false) as Element;
  const originalCells = tag === "TR" ? tableCells(node) : [];
  const originalItems = tag === "OL" ? Array.from(node.children).filter((child) => tagOf(child) === "LI") : [];
  let firstCellIndex = -1;
  let includedCells = 0;
  let firstItemIndex = -1;
  for (const child of Array.from(node.childNodes)) {
    if (!range.intersectsNode(child)) continue;
    const childClone = cloneSelectedNode(child, range, context);
    if (!childClone) continue;
    if (tag === "TR" && isElement(child)) {
      const childTag = tagOf(child);
      if (childTag === "TD" || childTag === "TH") {
        if (firstCellIndex === -1) firstCellIndex = originalCells.indexOf(child);
        includedCells += 1;
      }
    }
    if (tag === "OL" && isElement(child) && tagOf(child) === "LI" && firstItemIndex === -1) {
      firstItemIndex = originalItems.indexOf(child);
    }
    clone.appendChild(childClone);
  }
  if (clone.childNodes.length === 0) return null;
  if (tag === "OL" && firstItemIndex >= 0 && (validListStart(node) !== null || firstItemIndex > 0)) {
    clone.setAttribute("start", String(listStartNumber(node) + firstItemIndex));
  }
  if (tag === "TR" && firstCellIndex >= 0 && includedCells < originalCells.length) {
    context.rowSources.set(clone, { originalRow: node, firstIndex: firstCellIndex });
  }
  if (tag === "TABLE") alignClonedTable(clone, context.rowSources);
  return clone;
}

function isListElement(node: Node): boolean {
  return isElement(node) && (tagOf(node) === "UL" || tagOf(node) === "OL");
}

function clipNestedListWrappers(node: Node): void {
  if (!isElement(node)) return;
  for (const child of Array.from(node.childNodes)) clipNestedListWrappers(child);
  const tag = tagOf(node);
  if (tag !== "UL" && tag !== "OL") return;
  const items = Array.from(node.children).filter((child) => tagOf(child) === "LI");
  const only = items[0];
  if (items.length !== 1 || !only || !only.hasAttribute(SELECTION_WRAPPER_ATTR)) return;
  const children = Array.from(only.childNodes);
  const nested = children[0];
  if (children.length !== 1 || !nested || !isListElement(nested)) return;
  const parent = node.parentNode;
  if (!parent) return;
  parent.insertBefore(nested, node);
  parent.removeChild(node);
}

function cloneRangeContents(range: Range, messageRoot: Element): Node {
  const common = range.commonAncestorContainer;
  const commonElement = isElement(common) ? common : common.parentElement;
  const ownerDocument = common.ownerDocument ?? document;
  if (!commonElement) return ownerDocument.createDocumentFragment();
  const context: CloneContext = { rowSources: new Map() };
  const cloned = cloneSelectedNode(commonElement, range, context);
  if (!cloned) return ownerDocument.createDocumentFragment();
  let current: Node = cloned;
  let element = commonElement.parentElement;
  while (element && element !== messageRoot && messageRoot.contains(element)) {
    const clone = element.cloneNode(false) as Element;
    clone.appendChild(current);
    if (tagOf(element) === "OL") {
      const items = Array.from(element.children).filter((child) => tagOf(child) === "LI");
      const firstIndex = items.findIndex((item) => item.contains(range.startContainer));
      if (firstIndex >= 0 && (validListStart(element) !== null || firstIndex > 0)) {
        clone.setAttribute("start", String(listStartNumber(element) + firstIndex));
      }
    }
    if (tagOf(element) === "TABLE") alignClonedTable(clone, context.rowSources);
    if (tagOf(element) === "LI" && isListElement(current)) clone.setAttribute(SELECTION_WRAPPER_ATTR, "");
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
  if (node.hasAttribute("data-mermaid-diagram")) {
    const pre = node.querySelector("pre");
    return pre ? htmlFromNode(pre) : "";
  }
  const tag = tagOf(node);
  const children = () => Array.from(node.childNodes).map(htmlFromNode).join("");

  switch (tag) {
    case "BR":
      return "<br>";
    case "HR":
      return "<hr>";
    case "PRE":
      return `<pre><code>${escapeHtml(visibleText(node))}</code></pre>`;
    case "CODE": {
      const link = node.querySelector("a[href], [data-entity-href]");
      if (link) {
        const content = Array.from(node.childNodes)
          .map((child) => (child.nodeType === 3 ? escapeHtml(child.nodeValue ?? "") : htmlFromNode(child)))
          .join("");
        return `<code>${content}</code>`;
      }
      return `<code>${escapeHtml(node.textContent ?? "")}</code>`;
    }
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
      const href = linkDestination(node);
      return href ? `<a href="${escapeHtml(href)}">${children()}</a>` : children();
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
      const start = validListStart(node);
      const startAttr = start === null ? "" : ` start="${start}"`;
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
  const leading = content.match(/^[ \t\n\f\r]*/)?.[0] ?? "";
  const trailing = content.match(/[ \t\n\f\r]*$/)?.[0] ?? "";
  const inner = content.slice(leading.length, content.length - trailing.length);
  if (inner === "") return content;
  return `${leading}${marker}${inner}${marker}${trailing}`;
}

function longestRun(value: string, character: string): number {
  let longest = 0;
  let current = 0;
  for (const char of value) {
    if (char === character) {
      current += 1;
      longest = Math.max(longest, current);
    } else {
      current = 0;
    }
  }
  return longest;
}

function inlineCode(content: string): string {
  if (content === "") return "";
  const fence = "`".repeat(longestRun(content, "`") + 1);
  const needsPadding =
    content.startsWith("`") ||
    content.endsWith("`") ||
    (content.startsWith(" ") && content.endsWith(" ") && trimCollapsible(content) !== "");
  return `${fence}${needsPadding ? " " : ""}${content}${needsPadding ? " " : ""}${fence}`;
}

function markdownLink(label: string, href: string | null, title: string | null): string {
  if (!href) return label;
  const leading = label.match(/^[ \t\n\f\r]*/)?.[0] ?? "";
  const trailing = label.match(/[ \t\n\f\r]*$/)?.[0] ?? "";
  const text = label.slice(leading.length, label.length - trailing.length);
  if (text === "") return label;
  const destination = /[\s()<>]/.test(href) ? `<${href.replace(/</g, "%3C").replace(/>/g, "%3E")}>` : href;
  const titlePart = title ? ` "${title.replace(/\\/g, "\\\\").replace(/"/g, '\\"')}"` : "";
  return `${leading}[${text}](${destination}${titlePart})${trailing}`;
}

function markdownCodeBlock(element: Element, languageOverride?: string): string {
  const content = visibleText(element);
  const language = (languageOverride ?? element.getAttribute("data-code-language") ?? "").trim();
  const fenceCharacter = language.includes("`") ? "~" : "`";
  const fence = fenceCharacter.repeat(Math.max(3, longestRun(content, fenceCharacter) + 1));
  return `${fence}${language}\n${content}\n${fence}\n\n`;
}

function tableCells(row: Element): Element[] {
  return Array.from(row.children).filter((cell) => {
    const tag = tagOf(cell);
    return tag === "TH" || tag === "TD";
  });
}

function tableRows(table: Element): Element[] {
  const rows: Element[] = [];
  for (const child of Array.from(table.children)) {
    const tag = tagOf(child);
    if (tag === "TR") {
      rows.push(child);
    } else if (tag === "THEAD" || tag === "TBODY" || tag === "TFOOT") {
      for (const row of Array.from(child.children)) {
        if (tagOf(row) === "TR") rows.push(row);
      }
    }
  }
  return rows;
}

function tableHeaderRow(table: Element): Element | null {
  const rows = tableRows(table);
  return (
    rows.find((row) => row.parentElement && tagOf(row.parentElement) === "THEAD") ??
    rows.find((row) => tableCells(row).some((cell) => tagOf(cell) === "TH")) ??
    null
  );
}

function emptyTableCellLike(cell: Element): Element {
  const empty = cell.ownerDocument.createElement(tagOf(cell).toLowerCase());
  const align = cell.getAttribute("align");
  if (align) empty.setAttribute("align", align);
  return empty;
}

function alignClonedTable(table: Element, rowSources: Map<Element, ClonedRowSource>): void {
  const rows = tableRows(table);
  const hasMultipleCells = rows.some((row) => tableCells(row).length > 1);
  if (!tableHeaderRow(table) && rows.length <= 1 && !hasMultipleCells) return;
  for (const row of rows) {
    const source = rowSources.get(row);
    if (!source) continue;
    const originalCells = tableCells(source.originalRow);
    const clonedCells = tableCells(row);
    if (clonedCells.length === 0) continue;
    const anchor = clonedCells[0];
    for (let i = 0; i < source.firstIndex; i++) {
      const originalCell = originalCells[i];
      if (originalCell) row.insertBefore(emptyTableCellLike(originalCell), anchor ?? null);
    }
    const lastIndex = source.firstIndex + clonedCells.length;
    for (let i = lastIndex; i < originalCells.length; i++) {
      const originalCell = originalCells[i];
      if (originalCell) row.appendChild(emptyTableCellLike(originalCell));
    }
  }
}

function tableCellFragmentMarkdown(cell: Element): string {
  return trimCollapsible(markdownChildren(cell).replace(/\n+/g, " "));
}

function escapeTablePipes(value: string): string {
  let out = "";
  let backslashes = 0;
  for (const character of value) {
    if (character === "\\") {
      backslashes += 1;
      out += character;
      continue;
    }
    if (character === "|" && backslashes % 2 === 0) out += "\\";
    out += character;
    backslashes = 0;
  }
  return out;
}

function tableCellMarkdown(cell: Element): string {
  return escapeTablePipes(tableCellFragmentMarkdown(cell));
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
  const header = tableHeaderRow(table);
  if (!header) {
    const rowCells = rows.map(tableCells);
    const width = rowCells.reduce((max, cells) => Math.max(max, cells.length), 0);
    const needsTable = rows.length > 1 || rowCells.some((cells) => cells.length > 1);
    if (needsTable) {
      if (width === 0) return "";
      const emptyHeader = Array.from({ length: width }, () => "").join(" | ");
      const separator = Array.from({ length: width }, (_, columnIndex) => {
        const cell = rowCells.map((cells) => cells[columnIndex]).find((candidate) => candidate !== undefined);
        return cell ? tableAlignment(cell) : "---";
      }).join(" | ");
      const lines = [`| ${emptyHeader} |`, `| ${separator} |`];
      for (const cells of rowCells) {
        lines.push(`| ${cells.map(tableCellMarkdown).join(" | ")} |`);
      }
      return `${lines.join("\n")}\n\n`;
    }
    return `${rowCells.map((cells) => cells.map(tableCellFragmentMarkdown).join(" | ")).join("\n")}\n\n`;
  }
  const headerCells = tableCells(header);
  if (headerCells.length === 0) return "";
  const bodyRows = rows.filter((row) => row !== header);
  const lines = [
    `| ${headerCells.map(tableCellMarkdown).join(" | ")} |`,
    `| ${headerCells.map(tableAlignment).join(" | ")} |`,
  ];
  for (const row of bodyRows) {
    lines.push(`| ${tableCells(row).map(tableCellMarkdown).join(" | ")} |`);
  }
  return `${lines.join("\n")}\n\n`;
}

function renderListItem(item: Element, marker: string, indent: string): string[] {
  const continuation = `${indent}${" ".repeat(marker.length)}`;
  const chunks: string[] = [];
  let inline = "";
  let hasInline = false;
  let afterNestedList = false;
  const flushInline = () => {
    const trimmed = trimCollapsible(inline);
    if (trimmed !== "") {
      if (afterNestedList && chunks.length > 0) chunks.push("");
      chunks.push(trimmed);
      hasInline = true;
      afterNestedList = false;
    }
    inline = "";
  };
  const childNodes = Array.from(item.childNodes);
  let childIndex = 0;
  while (childIndex < childNodes.length) {
    const child = childNodes[childIndex];
    if (!child) break;
    if (isElement(child) && (tagOf(child) === "UL" || tagOf(child) === "OL")) {
      flushInline();
      if (
        tagOf(child) === "OL" &&
        listStartNumber(child) !== 1 &&
        chunks.length > 0 &&
        chunks[chunks.length - 1] !== ""
      ) {
        chunks.push("");
      }
      chunks.push(renderList(child, ""));
      afterNestedList = true;
      childIndex += 1;
      continue;
    }
    const isBlockChild = isElement(child) && (BLOCK_TAGS.has(tagOf(child)) || child.querySelector("pre") !== null);
    if (isBlockChild) {
      if (inline !== "" && !inline.endsWith("\n")) inline += "\n";
      inline += markdownFromNode(child);
      childIndex += 1;
      continue;
    }
    const inlineRun: Node[] = [];
    while (childIndex < childNodes.length) {
      const candidate = childNodes[childIndex];
      if (!candidate) break;
      if (isElement(candidate) && (tagOf(candidate) === "UL" || tagOf(candidate) === "OL")) break;
      const candidateIsBlock =
        isElement(candidate) && (BLOCK_TAGS.has(tagOf(candidate)) || candidate.querySelector("pre") !== null);
      if (candidateIsBlock) break;
      inlineRun.push(candidate);
      childIndex += 1;
    }
    inline += markdownInlineChildren(inlineRun);
  }
  flushInline();
  if (!hasInline) {
    const nested = chunks.join("\n").replace(/^\n+|\n+$/g, "");
    if (nested === "") return [`${indent}${marker.trimEnd()}`];
    const nestedLines = nested.split("\n");
    const lines = [`${indent}${marker.trimEnd()}`];
    for (const line of nestedLines) {
      lines.push(line === "" ? "" : `${continuation}${line}`);
    }
    return lines;
  }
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
  const start = listStartNumber(list);
  let familyIndex = 0;
  let previous = list.previousElementSibling;
  while (previous && tagOf(previous) === tagOf(list)) {
    familyIndex += 1;
    previous = previous.previousElementSibling;
  }
  const orderedDelimiter = familyIndex % 2 === 0 ? "." : ")";
  const bulletMarker = familyIndex % 2 === 0 ? "-" : "+";
  const items = Array.from(list.children).filter((child) => tagOf(child) === "LI");
  const loose = items.some((item) => Array.from(item.children).some((child) => tagOf(child) === "P"));
  const lines: string[] = [];
  let itemIndex = 0;
  for (const child of items) {
    const marker = ordered ? `${start + itemIndex}${orderedDelimiter} ` : `${bulletMarker} `;
    lines.push(...renderListItem(child, marker, indent));
    if (loose && itemIndex < items.length - 1) lines.push("");
    itemIndex += 1;
  }
  return lines.join("\n");
}

function emphasisMarker(node: Node): string | null {
  if (!isElement(node)) return null;
  const tag = tagOf(node);
  if (tag === "STRONG" || tag === "B") return "**";
  if (tag === "EM" || tag === "I") return "*";
  if (tag === "DEL" || tag === "S") return "~~";
  return null;
}

function markdownInlineChildren(childNodes: Node[]): string {
  const parts: string[] = [];
  for (let index = 0; index < childNodes.length; index += 1) {
    const child = childNodes[index];
    if (!child) continue;
    const marker = emphasisMarker(child);
    if (marker && isElement(child)) {
      let content = "";
      let end = index;
      while (end < childNodes.length) {
        const candidate = childNodes[end];
        if (!candidate) break;
        if (candidate.nodeType === 3 && (candidate.nodeValue ?? "") === "") {
          end += 1;
          continue;
        }
        if (emphasisMarker(candidate) !== marker || !isElement(candidate)) break;
        content += markdownChildren(candidate);
        end += 1;
      }
      parts.push(wrapInline(marker, content));
      index = end - 1;
      continue;
    }
    parts.push(markdownFromNode(child));
  }
  return parts.join("");
}

function markdownChildren(node: Element): string {
  return markdownInlineChildren(Array.from(node.childNodes));
}

function markdownBlockquote(element: Element): string {
  const inner = trimCollapsible(Array.from(element.childNodes).map(markdownFromNode).join(""));
  const quoted = inner
    .split("\n")
    .map((line) => (line === "" ? ">" : `> ${line}`))
    .join("\n");
  return `${quoted}\n\n`;
}

function markdownFromNode(node: Node): string {
  if (node.nodeType === 3) {
    if (whitespaceBetweenBlocks(node as Text)) return "";
    return escapeMarkdownText(normalizeInlineText(node.nodeValue ?? ""));
  }
  if (!isElement(node) || shouldSkip(node)) return "";
  if (node.hasAttribute("data-mermaid-diagram")) {
    const pre = node.querySelector("pre");
    return pre ? markdownCodeBlock(pre, "mermaid") : "";
  }
  const tag = tagOf(node);
  const children = () => markdownChildren(node);

  switch (tag) {
    case "BR":
      return "  \n";
    case "HR":
      return "***\n\n";
    case "PRE":
      return markdownCodeBlock(node);
    case "CODE": {
      const link = node.querySelector("a[href], [data-entity-href]");
      const href = link ? linkDestination(link) : null;
      const code = inlineCode(node.textContent ?? "");
      if (link && href && code !== "") return markdownLink(code, href, link.getAttribute("title"));
      return code;
    }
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
      return markdownLink(children(), linkDestination(node), node.getAttribute("title"));
    }
    case "SPAN": {
      const href = linkDestination(node);
      return href ? markdownLink(children(), href, node.getAttribute("title")) : children();
    }
    case "H1":
    case "H2":
    case "H3":
    case "H4":
    case "H5":
    case "H6": {
      const level = Number.parseInt(tag.slice(1), 10);
      const content = trimCollapsible(children());
      if ((level === 1 || level === 2) && content.includes("\n")) {
        const underline = level === 1 ? "===" : "---";
        return `${content}\n${underline}\n\n`;
      }
      return `${"#".repeat(level)} ${content}\n\n`;
    }
    case "P":
      return `${trimCollapsible(children())}\n\n`;
    case "UL":
    case "OL":
      return `${renderList(node, "")}\n\n`;
    case "BLOCKQUOTE":
      return markdownBlockquote(node);
    case "TABLE":
      return markdownTable(node);
    case "DIV": {
      const content = trimCollapsible(children());
      return content === "" ? "" : `${content}\n\n`;
    }
    default:
      return children();
  }
}

function tidyMarkdown(value: string): string {
  return trimCollapsible(value);
}

function isPlainTextBlock(node: Node | null): boolean {
  return node !== null && isElement(node) && PLAIN_TEXT_BLOCK_TAGS.has(tagOf(node));
}

function plainTextFromNode(node: Node): string {
  if (node.nodeType === 3) {
    const value = node.nodeValue ?? "";
    if (
      trimCollapsible(value) === "" &&
      (isPlainTextBlock(node.previousSibling) || isPlainTextBlock(node.nextSibling))
    ) {
      return "";
    }
    return normalizeInlineText(value);
  }
  if (!isElement(node) || shouldSkip(node)) return "";
  if (node.hasAttribute("data-mermaid-diagram")) {
    const pre = node.querySelector("pre");
    return pre ? plainTextFromNode(pre) : "";
  }
  const tag = tagOf(node);
  if (tag === "BR" || tag === "HR") return "\n";
  if (tag === "PRE") return `${visibleText(node)}\n`;
  const content = Array.from(node.childNodes).map(plainTextFromNode).join("");
  if (PLAIN_TEXT_BLOCK_TAGS.has(tag)) {
    const trimmed = content.replace(/^\n+|\n+$/g, "");
    return trimmed === "" ? "" : `${trimmed}\n`;
  }
  return content;
}

function tidyPlainText(value: string): string {
  return value.replace(/^\n+|\n+$/g, "");
}

function selectionFormatsForRange(range: Range, messageRoot: Element, selectedText?: string): SelectionFormats {
  const fallbackText = selectedText ?? range.toString();
  const fallback: SelectionFormats = { text: fallbackText, html: escapeHtml(fallbackText), markdown: fallbackText };
  try {
    const doc = ownerDocumentOf(range.startContainer);
    const container = doc.createElement("div");
    container.appendChild(cloneRangeContents(range, messageRoot));
    clipNestedListWrappers(container);
    const text = selectedText ?? tidyPlainText(Array.from(container.childNodes).map(plainTextFromNode).join(""));
    const html = htmlFromNode(container) || escapeHtml(text);
    const markdown = tidyMarkdown(markdownFromNode(container)) || text;
    return { text, html, markdown };
  } catch {
    return fallback;
  }
}

export type MessageSelectionRanges = readonly [MessageContentRange, ...MessageContentRange[]];

/** Reads clipped message ranges in document order. Each range carries its
 * message root so serialization neither searches for roots nor re-sorts them;
 * `selectedText` preserves the browser's plain-text form for single-message
 * selections. */
export function selectionFormatsForMessageRanges(
  fragments: MessageSelectionRanges,
  selectedText?: string,
): SelectionFormats {
  const ordered = [...fragments].sort((a, b) => a.range.compareBoundaryPoints(Range.START_TO_START, b.range)) as [
    MessageContentRange,
    ...MessageContentRange[],
  ];
  const [first, ...rest] = ordered;
  if (rest.length === 0) return selectionFormatsForRange(first.range, first.messageRoot, selectedText);
  const parts = ordered.map((fragment) => selectionFormatsForRange(fragment.range, fragment.messageRoot));
  const text = selectedText ?? parts.map((part) => part.text).join("\n");
  const html =
    parts
      .map((part) => part.html)
      .filter((part) => part !== "")
      .join("\n") || escapeHtml(text);
  const markdown =
    tidyMarkdown(
      parts
        .map((part) => part.markdown)
        .filter((part) => part !== "")
        .join("\n\n"),
    ) || text;
  return { text, html, markdown };
}
