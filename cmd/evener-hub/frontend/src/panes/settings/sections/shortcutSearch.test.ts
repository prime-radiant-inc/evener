import { type Binding, parseChord } from "@evener/appwire-client";
import { parseKeybinding } from "tinykeys";
import { expect, test } from "vitest";
import { matchesShortcut } from "./shortcutSearch";

function binding(id: string, keys: string) {
  return { id, actionId: "palette.open", chord: parseChord(parseKeybinding, keys) } as Binding;
}
const matches = (bindings: Binding[], query: string) =>
  matchesShortcut("palette.open", "Open the command palette", bindings, query);

test("search matches effective keys, title and identifier", () => {
  const original = binding("palette.open", "Control+K");
  for (const q of ["Ctrl", "Ctrl+K", "Ctrl + K", "control k", "palette.open", "command palette"])
    expect(matches([original], q)).toBe(true);
  const changed = [original, binding("palette.open#override", "Escape")];
  expect(matches(changed, "Ctrl+K")).toBe(false);
  expect(matches(changed, "Esc")).toBe(true);
  expect(matches(changed, "Escape")).toBe(true);
  expect(matches([], "Unbound")).toBe(true);
  expect(matches([], "Ctrl")).toBe(false);
  expect(matches([original, binding("second", "?")], "?")).toBe(true);
});

test("search also finds the session Find command", () => {
  expect(matchesShortcut("find", "Find in the session", [], "search")).toBe(true);
});
