import type { GlassScene, GlassSurfaceHandle } from "@glass-sdk/liquid-glass";
import { iPhoneHost } from "./iPhoneHost";

const reader = "[data-reading-scroll-host]";
const composer = '[data-iphone-composer="focused"] [data-prompt-card]';
const menus = '[role="menu"], [data-iphone-composer] [role="listbox"]';
const controls = [reader, composer, menus].join(", ");

function visible(element: HTMLElement) {
  return !element.closest("[hidden], [inert]") && element.getClientRects().length > 0;
}

function containsControl(nodes: NodeList): boolean {
  for (const node of nodes) {
    if (node instanceof Element && (node.matches(controls) || node.querySelector(controls) !== null)) {
      return true;
    }
  }
  return false;
}

export function isAppleTouchDevice(): boolean {
  // iPadOS desktop browsing identifies as a Mac, including in a Home Screen app.
  return (
    /iPhone|iPad|iPod/.test(navigator.userAgent) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1)
  );
}

// The scene samples only the current conversation; its controls may live in portals.
export function connectIPhoneGlass() {
  const browser = !iPhoneHost();
  if (browser && !isAppleTouchDevice()) return;
  const body = document.body;
  const contrast = matchMedia("(prefers-contrast: no-preference)");
  const reduce = matchMedia("(prefers-reduced-transparency: reduce)");
  const motion = matchMedia("(prefers-reduced-motion: reduce)");
  const colorScheme = matchMedia("(prefers-color-scheme: dark)");
  const browserBlur =
    browser && (CSS.supports("backdrop-filter", "blur(1px)") || CSS.supports("-webkit-backdrop-filter", "blur(1px)"));
  let sdk: typeof import("@glass-sdk/liquid-glass") | undefined;
  let loading = false;
  let closed = false;
  let source: HTMLElement | undefined;
  let scene: GlassScene | undefined;
  let failed = false;
  let themeDirty = true;
  let stopTelemetry: (() => void) | undefined;
  const handles = new Map<HTMLElement, GlassSurfaceHandle>();

  function clear() {
    stopTelemetry?.();
    stopTelemetry = undefined;
    for (const element of handles.keys()) delete element.dataset.iphoneGlassDrawn;
    handles.clear();
    scene?.destroy();
    scene = undefined;
    themeDirty = true;
  }

  function hasDisconnectedHandle(): boolean {
    for (const element of handles.keys()) {
      if (!element.isConnected) return true;
    }
    return false;
  }

  function relevantAttributeChange(change: MutationRecord): boolean {
    const { attributeName, target } = change;
    if (attributeName === "data-theme") {
      themeDirty = true;
      return true;
    }
    if (attributeName === "data-iphone-glass") return target === body;
    if (attributeName === "data-lg-fallback") {
      return target instanceof HTMLElement && handles.has(target);
    }
    if (attributeName === "data-iphone-composer") {
      if (!(target instanceof Element)) return false;
      for (const element of handles.keys()) {
        if (target.contains(element)) return true;
      }
      return target.querySelector("[data-prompt-card]") !== null;
    }
    if (attributeName === "hidden" || attributeName === "inert") {
      if (!(target instanceof Element)) return false;
      if (source && target.contains(source)) return true;
      for (const element of handles.keys()) {
        if (target.contains(element)) return true;
      }
      // Hidden/inert churn inside the sampled transcript cannot hide the scene root or its controls.
      if (source?.contains(target)) return false;
      return target.matches(controls) || target.querySelector(controls) !== null;
    }
    return false;
  }

  function reconcile() {
    if (closed) return;
    const transparent = contrast.matches && !reduce.matches;
    if (browser) {
      const material = browserBlur && transparent ? "regular" : "opaque";
      if (body.dataset.iphoneGlass !== material) body.dataset.iphoneGlass = material;
    }
    if (document.visibilityState === "hidden") {
      clear();
      source = undefined;
      return;
    }
    const allowed = body.dataset.iphoneGlass === "regular" && transparent && !motion.matches;
    const card = allowed ? [...body.querySelectorAll<HTMLElement>(composer)].find(visible) : undefined;
    const pane = card?.closest("[data-pane-scaffold-root]");
    const root = pane?.querySelector<HTMLElement>(reader) ?? undefined;
    if (root !== source) {
      clear();
      source = root;
      failed = false;
    }
    if (!card || !root || failed) return;
    if (!sdk) {
      if (!loading) {
        loading = true;
        void import("@glass-sdk/liquid-glass").then(
          (module) => {
            sdk = module;
            reconcile();
          },
          () => {
            loading = false;
            failed = true;
          },
        );
      }
      return;
    }
    if (scene?.error) {
      failed = true;
      clear();
      return;
    }
    try {
      if (!scene || themeDirty) {
        themeDirty = false;
        const appearance = getComputedStyle(root).colorScheme === "dark" ? "dark" : "light";
        if (!scene) {
          scene = sdk.createGlassScene({ root, material: "regular", appearance });
        } else if (scene.appearance !== appearance) {
          scene.configure({ appearance });
        }
      }
      const panels = new Set([card]);
      for (const menu of body.querySelectorAll<HTMLElement>(menus)) {
        const triggerId = menu.getAttribute("aria-labelledby");
        const owner = triggerId ? document.getElementById(triggerId) : menu;
        if (pane?.contains(owner) && visible(menu)) panels.add(menu);
      }
      for (const [element, handle] of handles) {
        if (panels.has(element)) continue;
        delete element.dataset.iphoneGlassDrawn;
        handle.remove();
        handles.delete(element);
      }
      let added = false;
      for (const element of panels) {
        if (handles.has(element)) continue;
        handles.set(element, scene.addSurface(element, { floating: element !== card }));
        added = true;
      }
      if (added) {
        // Keep this surface's CSS fill until the worker draws with it attached.
        // The public counter is sampled only during the handoff.
        stopTelemetry?.();
        const active = scene;
        const counter = sdk.TelemetryCounter.workerGlass;
        active.telemetry.setEnabled(true);
        stopTelemetry = active.telemetry.subscribe(({ counters }) => {
          if (active !== scene || active.error || !counters[counter]?.count) return;
          for (const element of handles.keys()) element.dataset.iphoneGlassDrawn = "";
          stopTelemetry?.();
          stopTelemetry = undefined;
          active.telemetry.setEnabled(false);
        });
      }
    } catch {
      failed = true;
      clear();
    }
  }

  function handleColorSchemeChange() {
    themeDirty = true;
    reconcile();
  }

  const observer = new MutationObserver((changes) => {
    if (document.visibilityState === "hidden") return;
    let needsReconcile = (source !== undefined && !source.isConnected) || hasDisconnectedHandle();
    for (const change of changes) {
      if (change.type === "attributes") {
        // Scan every record in the batch so an earlier attribute change never skips data-theme.
        if (relevantAttributeChange(change)) needsReconcile = true;
        continue;
      }
      if (needsReconcile) continue;
      // Streaming and virtual row turnover are the SDK's responsibility.
      if (source?.contains(change.target)) continue;
      if (containsControl(change.addedNodes) || containsControl(change.removedNodes)) {
        needsReconcile = true;
      }
    }
    if (needsReconcile) reconcile();
  });
  observer.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
  observer.observe(body, {
    subtree: true,
    childList: true,
    attributes: true,
    attributeFilter: ["data-iphone-glass", "data-iphone-composer", "data-lg-fallback", "hidden", "inert"],
  });
  contrast.addEventListener("change", reconcile);
  reduce.addEventListener("change", reconcile);
  motion.addEventListener("change", reconcile);
  colorScheme.addEventListener("change", handleColorSchemeChange);
  function handleVisibilityChange() {
    if (document.visibilityState === "visible") {
      failed = false;
      reconcile();
      return;
    }
    if (document.visibilityState === "hidden") reconcile();
  }
  document.addEventListener("visibilitychange", handleVisibilityChange);
  reconcile();
  return () => {
    closed = true;
    observer.disconnect();
    contrast.removeEventListener("change", reconcile);
    reduce.removeEventListener("change", reconcile);
    motion.removeEventListener("change", reconcile);
    colorScheme.removeEventListener("change", handleColorSchemeChange);
    document.removeEventListener("visibilitychange", handleVisibilityChange);
    clear();
    if (browser) delete body.dataset.iphoneGlass;
  };
}
