import type { ThreadCapabilities } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { manifest as navigationManifest } from "@evener/appwire-client/testing/navigation";
import { navigationStore } from "../../../stores/navigation/store";

export const NO_CAPABILITIES: ThreadCapabilities = {
  send: false,
  steer: false,
  interrupt: false,
  compact: false,
  clear: false,
  forkFromTurn: false,
  shutdown: false,
  changeModel: false,
  changeVisionModel: false,
  queue: false,
  goal: false,
  sharedNotes: false,
  rename: false,
};

// A location the navigation store has already fetched: the only source that
// can prove a nested session's top-level owner.
export function seedLocation(ref: string, topLevelRef: string) {
  const key = { kind: "location", ref } as const;
  const resources = new Map(navigationStore.getState().resources);
  resources.set(keyID(key), {
    key,
    data: {
      generation_id: "generation_test",
      revision: 1,
      ref,
      top_level_ref: topLevelRef,
      top_level: ref === topLevelRef,
    },
    loadedRevision: 1,
    targetRevision: null,
    forceToken: 0,
    etag: "etag",
    loading: false,
    stale: false,
    error: null,
    generationID: "generation_test",
  });
  navigationStore.setState({ resources });
}

// The hosts this client's hub lists among its navigation sources, by ID: the
// only foreign sources a transcript ref can open from here.
export function seedSources(ids: string[]): void {
  const sources = ids.map((id) => ({ id, label: id, kind: id === "local" ? "local" : "ssh", online: true }));
  navigationStore.setState({
    manifest: {
      key: { kind: "manifest" },
      data: navigationManifest({ sources }),
      loadedRevision: 1,
      targetRevision: 1,
      forceToken: 0,
      etag: '"manifest"',
      loading: false,
      stale: false,
      error: null,
      generationID: "test-generation",
    },
  });
}

// The text on either side of an inline element within its parent, walked
// over ALL siblings. ToolRow's tail glue renders a line's final word as its
// own text node (splitTrailingWord inside the TailUnit), so an assertion
// like "the control sits between the anchor prefix and the meta" spans the
// whole run of text around the control, never one sibling node.
export function textAround(el: Element): [before: string, after: string] {
  let before = "";
  for (let node = el.previousSibling; node; node = node.previousSibling) before = (node.textContent ?? "") + before;
  let after = "";
  for (let node = el.nextSibling; node; node = node.nextSibling) after += node.textContent ?? "";
  return [before, after];
}
