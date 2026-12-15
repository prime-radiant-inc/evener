import { isValidTranscriptRef } from "@evener/appwire-client";
import {
  docFileRawURL,
  docImageURL,
  findFileReferences,
  isImagePath,
  parseFileReference,
  resolveFileLink,
  type ServedRoots,
} from "@evener/appwire-client/docContent";
import { withAuthToken } from "../../../../authToken";
import { openInNewTab } from "../../../../shell/openInNewTab";
import { MERMAID_DIAGRAM_ATTR } from "../../../../widgets/mermaid/markers";
import { browserDocPort } from "../../../doc/browserDocPort";
import { docDeepLinkURL } from "../../../doc/docDeepLink";
import { type DocumentOpenRequest, openDocBeside } from "../../../doc/openDoc";
import type { AnalysisCache } from "./analysisCache";

const EXCLUDED = `a, pre, script, style, [data-entity-host], [data-file-action], [${MERMAID_DIAGRAM_ATTR}]`;
const BLOCKS = "p, h1, h2, h3, h4, h5, h6, li, td, th, blockquote, div, ul, ol, table, tr, hr, br";
const epochs = new WeakMap<HTMLElement, object>();

/** resolveAnchorReference is the transcript's name for the shared resolver, so
 * both anchor passes here and the phone ask one function what a link names. */
export const resolveAnchorReference = resolveFileLink;

interface TextOffset {
  node: Text;
  start: number;
  end: number;
}

/** Enhances sanitized DOM only. Block offsets preserve token boundaries across
 * inline formatting, but ambiguous multi-node references remain unchanged.
 * `analysis` lets a caller that enhances the same unchanged blocks after every
 * streamed delta reuse the previous pass's scan of them; a hit returns exactly
 * what the scan would have (see analysisCache.ts). */
export function enhanceFileReferences(
  root: HTMLElement,
  context: { sessionRef: string; cwd: string; sourcePaneId: string; artifactsDir?: string; scratchDir?: string },
  analysis?: AnalysisCache,
): () => void {
  const epoch = {};
  epochs.set(root, epoch);
  const cleanups: Array<() => void> = [];
  const ownerDocument = root.ownerDocument;
  const owns = (node: Node) => epochs.get(root) === epoch && root.contains(node);
  const qualifiedRef = context.sessionRef.includes(":") ? context.sessionRef : `local:${context.sessionRef}`;
  if (!isValidTranscriptRef(qualifiedRef) || !context.cwd || !context.sourcePaneId) return () => {};
  const served: ServedRoots = { artifactsDir: context.artifactsDir, scratchDir: context.scratchDir };

  function activate(link: HTMLAnchorElement, request: DocumentOpenRequest) {
    const href = link.getAttribute("href");
    const image = isImagePath(request.reference.path);
    // The resting href is the clean same-origin URL. Modified clicks open the
    // SPA document route with no credential in the URL; the recipient tab's
    // own stored token authorizes the read.
    const target = image
      ? docImageURL(browserDocPort.origin, request.session, request.reference.readTarget)
      : docFileRawURL(browserDocPort.origin, request.session, request.reference.readTarget);
    link.href = target;
    const openWithCredential = (event: MouseEvent) => {
      event.preventDefault();
      event.stopPropagation();
      openInNewTab(
        image ? docDeepLinkURL({ session: request.session, reference: request.reference }) : withAuthToken(target),
      );
    };
    const onClick = (event: MouseEvent) => {
      if (event.button !== 0) return;
      if (event.ctrlKey || event.metaKey) {
        openWithCredential(event);
        return;
      }
      if (event.shiftKey || event.altKey) return;
      event.preventDefault();
      event.stopPropagation();
      openDocBeside(request);
    };
    const onAuxClick = (event: MouseEvent) => {
      if (event.button === 1) openWithCredential(event);
    };
    link.addEventListener("click", onClick);
    link.addEventListener("auxclick", onAuxClick);
    cleanups.push(() => {
      link.removeEventListener("click", onClick);
      link.removeEventListener("auxclick", onAuxClick);
      if (!owns(link)) return;
      if (href === null) link.removeAttribute("href");
      else link.setAttribute("href", href);
    });
  }

  for (const link of root.querySelectorAll<HTMLAnchorElement>("a[href]")) {
    if (link.closest(`pre, [data-entity-host], [${MERMAID_DIAGRAM_ATTR}]`)) continue;
    const reference = resolveAnchorReference(link.getAttribute("href") ?? "", context.cwd, served);
    if (reference === undefined) continue;
    activate(link, { session: context.sessionRef, reference, sourcePaneId: context.sourcePaneId });
  }

  // Retain the original Text as an empty anchor, just like the entity pass.
  // Restoration touches only this epoch's still-owned DOM, not a newer render.
  function wrap(node: Text, spans: ReturnType<typeof findFileReferences>) {
    const original = node.data;
    const fragment = ownerDocument.createDocumentFragment();
    let cursor = 0;
    for (const span of spans) {
      fragment.append(original.slice(cursor, span.start));
      const link = ownerDocument.createElement("a");
      link.textContent = original.slice(span.start, span.end);
      fragment.append(link);
      activate(link, { session: context.sessionRef, reference: span.reference, sourcePaneId: context.sourcePaneId });
      cursor = span.end;
    }
    fragment.append(original.slice(cursor));
    const inserted = [...fragment.childNodes];
    node.before(fragment);
    node.data = "";
    cleanups.push(() => {
      if (!owns(node)) return;
      for (const child of inserted) child.parentNode?.removeChild(child);
      if (node.data === "") node.data = original;
    });
  }

  let text = "";
  let offsets: TextOffset[] = [];
  const codeElements: Array<{ element: HTMLElement; start: number; end: number }> = [];
  function flush() {
    const matches = analysis
      ? analysis.fileSpans(text, context.cwd, served)
      : findFileReferences(text, context.cwd, served);
    for (const offset of offsets) {
      const contained = matches
        .filter((span) => span.start >= offset.start && span.end <= offset.end)
        .map((span) => ({ ...span, start: span.start - offset.start, end: span.end - offset.start }));
      if (contained.length > 0) wrap(offset.node, contained);
    }
    if (codeElements.length > 0) {
      const delimiter = /[\s"'“”‘’]/u;
      const tokenStarts: number[] = [];
      let tokenStart = 0;
      for (let index = 0; index <= text.length; index += 1) {
        tokenStarts[index] = tokenStart;
        if (delimiter.test(text[index] ?? "")) tokenStart = index + 1;
      }
      const tokenEnds: number[] = [];
      let tokenEnd = text.length;
      for (let index = text.length; index >= 0; index -= 1) {
        if (delimiter.test(text[index] ?? "")) tokenEnd = index;
        tokenEnds[index] = tokenEnd;
      }
      for (const code of codeElements) {
        const reference = parseFileReference(code.element.textContent, "code", context.cwd, served);
        if (!reference) continue;
        // Code is a whole-element surface, not a suffix of a longer token.
        // Only surrounding delimiters may share its whitespace/quote token.
        const before = text.slice(tokenStarts[code.start], code.start);
        const after = text.slice(code.end, tokenEnds[code.end]);
        if (!/^[([{<]*$/u.test(before) || !/^[)\]}>.,;:!?…]*$/u.test(after)) continue;
        if (code.element.firstChild?.nodeType !== Node.TEXT_NODE || code.element.childNodes.length !== 1) continue;
        const child = code.element.firstChild as Text;
        wrap(child, [{ start: 0, end: child.data.length, reference }]);
      }
    }
    text = "";
    offsets = [];
    codeElements.length = 0;
  }

  function walk(node: Node) {
    // Adopted DOM can mix constructors from the opener and popout windows.
    if (node.nodeType === Node.TEXT_NODE) {
      const textNode = node as Text;
      offsets.push({ node: textNode, start: text.length, end: text.length + textNode.data.length });
      text += textNode.data;
      return;
    }
    if (node.nodeType !== Node.ELEMENT_NODE) return;
    const element = node as HTMLElement;
    if (element.namespaceURI !== "http://www.w3.org/1999/xhtml") return;
    if (element.matches(EXCLUDED)) {
      text += "\0"; // Not whitespace: a barrier must not authorize an adjacent suffix.
      return;
    }
    if (element.tagName === "CODE") {
      const start = text.length;
      text += element.textContent;
      codeElements.push({ element, start, end: text.length });
      return;
    }
    const block = element.matches(BLOCKS);
    if (block) flush();
    for (const child of [...element.childNodes]) walk(child);
    if (block) flush();
  }
  for (const child of [...root.childNodes]) walk(child);
  flush();

  return () => {
    for (const cleanup of cleanups.reverse()) cleanup();
  };
}
