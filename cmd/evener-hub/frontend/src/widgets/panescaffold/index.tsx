import { type ReactNode, useEffect, useLayoutEffect, useRef } from "react";
import { chromeStore } from "../../shell/chromeStore";
import { cancelPaneFocus, consumePaneFocus, subscribePaneFocusRequest } from "../../shell/workspace";
import { requireClass } from "../internal/requireClass";
import styles from "./panescaffold.module.css";

export interface PaneScaffoldProps {
  /** The pane's heading. Omitted by panes whose host already labels them
   * (the cascade: its tab label carries the selected conversation). */
  title?: string;
  projectName?: string;
  host?: string;
  paneId?: string;
  publishTabTitle?: boolean;
  /** Optional identifying detail for a tab and its open-tabs menu. */
  tabTitle?: string;
  focused?: boolean;
  focusSelector?: string;
  scaffoldMarker?: string;
  mobileTitle?: string;
  cadence?: ReactNode;
  actions?: ReactNode;
  footer?: ReactNode;
  edgeFooter?: ReactNode;
  /** Body scrolling: a pane whose content owns its own scrolling (the
   * cascade's internally scrolling columns) opts out, which also removes the
   * scrollable body's padding — the body becomes a plain layout box. */
  bodyScroll?: boolean;
  children: ReactNode;
}

const CLASS = {
  pane: requireClass(styles.pane, "panescaffold.module.css", "pane"),
  header: requireClass(styles.header, "panescaffold.module.css", "header"),
  title: requireClass(styles.title, "panescaffold.module.css", "title"),
  desktopTitle: requireClass(styles.desktopTitle, "panescaffold.module.css", "desktopTitle"),
  mobileTitle: requireClass(styles.mobileTitle, "panescaffold.module.css", "mobileTitle"),
  cadenceSlot: requireClass(styles.cadenceSlot, "panescaffold.module.css", "cadenceSlot"),
  actions: requireClass(styles.actions, "panescaffold.module.css", "actions"),
  body: requireClass(styles.body, "panescaffold.module.css", "body"),
  bodyNoScroll: requireClass(styles.bodyNoScroll, "panescaffold.module.css", "bodyNoScroll"),
  footer: requireClass(styles.footer, "panescaffold.module.css", "footer"),
  footerBeforeEdge: requireClass(styles.footerBeforeEdge, "panescaffold.module.css", "footerBeforeEdge"),
  edgeFooter: requireClass(styles.edgeFooter, "panescaffold.module.css", "edgeFooter"),
};

// Both className forms of the body, composed once: selected by bodyScroll.
const BODY_CLASS_NAME = {
  scrollable: CLASS.body,
  flush: `${CLASS.body} ${CLASS.bodyNoScroll}`,
};

/**
 * The standard pane chrome every pane type in the app uses: a header row
 * (truncating title + optional cadence slot + optional actions cluster), a
 * scrollable body, an optional padded footer, and an optional flush edge
 * footer. Deliberately boring - this is the most-copied layout primitive in
 * the app, so every pane looks and behaves the same way.
 */
export function PaneScaffold({
  title,
  projectName,
  host,
  paneId,
  publishTabTitle = true,
  tabTitle = title,
  focused = true,
  focusSelector,
  scaffoldMarker,
  mobileTitle,
  cadence,
  actions,
  footer,
  edgeFooter,
  bodyScroll = true,
  children,
}: PaneScaffoldProps) {
  // The focused-title channel supplies StackHost's mobile top bar without
  // asking which host is showing this pane. mobileTitle wins where both are
  // given: the top bar is exactly the cramped slot mobileTitle exists for.
  // The cleanup clears on unmount so a closed pane never leaves a stale
  // title behind (breakpoint crossings unmount every pane - StackHost.tsx's
  // own comment - and the bar must not keep naming one).
  const publishedTitle = mobileTitle ?? title;
  useEffect(() => {
    if (!focused) return;
    chromeStore.getState().setPaneTitle(publishedTitle ?? null);
    return () => chromeStore.getState().setPaneTitle(null);
  }, [publishedTitle, focused]);

  // A hydrated pane owns its display title. Desktop tabs consume that same
  // title without fetching another copy of the pane's underlying resource.
  // A different registered tab label keeps its own title owner.
  useEffect(() => {
    if (paneId === undefined || !publishTabTitle) return;
    chromeStore.getState().setPaneTitleFor(paneId, tabTitle ?? null);
    return () => chromeStore.getState().setPaneTitleFor(paneId, null);
  }, [paneId, tabTitle, publishTabTitle]);

  const paneRef = useRef<HTMLDivElement>(null);
  const bodyRef = useRef<HTMLDivElement>(null);
  // The document this pane lives in, published for shell-level observers that
  // must watch the reader's own window (a Dockview popout is a separate one).
  // Re-published every render because adoption changes ownerDocument without
  // re-rendering on its own; the store no-ops when it is unchanged.
  useLayoutEffect(() => {
    if (paneId === undefined) return;
    chromeStore.getState().setPaneDocumentFor(paneId, paneRef.current?.ownerDocument ?? null);
  });
  // Layout cleanup, not passive: a replacement under the same pane id runs
  // this teardown too, and a passive one would land after the replacement's
  // own publication and erase it.
  useLayoutEffect(() => {
    if (paneId === undefined) return;
    return () => chromeStore.getState().setPaneDocumentFor(paneId, null);
  }, [paneId]);
  useEffect(() => {
    if (paneId === undefined) return;
    if (!focused) {
      cancelPaneFocus(paneId);
      return;
    }
    const applyFocus = () => {
      if (!consumePaneFocus(paneId)) return;
      const target = focusSelector ? paneRef.current?.querySelector<HTMLElement>(focusSelector) : null;
      if (target) target.focus({ preventScroll: true });
      else bodyRef.current?.focus();
    };
    applyFocus();
    return subscribePaneFocusRequest((requestedId) => {
      if (requestedId === paneId) applyFocus();
    });
  }, [focused, paneId, focusSelector]);

  const locationLabel = projectName && host ? `${projectName}@${host}` : projectName || host;
  const hasHeader = title !== undefined || cadence !== undefined || actions !== undefined;
  const hasEdgeFooter = edgeFooter !== undefined;

  return (
    <div
      ref={paneRef}
      className={CLASS.pane}
      data-pane-scaffold-root={scaffoldMarker ?? ""}
      data-has-header={hasHeader ? "" : undefined}
      data-has-edge-footer={hasEdgeFooter ? "true" : undefined}
    >
      {hasHeader && (
        <div className={CLASS.header}>
          {title !== undefined && (
            <h2 className={CLASS.title}>
              {locationLabel && (
                <span className="harborProject" aria-hidden={host ? undefined : true} title={locationLabel}>
                  <span>{locationLabel}</span>
                  <span aria-hidden="true">/</span>
                </span>
              )}
              {mobileTitle === undefined ? (
                title
              ) : (
                <>
                  <span className={CLASS.desktopTitle} data-testid="pane-title-desktop">
                    {title}
                  </span>
                  <span className={CLASS.mobileTitle} data-testid="pane-title-mobile">
                    {mobileTitle}
                  </span>
                </>
              )}
            </h2>
          )}
          {cadence !== undefined && (
            <div className={CLASS.cadenceSlot} data-pane-cadence="" data-testid="pane-cadence-slot">
              {cadence}
            </div>
          )}
          {actions !== undefined && (
            <div className={CLASS.actions} data-testid="pane-actions">
              {actions}
            </div>
          )}
        </div>
      )}
      <div
        ref={bodyRef}
        className={bodyScroll ? BODY_CLASS_NAME.scrollable : BODY_CLASS_NAME.flush}
        tabIndex={-1}
        data-pane-scaffold={scaffoldMarker}
        data-has-edge-footer={hasEdgeFooter ? "true" : undefined}
      >
        {children}
      </div>
      {footer !== undefined && (
        <div
          className={hasEdgeFooter ? `${CLASS.footer} ${CLASS.footerBeforeEdge}` : CLASS.footer}
          data-testid="pane-footer"
        >
          {footer}
        </div>
      )}
      {hasEdgeFooter && (
        <div className={CLASS.edgeFooter} data-testid="pane-edge-footer">
          {edgeFooter}
        </div>
      )}
    </div>
  );
}
