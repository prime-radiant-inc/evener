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
import type {
  AlignType,
  BlockContent,
  Blockquote,
  Break,
  Code,
  Delete,
  Emphasis,
  Heading,
  InlineCode,
  Link,
  List,
  ListItem,
  Paragraph,
  PhrasingContent,
  Root,
  RootContent,
  Strong,
  Table,
  TableCell,
  TableRow,
} from "mdast";
import remarkGfm from "remark-gfm";
import remarkStringify from "remark-stringify";
import { unified } from "unified";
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

function hasSerializableContent(node: Node): boolean {
  if (node.nodeType === 3) return trimCollapsible(node.nodeValue ?? "") !== "";
  if (!isElement(node) || shouldSkip(node)) return false;
  const children = Array.from(node.childNodes);
  if (children.length === 0) return true;
  return children.some(hasSerializableContent);
}

function hasSkippedControl(node: Node): boolean {
  if (!isElement(node)) return false;
  if (shouldSkip(node)) return true;
  return Array.from(node.childNodes).some(hasSkippedControl);
}

function isControlOnlyListItem(item: Element): boolean {
  const children = Array.from(item.childNodes);
  if (children.length === 0) return false;
  if (children.some(hasSerializableContent)) return false;
  return children.some(hasSkippedControl);
}

function pruneControlOnlyListItems(node: Node): void {
  if (!isElement(node)) return;
  for (const child of Array.from(node.childNodes)) pruneControlOnlyListItems(child);
  const tag = tagOf(node);
  if (tag !== "UL" && tag !== "OL") return;
  const items = Array.from(node.children).filter((child) => tagOf(child) === "LI");
  for (const item of items) {
    if (isControlOnlyListItem(item)) node.removeChild(item);
  }
  if (items.length > 0 && !Array.from(node.children).some((child) => tagOf(child) === "LI")) {
    node.parentNode?.removeChild(node);
  }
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

type EmphasisKind = "strong" | "emphasis" | "delete";

const markdownStringifierOptions = {
  bullet: "-" as const,
  bulletOther: "+" as const,
  bulletOrdered: "." as const,
  emphasis: "*" as const,
  strong: "*" as const,
  fence: "`" as const,
  fences: true,
  rule: "*" as const,
  ruleRepetition: 3,
  ruleSpaces: false,
  listItemIndent: "one" as const,
  handlers: {
    break(_node: Break, _parent: unknown, state: { stack: string[] }) {
      return state.stack.includes("tableCell") ? " " : "  \n";
    },
  },
};

function createRemarkStringifier(fence: "`" | "~") {
  return unified()
    .use(remarkGfm)
    .use(remarkStringify, { ...markdownStringifierOptions, fence })
    .freeze();
}

const backtickStringifier = createRemarkStringifier("`");
const tildeStringifier = createRemarkStringifier("~");
const markdownProcessor = unified()
  .use(remarkGfm)
  .use(remarkStringify, {
    ...markdownStringifierOptions,
    handlers: {
      ...markdownStringifierOptions.handlers,
      code(node: Code) {
        const stringifier = node.lang?.includes("`") ? tildeStringifier : backtickStringifier;
        return stringifier.stringify({ type: "root", children: [node] }).replace(/\n$/, "");
      },
    },
  })
  .freeze();

function isFlowBlockNode(node: Node | null): boolean {
  if (node === null || !isElement(node)) return false;
  if (PLAIN_TEXT_BLOCK_TAGS.has(tagOf(node))) return true;
  return node.hasAttribute("data-mermaid-diagram") || node.querySelector("pre") !== null;
}

function emphasisKind(node: Node | null): EmphasisKind | null {
  if (node === null || !isElement(node)) return null;
  const tag = tagOf(node);
  if (tag === "STRONG" || tag === "B") return "strong";
  if (tag === "EM" || tag === "I") return "emphasis";
  if (tag === "DEL" || tag === "S") return "delete";
  return null;
}

function emphasisNode(kind: EmphasisKind, children: PhrasingContent[]): Strong | Emphasis | Delete {
  if (kind === "strong") return { type: "strong", children };
  if (kind === "emphasis") return { type: "emphasis", children };
  return { type: "delete", children };
}

function splitPhrasingWhitespace(nodes: PhrasingContent[]): {
  leading: string;
  trailing: string;
  children: PhrasingContent[];
} {
  const children = [...nodes];
  let leading = "";
  let trailing = "";
  while (children.length > 0) {
    const first = children[0];
    if (first?.type !== "text") break;
    const match = first.value.match(/^[ \t\n\f\r]+/);
    if (!match) break;
    leading += match[0];
    const rest = first.value.slice(match[0].length);
    if (rest === "") children.shift();
    else {
      children[0] = { ...first, value: rest };
      break;
    }
  }
  while (children.length > 0) {
    const last = children[children.length - 1];
    if (last?.type !== "text") break;
    const match = last.value.match(/[ \t\n\f\r]+$/);
    if (!match) break;
    trailing = match[0] + trailing;
    const rest = last.value.slice(0, last.value.length - match[0].length);
    if (rest === "") children.pop();
    else {
      children[children.length - 1] = { ...last, value: rest };
      break;
    }
  }
  return { leading, trailing, children };
}

function trimPhrasingEdges(nodes: PhrasingContent[]): PhrasingContent[] {
  return splitPhrasingWhitespace(nodes).children;
}

function wrapPhrasing(kind: EmphasisKind, children: PhrasingContent[]): PhrasingContent[] {
  const { leading, trailing, children: inner } = splitPhrasingWhitespace(children);
  if (inner.length === 0) return children;
  const result: PhrasingContent[] = [];
  if (leading !== "") result.push({ type: "text", value: leading });
  result.push(emphasisNode(kind, inner));
  if (trailing !== "") result.push({ type: "text", value: trailing });
  return result;
}

function linkNodesFromElement(element: Element): PhrasingContent[] {
  const href = linkDestination(element);
  const children = inlineNodesFromNodes(Array.from(element.childNodes));
  if (!href) return children;
  const { leading, trailing, children: label } = splitPhrasingWhitespace(children);
  if (label.length === 0) return children;
  const link: Link = { type: "link", url: href, children: label };
  const title = element.getAttribute("title");
  if (title !== null) link.title = title;
  const result: PhrasingContent[] = [];
  if (leading !== "") result.push({ type: "text", value: leading });
  result.push(link);
  if (trailing !== "") result.push({ type: "text", value: trailing });
  return result;
}

function codeNodesFromElement(element: Element): PhrasingContent[] {
  const value = element.textContent ?? "";
  if (value === "") return [];
  const code: InlineCode = { type: "inlineCode", value };
  const link = element.querySelector("a[href], [data-entity-href]");
  const href = link ? linkDestination(link) : null;
  if (!link || !href) return [code];
  const linkNode: Link = { type: "link", url: href, children: [code] };
  const title = link.getAttribute("title");
  if (title !== null) linkNode.title = title;
  return [linkNode];
}

function inlineNodesFromNodes(nodes: Node[]): PhrasingContent[] {
  const result: PhrasingContent[] = [];
  for (let index = 0; index < nodes.length; index += 1) {
    const node = nodes[index];
    if (!node) continue;
    if (node.nodeType === 3) {
      if (whitespaceBetweenBlocks(node as Text)) continue;
      const value = normalizeInlineText(node.nodeValue ?? "");
      if (value !== "") result.push({ type: "text", value });
      continue;
    }
    if (!isElement(node) || shouldSkip(node)) continue;
    if (node.hasAttribute("data-mermaid-diagram")) continue;
    const tag = tagOf(node);
    if (tag === "BR") {
      result.push({ type: "break" });
      continue;
    }
    const kind = emphasisKind(node);
    if (kind) {
      const content: PhrasingContent[] = [];
      let end = index;
      while (end < nodes.length) {
        const candidate = nodes[end];
        if (!candidate) break;
        if (candidate.nodeType === 3 && (candidate.nodeValue ?? "") === "") {
          end += 1;
          continue;
        }
        if (emphasisKind(candidate) !== kind || !isElement(candidate)) break;
        content.push(...inlineNodesFromNodes(Array.from(candidate.childNodes)));
        end += 1;
      }
      result.push(...wrapPhrasing(kind, content));
      index = end - 1;
      continue;
    }
    if (tag === "CODE") {
      result.push(...codeNodesFromElement(node));
      continue;
    }
    if (tag === "A" || tag === "SPAN") {
      result.push(...linkNodesFromElement(node));
      continue;
    }
    result.push(...inlineNodesFromNodes(Array.from(node.childNodes)));
  }
  return result;
}

function codeNodeFromPre(element: Element, languageOverride?: string): Code {
  const value = visibleText(element);
  const language = (languageOverride ?? element.getAttribute("data-code-language") ?? "").trim();
  const node: Code = { type: "code", value };
  if (language !== "") node.lang = language;
  return node;
}

function listNodeFromElement(list: Element): List | null {
  const items = Array.from(list.children).filter(
    (child): child is Element => isElement(child) && tagOf(child) === "LI",
  );
  if (items.length === 0) return null;
  const ordered = tagOf(list) === "OL";
  const loose = items.some((item) => Array.from(item.children).some((child) => tagOf(child) === "P"));
  const children: ListItem[] = items.map((item) => ({
    type: "listItem",
    spread: false,
    children: flowNodesFromContainer(item) as BlockContent[],
  }));
  return {
    type: "list",
    ordered,
    start: ordered ? listStartNumber(list) : null,
    spread: loose,
    children,
  };
}

function tableAlignValue(cell: Element): AlignType {
  const align = cell.getAttribute("align");
  return align === "left" || align === "center" || align === "right" ? align : null;
}

function cellPhrasing(cell: Element): PhrasingContent[] {
  const phrasing: PhrasingContent[] = [];
  let inlineRun: Node[] = [];
  const appendGroup = (children: PhrasingContent[]) => {
    if (children.length === 0) return;
    if (phrasing.length > 0) {
      const last = phrasing[phrasing.length - 1];
      if (last?.type === "text" && !last.value.endsWith(" ")) phrasing.push({ type: "text", value: " " });
    }
    phrasing.push(...children);
  };
  const flushInline = () => {
    if (inlineRun.length === 0) return;
    appendGroup(trimPhrasingEdges(inlineNodesFromNodes(inlineRun)));
    inlineRun = [];
  };
  for (const child of Array.from(cell.childNodes)) {
    if (isElement(child) && !shouldSkip(child) && isFlowBlockNode(child)) {
      flushInline();
      appendGroup(trimPhrasingEdges(inlineNodesFromNodes(Array.from(child.childNodes))));
    } else {
      inlineRun.push(child);
    }
  }
  flushInline();
  return trimPhrasingEdges(phrasing);
}

function tableRowNode(cells: Element[], width: number): TableRow {
  const children: TableCell[] = cells.map((cell) => ({ type: "tableCell", children: cellPhrasing(cell) }));
  while (children.length < width) children.push({ type: "tableCell", children: [] });
  return { type: "tableRow", children };
}

function emptyTableRow(width: number): TableRow {
  return {
    type: "tableRow",
    children: Array.from({ length: width }, () => ({ type: "tableCell", children: [] })),
  };
}

function tableNodesFromElement(table: Element): RootContent[] {
  const rows = Array.from(table.querySelectorAll("tr")).filter((row) => !shouldSkip(row));
  if (rows.length === 0) return [];
  const header = tableHeaderRow(table);
  if (!header) {
    const rowCells = rows.map(tableCells);
    const width = rowCells.reduce((max, cells) => Math.max(max, cells.length), 0);
    const needsTable = rows.length > 1 || rowCells.some((cells) => cells.length > 1);
    if (!needsTable) {
      const cell = rowCells[0]?.[0];
      if (!cell) return [];
      const children = cellPhrasing(cell);
      return children.length > 0 ? [{ type: "paragraph", children }] : [];
    }
    if (width === 0) return [];
    const align: AlignType[] = [];
    for (let column = 0; column < width; column += 1) {
      const cell = rowCells
        .map((cells) => cells[column])
        .find((candidate): candidate is Element => candidate !== undefined);
      align.push(cell ? tableAlignValue(cell) : null);
    }
    const tableNode: Table = {
      type: "table",
      align,
      children: [emptyTableRow(width), ...rowCells.map((cells) => tableRowNode(cells, width))],
    };
    return [tableNode];
  }
  const headerCells = tableCells(header);
  if (headerCells.length === 0) return [];
  const bodyRows = rows.filter((row) => row !== header);
  const width = Math.max(headerCells.length, ...bodyRows.map((row) => tableCells(row).length));
  const align: AlignType[] = Array.from({ length: width }, (_, index) => {
    const cell = headerCells[index];
    return cell ? tableAlignValue(cell) : null;
  });
  const tableNode: Table = {
    type: "table",
    align,
    children: [tableRowNode(headerCells, width), ...bodyRows.map((row) => tableRowNode(tableCells(row), width))],
  };
  return [tableNode];
}

function flowNodesFromContainer(container: Element): RootContent[] {
  const blocks: RootContent[] = [];
  let inlineRun: Node[] = [];
  const flushInline = () => {
    if (inlineRun.length === 0) return;
    const children = trimPhrasingEdges(inlineNodesFromNodes(inlineRun));
    if (children.length > 0) {
      const paragraph: Paragraph = { type: "paragraph", children };
      blocks.push(paragraph);
    }
    inlineRun = [];
  };
  for (const child of Array.from(container.childNodes)) {
    if (isElement(child) && shouldSkip(child)) continue;
    if (isFlowBlockNode(child)) {
      flushInline();
      blocks.push(...flowNodesFromElement(child as Element));
    } else {
      inlineRun.push(child);
    }
  }
  flushInline();
  return blocks;
}

function flowNodesFromElement(element: Element): RootContent[] {
  if (shouldSkip(element)) return [];
  if (element.hasAttribute("data-mermaid-diagram")) {
    const pre = element.querySelector("pre");
    return pre ? [codeNodeFromPre(pre, "mermaid")] : [];
  }
  const tag = tagOf(element);
  switch (tag) {
    case "P": {
      const children = trimPhrasingEdges(inlineNodesFromNodes(Array.from(element.childNodes)));
      return children.length > 0 ? [{ type: "paragraph", children }] : [];
    }
    case "H1":
    case "H2":
    case "H3":
    case "H4":
    case "H5":
    case "H6": {
      const children = trimPhrasingEdges(inlineNodesFromNodes(Array.from(element.childNodes)));
      if (children.length === 0) return [];
      const depth = Number.parseInt(tag.slice(1), 10) as Heading["depth"];
      const heading: Heading = { type: "heading", depth, children };
      return [heading];
    }
    case "PRE":
      return [codeNodeFromPre(element)];
    case "HR":
      return [{ type: "thematicBreak" }];
    case "UL":
    case "OL": {
      const list = listNodeFromElement(element);
      return list ? [list] : [];
    }
    case "BLOCKQUOTE": {
      const children = flowNodesFromContainer(element) as BlockContent[];
      if (children.length === 0) return [];
      const quote: Blockquote = { type: "blockquote", children };
      return [quote];
    }
    case "TABLE":
      return tableNodesFromElement(element);
    default:
      return flowNodesFromContainer(element);
  }
}

function markdownFromContainer(container: Element): string {
  const blocks = flowNodesFromContainer(container);
  if (blocks.length === 0) return "";
  const root: Root = { type: "root", children: blocks };
  return markdownProcessor.stringify(root);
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
    pruneControlOnlyListItems(container);
    const text = selectedText ?? tidyPlainText(Array.from(container.childNodes).map(plainTextFromNode).join(""));
    const html = htmlFromNode(container) || escapeHtml(text);
    const markdown = tidyMarkdown(markdownFromContainer(container)) || text;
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
