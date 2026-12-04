import { isEntityLinkScheme, parseEntityLink } from "@evener/appwire-client";
import { createElement, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { MERMAID_DIAGRAM_ATTR } from "../../../../widgets/mermaid/markers";
import { EntityLink } from "../EntityRef";

// A render installs a new epoch so an older cleanup leaves its DOM alone.
const epochs = new WeakMap<HTMLElement, object>();
const EXCLUDED = `pre, [data-entity-host], [${MERMAID_DIAGRAM_ATTR}]`;
const LABEL_TAGS = new Set(["STRONG", "EM", "DEL", "CODE", "SPAN", "B", "I"]);
// A key names the original node, never its position, so React reuses elements.
const labelKeys = new WeakMap<Node, string>();
let labelKeySequence = 0;
function labelKey(node: Node): string {
  let key = labelKeys.get(node);
  if (!key) {
    key = `entity-label-${++labelKeySequence}`;
    labelKeys.set(node, key);
  }
  return key;
}

function labelChildren(node: Node): ReactNode[] {
  const children: ReactNode[] = [];
  for (const child of node.childNodes) {
    if (child.nodeType === Node.TEXT_NODE) children.push(child.textContent);
    else if (child.nodeType === Node.ELEMENT_NODE) {
      const element = child as HTMLElement;
      if (element.tagName === "BR") children.push(<br key={labelKey(child)} />);
      else if (!LABEL_TAGS.has(element.tagName)) children.push(element.textContent);
      else
        children.push(
          createElement(
            element.tagName.toLowerCase(),
            {
              key: labelKey(child),
              className: element.className || undefined,
              "data-long-token": element.getAttribute("data-long-token") ?? undefined,
            },
            labelChildren(element),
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
  const epoch = {};
  epochs.set(root, epoch);
  const portals: ReactNode[] = [];
  const cleanups: Array<() => void> = [];
  const doc = root.ownerDocument;
  const owns = (node: Node) => epochs.get(root) === epoch && root.contains(node);
  const degrade = (link: HTMLAnchorElement) => {
    const saved = ["href", "target", "rel"].map((name) => [name, link.getAttribute(name)] as const);
    for (const [name] of saved) link.removeAttribute(name);
    cleanups.push(() => {
      if (!owns(link)) return;
      for (const [name, value] of saved) {
        if (value === null) link.removeAttribute(name);
        else link.setAttribute(name, value);
      }
    });
  };

  for (const link of root.querySelectorAll<HTMLAnchorElement>("a[href]")) {
    if (link.closest(EXCLUDED)) continue;
    const rawHref = link.getAttribute("href") ?? "";
    const parsed = parseEntityLink(rawHref);
    if ((!parsed && isEntityLinkScheme(rawHref)) || (parsed && !context.ownerRef)) {
      degrade(link);
      continue;
    }
    if (!parsed || !context.ownerRef) continue;
    const host = doc.createElement("span");
    host.setAttribute("data-entity-host", "");
    link.before(host);
    link.remove();
    portals.push(
      createPortal(
        <EntityLink target={parsed} href={rawHref} ownerRef={context.ownerRef} sourcePaneId={context.sourcePaneId}>
          {labelChildren(link)}
        </EntityLink>,
        host,
        `entity-link-${portals.length}`,
      ),
    );
    cleanups.push(() => {
      if (!owns(host)) return;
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
