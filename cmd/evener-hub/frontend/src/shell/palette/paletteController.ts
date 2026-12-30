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

export interface PaletteState {
  open: boolean;
  query: string;
  // True when opened from a Search trigger (mobile/Duo/native magnifier or
  // mobile-stack Board Search): keeps slash paths and bare "?" as literal
  // search queries unless a registered command prefix matches, prioritizes
  // in-session matches on Enter, and offers a Find in session handoff when
  // older history or Find-only loaded matches exist.
  searchFirst: boolean;
  dismissNavigation?: () => void;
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

function focusPaletteTrigger(trigger: EventTarget | null | undefined): void {
  if (
    trigger !== null &&
    typeof trigger === "object" &&
    "focus" in trigger &&
    typeof trigger.focus === "function" &&
    "ownerDocument" in trigger
  ) {
    const element = trigger as HTMLElement;
    if (element.ownerDocument.activeElement !== element) {
      element.focus({ preventScroll: true });
    }
  }
}

export function openPalette(initialQuery = "", dismissNavigation?: () => void): void {
  paletteStore.setState((s) => ({
    open: true,
    query: initialQuery,
    searchFirst: false,
    dismissNavigation,
    openSeq: s.openSeq + 1,
  }));
  if (buildPaletteContext().sessionRef !== null) void useCommandCatalog.getState().refresh();
}

export function openSearchPalette(initialQuery = "", dismissNavigation?: () => void): void {
  paletteStore.setState((s) => ({
    open: true,
    query: initialQuery,
    searchFirst: true,
    dismissNavigation,
    openSeq: s.openSeq + 1,
  }));
  if (buildPaletteContext().sessionRef !== null) void useCommandCatalog.getState().refresh();
}

/** Focus the clicked trigger with preventScroll before opening the palette so
 * FocusScope restores focus to that trigger on dismissal even in browsers
 * (such as Safari) that do not focus a button on tap or click. */
export function openPaletteFromTrigger(trigger: EventTarget | null | undefined, initialQuery = ""): void {
  focusPaletteTrigger(trigger);
  openPalette(initialQuery);
}

export function openSearchPaletteFromTrigger(
  trigger: EventTarget | null | undefined,
  initialQuery = "",
  dismissNavigation?: () => void,
): void {
  focusPaletteTrigger(trigger);
  openSearchPalette(initialQuery, dismissNavigation);
}

export function closePalette(): void {
  paletteStore.setState({ open: false, query: "", searchFirst: false, dismissNavigation: undefined });
}

export function usePaletteStore<T>(selector: (state: PaletteState) => T): T {
  return useStore(paletteStore, selector);
}
