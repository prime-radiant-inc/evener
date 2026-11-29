import { type ReactNode, useEffect, useLayoutEffect, useRef, useState } from "react";
import { useResolvedScheme } from "../../stores/prefs";
import { CODEBLOCK_CLASS, CodeBlockHeader, CodeBlockPre } from "../codeblock";
import { requireClass } from "../internal/requireClass";
import { readingColumnElement, readingColumnWidth, widthBucketFor } from "../internal/widthBucket";
import { ZoomableMedia } from "../zoomablemedia";
import { DiagramViewer } from "./DiagramViewer";
import { MERMAID_DIAGRAM_ATTR, MERMAID_FENCE_LANGUAGE } from "./markers";
import styles from "./mermaid.module.css";
import { cachedMermaidSize, noteMermaidRender, noteMermaidSize } from "./renderState";
import { mermaidThemeVariables } from "./resolveScheme";
import { renderMermaidSvg } from "./security";

export { MERMAID_DIAGRAM_ATTR, MERMAID_FENCE_LANGUAGE } from "./markers";

const CLASS = {
  root: requireClass(styles.root, "mermaid.module.css", "root"),
  error: requireClass(styles.error, "mermaid.module.css", "error"),
  svg: requireClass(styles.svg, "mermaid.module.css", "svg"),
};

// An unmeasured diagram's pending box. A diagram has no intrinsic height until
// its async render lands, so without this floor a remount would collapse the
// row to 0px and the scroll position would jump when the SVG arrives.
const DEFAULT_PENDING_HEIGHT_PX = 180;

type State = { status: "loading" } | { status: "ok"; svg: string } | { status: "error" };

export interface MermaidDiagramProps {
  source: string;
  renderTimeoutMs?: number;
}

/** Renders one mermaid diagram inline. The source is model-authored, so the
 * render pipeline is the two-layer sanitize in security.ts; the rendered SVG
 * is non-interactive (the container opens the fullscreen DiagramViewer on
 * click - the svg itself never takes pointer events, so no anchor that could
 * survive a future sanitizer regression is ever clickable). The diagram is
 * only a button (ZoomableMedia) once it has rendered; while loading (or after
 * a failed render) it stays a plain, non-focusable <div>, since there is no
 * rendered diagram for the viewer to open. */
export function MermaidDiagram({ source, renderTimeoutMs = 10000 }: MermaidDiagramProps) {
  const scheme = useResolvedScheme();
  const [state, setState] = useState<State>({ status: "loading" });
  // The SVG snapshot the viewer is showing, set on click. Holding the svg in
  // state (rather than threading an onOpen prop to a caller) is what makes the
  // diagram's own container the viewer's trigger.
  const [viewer, setViewer] = useState<{ svg: string } | null>(null);
  // The reading column the diagram was rendered into. null until the first
  // measurement, which happens before paint; the pending box uses bucket 0
  // until then.
  const [widthBucket, setWidthBucket] = useState<number | null>(null);
  const rootRef = useRef<HTMLDivElement>(null);
  const renderedRef = useRef<HTMLDivElement>(null);
  const bucket = widthBucket ?? 0;
  const cachedSize = cachedMermaidSize(source, scheme, bucket);

  useEffect(() => {
    let cancelled = false;
    setState({ status: "loading" });
    let timeoutId: ReturnType<typeof setTimeout> | undefined;
    const timeout = new Promise<never>((_resolve, reject) => {
      timeoutId = setTimeout(() => reject(new Error("render timed out")), renderTimeoutMs);
    });
    Promise.race([renderMermaidSvg(source, mermaidThemeVariables(scheme)), timeout])
      .then((svg) => {
        if (!cancelled) {
          setState({ status: "ok", svg });
          noteMermaidRender(source, "ok");
        }
      })
      .catch(() => {
        if (!cancelled) {
          setState({ status: "error" });
          // A failed diagram shows its source as code, so those words are on
          // screen and Find has to count them.
          noteMermaidRender(source, "error");
        }
      });
    return () => {
      cancelled = true;
      // The race leaves the timer pending once the render settles first, so it
      // must be cleared here or it lives for the full timeout after unmount.
      if (timeoutId !== undefined) clearTimeout(timeoutId);
    };
  }, [source, scheme, renderTimeoutMs]);

  // Measure the reading column before paint and follow it on resize, so the
  // cache key tracks the width the diagram actually lays out at. The column
  // around a fit-content bubble is what constrains it; the bubble's own box is
  // only as wide as its content. The settling branch renders its own root, so
  // the observation is re-established from the element that branch mounts.
  // biome-ignore lint/correctness/useExhaustiveDependencies: the rendered branch, not the effect body, is what the observation follows
  useLayoutEffect(() => {
    const root = rootRef.current;
    if (root === null) return;
    const measure = () => {
      const width = readingColumnWidth(root);
      if (width <= 0) return;
      const next = widthBucketFor(width);
      setWidthBucket((current) => (current === next ? current : next));
    };
    measure();
    // The measure preference caps the column without resizing the scroller, so
    // the body attribute is the signal that a remount in this column would lay
    // the diagram out differently.
    const body = root.ownerDocument.body;
    let mutations: MutationObserver | undefined;
    if (
      root.closest("[data-reading-scroll-host]") !== null &&
      body !== null &&
      typeof MutationObserver !== "undefined"
    ) {
      mutations = new MutationObserver(measure);
      mutations.observe(body, { attributes: true, attributeFilter: ["data-transcript-measure"] });
    }
    const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(measure);
    observer?.observe(readingColumnElement(root));
    return () => {
      observer?.disconnect();
      mutations?.disconnect();
    };
  }, [state.status]);

  // Record the height the rendered SVG occupies in this reading column so a
  // later mount in the same column can reserve it before the render resolves.
  // A narrower column has its own key and cannot reuse a wider measurement.
  // biome-ignore lint/correctness/useExhaustiveDependencies: the observed column is the effect's signal, and the DOM is its key
  useLayoutEffect(() => {
    if (state.status !== "ok") return;
    const rendered = renderedRef.current;
    if (rendered === null) return;
    const height = rendered.getBoundingClientRect().height;
    if (height > 0) noteMermaidSize(source, scheme, widthBucketFor(readingColumnWidth(rendered)), { height });
  }, [state, source, scheme, widthBucket]);

  let body: ReactNode;
  if (state.status === "error") {
    // Same styling as a fenced code block, plus the honest note.
    body = (
      <div className={CODEBLOCK_CLASS.root}>
        <CodeBlockHeader language={MERMAID_FENCE_LANGUAGE} />
        <CodeBlockPre>{source}</CodeBlockPre>
        <p className={CLASS.error}>Couldn&apos;t render this diagram.</p>
      </div>
    );
  } else if (state.status === "ok") {
    const svg = state.svg;
    body = (
      // Sanitized by security.ts's two layers; see that file. pointer-events
      // come from mermaid.module.css's .svg rules.
      // biome-ignore lint/security/noDangerouslySetInnerHtml: sanitized via the mermaid pipeline's two DOMPurify layers, see security.ts
      <div ref={renderedRef} className={CLASS.svg} aria-hidden="true" dangerouslySetInnerHTML={{ __html: svg }} />
    );
    // A rendered diagram is a real control, not a static block: it renders as
    // ZoomableMedia so a keyboard user can open the viewer too, and the click
    // handler is on a focusable element (no a11y suppression).
    return (
      <>
        <div ref={rootRef} className={CLASS.root}>
          <ZoomableMedia
            label="Open diagram fullscreen"
            onOpen={() => setViewer({ svg })}
            {...{ [MERMAID_DIAGRAM_ATTR]: "" }}
          >
            {body}
          </ZoomableMedia>
        </div>
        {viewer !== null && <DiagramViewer open svg={viewer.svg} source={source} onClose={() => setViewer(null)} />}
      </>
    );
  } else {
    body = (
      <div
        className={CLASS.svg}
        aria-busy="true"
        style={{ minHeight: `${cachedSize?.height ?? DEFAULT_PENDING_HEIGHT_PX}px` }}
      />
    );
  }

  return (
    <div ref={rootRef} className={CLASS.root} {...{ [MERMAID_DIAGRAM_ATTR]: "" }}>
      {body}
    </div>
  );
}
