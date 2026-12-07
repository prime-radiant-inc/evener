import { findEntityIds } from "@evener/appwire-client";
import { type ReactNode, type ReactPortal, type RefObject, useLayoutEffect, useState } from "react";
import { createPortal } from "react-dom";
import { MERMAID_DIAGRAM_ATTR } from "../../../widgets/mermaid/markers";
import { EntityLink } from "./EntityRef";
import type { AnalysisCache } from "./messages/analysisCache";

const ENTITY_SKIP_SELECTOR = `code, pre, script, style, a, [data-entity-host], [${MERMAID_DIAGRAM_ATTR}]`;
const entityEpochs = new WeakMap<HTMLElement, object>();

/** Enhances only plain text owned by a rendered prose root. The original text
 * nodes stay in the tree as empty anchors so cleanup can restore React's DOM
 * exactly before the next enhancement pass. `analysis` lets a caller that
 * enhances the same unchanged text after every streamed delta reuse the
 * previous pass's scan of it; a hit returns exactly what the scan would have
 * (see messages/analysisCache.ts). */
export function enhanceEntityText(
  root: HTMLElement,
  analysis?: AnalysisCache,
  sourcePaneId?: string,
): { portals: ReactNode[]; cleanup(): void } {
  const ids = (value: string) => (analysis ? analysis.entityIds(value) : findEntityIds(value));
  const epoch = {};
  entityEpochs.set(root, epoch);
  const mounts: ReactPortal[] = [];
  const cleanups: Array<() => void> = [];
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  const nodes: Text[] = [];
  while (walker.nextNode()) {
    const node = walker.currentNode as Text;
    const parent = node.parentElement;
    if (!parent || parent.closest(ENTITY_SKIP_SELECTOR)) continue;
    if (ids(node.data).length > 0) nodes.push(node);
  }

  for (const node of nodes) {
    const original = node.data;
    const fragment = document.createDocumentFragment();
    let cursor = 0;
    for (const match of ids(original)) {
      fragment.append(original.slice(cursor, match.start));
      const host = document.createElement("span");
      host.setAttribute("data-entity-host", match.id);
      fragment.append(host);
      const kind = match.kind === "delegate" ? "agent" : match.kind;
      const href = kind === "watch" ? match.id : `${kind}:${match.id}`;
      mounts.push(
        createPortal(
          <EntityLink bare target={{ kind, id: match.id }} href={href} sourcePaneId={sourcePaneId} />,
          host,
          `${mounts.length}:${match.id}`,
        ),
      );
      cursor = match.end;
    }
    fragment.append(original.slice(cursor));

    const inserted = [...fragment.childNodes];
    node.before(fragment);
    node.data = "";
    cleanups.push(() => {
      if (entityEpochs.get(root) !== epoch || !root.contains(node)) return;
      for (const insertedNode of inserted) insertedNode.parentNode?.removeChild(insertedNode);
      if (node.data === "") node.data = original;
    });
  }

  return {
    portals: mounts,
    cleanup() {
      for (const cleanup of cleanups.reverse()) cleanup();
    },
  };
}

/** Other prose callers retain the entity-only lifetime. AgentMarkdown owns the
 * coordinated file-first/entity-second lifetime instead. */
export function useEntityTextEnhancement(rootRef: RefObject<HTMLElement | null>, deps: unknown[]) {
  const [portals, setPortals] = useState<ReactNode[]>([]);

  useLayoutEffect(
    () => {
      const root = rootRef.current;
      if (!root) return;
      const result = enhanceEntityText(root);
      setPortals(result.portals);
      return result.cleanup;
    },
    // Callers know which render inputs replace the DOM owned by their root.
    // biome-ignore lint/correctness/useExhaustiveDependencies: the caller intentionally owns this hook's dependency tuple
    deps,
  );

  return portals;
}
