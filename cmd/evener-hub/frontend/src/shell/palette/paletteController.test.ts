// @vitest-environment node
import { beforeEach, expect, test, vi } from "vitest";
import {
  closePalette,
  openPalette,
  openPaletteFromTrigger,
  openSearchPalette,
  openSearchPaletteFromTrigger,
  paletteStore,
} from "./paletteController";

beforeEach(() => {
  paletteStore.setState({ open: false, query: "", searchFirst: false });
});

test("openPalette opens the palette with an empty query by default", () => {
  openPalette();
  expect(paletteStore.getState().open).toBe(true);
  expect(paletteStore.getState().query).toBe("");
});

test("openPalette seeds the initial query (the leading-slash composer entry)", () => {
  openPalette("/");
  expect(paletteStore.getState().open).toBe(true);
  expect(paletteStore.getState().query).toBe("/");
});

test("closePalette closes the palette", () => {
  openPalette("/model");
  closePalette();
  expect(paletteStore.getState().open).toBe(false);
});

test("re-opening with no argument reseeds the query to empty", () => {
  openPalette("/model");
  closePalette();
  openPalette();
  expect(paletteStore.getState().query).toBe("");
});

test("openPaletteFromTrigger and openSearchPaletteFromTrigger focus an unfocused trigger with preventScroll before opening", () => {
  const focus = vi.fn();
  const trigger = { focus, ownerDocument: { activeElement: null } };
  openPaletteFromTrigger(trigger as unknown as HTMLElement);
  expect(focus).toHaveBeenCalledWith({ preventScroll: true });
  expect(paletteStore.getState()).toMatchObject({ open: true, query: "", searchFirst: false });

  focus.mockClear();
  openSearchPaletteFromTrigger(trigger as unknown as HTMLElement);
  expect(focus).toHaveBeenCalledWith({ preventScroll: true });
  expect(paletteStore.getState()).toMatchObject({ open: true, query: "", searchFirst: true });

  focus.mockClear();
  const activeTrigger = { focus, ownerDocument: { activeElement: null as unknown } };
  activeTrigger.ownerDocument.activeElement = activeTrigger;
  openSearchPaletteFromTrigger(activeTrigger as unknown as HTMLElement);
  expect(focus).not.toHaveBeenCalled();

  openSearchPalette("needle");
  expect(paletteStore.getState()).toMatchObject({ open: true, query: "needle", searchFirst: true });
  closePalette();
  expect(paletteStore.getState()).toMatchObject({ open: false, query: "", searchFirst: false });
});
