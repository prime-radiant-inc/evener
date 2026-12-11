import { isEntityLinkScheme, parseEntityLink } from "@evener/appwire-client";
import { createElement, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { MERMAID_DIAGRAM_ATTR } from "../../../../widgets/mermaid/markers";
import { EntityLink } from "../EntityRef";

export const EXCLUDED_ANCHOR_SELECTOR = `pre, [data-entity-host], [${MERMAID_DIAGRAM_ATTR}]`;
const LABEL_TAGS = new Set(["STRONG", "EM", "DEL", "CODE", "SPAN", "B", "I"]);

function labelChildren(node: Node, nextKey = { count: 0 }): ReactNode[] {
  const children: ReactNode[] = [];
  for (const child of node.childNodes) {
    if (child.nodeType === Node.TEXT_NODE) children.push(child.textContent);
    else if (child.nodeType === Node.ELEMENT_NODE) {
      const element = child as HTMLElement;
      if (element.tagName === "BR") children.push(<br key={`el-${++nextKey.count}`} />);
      else if (!LABEL_TAGS.has(element.tagName)) children.push(element.textContent);
      else
        children.push(
          createElement(
            element.tagName.toLowerCase(),
            {
              key: `el-${++nextKey.count}`,
              className: element.className || undefined,
              "data-long-token": element.getAttribute("data-long-token") ?? undefined,
            },
            labelChildren(element, nextKey),
          ),
        );
    }
  }
  return children;
}

/** Turns sanitized Markdown anchors whose destination names an entity into
 * in-app links; a malformed scheme or a link with no owner loses its
 * destination so it is never followed as a URL. */
export function enhanceEntityLinks(
  root: HTMLElement,
  context: { ownerRef?: string; sourcePaneId?: string },
): { portals: ReactNode[]; cleanup(): void } {
  const portals: ReactNode[] = [];
  const cleanups: Array<() => void> = [];
  const doc = root.ownerDocument;
  const degrade = (link: HTMLElement) => {
    const saved = ["href", "target", "rel"].map((name) => [name, link.getAttribute(name)] as const);
    for (const [name] of saved) link.removeAttribute(name);
    cleanups.push(() => {
      if (!root.contains(link)) return;
      for (const [name, value] of saved) {
        if (value === null) link.removeAttribute(name);
        else link.setAttribute(name, value);
      }
    });
  };

  for (const link of root.querySelectorAll<HTMLElement>("a[href], span[data-entity-href]")) {
    if (link.closest(EXCLUDED_ANCHOR_SELECTOR)) continue;
    const rawHref = link.getAttribute("data-entity-href") ?? link.getAttribute("href") ?? "";
    const parsed = parseEntityLink(rawHref);
    if ((!parsed && isEntityLinkScheme(rawHref)) || (parsed && !context.ownerRef)) {
      if (link.hasAttribute("href")) degrade(link);
      continue;
    }
    if (!parsed || !context.ownerRef) continue;
    const title = link.getAttribute("title") ?? undefined;
    const longToken = link.hasAttribute("data-long-token");
    const text = link.textContent ?? "";
    const hasLabel = text.trim() !== "";
    const host = doc.createElement("span");
    host.setAttribute("data-entity-host", "");
    if (!hasLabel) host.setAttribute("data-find-source", text ? " " : "");
    link.before(host);
    link.remove();
    portals.push(
      createPortal(
        <EntityLink
          target={parsed}
          href={rawHref}
          ownerRef={context.ownerRef}
          sourcePaneId={context.sourcePaneId}
          title={title}
          longToken={longToken}
        >
          {hasLabel ? labelChildren(link) : undefined}
        </EntityLink>,
        host,
        `entity-link-${portals.length}`,
      ),
    );
    cleanups.push(() => {
      if (!root.contains(host)) return;
      host.before(link);
      host.remove();
    });
  }

  return {
    portals,
    cleanup() {
      for (const cleanup of cleanups.reverse()) cleanup();
    },
  };
}
