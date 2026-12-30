import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { MermaidDiagram as FromBarrel } from "..";
import { widthBucketFor } from "../internal/widthBucket";
import { MermaidDiagram } from "./index";
import { installJsdomSvgShims } from "./jsdomSvgShims";
import { cachedMermaidSize, noteMermaidSize, resetMermaidRenderStateForTests } from "./renderState";

// The timeout case must not depend on how fast the real render happens to be:
// once mermaid is warm from an earlier case, a real render of "A-->B" settles
// before a 1ms timer ever gets the event loop, so the race is decided by
// scheduling, not by the timeout wrapper. To pin the wrapper itself, the one
// timeout case swaps in a render that never settles - the fake boundary here is
// the component's own render port (renderMermaidSvg), the "external" call the
// timeout exists to bound, never the wrapper under test. Every other case runs
// the real security pipeline. vi.mock is hoisted, so the controllable
// implementation lives in vi.hoisted.
const renderPort = vi.hoisted(() => ({
  impl: null as null | ((source: string, themeVariables: Record<string, string>) => Promise<string>),
}));

vi.mock("./security", async () => {
  const actual = await vi.importActual<typeof import("./security")>("./security");
  return {
    ...actual,
    renderMermaidSvg: (source: string, themeVariables: Record<string, string>) =>
      renderPort.impl ? renderPort.impl(source, themeVariables) : actual.renderMermaidSvg(source, themeVariables),
  };
});

// A real mermaid render in jsdom costs roughly half a second, and jsdom has no
// SVG layout (jsdomSvgShims supplies the missing measurement APIs). This file
// keeps its render count small - one benign flowchart plus the failure paths -
// so each case carries a generous per-test ceiling that is a tripwire for a
// genuine hang, never the mechanism.
beforeAll(() => installJsdomSvgShims());
afterEach(() => {
  cleanup();
  renderPort.impl = null;
  resetMermaidRenderStateForTests();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

// jsdom has no layout engine, so a diagram's container and rendered SVG report
// a zero rect unless a case supplies the browser boundary. The root container
// is the element carrying data-mermaid-diagram; the rendered SVG container is
// its aria-hidden child. Everything else keeps jsdom's zero rect.
function installDiagramGeometry(containerWidth: number, renderedHeight: number): void {
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    if (this.hasAttribute("data-mermaid-diagram")) return new DOMRect(0, 0, containerWidth, renderedHeight);
    if (this.getAttribute("aria-hidden") === "true") return new DOMRect(0, 0, containerWidth, renderedHeight);
    return new DOMRect(0, 0, 0, 0);
  });
}

const WIDTH_BUCKET = Math.round(704 / 32) * 32;

// jsdom has no ResizeObserver, so a case supplies a recorder: it fires the
// observers watching the element that resized, as a browser would, and names
// every element the widget asked to follow. `fire` returns how many observers
// the resize delivered to, so a case can pin single observation.
function installRecordingResizeObserver(): {
  observed: Set<Element>;
  fire: (target: Element) => Promise<number>;
} {
  const observed = new Set<Element>();
  const watching = new Map<ResizeObserverCallback, Set<Element>>();
  class RecordingResizeObserver implements ResizeObserver {
    private readonly targets = new Set<Element>();
    constructor(readonly callback: ResizeObserverCallback) {
      watching.set(callback, this.targets);
    }
    observe(target: Element) {
      this.targets.add(target);
      observed.add(target);
    }
    unobserve(target: Element) {
      this.targets.delete(target);
    }
    disconnect() {
      watching.delete(this.callback);
    }
  }
  vi.stubGlobal("ResizeObserver", RecordingResizeObserver);
  return {
    observed,
    fire: async (target) => {
      let delivered = 0;
      await act(async () => {
        for (const [callback, targets] of watching) {
          if (!targets.has(target)) continue;
          delivered += 1;
          const entry = { target, contentRect: target.getBoundingClientRect() } as ResizeObserverEntry;
          callback([entry], {} as ResizeObserver);
        }
      });
      return delivered;
    },
  };
}

// The height the pending placeholder reserves, which is what the size cache is
// for.
function pendingPlaceholderHeight(): string | undefined {
  return document.querySelector<HTMLElement>('[data-mermaid-diagram] [aria-busy="true"]')?.style.minHeight;
}

describe("MermaidDiagram size reservation", () => {
  // Measurements are cached per color scheme, and these cases use dark.
  beforeEach(() => {
    vi.stubGlobal("matchMedia", (media: string) =>
      Object.assign(new EventTarget(), { media, matches: media === "(prefers-color-scheme: dark)" }),
    );
  });

  it("reserves a 180px loading box before any diagram has been measured", () => {
    renderPort.impl = () => new Promise<string>(() => {});
    render(<MermaidDiagram source={"graph TD; A-->B"} />);

    const placeholder = document.querySelector<HTMLElement>('[data-mermaid-diagram] [aria-busy="true"]');
    expect(placeholder).not.toBeNull();
    expect(placeholder?.style.minHeight).toBe("180px");
  });

  it("reserves the last measured height on remount while the diagram rerenders", async () => {
    installDiagramGeometry(704, 321);
    renderPort.impl = async () => '<svg role="graphics-document document"><text>hi</text></svg>';
    const source = "graph TD; A-->B";

    const first = render(<MermaidDiagram source={source} />);
    await waitFor(() => {
      expect(document.querySelector('[data-mermaid-diagram] [aria-hidden="true"]')).not.toBeNull();
    });
    first.unmount();

    renderPort.impl = () => new Promise<string>(() => {});
    render(<MermaidDiagram source={source} />);

    const placeholder = document.querySelector<HTMLElement>('[data-mermaid-diagram] [aria-busy="true"]');
    expect(placeholder).not.toBeNull();
    expect(placeholder?.style.minHeight).toBe("321px");
  });

  it("keys measurements by scheme and width bucket and clears them on reset", () => {
    noteMermaidSize("graph TD; A-->B\n", "dark", WIDTH_BUCKET, { height: 250 });

    // The trailing newline a fence carries is not part of the identity.
    expect(cachedMermaidSize("graph TD; A-->B", "dark", WIDTH_BUCKET)).toEqual({ height: 250 });
    expect(cachedMermaidSize("graph TD; A-->B", "light", WIDTH_BUCKET)).toBeUndefined();
    expect(cachedMermaidSize("graph TD; A-->B", "dark", WIDTH_BUCKET + 32)).toBeUndefined();

    resetMermaidRenderStateForTests();

    expect(cachedMermaidSize("graph TD; A-->B", "dark", WIDTH_BUCKET)).toBeUndefined();
  });

  it("bounds the cache so a long transcript cannot grow it without limit", () => {
    for (let index = 0; index < 257; index += 1) {
      noteMermaidSize(`graph TD; A-->B${index}`, "dark", WIDTH_BUCKET, { height: index });
    }

    expect(cachedMermaidSize("graph TD; A-->B0", "dark", WIDTH_BUCKET)).toBeUndefined();
    expect(cachedMermaidSize("graph TD; A-->B256", "dark", WIDTH_BUCKET)).toEqual({ height: 256 });
  });

  it("follows the settled diagram's width so a resize lands in a new cache bucket", async () => {
    // jsdom has no layout engine: the diagram's container reports the width
    // this case controls.
    let width = 704;
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.hasAttribute("data-mermaid-diagram")) return new DOMRect(0, 0, width, 300);
      if (this.querySelector(":scope > [data-mermaid-diagram]")) return new DOMRect(0, 0, width, 300);
      if (this.getAttribute("aria-hidden") === "true") return new DOMRect(0, 0, width, 300);
      return new DOMRect(0, 0, 0, 0);
    });
    const { observed, fire } = installRecordingResizeObserver();
    renderPort.impl = async () => '<svg role="graphics-document document"><text>hi</text></svg>';
    const source = "graph TD; A-->B";

    render(<MermaidDiagram source={source} />);
    const settledRoot = await waitFor(() => {
      const trigger = document.querySelector<HTMLElement>("button[data-mermaid-diagram]");
      expect(trigger).not.toBeNull();
      const root = trigger?.parentElement;
      if (!root || !observed.has(root)) throw new Error("the settled root is not observed");
      return root;
    });
    expect(settledRoot.isConnected).toBe(true);

    width = 1000;
    await fire(settledRoot);

    await waitFor(() => expect(cachedMermaidSize(source, "dark", 992)).toEqual({ height: 300 }));
  });

  it("reserves a measured height only in the reading column that measured it", async () => {
    // A fit-content user bubble gives its empty placeholder the bubble's
    // padding as a width, so the placeholder's own box is the same in every
    // layout. Only the column around it says how wide the diagram can lay out.
    let columnWidth = 992;
    const placeholderWidth = 32;
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.hasAttribute("data-reading-scroll-host")) return new DOMRect(0, 0, columnWidth, 800);
      if (this.hasAttribute("data-mermaid-diagram")) return new DOMRect(0, 0, placeholderWidth, 300);
      if (this.getAttribute("aria-hidden") === "true") return new DOMRect(0, 0, placeholderWidth, 300);
      return new DOMRect(0, 0, 0, 0);
    });
    renderPort.impl = async () => '<svg role="graphics-document document"><text>hi</text></svg>';
    const source = "graph TD; A-->B";
    const mount = () =>
      render(
        <div data-reading-scroll-host="">
          <MermaidDiagram source={source} />
        </div>,
      );

    const wide = mount();
    await waitFor(() => {
      expect(document.querySelector('[data-mermaid-diagram] [aria-hidden="true"]')).not.toBeNull();
    });
    wide.unmount();

    renderPort.impl = () => new Promise<string>(() => {});
    const sameColumn = mount();
    expect(pendingPlaceholderHeight()).toBe("300px");
    sameColumn.unmount();

    columnWidth = 400;
    mount();
    expect(pendingPlaceholderHeight()).toBe("180px");
  });

  it("follows a reading-column resize that leaves the pending placeholder's own box unchanged", async () => {
    // A fit-content user bubble gives the empty placeholder only its padding as
    // a width, so resizing the transcript changes the column the diagram will
    // lay out in without changing the box its root reports.
    let columnWidth = 992;
    const placeholderWidth = 32;
    const narrowColumn = 400;
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.hasAttribute("data-reading-scroll-host")) return new DOMRect(0, 0, columnWidth, 800);
      if (this.hasAttribute("data-mermaid-diagram")) return new DOMRect(0, 0, placeholderWidth, 300);
      if (this.getAttribute("aria-hidden") === "true") return new DOMRect(0, 0, placeholderWidth, 300);
      return new DOMRect(0, 0, 0, 0);
    });
    const { observed, fire } = installRecordingResizeObserver();
    // The render port stands in for the async render so the placeholder stays
    // pending across the resize.
    renderPort.impl = () => new Promise<string>(() => {});
    const source = "graph TD; bubble-->column";
    noteMermaidSize(source, "dark", widthBucketFor(narrowColumn), { height: 240 });

    render(
      <div data-reading-scroll-host="">
        <MermaidDiagram source={source} />
      </div>,
    );
    const columnHost = document.querySelector("[data-reading-scroll-host]");
    if (columnHost === null) throw new Error("the case did not mount a reading host");

    expect(pendingPlaceholderHeight()).toBe("180px");

    columnWidth = narrowColumn;
    const delivered = await fire(columnHost);

    expect(pendingPlaceholderHeight()).toBe("240px");
    expect(delivered).toBe(1);
    // One observed element: the column that supplies the cache key, never the
    // placeholder's own box as well.
    expect([...observed]).toEqual([columnHost]);
  });

  it("observes the diagram root when no reading column surrounds it", async () => {
    let rootWidth = 992;
    const narrowRoot = 700;
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.hasAttribute("data-mermaid-diagram")) return new DOMRect(0, 0, rootWidth, 300);
      if (this.getAttribute("aria-hidden") === "true") return new DOMRect(0, 0, rootWidth, 300);
      return new DOMRect(0, 0, 0, 0);
    });
    const { observed, fire } = installRecordingResizeObserver();
    renderPort.impl = () => new Promise<string>(() => {});
    const source = "graph TD; standalone-->root";
    noteMermaidSize(source, "dark", widthBucketFor(rootWidth), { height: 300 });
    noteMermaidSize(source, "dark", widthBucketFor(narrowRoot), { height: 210 });

    render(<MermaidDiagram source={source} />);
    const root = document.querySelector("[data-mermaid-diagram]");
    if (root === null) throw new Error("the case did not mount a diagram");

    expect(pendingPlaceholderHeight()).toBe("300px");
    expect([...observed]).toEqual([root]);

    rootWidth = narrowRoot;
    const delivered = await fire(root);

    expect(pendingPlaceholderHeight()).toBe("210px");
    expect(delivered).toBe(1);
  });

  it("keys the reservation by the capped reading column, not the scroll host", async () => {
    // The reading measure caps the column without resizing the scroller, so a
    // remount after switching Reading to Wide must not reuse Reading's height.
    const previousMeasure = document.body.dataset.transcriptMeasure;
    let diagramHeight = 300;
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.hasAttribute("data-reading-scroll-host")) return new DOMRect(0, 0, 1400, 800);
      if (this.hasAttribute("data-mermaid-diagram")) return new DOMRect(0, 0, 32, diagramHeight);
      if (this.getAttribute("aria-hidden") === "true") return new DOMRect(0, 0, 32, diagramHeight);
      return new DOMRect(0, 0, 0, 0);
    });
    const source = "graph TD; measure-->column";
    const mount = () =>
      render(
        <div data-reading-scroll-host="">
          <MermaidDiagram source={source} />
        </div>,
      );
    try {
      renderPort.impl = async () => '<svg role="graphics-document document"><text>hi</text></svg>';
      document.body.dataset.transcriptMeasure = "reading";
      const reading = mount();
      await waitFor(() => expect(document.querySelector('[data-mermaid-diagram] [aria-hidden="true"]')).not.toBeNull());
      reading.unmount();

      renderPort.impl = () => new Promise<string>(() => {});
      document.body.dataset.transcriptMeasure = "wide";
      const widePending = mount();
      // Reading's height belongs to the reading measure; Wide has nothing yet.
      expect(pendingPlaceholderHeight()).toBe("180px");
      await act(async () => {
        document.body.dataset.transcriptMeasure = "reading";
      });
      await waitFor(() => expect(pendingPlaceholderHeight()).toBe("300px"));
      await act(async () => {
        document.body.dataset.transcriptMeasure = "wide";
      });
      await waitFor(() => expect(pendingPlaceholderHeight()).toBe("180px"));
      widePending.unmount();

      diagramHeight = 220;
      renderPort.impl = async () => '<svg role="graphics-document document"><text>hi</text></svg>';
      const wide = mount();
      await waitFor(() => expect(document.querySelector('[data-mermaid-diagram] [aria-hidden="true"]')).not.toBeNull());
      wide.unmount();

      renderPort.impl = () => new Promise<string>(() => {});
      const wideAgain = mount();
      expect(pendingPlaceholderHeight()).toBe("220px");
      wideAgain.unmount();
      document.body.dataset.transcriptMeasure = "reading";
      const readingAgain = mount();
      expect(pendingPlaceholderHeight()).toBe("300px");
      readingAgain.unmount();
    } finally {
      if (previousMeasure === undefined) delete document.body.dataset.transcriptMeasure;
      else document.body.dataset.transcriptMeasure = previousMeasure;
    }
  });
});

describe("MermaidDiagram", () => {
  it("is exported from the widget barrel", () => {
    expect(FromBarrel).toBe(MermaidDiagram);
  });

  it("renders a real flowchart with its labels", async () => {
    render(<MermaidDiagram source={"graph TD; A[Start node]-->B{Decision label}"} />);
    await waitFor(() => expect(document.querySelector("[data-mermaid-diagram] svg")).not.toBeNull(), {
      timeout: 15000,
    });
    expect(screen.getByText("Start node")).toBeTruthy();
    expect(screen.getByText("Decision label")).toBeTruthy();
  }, 20000);

  it("falls back to the source with an error note on invalid mermaid", async () => {
    render(<MermaidDiagram source={"graph TD; A[unclosed"} />);
    await waitFor(() => expect(screen.getByText(/couldn't render this diagram/i)).toBeTruthy(), {
      timeout: 15000,
    });
    expect(screen.getByText(/graph TD/)).toBeTruthy();
  }, 20000);

  it("renders no anchor for an authored link label or click directive", async () => {
    render(
      <MermaidDiagram
        source={
          'graph TD; A["<a href=\'https://evil.example\'>click</a>"] --> B; click B href "https://evil.example/click";'
        }
      />,
    );
    await waitFor(() => expect(document.querySelector("[data-mermaid-diagram] svg")).not.toBeNull(), {
      timeout: 15000,
    });
    expect(document.querySelector("[data-mermaid-diagram] a")).toBeNull();
  }, 20000);

  it("times a wedged render out to the error fallback", async () => {
    renderPort.impl = () => new Promise<string>(() => {});
    render(<MermaidDiagram source={"graph TD; A-->B"} renderTimeoutMs={1} />);
    await waitFor(() => expect(screen.getByText(/couldn't render this diagram/i)).toBeTruthy(), { timeout: 15000 });
  }, 20000);

  it("hits the error fallback for an empty diagram", async () => {
    render(<MermaidDiagram source="" />);
    await waitFor(() => expect(screen.getByText(/couldn't render this diagram/i)).toBeTruthy(), { timeout: 15000 });
  }, 20000);

  // The viewer wiring, pinned without a real mermaid render: the render port
  // stands in for the settled SVG (the boundary the timeout case above also
  // swaps), so this stays fast. A rendered diagram is a focusable button and
  // clicking it opens the internal DiagramViewer.
  it("opens the fullscreen viewer when the rendered diagram is clicked", async () => {
    renderPort.impl = async () => '<svg role="graphics-document document"><text>hi</text></svg>';
    const user = userEvent.setup();
    render(<MermaidDiagram source={"graph TD; A-->B"} />);
    const trigger = await waitFor(() => {
      const button = document.querySelector<HTMLButtonElement>("button[data-mermaid-diagram]");
      expect(button).not.toBeNull();
      return button!;
    });
    // The trigger's only content is the (aria-hidden) SVG, so its name must
    // come from aria-label or a screen reader announces a bare "button".
    expect(screen.getByRole("button", { name: "Open diagram fullscreen" })).toBe(trigger);
    expect(trigger.querySelector('[aria-hidden="true"]')).not.toBeNull();
    await user.click(trigger);
    expect(screen.getByRole("dialog")).toBeTruthy();
  });
});
