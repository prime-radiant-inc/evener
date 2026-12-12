// The app's one disclosure store: the package's framework-free factory bound
// to zustand's useStore for the reactive read. A disclosure's expansion lives
// here rather than in component-local useState so it survives the remount
// that VirtualList (off-window transcript rows) and dockview (a layout change
// unmounting the pane tree) inflict (yt2q). Tests that need a clean slate call
// resetDisclosureStoreForTests; Vitest file isolation keeps this instance from
// crossing files.
import {
  createDisclosureStore,
  type DisclosureReadOptions,
  type DisclosureState,
  isDisclosureOpenIn,
} from "@evener/appwire-client";
import { createContext, useContext, useLayoutEffect } from "react";
import { useStore } from "zustand";
import { keepRecentEntries, parseStorageJSON, readStorageRaw, writeStorageJSON } from "../../stores/localStoragePort";

const store = createDisclosureStore();

/** Only a view that promises reload retention opts in. The namespace includes
 * its owning public ref and category; unrelated transcript disclosures remain
 * page-lifetime choices. This binding persists booleans, not domain data. */
export const DisclosurePersistenceContext = createContext<string | null>(null);
export const DISCLOSURE_STORAGE_KEY = "evener.disclosure.v1";
export const DISCLOSURE_STORAGE_LIMIT = 2000;

let savedRaw: string | null = null;
let savedChoices = new Map<string, boolean>();

function readChoices(): ReadonlyMap<string, boolean> {
  // The raw string is the memo: re-read on every render, re-parsed only when
  // the stored text actually changed.
  const raw = readStorageRaw(DISCLOSURE_STORAGE_KEY);
  if (raw !== savedRaw) {
    savedRaw = raw;
    savedChoices = new Map();
    const parsed: unknown = parseStorageJSON(raw);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      for (const [key, value] of keepRecentEntries(Object.entries(parsed), DISCLOSURE_STORAGE_LIMIT))
        if (typeof value === "boolean") savedChoices.set(key, value);
    }
  }
  return savedChoices;
}

function saveChoice(key: string, choice: boolean | undefined): void {
  const choices = new Map(readChoices());
  choices.delete(key);
  if (choice !== undefined) choices.set(key, choice);
  writeStorageJSON(
    DISCLOSURE_STORAGE_KEY,
    Object.fromEntries(keepRecentEntries([...choices], DISCLOSURE_STORAGE_LIMIT)),
  );
}

function useDisclosurePersistence(id: string): void {
  const scope = useContext(DisclosurePersistenceContext);
  useLayoutEffect(() => {
    if (scope === null) return;
    const key = JSON.stringify([scope, id]);
    try {
      const saved = readChoices().get(key);
      if (!store.getState().open.has(id) && saved !== undefined) store.setOpen(id, saved);
    } catch {
      // Storage is optional; the existing in-memory owner stays usable.
    }
    return store.subscribe((state, previous) => {
      const choice = state.open.get(id)?.open;
      if (choice === previous.open.get(id)?.open) return;
      try {
        saveChoice(key, choice);
      } catch {
        // Failed persistence must not undo the reader's live choice.
      }
    });
  }, [id, scope]);
}

/** Reactive: re-renders the caller when this id's open state changes. This IS
 * a custom hook (it rides zustand's useStore, exactly as useSubagentRows does);
 * it is only ever called at the top of a component's render (Disclosure). Its
 * name follows the boolean-predicate shape the interface specifies rather than
 * a use- prefix, so biome's hook-name heuristic can't recognize it as a hook. */
export function isDisclosureOpen(id: string, fallback: boolean, options?: DisclosureReadOptions): boolean {
  // biome-ignore lint/correctness/useHookAtTopLevel: this predicate is a custom hook, as explained below
  useDisclosurePersistence(id);
  // biome-ignore lint/correctness/useHookAtTopLevel: custom hook wrapping useDisclosureSnapshot; called unconditionally at the top of Disclosure's render, only the non-use- name defeats the heuristic
  return useDisclosureSnapshot((s) => isDisclosureOpenIn(s, id, fallback, options));
}

export function useDisclosureSnapshot<T>(selector: (state: DisclosureState) => T): T {
  return useStore(store, selector);
}
export const setDisclosureOpen = store.setOpen;
/** Non-reactive read, for a caller outside a render (a find landing). */
export const isDisclosureOpenNow = store.isOpen;
/** Whether the reader's own choice has this id open, ignoring any baseline (a
 * closed row stays closed to this even under expand-all). Non-reactive, for a
 * caller outside a render. */
export function isDisclosureOpenExplicitly(id: string): boolean {
  return isDisclosureOpenIn(store.getState(), id, false, { ignoreBaseline: true });
}
export const toggleDisclosure = store.toggle;
export const beginDisclosureBaseline = store.beginBaseline;
export const disclosureDefault = store.defaultFor;

/**
 * Move the reader's explicit choice for one disclosure id to another. A row
 * that settles into a recorded item, or a coalesced group whose leader changes
 * when older members prepend into it, keeps the expansion the reader chose.
 * A choice already recorded on the destination is newer and wins.
 */
export function migrateDisclosureChoice(from: string, to: string): void {
  if (from === to) return;
  store.setState((state) => {
    const choice = state.open.get(from);
    if (choice === undefined) return state;
    const open = new Map(state.open);
    open.delete(from);
    if (!open.has(to)) open.set(to, { open: choice.open, revision: state.revision + 1 });
    return { open, revision: state.revision + 1 };
  });
}

export function resetDisclosureStoreForTests(): void {
  store.setState(store.getInitialState());
  savedRaw = null;
  savedChoices = new Map();
}
