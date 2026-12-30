import { type Binding, chordDisplayKeys, displayBindingsFor, serializeChord } from "@evener/appwire-client";

function normalize(keys: string): string {
  return keys
    .toLowerCase()
    .replaceAll("control", "ctrl")
    .replaceAll("escape", "esc")
    .replace(/command|cmd|meta/g, "⌘")
    .replace(/\s*\+\s*|\s+/g, "+");
}

/** Match the keys actually shown, including overrides and the optional ? binding. */
export function matchesShortcut(
  actionId: string,
  title: string,
  bindings: readonly Binding[],
  search: string,
): boolean {
  const query = search.trim().toLowerCase();
  if (!query || `${title} ${actionId}`.toLowerCase().includes(query)) return true;
  if (title.startsWith("Find ") && "search".startsWith(query)) return true;
  const keys = normalize(query);
  const entries = displayBindingsFor(bindings, actionId);
  if (!entries.length) return "unbound".includes(query);
  return entries.some(({ chord }) => {
    const label = chord.map((press) => chordDisplayKeys(press).join("+")).join(" ");
    return normalize(label).includes(keys) || normalize(serializeChord(chord)).includes(keys);
  });
}
