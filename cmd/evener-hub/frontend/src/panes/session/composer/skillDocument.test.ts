import { describe, expect, it } from "vitest";
import {
  atomLabel,
  documentPositionToTextOffset,
  extractMentionsInRange,
  maskSkillAtoms,
  materializeSkillReferences,
  parseSkillDocument,
  patchSelectionText,
  serializeSkillDocument,
  stagedImageRangesAddedBy,
  submissionMentions,
  textOffsetToDocumentPosition,
} from "./skillDocument";

describe("skill document", () => {
  it("patches explicit same-name identities without selecting newly typed prose", () => {
    const value = {
      text: "/inspect then /inspect",
      skillNames: ["inspect"],
      commandNames: ["inspect"],
      mentions: [
        { kind: "skill" as const, name: "inspect", offset: 0 },
        { kind: "command" as const, name: "inspect", offset: 14 },
      ],
    };
    const shifted = patchSelectionText(value, `😀 ${value.text}`);
    expect(shifted).toEqual({
      ...value,
      text: `😀 ${value.text}`,
      mentions: [
        { kind: "skill", name: "inspect", offset: 3 },
        { kind: "command", name: "inspect", offset: 17 },
      ],
    });
    expect(patchSelectionText(shifted, value.text)).toEqual(value);
    expect(patchSelectionText(value, `${value.text} /inspect`)).toEqual({ ...value, text: `${value.text} /inspect` });
    expect(patchSelectionText(value, "/changed then /inspect")).toEqual({
      text: "/changed then /inspect",
      skillNames: [],
      commandNames: ["inspect"],
      mentions: [{ kind: "command", name: "inspect", offset: 14 }],
    });
    // Browser parsing still drops incomplete references and derives implicit atoms.
    expect(patchSelectionText(value, `${value.text}x`)).toEqual({ text: `${value.text}x`, skillNames: ["inspect"] });
    expect(patchSelectionText({ text: "/inspect", skillNames: ["inspect"] }, "😀 /inspect")).toEqual({
      text: "😀 /inspect",
      skillNames: ["inspect"],
    });
  });

  it("reads a trailing colon as sentence punctuation, like a period", () => {
    for (const text of ["Run /cleanup.", "Run /cleanup: fix the parser", "Run /cleanup,"]) {
      expect(serializeSkillDocument(parseSkillDocument({ text, skillNames: ["cleanup"] }))).toEqual({
        text,
        skillNames: ["cleanup"],
      });
    }
  });

  it("still prefers a longer colon-qualified name over its own prefix", () => {
    // The colon inside `plugin:hidden` continues the name; only a trailing one
    // is punctuation.
    expect(
      serializeSkillDocument(
        parseSkillDocument({ text: "Run /plugin:hidden", skillNames: ["plugin", "plugin:hidden"] }),
      ),
    ).toEqual({ text: "Run /plugin:hidden", skillNames: ["plugin:hidden"] });
    expect(serializeSkillDocument(parseSkillDocument({ text: "Run /cleanup.v2", skillNames: ["cleanup"] }))).toEqual({
      text: "Run /cleanup.v2",
      skillNames: [],
    });
  });

  it("creates a file atom only for a recorded complete mention", () => {
    const recorded = parseSkillDocument({
      text: "see @docs/a.md ok",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 4 }],
    });
    expect(recorded.content.childCount).toBe(3);
    expect(recorded.content.child(1).type.name).toBe("file");
    expect(recorded.textContent).toBe("see @docs/a.md ok");

    const typed = parseSkillDocument({ text: "see @docs/a.md ok", skillNames: [] });
    expect(typed.content.childCount).toBe(1);
    expect(typed.textContent).toBe("see @docs/a.md ok");

    const broken = parseSkillDocument({
      text: "x@docs/a.md",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 1 }],
    });
    expect(broken.content.childCount).toBe(1);
    expect(broken.textContent).toBe("x@docs/a.md");
  });

  it("round trips file atoms into the same text and their mention identities", () => {
    const value = serializeSkillDocument(
      parseSkillDocument({
        text: "a @docs/a.md b",
        skillNames: [],
        mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 2 }],
      }),
    );
    expect(value.text).toBe("a @docs/a.md b");
    expect(value.mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 2 }]);
    expect(value.skillNames).toEqual([]);
  });

  it("masks file atom labels like skill atom labels", () => {
    const value = {
      text: "@docs/a.md end",
      skillNames: [] as string[],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 0 }],
    };
    expect(maskSkillAtoms(value)).toBe("           end");
  });

  it("keeps a file mention across an edit before it and drops a collided label", () => {
    const value = {
      text: "@docs/a.md rest",
      skillNames: [] as string[],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 0 }],
    };
    const shifted = patchSelectionText(value, "pre @docs/a.md rest");
    expect(shifted.mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 4 }]);
    const dropped = patchSelectionText(value, "@docs/a.mdx rest");
    expect(dropped.mentions ?? []).toEqual([]);
  });

  it("extracts skill mentions for queue carry but never file mentions", () => {
    const value = {
      text: "@docs/a.md /inspect",
      skillNames: [] as string[],
      commandNames: ["inspect"],
      mentions: [
        { kind: "file" as const, name: "@docs/a.md", offset: 0 },
        { kind: "command" as const, name: "inspect", offset: 11 },
      ],
    };
    expect(extractMentionsInRange(value, 0, value.text.length)).toEqual([
      { kind: "command", name: "inspect", offset: 11 },
    ]);
  });

  it("appends a missing reference without disturbing the draft's own whitespace", () => {
    // The append happens when a restore carries a selection with no visible
    // reference; the text around it must survive exactly as the user left it.
    expect(materializeSkillReferences("follow up\n", ["probe"])).toBe("follow up\n/probe");
    expect(materializeSkillReferences("follow up", ["probe"])).toBe("follow up /probe");
    expect(materializeSkillReferences("", ["probe"])).toBe("/probe");
    expect(materializeSkillReferences("also /probe\n\n", ["probe"])).toBe("also /probe\n\n");
  });
  it("round trips text, newlines, and repeated atoms with document-ordered deduplicated metadata", () => {
    const value = {
      text: "Run /skill-1\nand then /skill-2 and /skill-1",
      skillNames: ["skill-2", "skill-1", "skill-1", "invisible"],
    };
    const doc = parseSkillDocument(value);
    expect(serializeSkillDocument(doc)).toEqual({ text: value.text, skillNames: ["skill-1", "skill-2"] });
    expect(doc.content.content.filter((node) => node.type.name === "skill").map((node) => node.attrs.name)).toEqual([
      "skill-1",
      "skill-2",
      "skill-1",
    ]);
  });

  it("activates complete canonical tokens only, not prefixes, aliases, paths, or unknown slash text", () => {
    const text = "/reviewer /review-extra x/review /review:other /team:review /unknown (/review), /review";
    const doc = parseSkillDocument({ text, skillNames: ["review", "team:review", "missing"] });
    expect(doc.content.content.filter((node) => node.type.name === "skill").map((node) => node.attrs.name)).toEqual([
      "team:review",
      "review",
      "review",
    ]);
    expect(serializeSkillDocument(doc)).toEqual({ text, skillNames: ["team:review", "review"] });
    expect(serializeSkillDocument(parseSkillDocument({ text: "/review", skillNames: [] }))).toEqual({
      text: "/review",
      skillNames: [],
    });
  });

  it.each([
    { text: "Run /cleanup.", selected: ["cleanup"], active: ["cleanup"] },
    { text: "Run /cleanup.v2", selected: ["cleanup", "cleanup.v2"], active: ["cleanup.v2"] },
    { text: "Run /cleanup.v2", selected: ["cleanup"], active: [] },
    { text: "Run /cleanup/extra", selected: ["cleanup"], active: [] },
  ])("review regression: round trips $text with selected $selected", ({ text, selected, active }) => {
    const doc = parseSkillDocument({ text, skillNames: selected });
    expect.soft(serializeSkillDocument(doc)).toEqual({ text, skillNames: active });
    expect
      .soft(doc.content.content.filter((node) => node.type.name === "skill").map((node) => node.attrs.name))
      .toEqual(active);
  });

  it("keeps empty documents and whitespace without invisible metadata", () => {
    for (const text of ["", " \n\n ", "/unknown\n"]) {
      expect(serializeSkillDocument(parseSkillDocument({ text, skillNames: ["review"] }))).toEqual({
        text,
        skillNames: [],
      });
    }
  });

  it("maps UTF-16 offsets around atoms and literal newlines, snapping interiors by bias", () => {
    const doc = parseSkillDocument({ text: "😀\n/review\nz", skillNames: ["review"] });
    // A flat inline document has no paragraph opening/closing positions.
    for (const [position, offset] of [
      [0, 0],
      [1, 1],
      [2, 2],
      [3, 3],
      [4, 10],
      [5, 11],
      [6, 12],
    ] as const) {
      expect(documentPositionToTextOffset(doc, position)).toBe(offset);
      expect(textOffsetToDocumentPosition(doc, offset)).toBe(position);
    }
    expect(textOffsetToDocumentPosition(doc, 6, -1)).toBe(3);
    expect(textOffsetToDocumentPosition(doc, 6, 1)).toBe(4);
    expect(textOffsetToDocumentPosition(doc, -1)).toBe(0);
    expect(textOffsetToDocumentPosition(doc, 100)).toBe(6);
  });
  it("atoms exactly the adopted occurrences and round trips them", () => {
    // Only marker 2 is adopted: marker 1 is prose the same text spells, and a
    // marker the caller did not name must never become an atom.
    const doc = parseSkillDocument({ text: "a [image 1] b [image 2]", skillNames: [], adoptedImageMarkers: [2] });
    expect(doc.childCount).toBe(2);
    expect(doc.child(0).isText).toBe(true);
    expect(doc.child(0).text).toBe("a [image 1] b ");
    expect(doc.child(1).type.name).toBe("attachment");
    expect(doc.child(1).attrs).toMatchObject({ marker: 2, staged: false });
    expect(serializeSkillDocument(doc)).toEqual({
      text: "a [image 1] b [image 2]",
      skillNames: [],
      adoptedImageMarkers: [2],
      adoptedImageRanges: [{ marker: 2, start: 14, end: 23 }],
    });
  });

  it("keeps the atom to the literal only, not on text that follows it", () => {
    // An atom that swallowed following prose would eat text the person typed.
    const doc = parseSkillDocument({ text: "[image 1] tail", skillNames: [], adoptedImageMarkers: [1] });
    expect(doc.childCount).toBe(2);
    expect(doc.child(0).type.name).toBe("attachment");
    expect(doc.child(1).isText).toBe(true);
    expect(doc.child(1).text).toBe(" tail");
  });

  it("drops the adoption when the occurrence is gone and restores nothing it did not mark", () => {
    // What a delete does to the document: no literal, so nothing to report.
    expect(
      serializeSkillDocument(parseSkillDocument({ text: "a b", skillNames: [], adoptedImageMarkers: [2] })),
    ).toEqual({
      text: "a b",
      skillNames: [],
    });
    // A marker with no adoption is not provenance, whatever the number.
    expect(serializeSkillDocument(parseSkillDocument({ text: "[image 2]", skillNames: [] }))).toEqual({
      text: "[image 2]",
      skillNames: [],
    });
  });

  it("splits a run so an adopted occurrence between atoms keeps its mark", () => {
    const doc = parseSkillDocument({
      text: "/cleanup and [image 1] done",
      skillNames: [],
      commandNames: ["cleanup"],
      adoptedImageMarkers: [1],
    });
    expect(serializeSkillDocument(doc)).toEqual({
      text: "/cleanup and [image 1] done",
      skillNames: [],
      commandNames: ["cleanup"],
      mentions: [{ kind: "command", name: "cleanup", offset: 0 }],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 13, end: 22 }],
    });
  });

  it("keeps the adoption across a plain-text patch that leaves the occurrence alone", () => {
    const value = { text: "kept [image 1]", skillNames: [], adoptedImageMarkers: [1] };
    expect(patchSelectionText(value, "😀 kept [image 1]")).toEqual({
      text: "😀 kept [image 1]",
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 8, end: 17 }],
    });
    // The same patch with the occurrence deleted reflects that, because the
    // patched document no longer holds the mark.
    expect(patchSelectionText(value, "kept ")).toEqual({ text: "kept ", skillNames: [] });
  });

  // Two spellings of one number in one document. The ranges say WHICH one has
  // no image behind it, so the literal the person typed stays unmarked - that
  // distinction is the whole fix: without it any reader of the record has to
  // guess, and deleting "the first [image 1]" removes the wrong one.
  it("atoms only the occurrence an explicit range names, not an identical literal", () => {
    const text = "[image 1] tail [image 1]";
    const doc = parseSkillDocument({
      text,
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 15, end: 24 }],
    });
    expect(doc.childCount).toBe(2);
    expect(doc.child(0).isText).toBe(true);
    expect(doc.child(0).text).toBe("[image 1] tail ");
    expect(doc.child(1).type.name).toBe("attachment");
    expect(doc.child(1).attrs).toMatchObject({ marker: 1, staged: false });
    // Round trip: the same ranges come back, still naming the adopted one.
    expect(serializeSkillDocument(doc)).toEqual({
      text,
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 15, end: 24 }],
    });
  });

  it("falls back to every occurrence of an adopted number when a value carries no ranges", () => {
    // A record an older build wrote has numbers only. Marking all of them is
    // the only honest reading of such a record - and the ranges it serializes
    // back out name each one, so the next reader can be exact.
    const text = "[image 1] tail [image 1]";
    expect(serializeSkillDocument(parseSkillDocument({ text, skillNames: [], adoptedImageMarkers: [1] }))).toEqual({
      text,
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [
        { marker: 1, start: 0, end: 9 },
        { marker: 1, start: 15, end: 24 },
      ],
    });
  });

  it("discards a range whose slice is not that marker", () => {
    // A range is only a fact about the text when it still spells the marker.
    // With nothing else to go on (no number list), the stale offset marks
    // nothing - prose never becomes a refusal on the strength of a bad offset.
    const doc = parseSkillDocument({
      text: "[image 1] tail [image 1]",
      skillNames: [],
      adoptedImageMarkers: [],
      adoptedImageRanges: [{ marker: 1, start: 2, end: 11 }],
    });
    const marked = doc.content.content.filter((node) => node.marks.some((mark) => mark.type.name === "stagedAnchor"));
    expect(marked.map((node) => node.text)).toEqual([]);
  });

  it("shifts the ranges when a patch prepends text before them", () => {
    const value = {
      text: "[image 1] tail [image 1]",
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 15, end: 24 }],
    };
    expect(patchSelectionText(value, "😀 [image 1] tail [image 1]")).toEqual({
      text: "😀 [image 1] tail [image 1]",
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 18, end: 27 }],
    });
  });

  it("keeps an adopted occurrence across a splice the caller reports exactly", () => {
    const value = {
      text: "[image 1]",
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 0, end: 9 }],
    };
    // An attachment gesture inserted "[image 2]" at the caret before the
    // adopted literal. The inferred splice shares "[image " with it and reads
    // as a replacement THROUGH the anchor; the gesture's own coordinates say
    // it replaced nothing before the anchor, so the anchor survives.
    expect(patchSelectionText(value, "[image 2][image 1]")).toEqual({ text: "[image 2][image 1]", skillNames: [] });
    expect(patchSelectionText(value, "[image 2][image 1]", { start: 0, end: 0, insertedLength: 9 })).toEqual({
      text: "[image 2][image 1]",
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 9, end: 18 }],
    });
  });
});

describe("kind-qualified staged marks", () => {
  it("keeps [image 1] and [file 1] distinct in their atoms and through serialization", () => {
    const value = {
      text: "[image 1] and [file 1]",
      skillNames: [],
      stagedImageRanges: [
        { kind: "image" as const, marker: 1, start: 0, end: 9 },
        { kind: "file" as const, marker: 1, start: 14, end: 22 },
      ],
    };

    const doc = parseSkillDocument(value);
    expect(doc.child(0).type.name).toBe("attachment");
    expect(doc.child(0).attrs).toMatchObject({ marker: 1, kind: "image" });
    expect(doc.child(2).type.name).toBe("attachment");
    expect(doc.child(2).attrs).toMatchObject({ marker: 1, kind: "file" });

    expect(serializeSkillDocument(doc)).toEqual({
      text: "[image 1] and [file 1]",
      skillNames: [],
      stagedImageRanges: [
        { marker: 1, start: 0, end: 9 },
        { kind: "file", marker: 1, start: 14, end: 22 },
      ],
    });
  });

  it("carries a file kind through an adopted attachment atom", () => {
    const doc = parseSkillDocument({
      text: "[file 1]",
      skillNames: [],
      adoptedImageRanges: [{ kind: "file", marker: 1, start: 0, end: 8 }],
    });

    expect(doc.child(0).type.name).toBe("attachment");
    expect(doc.child(0).attrs).toEqual({ marker: 1, kind: "file", staged: false });
    expect(serializeSkillDocument(doc).adoptedImageRanges).toEqual([{ kind: "file", marker: 1, start: 0, end: 8 }]);
  });

  it("names a spliced file marker as a file when it discovers the inserted span", () => {
    expect(stagedImageRangesAddedBy("[file 1]", { start: 0, end: 0, insertedLength: 8 })).toEqual([
      { marker: 1, kind: "file", start: 0, end: 8 },
    ]);
  });

  it("does not adopt typed [image N] prose from an adopted file anchor's number", () => {
    const doc = parseSkillDocument({
      text: "[file 1] then [image 1]",
      skillNames: [],
      adoptedImageRanges: [{ kind: "file", marker: 1, start: 0, end: 8 }],
    });

    const value = serializeSkillDocument(doc);
    expect(value.adoptedImageRanges).toEqual([{ kind: "file", marker: 1, start: 0, end: 8 }]);
    // The legacy number list means "adopt every occurrence as an image". A file
    // number must not enter it, or re-parsing would adopt the typed prose.
    expect(value.adoptedImageMarkers).toBeUndefined();

    const atoms: { label: string; kind: string }[] = [];
    parseSkillDocument(value).forEach((node) => {
      if (node.type.name === "attachment") atoms.push({ label: atomLabel(node), kind: String(node.attrs.kind) });
    });
    expect(atoms).toEqual([{ label: "[file 1]", kind: "file" }]);
  });

  it("patchSelectionText keeps a file anchor's number out of the legacy image markers", () => {
    const value = {
      text: "[file 1] then [image 1]",
      skillNames: [],
      adoptedImageRanges: [{ kind: "file" as const, marker: 1, start: 0, end: 8 }],
    };

    const patched = patchSelectionText(value, value.text);

    expect(patched.adoptedImageRanges).toEqual([{ kind: "file", marker: 1, start: 0, end: 8 }]);
    expect(patched.adoptedImageMarkers).toBeUndefined();

    const atoms: { label: string; kind: string }[] = [];
    parseSkillDocument(patched).forEach((node) => {
      if (node.type.name === "attachment") atoms.push({ label: atomLabel(node), kind: String(node.attrs.kind) });
    });
    expect(atoms).toEqual([{ label: "[file 1]", kind: "file" }]);
  });

  it("judges submission locations on the document a recovery restores", () => {
    // A durable record never carries file identity, so the row a recovery
    // restores renders file pills as prose. A submission must decide its
    // skill and command locations on that same degraded document, or an
    // unchanged resend serializes differently and the outbox mints a fresh
    // mutation identity for work that may already have been delivered.
    const sent = {
      text: "/review @docs/a.md now",
      skillNames: ["review"],
      mentions: [
        { kind: "skill" as const, name: "review", offset: 0 },
        { kind: "file" as const, name: "@docs/a.md", offset: 8 },
      ],
    };
    expect(submissionMentions(sent)).toBeUndefined();
    // The recovered draft holds exactly the degraded document: names alone
    // re-derive the unambiguous skill pill, so the resend agrees.
    const recovered = {
      text: "/review @docs/a.md now",
      skillNames: ["review"],
    };
    expect(submissionMentions(recovered)).toBeUndefined();

    // Same-spelling prose needs the location, on both the sent and the
    // recovered document, so the resend still replays the same identity.
    const ambiguousSent = {
      text: "/review or /review @docs/a.md",
      skillNames: ["review"],
      mentions: [
        { kind: "skill" as const, name: "review", offset: 0 },
        { kind: "file" as const, name: "@docs/a.md", offset: 17 },
      ],
    };
    expect(submissionMentions(ambiguousSent)).toEqual([{ kind: "skill", name: "review", offset: 0 }]);
    const ambiguousRecovered = {
      text: "/review or /review @docs/a.md",
      skillNames: ["review"],
      mentions: [{ kind: "skill" as const, name: "review", offset: 0 }],
    };
    expect(submissionMentions(ambiguousRecovered)).toEqual([{ kind: "skill", name: "review", offset: 0 }]);
  });
});

describe("attachment atoms", () => {
  it("parses a recorded occurrence into an indivisible atom that serializes to the literal", () => {
    const doc = parseSkillDocument({
      text: "see [image 1] now",
      skillNames: [],
      stagedImageRanges: [{ marker: 1, start: 4, end: 13 }],
    });
    const atom = doc.child(1);
    expect(atom.isText).toBe(false);
    expect(atom.type.name).toBe("attachment");
    expect(atom.isAtom).toBe(true);
    expect(atom.attrs).toMatchObject({ marker: 1, kind: "image", staged: true });
    expect(serializeSkillDocument(doc)).toEqual({
      text: "see [image 1] now",
      skillNames: [],
      stagedImageRanges: [{ marker: 1, start: 4, end: 13 }],
    });
  });

  it("parses an adopted occurrence as an atom this composer does not back", () => {
    const value = serializeSkillDocument(
      parseSkillDocument({ text: "[image 1] tail", skillNames: [], adoptedImageMarkers: [1] }),
    );
    expect(value).toEqual({
      text: "[image 1] tail",
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 0, end: 9 }],
    });
  });

  it("keeps a typed literal text because no record names it", () => {
    const doc = parseSkillDocument({ text: "see [image 1] now", skillNames: [] });
    expect(doc.childCount).toBe(1);
    expect(doc.child(0).isText).toBe(true);
    expect(serializeSkillDocument(doc)).toEqual({ text: "see [image 1] now", skillNames: [] });
  });

  it("carries a file marker's kind and literal", () => {
    const doc = parseSkillDocument({
      text: "a [file 2] b",
      skillNames: [],
      stagedImageRanges: [{ marker: 2, kind: "file", start: 2, end: 10 }],
    });
    expect(doc.child(1).type.name).toBe("attachment");
    expect(doc.child(1).attrs).toMatchObject({ marker: 2, kind: "file", staged: true });
    expect(serializeSkillDocument(doc)).toEqual({
      text: "a [file 2] b",
      skillNames: [],
      stagedImageRanges: [{ marker: 2, kind: "file", start: 2, end: 10 }],
    });
  });
});
