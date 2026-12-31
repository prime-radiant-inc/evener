import { afterEach, expect, test, vi } from "vitest";
import { connectIPhoneGlass } from "./iPhoneGlass";

const create = vi.hoisted(() => vi.fn());
vi.mock("@glass-sdk/liquid-glass", () => ({
  createGlassScene: create,
  TelemetryCounter: { workerGlass: "worker.glass" },
}));

afterEach(() => {
  document.body.replaceChildren();
  delete document.body.dataset.iphoneGlass;
  delete document.documentElement.dataset.theme;
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

test.each([
  { userAgent: "iPhone", platform: "iPhone", points: 5, glass: true },
  { userAgent: "Macintosh", platform: "MacIntel", points: 5, glass: true },
  { userAgent: "Macintosh", platform: "MacIntel", points: 0, glass: false },
  { userAgent: "Android", platform: "Linux", points: 5, glass: false },
])("browser material on $platform with $points touch points follows its accessibility settings", (device) => {
  vi.stubGlobal("navigator", { userAgent: device.userAgent, platform: device.platform, maxTouchPoints: device.points });
  vi.stubGlobal("CSS", { supports: () => true });
  const contrast = Object.assign(new EventTarget(), { matches: true });
  const reduce = Object.assign(new EventTarget(), { matches: false });
  vi.stubGlobal("matchMedia", (query: string) => (query.includes("contrast") ? contrast : reduce));
  const stop = connectIPhoneGlass();
  try {
    expect(document.body.dataset.iphoneGlass).toBe(device.glass ? "regular" : undefined);
    reduce.matches = true;
    reduce.dispatchEvent(new Event("change"));
    expect(document.body.dataset.iphoneGlass).toBe(device.glass ? "opaque" : undefined);
    reduce.matches = false;
    reduce.dispatchEvent(new Event("change"));
    expect(document.body.dataset.iphoneGlass).toBe(device.glass ? "regular" : undefined);
  } finally {
    stop?.();
  }
  expect(document.body.dataset.iphoneGlass).toBeUndefined();
});

test("only the active session owns the worker and its inline and portaled surfaces", async () => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  vi.stubGlobal("ReactNativeWebView", { postMessage: vi.fn() });
  const contrast = Object.assign(new EventTarget(), { matches: true });
  const motion = Object.assign(new EventTarget(), { matches: false });
  vi.stubGlobal("matchMedia", (query: string) =>
    query.includes("contrast") ? contrast : query.includes("motion") ? motion : new EventTarget(),
  );
  vi.spyOn(HTMLElement.prototype, "getClientRects").mockImplementation(function (this: HTMLElement) {
    return [this.getBoundingClientRect()] as unknown as DOMRectList;
  });
  const surfaces = new Set<Element>();
  let report: (() => void) | undefined;
  const worker = {
    error: null as string | null,
    appearance: "light",
    configure: vi.fn((patch: { appearance?: string }) => {
      if (patch.appearance) worker.appearance = patch.appearance;
    }),
    telemetry: {
      setEnabled: vi.fn(),
      subscribe(listener: (sample: unknown) => void) {
        report = () => listener({ counters: { "worker.glass": { count: 1 } } });
        return () => {
          report = undefined;
        };
      },
    },
    addSurface(element: HTMLElement) {
      surfaces.add(element);
      return { remove: () => surfaces.delete(element) };
    },
    destroy: vi.fn(() => {
      for (const element of surfaces) element.removeAttribute("data-lg-fallback");
      surfaces.clear();
    }),
  };
  create.mockImplementation(() => {
    worker.error = null;
    return worker;
  });
  const pane = document.createElement("div");
  pane.dataset.paneScaffoldRoot = "";
  const reader = document.createElement("section");
  reader.dataset.readingScrollHost = "";
  const form = document.createElement("form");
  form.dataset.iphoneComposer = "focused";
  const card = document.createElement("div");
  card.dataset.promptCard = "";
  card.id = "glass-test-trigger";
  form.append(card);
  pane.append(reader, form);
  document.body.append(pane);
  const stop = connectIPhoneGlass();
  try {
    expect(create).not.toHaveBeenCalled();
    document.body.dataset.iphoneGlass = "regular";
    await vi.waitFor(() => expect(surfaces.has(card)).toBe(true));
    expect(create.mock.calls[0]?.[0].root).toBe(reader);
    expect(card.hasAttribute("data-iphone-glass-drawn")).toBe(false);
    report?.();
    expect(card.hasAttribute("data-iphone-glass-drawn")).toBe(true);

    const menu = document.createElement("ul");
    menu.setAttribute("role", "menu");
    menu.setAttribute("aria-labelledby", card.id);
    const unrelated = document.createElement("ul");
    unrelated.setAttribute("role", "menu");
    const completion = document.createElement("div");
    completion.setAttribute("role", "listbox");
    card.append(completion);
    document.body.append(menu, unrelated);
    await Promise.resolve();
    expect(surfaces).toEqual(new Set([card, menu, completion]));
    expect(create).toHaveBeenCalledTimes(1);
    expect(menu.hasAttribute("data-iphone-glass-drawn")).toBe(false);
    report?.();
    expect(menu.hasAttribute("data-iphone-glass-drawn")).toBe(true);
    menu.remove();
    completion.remove();
    await Promise.resolve();
    expect(surfaces).toEqual(new Set([card]));
    expect(menu.hasAttribute("data-iphone-glass-drawn")).toBe(false);

    reader.style.colorScheme = "dark";
    document.documentElement.dataset.theme = "dark";
    await Promise.resolve();
    expect(worker.configure).toHaveBeenCalledWith({ appearance: "dark" });

    worker.configure.mockClear();
    form.dataset.iphoneComposer = "idle";
    form.dataset.iphoneComposer = "focused";
    reader.style.colorScheme = "light";
    document.documentElement.dataset.theme = "light";
    await Promise.resolve();
    expect(worker.configure).toHaveBeenCalledWith({ appearance: "light" });
    reader.style.colorScheme = "dark";
    document.documentElement.dataset.theme = "dark";
    await Promise.resolve();
    expect(worker.configure).toHaveBeenCalledWith({ appearance: "dark" });
    worker.error = "worker unavailable";
    card.setAttribute("data-lg-fallback", "");
    await Promise.resolve();
    await Promise.resolve();
    expect(card.hasAttribute("data-iphone-glass-drawn")).toBe(false);
    expect(create).toHaveBeenCalledTimes(1);
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    document.dispatchEvent(new Event("visibilitychange"));
    expect(create).toHaveBeenCalledTimes(1);
    visibility.mockReturnValue("visible");
    document.dispatchEvent(new Event("visibilitychange"));
    expect(create).toHaveBeenCalledTimes(2);
    report?.();
    expect(card.hasAttribute("data-iphone-glass-drawn")).toBe(true);
    const otherReader = reader.cloneNode() as HTMLElement;
    reader.replaceWith(otherReader);
    await Promise.resolve();
    expect(create.mock.lastCall?.[0].root).toBe(otherReader);
    expect(create).toHaveBeenCalledTimes(3);
    contrast.matches = false;
    contrast.dispatchEvent(new Event("change"));
    expect(surfaces.size).toBe(0);
    motion.matches = true;
    contrast.matches = true;
    contrast.dispatchEvent(new Event("change"));
    expect(surfaces.size).toBe(0);
    motion.matches = false;
    motion.dispatchEvent(new Event("change"));
    expect(surfaces.has(card)).toBe(true);
  } finally {
    stop?.();
  }
  expect(report).toBeUndefined();
});

test("visibility hides tear down the active scene and unrelated mutations avoid style and DOM churn", async () => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  vi.stubGlobal("ReactNativeWebView", { postMessage: vi.fn() });
  const contrast = Object.assign(new EventTarget(), { matches: true });
  const motion = Object.assign(new EventTarget(), { matches: false });
  const colorScheme = Object.assign(new EventTarget(), { matches: false });
  vi.stubGlobal("matchMedia", (query: string) =>
    query.includes("contrast")
      ? contrast
      : query.includes("motion")
        ? motion
        : query.includes("color-scheme")
          ? colorScheme
          : new EventTarget(),
  );
  vi.spyOn(HTMLElement.prototype, "getClientRects").mockImplementation(function (this: HTMLElement) {
    return [this.getBoundingClientRect()] as unknown as DOMRectList;
  });
  const surfaces = new Set<Element>();
  let report: (() => void) | undefined;
  const worker = {
    error: null as string | null,
    appearance: "light",
    configure: vi.fn((opts: { appearance: string }) => {
      worker.appearance = opts.appearance;
    }),
    telemetry: {
      setEnabled: vi.fn(),
      subscribe(listener: (sample: unknown) => void) {
        report = () => listener({ counters: { "worker.glass": { count: 1 } } });
        return () => {
          report = undefined;
        };
      },
    },
    addSurface(element: HTMLElement) {
      surfaces.add(element);
      return { remove: () => surfaces.delete(element) };
    },
    destroy: vi.fn(() => {
      surfaces.clear();
    }),
  };
  create.mockClear();
  create.mockImplementation(() => {
    worker.error = null;
    worker.appearance = "light";
    return worker;
  });

  const pane = document.createElement("div");
  pane.dataset.paneScaffoldRoot = "";
  const reader = document.createElement("section");
  reader.dataset.readingScrollHost = "";
  const transcriptRow = document.createElement("div");
  reader.append(transcriptRow);
  const unrelatedPanel = document.createElement("aside");
  const form = document.createElement("form");
  form.dataset.iphoneComposer = "focused";
  const card = document.createElement("div");
  card.dataset.promptCard = "";
  card.id = "glass-churn-trigger";
  form.append(card);
  pane.append(reader, form);
  document.body.append(pane, unrelatedPanel);
  document.body.dataset.iphoneGlass = "regular";

  const computedStyleSpy = vi.spyOn(window, "getComputedStyle");
  const querySpy = vi.spyOn(document.body, "querySelectorAll");
  const stop = connectIPhoneGlass();
  try {
    await vi.waitFor(() => expect(surfaces.has(card)).toBe(true));
    report?.();
    expect(card.hasAttribute("data-iphone-glass-drawn")).toBe(true);

    computedStyleSpy.mockClear();
    querySpy.mockClear();
    transcriptRow.setAttribute("hidden", "");
    transcriptRow.removeAttribute("hidden");
    unrelatedPanel.setAttribute("inert", "");
    unrelatedPanel.removeAttribute("inert");
    await Promise.resolve();
    expect(computedStyleSpy).not.toHaveBeenCalled();
    expect(querySpy).not.toHaveBeenCalled();

    const menu = document.createElement("ul");
    menu.setAttribute("role", "menu");
    menu.setAttribute("aria-labelledby", card.id);
    document.body.append(menu);
    await Promise.resolve();
    expect(surfaces.has(menu)).toBe(true);
    expect(computedStyleSpy).not.toHaveBeenCalled();
    menu.remove();
    await Promise.resolve();

    reader.style.colorScheme = "dark";
    colorScheme.matches = true;
    colorScheme.dispatchEvent(new Event("change"));
    expect(computedStyleSpy).toHaveBeenCalledTimes(1);
    expect(worker.configure).toHaveBeenCalledWith({ appearance: "dark" });

    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    document.dispatchEvent(new Event("visibilitychange"));
    expect(worker.destroy).toHaveBeenCalledTimes(1);
    expect(card.hasAttribute("data-iphone-glass-drawn")).toBe(false);

    querySpy.mockClear();
    const hiddenMenu = document.createElement("ul");
    hiddenMenu.setAttribute("role", "menu");
    hiddenMenu.setAttribute("aria-labelledby", card.id);
    document.body.append(hiddenMenu);
    await Promise.resolve();
    expect(querySpy).not.toHaveBeenCalled();
    expect(create).toHaveBeenCalledTimes(1);

    visibility.mockReturnValue("visible");
    document.dispatchEvent(new Event("visibilitychange"));
    expect(create).toHaveBeenCalledTimes(2);
    expect(surfaces).toEqual(new Set([card, hiddenMenu]));
  } finally {
    stop?.();
  }
});
