import { type Binding, type Chord, displayBindingsFor, formatSequence, serializeChord } from "@evener/appwire-client";

export interface SavedDisplay {
  chord: string;
  key: string;
}

/** The press as the row shows it: a recorded character replaces a stored
 * physical key while the saved chord still matches. */
export function displayedPress(press: Chord, chordLength: number, savedDisplay?: SavedDisplay): Chord {
  return chordLength === 1 && savedDisplay !== undefined && savedDisplay.chord === serializeChord([press])
    ? { ...press, key: savedDisplay.key }
    : press;
}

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
  savedDisplay?: SavedDisplay,
): boolean {
  const query = search.trim().toLowerCase();
  if (!query || `${title} ${actionId}`.toLowerCase().includes(query)) return true;
  if (title.startsWith("Find ") && "search".startsWith(query)) return true;
  const keys = normalize(query);
  const entries = displayBindingsFor(bindings, actionId);
  if (!entries.length) return "unbound".includes(query);
  return entries.some(({ chord }) => {
    const label = formatSequence(chord.map((press) => displayedPress(press, chord.length, savedDisplay)));
    return normalize(label).includes(keys) || normalize(serializeChord(chord)).includes(keys);
  });
}
