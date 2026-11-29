import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { MermaidDiagram as FromBarrel } from "..";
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

describe("MermaidDiagram size reservation", () => {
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
    // jsdom has no layout engine and no ResizeObserver: the diagram's container
    // reports the width this case controls, and the observer is a stand-in the
    // case fires itself.
    let width = 704;
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.hasAttribute("data-mermaid-diagram")) return new DOMRect(0, 0, width, 300);
      if (this.querySelector(":scope > [data-mermaid-diagram]")) return new DOMRect(0, 0, width, 300);
      if (this.getAttribute("aria-hidden") === "true") return new DOMRect(0, 0, width, 300);
      return new DOMRect(0, 0, 0, 0);
    });
    const observed = new Set<Element>();
    const callbacks = new Set<ResizeObserverCallback>();
    class RecordingResizeObserver implements ResizeObserver {
      constructor(readonly callback: ResizeObserverCallback) {
        callbacks.add(callback);
      }
      observe(target: Element) {
        observed.add(target);
      }
      unobserve(target: Element) {
        observed.delete(target);
      }
      disconnect() {
        callbacks.delete(this.callback);
      }
    }
    vi.stubGlobal("ResizeObserver", RecordingResizeObserver);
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
    await act(async () => {
      for (const callback of callbacks) callback([], {} as ResizeObserver);
    });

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
    const placeholderHeight = () =>
      document.querySelector<HTMLElement>('[data-mermaid-diagram] [aria-busy="true"]')?.style.minHeight;

    const wide = mount();
    await waitFor(() => {
      expect(document.querySelector('[data-mermaid-diagram] [aria-hidden="true"]')).not.toBeNull();
    });
    wide.unmount();

    renderPort.impl = () => new Promise<string>(() => {});
    const sameColumn = mount();
    expect(placeholderHeight()).toBe("300px");
    sameColumn.unmount();

    columnWidth = 400;
    mount();
    expect(placeholderHeight()).toBe("180px");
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
    const placeholderHeight = () =>
      document.querySelector<HTMLElement>('[data-mermaid-diagram] [aria-busy="true"]')?.style.minHeight;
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
      expect(placeholderHeight()).toBe("180px");
      await act(async () => {
        document.body.dataset.transcriptMeasure = "reading";
      });
      await waitFor(() => expect(placeholderHeight()).toBe("300px"));
      await act(async () => {
        document.body.dataset.transcriptMeasure = "wide";
      });
      await waitFor(() => expect(placeholderHeight()).toBe("180px"));
      widePending.unmount();

      diagramHeight = 220;
      renderPort.impl = async () => '<svg role="graphics-document document"><text>hi</text></svg>';
      const wide = mount();
      await waitFor(() => expect(document.querySelector('[data-mermaid-diagram] [aria-hidden="true"]')).not.toBeNull());
      wide.unmount();

      renderPort.impl = () => new Promise<string>(() => {});
      const wideAgain = mount();
      expect(placeholderHeight()).toBe("220px");
      wideAgain.unmount();
      document.body.dataset.transcriptMeasure = "reading";
      const readingAgain = mount();
      expect(placeholderHeight()).toBe("300px");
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
