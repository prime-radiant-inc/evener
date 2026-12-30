import { parseKeybinding } from "tinykeys";
import { describe, expect, test } from "vitest";
import {
  type Chord,
  chordsOverlap,
  formatChord,
  formatSequence,
  type KeybindingParser,
  parseChord,
  serializeChord,
} from "./keybindingChord";

function singleChord(input: string): Chord {
  const sequence = parseChord(parseKeybinding, input);
  if (sequence.length !== 1) throw new Error(`expected exactly one press in "${input}"`);
  return sequence[0]!;
}

describe("the parser port", () => {
  test("canonicalizes whatever the injected parser returns and never parses on its own", () => {
    const seen: string[] = [];
    const parse: KeybindingParser = (keybinding) => {
      seen.push(keybinding);
      return [[["Shift", "Control"], ["Alt"], "k"]];
    };
    expect(parseChord(parse, "anything")).toEqual([
      { modifiers: ["Control", "Shift"], optionalModifiers: ["Alt"], key: "k" },
    ]);
    expect(seen).toEqual(["anything"]);
  });
});

// These tests spell the modifier explicitly ("Control+..."/"Meta+...") instead
// of the "$mod" alias: tinykeys resolves "$mod" from navigator.platform when it
// loads, so under a bare Node vitest on macOS it becomes "Meta" and an
// assertion against "Control" would depend on the host running the suite.
// Spelling the modifier pins the expected value on every host.
describe("parseChord", () => {
  test("parses a single press with a modifier", () => {
    expect(parseChord(parseKeybinding, "Control+K")).toEqual([
      { modifiers: ["Control"], optionalModifiers: [], key: "K" },
    ]);
  });

  test("parses a bare key with no modifiers", () => {
    expect(parseChord(parseKeybinding, "Escape")).toEqual([{ modifiers: [], optionalModifiers: [], key: "Escape" }]);
  });

  test("parses a sequence of presses", () => {
    expect(parseChord(parseKeybinding, "Shift+A b")).toEqual([
      { modifiers: ["Shift"], optionalModifiers: [], key: "A" },
      { modifiers: [], optionalModifiers: [], key: "b" },
    ]);
  });

  test("parses optional modifiers", () => {
    expect(parseChord(parseKeybinding, "Control+[Alt]+K")).toEqual([
      { modifiers: ["Control"], optionalModifiers: ["Alt"], key: "K" },
    ]);
  });

  test("canonicalizes modifier order", () => {
    expect(parseChord(parseKeybinding, "Shift+Control+K")).toEqual([
      { modifiers: ["Control", "Shift"], optionalModifiers: [], key: "K" },
    ]);
  });

  test("parses a regex key", () => {
    const chord = singleChord("(a|b)");
    expect(chord.modifiers).toEqual([]);
    expect(chord.key).toBeInstanceOf(RegExp);
  });

  test("rejects a blank keybinding string", () => {
    expect(() => parseChord(parseKeybinding, "")).toThrow();
    expect(() => parseChord(parseKeybinding, "   ")).toThrow();
  });

  test("rejects a modifier-only keybinding", () => {
    expect(() => parseChord(parseKeybinding, "Meta+")).toThrow();
  });
});

describe("serializeChord round-trips", () => {
  const CASES = ["$mod+K", "$mod+B", "$mod+'", "Escape", "Shift+A b", "$mod+[Alt]+K", "Control+Shift+Home"];

  test.each(CASES)("parse -> serialize -> parse is stable: %s", (input) => {
    const ast = parseChord(parseKeybinding, input);
    expect(parseChord(parseKeybinding, serializeChord(ast))).toEqual(ast);
  });

  test.each(CASES)("serialization is idempotent: %s", (input) => {
    const once = serializeChord(parseChord(parseKeybinding, input));
    expect(serializeChord(parseChord(parseKeybinding, once))).toBe(once);
  });

  test("serializes modifiers in canonical order", () => {
    expect(serializeChord(parseChord(parseKeybinding, "Shift+Control+K"))).toBe("Control+Shift+K");
  });

  test("serializes optional modifiers with bracket syntax", () => {
    expect(serializeChord(parseChord(parseKeybinding, "Control+[Alt]+K"))).toBe("Control+[Alt]+K");
  });

  test("serializes a sequence as space-separated presses", () => {
    expect(serializeChord(parseChord(parseKeybinding, "Shift+A b"))).toBe("Shift+A b");
  });
});

describe("formatChord", () => {
  // The Mod platform-split concept from widgets/keyhint: the primary modifier
  // reads "Ctrl" off Apple platforms and "⌘" on them. tinykeys has already
  // resolved "$mod" by parse time, so formatting maps the resolved modifier.
  test("formats Control with the Ctrl label", () => {
    expect(formatChord(singleChord("Control+K"))).toBe("Ctrl+K");
  });

  test("formats Meta with the Apple command glyph", () => {
    expect(formatChord(singleChord("Meta+K"))).toBe("⌘+K");
  });

  test("leaves non-split keys verbatim", () => {
    expect(formatChord(singleChord("Shift+Enter"))).toBe("Shift+Enter");
  });

  test("formats a bare key", () => {
    expect(formatChord(singleChord("Escape"))).toBe("Escape");
  });
});

describe("formatSequence", () => {
  test("joins presses with a space", () => {
    expect(formatSequence(parseChord(parseKeybinding, "Shift+A b"))).toBe("Shift+A b");
  });
});

describe("chordsOverlap", () => {
  test.each([
    ["identical single-press chords overlap", "Control+K", "Control+K", true],
    ["keys match case-insensitively", "Control+K", "Control+k", true],
    // The dispatch-time shadowing: Control+K matches palette.open's
    // Control+[Meta]+K default.
    ["an exact-required chord overlaps a chord that lists the rest as OPTIONAL", "Control+K", "Control+[Meta]+K", true],
    // Symmetrically, the fully-loaded press also overlaps the plain one.
    ["an exact-required chord overlaps a chord that lists the rest as OPTIONAL", "Control+[Meta]+K", "Control+K", true],
    [
      "an extra REQUIRED modifier escapes the overlap when the other side does not allow it",
      "Control+Alt+B",
      "Control+B",
      false,
    ],
    [
      "an extra REQUIRED modifier escapes the overlap when the other side does not allow it",
      "Control+B",
      "Control+Alt+B",
      false,
    ],
    [
      "an extra required modifier still overlaps when the other side lists it as optional",
      "Control+Alt+K",
      "Control+[Alt]+K",
      true,
    ],
    ["different keys never overlap", "Control+K", "Control+J", false],
    // tinykeys defers a completing binding while another holds a pending
    // partial: "Control+K" pressed with "Control+K Control+W" registered
    // leaves the sequence pending, so the single-press binding never fires.
    [
      "multi-press sequences conflict when one is a press-overlapping prefix of the other",
      "Control+K",
      "Control+K Control+W",
      true,
    ],
    [
      "multi-press sequences conflict when one is a press-overlapping prefix of the other",
      "Control+K Control+W",
      "Control+K",
      true,
    ],
    [
      "multi-press sequences conflict when one is a press-overlapping prefix of the other",
      "Control+K Control+W",
      "Control+K Control+W",
      true,
    ],
    [
      "multi-press sequences that diverge at a shared position never shadow",
      "Control+K Control+W",
      "Control+K Control+V",
      false,
    ],
    ["multi-press sequences that diverge at a shared position never shadow", "a b", "x b", false],
    // Prefix positions must overlap with modifiers too, not just keys.
    ["multi-press sequences that diverge at a shared position never shadow", "Control+K", "Shift+K Control+W", false],
    // tinykeys tests a regex against event.key AND event.code.
    ["a regex key overlaps a literal it matches, on key OR code spellings", "(K|X)", "K", true],
    ["a regex key overlaps a literal it matches, on key OR code spellings", "K", "(K|X)", true],
    // The literal's code-name form matches too: "(KeyK)" shares the event
    // with the "K" spelling via event.code.
    ["a regex key overlaps a literal it matches, on key OR code spellings", "(KeyK)", "K", true],
    ["a regex key overlaps a literal it matches, on key OR code spellings", "(K|X)", "J", false],
    // A code-spelled literal matches only its own code's events: "(7)" and
    // "Numpad7" share the numpad event, but "(Numpad7)" and "Digit7" never
    // share one (the Digit7 event's code is not Numpad7).
    ["regex-vs-literal honors the literal's spelling class", "(7)", "Numpad7", true],
    ["regex-vs-literal honors the literal's spelling class", "(Numpad7)", "Digit7", false],
    ["regex-vs-literal honors the literal's spelling class", "(Numpad7)", "Numpad7", true],
    // A key-spelled literal matches every event carrying the key, so "(7)"
    // overlaps "7" (whose events include the numpad one).
    ["regex-vs-literal honors the literal's spelling class", "(7)", "7", true],
    // A false non-overlap lets dispatch order silently shadow one binding;
    // only hand-authored hub payloads can carry regex chords, so the
    // conservative block has no shipped cost.
    ["two regex chords ALWAYS overlap - fail closed (regex intersection is undecidable here)", "(K|X)", "(K|X)", true],
    ["two regex chords ALWAYS overlap - fail closed (regex intersection is undecidable here)", "(K|X)", "(K|Y)", true],
    [
      "two regex chords ALWAYS overlap - fail closed (regex intersection is undecidable here)",
      "([A-Z])",
      "([0-9])",
      true,
    ],
    // tinykeys matches a string key against event.key OR event.code, so a
    // code-named chord and a key-named chord claim the same physical press.
    // Overlap must fold the aliases or validation passes a shadowing override.
    ["touch Shift+Slash conflicts with Help", "Shift+Slash", "[Shift]+?", true],
    ["optional Shift can match the physical key in either order", "[Shift]+?", "Shift+Slash", true],
    ["an unshifted Slash remains distinct", "Slash", "[Shift]+?", false],
    ["other shifted punctuation overlaps", "Shift+Digit1", "Shift+!", true],
    ["different physical keys stay distinct", "Shift+Slash", "Shift+Period", false],
    ["code-name spellings overlap their key spellings", "Control+Slash", "Control+/", true],
    ["code-name spellings overlap their key spellings", "Meta+KeyW", "Meta+W", true],
    ["code-name spellings overlap their key spellings", "Control+Digit7", "Control+7", true],
    ["code-name spellings overlap their key spellings", "Meta+Comma", "Meta+,", true],
    // A numpad-7 event matches a "7" binding via event.key, but a top-row 7
    // never matches a Numpad7 binding - folding them would invent a conflict.
    ["physically distinct numpad codes do NOT fold onto the top-row key", "Control+Numpad7", "Control+Digit7", false],
    // The containment the fold cannot express: a NumLock-on numpad event is
    // {key: "7", code: "Numpad7"}, so the plain "7" spelling matches it via
    // key AND the code-named spelling matches it via code. Both bindings
    // matching one event means registration order silently shadows one -
    // validation must call it a conflict.
    [
      "a plain key spelling overlaps the numpad code name for the same physical value",
      "Control+7",
      "Control+Numpad7",
      true,
    ],
    [
      "a plain key spelling overlaps the numpad code name for the same physical value",
      "Control+Numpad7",
      "Control+7",
      true,
    ],
    ["a plain key spelling overlaps the numpad code name for the same physical value", "Enter", "NumpadEnter", true],
  ] as const)("%s: %s vs %s", (_name, a, b, overlaps) => {
    expect(chordsOverlap(parseChord(parseKeybinding, a), parseChord(parseKeybinding, b))).toBe(overlaps);
  });
});
