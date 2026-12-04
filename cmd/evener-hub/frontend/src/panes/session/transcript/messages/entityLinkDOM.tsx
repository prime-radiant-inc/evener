import { entityOpenTarget, hasEntityLinkScheme, parseEntityLink } from "@evener/appwire-client";
import type { ReactNode } from "react";
import { createPortal } from "react-dom";
import { activitySidebarStore } from "../../../../shell/activitybar/activitySidebarStore";
import { tasksPanelStore } from "../../../../stores/tasksPanel";
import { setDisclosureOpen } from "../../../../widgets";
import { MERMAID_DIAGRAM_ATTR } from "../../../../widgets/mermaid/markers";
import { taskDisclosureId } from "../../chrome/TasksPanel";
import { EntityHoverLink } from "../EntityRef";
import { openTranscript } from "../openTranscript";

const epochs = new WeakMap<HTMLElement, object>();

function openTaskTarget(sessionRef: string, taskId: number): void {
  const anchorId = taskDisclosureId(sessionRef, taskId);
  activitySidebarStore.getState().openFor(sessionRef, "tasks");
  setDisclosureOpen(anchorId, true);
  const row = tasksPanelStore
    .getState()
    .entries.get(sessionRef)
    ?.rows?.find((candidate) => candidate.id === taskId);
  if (row && (row.status === "done" || row.status === "cancelled")) {
    setDisclosureOpen(`${sessionRef}\0settled-group`, true);
  }
  activitySidebarStore.getState().setCategoryView(sessionRef, "tasks", {
    anchor: { id: anchorId, offset: 0 },
  });
}

function replaceWithInertSpan(
  link: HTMLAnchorElement,
  owns: (node: Node) => boolean,
  cleanups: Array<() => void>,
): void {
  const ownerDocument = link.ownerDocument;
  const span = ownerDocument.createElement("span");
  span.setAttribute("data-entity-link", "inert");
  const children = [...link.childNodes];
  for (const child of children) span.appendChild(child);
  link.replaceWith(span);
  cleanups.push(() => {
    if (!owns(span)) return;
    for (const child of children) link.appendChild(child);
    span.replaceWith(link);
  });
}

/** Enhances authored Markdown entity links (`job:`, `task:`, `agent:`,
 * `session:`, and scheme-less `job_...` / `dlg_...` / `watch_...`) before file
 * link resolution, and degrades malformed entity schemes to inert text. */
export function enhanceEntityLinks(
  root: HTMLElement,
  sessionRef: string | undefined,
  routingRef?: string,
): { portals: ReactNode[]; cleanup(): void } {
  const epoch = {};
  epochs.set(root, epoch);
  const portals: ReactNode[] = [];
  const cleanups: Array<() => void> = [];
  const ownerDocument = root.ownerDocument;
  const owns = (node: Node) => epochs.get(root) === epoch && root.contains(node);

  for (const link of [...root.querySelectorAll<HTMLAnchorElement>("a[href]")]) {
    if (link.closest(`pre, [data-entity-host], [${MERMAID_DIAGRAM_ATTR}]`)) continue;
    const rawHref = link.getAttribute("href") ?? "";
    const entity = parseEntityLink(rawHref);

    if (!entity) {
      if (hasEntityLinkScheme(rawHref)) {
        replaceWithInertSpan(link, owns, cleanups);
      }
      continue;
    }

    if (entity.kind === "session") {
      const prevHost = link.getAttribute("data-entity-host");
      const prevKind = link.getAttribute("data-entity-link");
      link.setAttribute("data-entity-host", "");
      link.setAttribute("data-entity-link", "session");
      const onClick = (event: MouseEvent) => {
        if (event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        event.preventDefault();
        event.stopPropagation();
        openTranscript(entity.ref, routingRef ?? sessionRef);
      };
      link.addEventListener("click", onClick);
      cleanups.push(() => {
        link.removeEventListener("click", onClick);
        if (!owns(link)) return;
        if (prevHost === null) link.removeAttribute("data-entity-host");
        else link.setAttribute("data-entity-host", prevHost);
        if (prevKind === null) link.removeAttribute("data-entity-link");
        else link.setAttribute("data-entity-link", prevKind);
      });
      continue;
    }

    if (!sessionRef) {
      replaceWithInertSpan(link, owns, cleanups);
      continue;
    }

    if (entity.kind === "task") {
      const prevHost = link.getAttribute("data-entity-host");
      const prevKind = link.getAttribute("data-entity-link");
      link.setAttribute("data-entity-host", "");
      link.setAttribute("data-entity-link", "task");
      const onClick = (event: MouseEvent) => {
        if (event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        event.preventDefault();
        event.stopPropagation();
        openTaskTarget(sessionRef, entity.id);
      };
      link.addEventListener("click", onClick);
      cleanups.push(() => {
        link.removeEventListener("click", onClick);
        if (!owns(link)) return;
        if (prevHost === null) link.removeAttribute("data-entity-host");
        else link.setAttribute("data-entity-host", prevHost);
        if (prevKind === null) link.removeAttribute("data-entity-link");
        else link.setAttribute("data-entity-link", prevKind);
      });
      continue;
    }

    const host = ownerDocument.createElement("span");
    host.setAttribute("data-entity-host", "");
    host.setAttribute("data-entity-link", entity.kind);
    const label = link.textContent ?? rawHref;
    link.replaceWith(host);
    cleanups.push(() => {
      if (!owns(host)) return;
      host.replaceWith(link);
    });

    const viewKind = entity.kind === "agent" ? "delegate" : entity.kind;
    portals.push(
      createPortal(
        <EntityHoverLink
          id={entity.id}
          kind={viewKind}
          href={rawHref}
          label={label}
          fallbackSessionRef={sessionRef}
          onActivate={(resolved, openParentRef) => {
            if (entity.kind === "job") {
              openTranscript(`job:${entity.id}`, openParentRef);
            } else if (entity.kind === "agent") {
              const target = resolved ? entityOpenTarget(resolved) : undefined;
              if (target) openTranscript(target.ref, openParentRef);
              else activitySidebarStore.getState().openFor(sessionRef, "agents");
            } else {
              activitySidebarStore.getState().openFor(sessionRef, "watches");
            }
          }}
        />,
        host,
        `${portals.length}:${entity.kind}:${entity.id}`,
      ),
    );
  }

  return {
    portals,
    cleanup() {
      for (const cleanup of cleanups.reverse()) cleanup();
    },
  };
}
