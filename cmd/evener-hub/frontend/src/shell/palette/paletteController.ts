// The command palette's global opener: a vanilla store the mounted
// <CommandPalette/> subscribes to, plus the two functions the whole app wires
// to (AppShell's ⌘K/Ctrl-K + [data-search-trigger] listeners, Composer's
// leading-"/"-on-empty hook). openPalette seeds the input the same way the
// legacy openWith did (search.js:164-169) - "render immediately, pre-seeded".
//
// T1 ships this singleton and an empty overlay (CommandPalette.tsx); T3 fills
// the overlay body (search + the 22-command registry) reading the same store.
import { useStore } from "zustand";
import { createStore } from "zustand/vanilla";
import { useCommandCatalog } from "../../stores/commandCatalog";
import { buildPaletteContext } from "./paletteContext";

export interface OpenPaletteOptions {
  /** Opened from a touch Search magnifier: prefer transcript/search matches
   * over exact commands on plain-text Enter, and keep unmatched slash-prefixed
   * queries (such as "/home", "/bin", or "/tmp/build.log") in literal search
   * instead of forwarding to the focused session as a raw message. */
  searchFirst?: boolean;
}

export interface PaletteState {
  open: boolean;
  query: string;
  searchFirst: boolean;
  // Bumped on every openPalette call. The overlay keys its body on this so
  // EVERY open (even one issued while already open) remounts the body fresh,
  // which is how the atomic "reset state on open" contract (§2.1,
  // search.js:150-161) is met - a fresh mount seeds its state from `query`
  // and starts with a cleared error strip / active row.
  openSeq: number;
}

export const paletteStore = createStore<PaletteState>(() => ({
  open: false,
  query: "",
  searchFirst: false,
  openSeq: 0,
}));

export function openPalette(initialQuery = "", opts?: OpenPaletteOptions): void {
  paletteStore.setState((s) => ({
    open: true,
    query: initialQuery,
    searchFirst: opts?.searchFirst === true,
    openSeq: s.openSeq + 1,
  }));
  if (buildPaletteContext().sessionRef !== null) void useCommandCatalog.getState().refresh();
}

export function openSearchPalette(): void {
  openPalette("", { searchFirst: true });
}

export function closePalette(): void {
  paletteStore.setState({ open: false, query: "", searchFirst: false });
}

export function usePaletteStore<T>(selector: (state: PaletteState) => T): T {
  return useStore(paletteStore, selector);
}
