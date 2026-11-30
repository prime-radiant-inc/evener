import { expect, test } from "vitest";
import { buildComposerInput, type InputAttachment } from "./composerInput";
import {
  type ComposerComposition,
  mergeComposerCompositions,
  nextComposerImageMarker,
  type RecoveredComposition,
  recoverMutationComposition,
} from "./composerRecovery";
import type { MutationAttachmentRef, MutationRecord } from "./state/mutation/records";
import { markerText, stripMarker } from "./textareaMarkers";
import type { InputItem } from "./types.gen";

function attachment(marker: number, name: string): MutationAttachmentRef {
  return {
    presentationId: `presentation-${name}`,
    marker,
    name,
    mediaType: "image/png",
  };
}

function mutationRecord(input: InputItem[], overrides: Partial<MutationRecord> = {}): MutationRecord {
  return {
    version: 1,
    clientMutationId: "mutation-1",
    intentSequence: 1,
    createdAt: 1,
    targetRef: "local:thread-1",
    threadId: "thread-1",
    method: "turn/queue",
    payload: { ref: "local:thread-1", input },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input },
    ...overrides,
  };
}

function imageData(input: InputItem[]): string[] {
  return input.flatMap((item) => (item.type === "image" && typeof item.data === "string" ? [item.data] : []));
}

test("compositionRoundTripPreservesAssociations", () => {
  const imageOnly = recoverMutationComposition(
    mutationRecord([{ type: "image", mediaType: "image/png", data: "IMAGE_ONLY", name: "only.png" }], {
      composerText: "",
      attachments: [attachment(4, "only.png")],
    }),
  );
  expect(imageOnly).toEqual({
    text: "",
    attachments: [{ marker: 4, mediaType: "image/png", data: "IMAGE_ONLY", name: "only.png" }],
    skillNames: [],
    commandNames: [],
    imageReferences: "recorded",
  });

  const selectionOnly = recoverMutationComposition(
    mutationRecord([
      { type: "skill", name: " pkg:inspect " },
      { type: "command", name: "review" },
    ]),
  );
  expect(selectionOnly).toMatchObject({
    text: "",
    attachments: [],
    skillNames: ["pkg:inspect"],
    commandNames: ["review"],
  });

  const currentAttachment = {
    marker: 9,
    mediaType: "image/png",
    data: "CURRENT_IMAGE",
    name: "current.png",
  };
  const currentText = "😀 [image 1][image 2][image 3][image 4][image 5][image 6][image 7][image 8][image 9]";
  const recovered = recoverMutationComposition(
    mutationRecord(
      [
        { type: "text", text: "wire text", mentions: [{ kind: "command", name: "inspect", offset: 28 }] },
        { type: "image", mediaType: "image/png", data: "SECOND_IMAGE", name: "second.png" },
        { type: "image", mediaType: "image/png", data: "SEVENTH_IMAGE", name: "seventh.png" },
        { type: "skill", name: "pkg:inspect" },
        { type: "command", name: "inspect" },
      ],
      {
        composerText: "😀 [image 2] then [image 7] /inspect",
        composerMentions: [{ kind: "command", name: "inspect", offset: 28 }],
        attachments: [attachment(2, "second.png"), attachment(7, "seventh.png")],
      },
    ),
  );
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [currentAttachment],
    skillNames: ["pkg:current"],
    commandNames: [],
  };

  const merged = mergeComposerCompositions(current, recovered);
  expect(merged.text).toBe(`${currentText}\n\n😀 [image 10] then [image 11] /inspect`);
  expect(merged.attachments[0]).toBe(currentAttachment);
  expect(merged.attachments.map((image) => image.marker)).toEqual([9, 10, 11]);
  expect(merged.skillNames).toEqual(["pkg:current", "pkg:inspect"]);
  expect(merged.commandNames).toEqual(["inspect"]);
  expect(merged.mentions).toEqual([{ kind: "command", name: "inspect", offset: 116 }]);

  const encoded = buildComposerInput(
    merged.text,
    merged.attachments,
    merged.skillNames,
    merged.commandNames,
    merged.mentions,
  );
  expect(imageData(encoded)).toEqual(["CURRENT_IMAGE", "SECOND_IMAGE", "SEVENTH_IMAGE"]);
  expect(encoded.find((item) => item.type === "text")?.mentions).toEqual([
    { kind: "command", name: "inspect", offset: 181 },
  ]);
});

test("recordedLiteralNeverCapturesCurrentTile", () => {
  const currentText = "current [image 1] /inspect";
  const recoveredText =
    "literal [image 1][image 2][image 3][image 4][image 5][image 6][image 7][image 8][image 9] /inspect";
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [{ marker: 1, name: "current.png", mediaType: "image/png", data: "CURRENT" }],
    skillNames: ["inspect"],
    commandNames: [],
    mentions: [{ kind: "skill", name: "inspect", offset: currentText.indexOf("/inspect") }],
  };
  const recovered = recoverMutationComposition(
    mutationRecord(
      [
        { type: "text", text: recoveredText },
        { type: "command", name: "inspect" },
      ],
      {
        composerText: recoveredText,
        composerMentions: [{ kind: "command", name: "inspect", offset: recoveredText.indexOf("/inspect") }],
      },
    ),
  );
  const merged = mergeComposerCompositions(current, recovered);
  const wire = buildComposerInput(
    merged.text,
    merged.attachments,
    merged.skillNames,
    merged.commandNames,
    merged.mentions,
  );
  expect(wire[0]?.text).toBe(`current (attached image 10: current.png) /inspect\n\n${recoveredText}`);
  expect(merged.text).toBe(`current [image 10] /inspect\n\n${recoveredText}`);
  expect(merged.attachments).toEqual([{ ...current.attachments[0], marker: 10 }]);
  expect(merged.mentions).toEqual([
    { kind: "skill", name: "inspect", offset: merged.text.indexOf("/inspect") },
    { kind: "command", name: "inspect", offset: merged.text.lastIndexOf("/inspect") },
  ]);
  expect(wire[0]?.mentions).toEqual([
    { kind: "skill", name: "inspect", offset: wire[0]?.text?.indexOf("/inspect") },
    { kind: "command", name: "inspect", offset: wire[0]?.text?.lastIndexOf("/inspect") },
  ]);
  expect(imageData(wire)).toEqual(["CURRENT"]);
});

test("legacyLiteralNeverCapturesATile", () => {
  const currentImageData = "CURRENT_IMAGE_DATA";
  const legacyImageData = "LEGACY_IMAGE_DATA";
  const legacyText = "legacy 😀 [image 1] stays literal";
  expect(nextComposerImageMarker(legacyText, [])).toBe(2);
  const currentText = "current [image 1][image 2][image 3][image 4][image 5][image 6][image 7][image 8][image 9]";
  const currentAttachment = {
    marker: 1,
    mediaType: "image/png",
    data: currentImageData,
    name: "current.png",
  };
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [currentAttachment],
    skillNames: [],
    commandNames: [],
    mentions: [{ kind: "command", name: "after", offset: 89 }],
  };
  const legacy = recoverMutationComposition(
    mutationRecord(
      [
        { type: "text", text: legacyText },
        { type: "image", mediaType: "image/png", data: legacyImageData, name: "legacy.png" },
      ],
      { attachments: [attachment(7, "legacy.png")] },
    ),
  );

  const merged = mergeComposerCompositions(current, legacy);
  expect(merged.text).toContain(legacyText);
  expect(merged.text).toBe(
    `current [image 10][image 2][image 3][image 4][image 5][image 6][image 7][image 8][image 9]\n\n${legacyText}`,
  );
  expect(merged.attachments.every((image) => image.marker !== 1)).toBe(true);
  expect(merged.attachments[0]).not.toBe(currentAttachment);
  expect(merged.mentions).toEqual([{ kind: "command", name: "after", offset: 90 }]);
  const encodedImageData = imageData(
    buildComposerInput(merged.text, merged.attachments, merged.skillNames, merged.commandNames, merged.mentions),
  );
  expect(encodedImageData).toEqual([currentImageData, legacyImageData]);
  expect(buildComposerInput(merged.text, merged.attachments)[0]).toMatchObject({
    type: "text",
    text: expect.stringContaining(legacyText),
  });

  for (const removed of merged.attachments) {
    const withoutMarker = stripMarker(merged.text, merged.text.length, removed.marker).value;
    const remaining = merged.attachments.filter((image) => image !== removed);
    const marker = nextComposerImageMarker(withoutMarker, remaining, 11);
    expect(marker).toBe(12);
    const added = {
      marker,
      mediaType: "image/png",
      data: `ADDED_AFTER_${removed.marker}`,
      name: "added.png",
    };
    const withAdded: ComposerComposition<InputAttachment> = {
      text: `${withoutMarker}\n${markerText(marker)}`,
      attachments: [...remaining, added],
      skillNames: [],
      commandNames: [],
      mentions: merged.mentions,
    };
    const later = recoverMutationComposition(
      mutationRecord(
        [
          { type: "text", text: "later wire" },
          { type: "image", mediaType: "image/png", data: "LATER_IMAGE", name: "later.png" },
        ],
        {
          clientMutationId: `later-${removed.marker}`,
          composerText: "later [image 1]",
          attachments: [attachment(1, "later.png")],
        },
      ),
    );
    const afterLaterMerge = mergeComposerCompositions(withAdded, later);
    const encoded = buildComposerInput(
      afterLaterMerge.text,
      afterLaterMerge.attachments,
      afterLaterMerge.skillNames,
      afterLaterMerge.commandNames,
      afterLaterMerge.mentions,
    );
    const encodedText = encoded.find((item) => item.type === "text")?.text;

    expect(encodedText).toContain(legacyText);
    expect(afterLaterMerge.attachments.every((image) => image.marker !== 1)).toBe(true);
    expect(imageData(encoded)).toEqual([...remaining.map((image) => image.data), added.data, "LATER_IMAGE"]);
    if (remaining.some((image) => image.marker === 10)) {
      expect(encodedText).toContain("(attached image 10: current.png)");
    }
  }
});

// The worst shape: a reader holds its OWN old tile 1, adopts another reader's
// "[image 1]" (whose bytes never travelled), and then edits a queued message
// whose prose also says "[image 1]". A merge that renumbered by number alone
// would move the tile to 2 and rewrite BOTH occurrences to "[image 2]" - the
// adopted anchor then sends the retained tile's bytes, and the repair that
// removes the "missing" reference deletes the queued prose. Adoption is what
// tells the two occurrences apart.
test("adoptedOccurrenceSurvivesAQueuedLiteralBesideARetainedTile", () => {
  const currentText = "adopted [image 1] prose";
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [{ marker: 1, name: "retained.png", mediaType: "image/png", data: "RETAINED_BYTES" }],
    skillNames: [],
    commandNames: [],
    // Another writer staged this marker and the bytes stayed with them.
    adoptedImageMarkers: [1],
  };
  const queuedText = "queued prose says [image 1]";
  const recovered = recoverMutationComposition(mutationRecord([{ type: "text", text: queuedText }]));

  const merged = mergeComposerCompositions(current, recovered);
  const wire = buildComposerInput(merged.text, merged.attachments, merged.skillNames, merged.commandNames);

  // The queued prose keeps the number it names, untouched.
  expect(merged.text).toContain(queuedText);
  // The adopted occurrence moved off that number; the retained tile moved too,
  // so the anchor is not backed by the old image's bytes.
  expect(merged.attachments.map((image) => image.marker)).toEqual([2]);
  const adoptedMarker = merged.adoptedImageMarkers?.[0];
  if (adoptedMarker === undefined) throw new Error("expected the adopted occurrence to keep its provenance");
  expect(adoptedMarker).not.toBe(1);
  // Exactly one occurrence still says "[image 1]" - the queued prose - so the
  // repair can only ever remove the text the person just edited back in.
  expect(merged.text.match(/\[image 1\]/g)?.length).toBe(1);
  // And the adopted anchor is the one occurrence nothing on the wire backs:
  // the retained tile moved off 1 too, so no text names its number and its
  // bytes are never translated into a reference the adopted anchor sits on.
  // (It still travels as its own image part, which is the pre-existing
  // behavior for a staged tile whose text reference was edited away.)
  expect(merged.text).not.toContain("[image 2]");
  expect(wire.find((item) => item.type === "text")?.text).not.toContain("(attached image");
  expect(wire.filter((item) => item.type === "image").map((item) => item.data)).toEqual(["RETAINED_BYTES"]);
});

// Restore: a durable record that names an adopted anchor must give it back.
// Without this the row's text returns as if its writer had staged every
// marker it spells, so a reload sends the orphan as prose or pairs it with a
// retained tile at that number.
test("recoverMutationComposition restores the adoption a record carries", () => {
  const text = "kept [image 1] and [image 2]";
  const record = mutationRecord([{ type: "text", text }], {
    composerText: text,
    adoptedImageMarkers: [1],
  });

  const recovered = recoverMutationComposition(record);
  expect(recovered.adoptedImageMarkers).toEqual([1]);
});

// The range survives the durable hop, so a record holding a literal beside an
// adopted spelling of one number comes back naming WHICH occurrence it means.
// The number alone cannot distinguish them, and a reader that guesses removes
// the person's prose.
test("recoverMutationComposition restores the exact occurrence a record names", () => {
  const text = "[image 1] tail [image 1]";
  const record = mutationRecord([{ type: "text", text }], {
    composerText: text,
    adoptedImageMarkers: [1],
    adoptedImageRanges: [{ marker: 1, start: 15, end: 24 }],
  });

  const recovered = recoverMutationComposition(record);
  expect(recovered.adoptedImageMarkers).toEqual([1]);
  expect(recovered.adoptedImageRanges).toEqual([{ marker: 1, start: 15, end: 24 }]);
});

// A merge that appends the recovered text moves its adopted occurrence by the
// append offset. The range must travel with it, or the repaired record would
// name an offset that now holds someone else's prose.
test("a merged recovered adoption keeps its range at the offset it lands on", () => {
  const current: ComposerComposition<InputAttachment> = {
    text: "mine ",
    attachments: [],
    skillNames: [],
    commandNames: [],
  };
  const queuedText = "[image 1] tail";
  const recovered = recoverMutationComposition(
    mutationRecord([{ type: "text", text: queuedText }], {
      composerText: queuedText,
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 0, end: 9 }],
    }),
  );

  const merged = mergeComposerCompositions(current, recovered);
  // The merge joins the two sides with a blank line: "mine " is 5 units, the
  // separator 2, so the adopted occurrence lands at 7.
  const expected = merged.text.indexOf("[image 1]");
  expect(expected).toBe(7);
  expect(merged.adoptedImageRanges).toEqual([{ marker: 1, start: expected, end: expected + 9 }]);
  expect(merged.text.slice(expected, expected + 9)).toBe("[image 1]");
});

// The record's provenance is only ever about anchors its own text spells. A
// repair that removed one retires nothing durable, so a stale number must be
// filtered rather than restored as a refusal the text no longer earns.
test("recoverMutationComposition drops adoption its text no longer spells", () => {
  const record = mutationRecord([{ type: "text", text: "prose only" }], {
    composerText: "prose only",
    adoptedImageMarkers: [1],
  });

  expect(recoverMutationComposition(record).adoptedImageMarkers).toBeUndefined();
});

// Bytes that DID travel back the marker, so a record naming it is describing a
// staged tile rather than a missing image. Restoring adoption here would refuse
// a send whose image is right there in the composer.
test("recoverMutationComposition does not adopt a marker its own attachments back", () => {
  const text = "backed [image 1]";
  const record = mutationRecord(
    [
      { type: "text", text },
      { type: "image", data: "BACKED_BYTES", mediaType: "image/png" },
    ],
    {
      composerText: text,
      attachments: [attachment(1, "backed.png")],
      adoptedImageMarkers: [1],
    },
  );

  expect(recoverMutationComposition(record).adoptedImageMarkers).toBeUndefined();
});

// The merge rule stated as what it protects: provenance belongs to the side
// that supplied the occurrence. A current-side adoption whose anchor the
// person already removed is dormant - it must not claim a literal marker in
// the queued message, because repairing that "missing" reference would delete
// prose the person wrote.
test("a dormant current-side adoption does not claim a queued literal", () => {
  const current: ComposerComposition<InputAttachment> = {
    text: "prose only",
    attachments: [],
    skillNames: [],
    commandNames: [],
    // Removed from the text, still carried: this is what an undo would restore.
    adoptedImageMarkers: [1],
  };
  const queuedText = "queued prose says [image 1]";
  const recovered = recoverMutationComposition(mutationRecord([{ type: "text", text: queuedText }]));

  const merged = mergeComposerCompositions(current, recovered);
  expect(merged.adoptedImageMarkers).toBeUndefined();
  expect(merged.text).toContain(queuedText);
});

// The same rule from the other side: a recovered adoption the merge had to
// renumber keeps its provenance at the number it actually sits on, so the
// refusal and the repair both name the occurrence whose bytes are gone.
test("a recovered adoption keeps its provenance at the number it lands on", () => {
  const current: ComposerComposition<InputAttachment> = {
    text: "mine [image 1]",
    attachments: [{ marker: 1, name: "retained.png", mediaType: "image/png", data: "RETAINED_BYTES" }],
    skillNames: [],
    commandNames: [],
  };
  const queuedText = "theirs [image 1]";
  const recovered = recoverMutationComposition(
    mutationRecord([{ type: "text", text: queuedText }], {
      composerText: queuedText,
      adoptedImageMarkers: [1],
    }),
  );

  const merged = mergeComposerCompositions(current, recovered);
  // The retained tile moves off 1, because the queued literal spells that
  // number and the tile's bytes must never back it.
  expect(merged.attachments.map((item) => item.marker)).toEqual([2]);
  // Nothing on this side claims 1 any more, so the recovered adoption keeps the
  // number its own text names.
  expect(merged.adoptedImageMarkers).toEqual([1]);
  expect(merged.text).toContain("theirs [image 1]");
});

// The allocation rule: a number a dormant adoption still names is not free.
// Reusing it would pair a fresh tile's bytes with an anchor the person did
// not stage, and the stale refusal would then block the new image.
test("nextComposerImageMarker skips a number a dormant adoption reserves", () => {
  // The person removed the anchor, so the text no longer spells 1 - without the
  // reservation the next gesture reuses it, which is the bug.
  expect(nextComposerImageMarker("kept ", [], 0)).toBe(1);
  expect(nextComposerImageMarker("kept ", [], 0, [1])).toBe(2);
});

// The current side of a merge, with a number spelled twice: one occurrence is
// the missing anchor its record located by range, the other is prose the
// person typed beside it. A queued message that also says "[image 1]" forces
// this side's adopted anchor off that number, and the rename may move ONLY the
// located occurrence. Rewriting by number silently changes the person's prose.
test("a current-side adopted rename moves only the occurrence the record located", () => {
  const currentText =
    "missing [image 1] typed [image 1] [image 2] [image 3] [image 4] [image 5] [image 6] [image 7] [image 8] [image 9] /inspect";
  const adoptedStart = currentText.indexOf("[image 1]");
  const adopted = { marker: 1, start: adoptedStart, end: adoptedStart + "[image 1]".length };
  expect(adopted).toEqual({ marker: 1, start: 8, end: 17 });
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [],
    skillNames: [],
    commandNames: [],
    mentions: [{ kind: "command", name: "inspect", offset: currentText.indexOf("/inspect") }],
    adoptedImageMarkers: [1],
    adoptedImageRanges: [adopted],
  };
  const recovered = recoverMutationComposition(mutationRecord([{ type: "text", text: "queued prose says [image 1]" }]));

  const merged = mergeComposerCompositions(current, recovered);
  const expected =
    "missing [image 10] typed [image 1] [image 2] [image 3] [image 4] [image 5] [image 6] [image 7] [image 8] [image 9] /inspect\n\nqueued prose says [image 1]";
  expect(merged.text).toBe(expected);
  // The adopted anchor follows the number it was renamed to, at the position
  // the one width-growing replacement left it.
  expect(merged.adoptedImageMarkers).toEqual([10]);
  expect(merged.adoptedImageRanges).toEqual([{ marker: 10, start: 8, end: 18 }]);
  expect(merged.text.slice(8, 18)).toBe("[image 10]");
  // ...and the literal the person typed still spells its own number, exactly
  // where it was.
  const literal = merged.text.indexOf("[image 1]", adopted.end);
  expect(literal).toBe(25);
  expect(merged.text.slice(literal, literal + "[image 1]".length)).toBe("[image 1]");
  // Exactly one +1 shift was made, so the mention past both occurrences moves
  // by one and lands on the literal "/inspect" in the merged text.
  const expectedInspect = expected.indexOf("/inspect");
  expect(expectedInspect).toBe(115);
  expect(merged.mentions).toEqual([{ kind: "command", name: "inspect", offset: expectedInspect }]);
});

// The mirror case, on the recovered side: the record it came from located its
// missing anchor by range, and the same number is spelled again as the queued
// message's own prose. The merge has to move the adopted occurrence to a free
// number, and only that occurrence - the queued literal keeps the number it
// names, and the mention past it keeps its exact position.
test("a recovered-side adopted rename moves only the occurrence the record located", () => {
  const currentText = "mine [image 1] [image 2] [image 3] [image 4] [image 5] [image 6] [image 7] [image 8] [image 9]";
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [],
    skillNames: [],
    commandNames: [],
  };
  const queuedText = "theirs [image 1] literal [image 1] /inspect";
  const adoptedStart = queuedText.indexOf("[image 1]");
  expect(adoptedStart).toBe(7);
  const recovered = recoverMutationComposition(
    mutationRecord([{ type: "text", text: queuedText }], {
      composerText: queuedText,
      composerMentions: [{ kind: "command", name: "inspect", offset: queuedText.indexOf("/inspect") }],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: adoptedStart, end: adoptedStart + "[image 1]".length }],
    }),
  );

  const merged = mergeComposerCompositions(current, recovered);
  const expected = `${currentText}\n\ntheirs [image 10] literal [image 1] /inspect`;
  expect(merged.text).toBe(expected);
  // The queued message's own literal keeps its spelling and its place.
  const literal = merged.text.indexOf("[image 1]", currentText.length);
  // Its own spelling is untouched; the only change to its offset is the one
  // the renamed occurrence before it made by growing a character.
  expect(literal).toBe(currentText.length + 2 + 26);
  expect(merged.text.slice(literal, literal + "[image 1]".length)).toBe("[image 1]");
  // One width-growing replacement, so the queued mention moved exactly one.
  const expectedInspect = expected.indexOf("/inspect");
  expect(expectedInspect).toBe(132);
  expect(merged.mentions).toEqual([{ kind: "command", name: "inspect", offset: expectedInspect }]);
  // The adopted occurrence's range moved with it and past the join.
  expect(merged.adoptedImageMarkers).toEqual([10]);
  const range = merged.adoptedImageRanges?.[0];
  if (range === undefined) throw new Error("expected the adopted occurrence to keep its provenance");
  expect(range).toEqual({ marker: 10, start: 103, end: 113 });
  expect(merged.text.slice(range.start, range.end)).toBe("[image 10]");
});

// Two renumberings in one merge, and the second cannot use the first's offsets.
// The current draft spells a backed "[image 10]" and, after it, a MISSING
// "[image 1]"; the queued message spells "[image 10]" and "[image 1]" as its
// own prose. Detaching the backed tile renames "[image 10]" to "[image 2]",
// which is one character SHORTER, so the missing anchor and everything after
// it shift left. The rename that follows must look for the missing occurrence
// at the position the text has NOW. A lookup built before the first rewrite
// names the spot it used to occupy, so the adopted occurrence is never
// renamed, its provenance is filtered away as no-longer-spelled, and Send
// delivers the missing reference as ordinary text.
test("a second rename locates its adopted occurrence after the first rewrite moved it", () => {
  const currentText = "backed [image 10] then missing [image 1]";
  const missingStart = currentText.indexOf("[image 1]");
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [{ marker: 10, name: "backed.png", mediaType: "image/png", data: "BACKED_BYTES" }],
    skillNames: [],
    commandNames: [],
    // The occurrence after the tile is the one whose bytes are gone.
    adoptedImageMarkers: [1],
    adoptedImageRanges: [{ marker: 1, start: missingStart, end: missingStart + "[image 1]".length }],
  };
  const queuedText = "queued [image 10] and [image 1]";
  const recovered = recoverMutationComposition(mutationRecord([{ type: "text", text: queuedText }]));

  const merged = mergeComposerCompositions(current, recovered);

  // The backed marker moved off the queued literal, and the missing one moved
  // off BOTH the queued number and the tile's old one.
  const expectedCurrentText = "backed [image 2] then missing [image 3]";
  expect(merged.text).toBe(`${expectedCurrentText}\n\n${queuedText}`);
  // The queued prose keeps the numbers it named, untouched and in place.
  expect(merged.text.endsWith(queuedText)).toBe(true);
  expect(merged.attachments.map((item) => item.marker)).toEqual([2]);
  // The missing occurrence still carries its provenance, at the offset it was
  // renumbered at - not the one it occupied before the tile's rewrite.
  expect(merged.adoptedImageMarkers).toEqual([3]);
  const adopted = merged.adoptedImageRanges?.[0];
  if (adopted === undefined) throw new Error("expected the missing reference to keep its provenance");
  const adoptedStart = expectedCurrentText.indexOf("[image 3]");
  expect(adopted).toEqual({ marker: 3, start: adoptedStart, end: adoptedStart + "[image 3]".length });
  expect(merged.text.slice(adopted.start, adopted.end)).toBe("[image 3]");
  // The refusal names that occurrence and not the tile that moved.
  expect(merged.adoptedImageMarkers).not.toContain(2);
});

// A file staged inline still travels with its bytes, so recovery reads it from
// the wire item. A file whose bytes live in the outbox carries only identity,
// which the ref and the item's client metadata together supply.
test("recoverMutationComposition lifts an inline file and a dehydrated file", () => {
  const record = mutationRecord(
    [
      { type: "text", text: "see [file 1] and [file 3]" },
      { type: "file", mediaType: "text/csv", name: "a.csv", data: "FILE_BYTES" },
      { type: "file", mediaType: "application/pdf", name: "b.pdf" },
    ],
    {
      composerText: "see [file 1] and [file 3]",
      attachments: [
        { presentationId: "presentation-a.csv", marker: 1, name: "a.csv", mediaType: "text/csv", kind: "file" },
        {
          presentationId: "presentation-b.pdf",
          marker: 3,
          name: "b.pdf",
          mediaType: "application/pdf",
          kind: "file",
          size: 2048,
          contentSha: "sha-b",
        },
      ],
    },
  );

  expect(recoverMutationComposition(record).attachments).toEqual([
    { marker: 1, kind: "file", mediaType: "text/csv", data: "FILE_BYTES", name: "a.csv" },
    {
      marker: 3,
      kind: "file",
      mediaType: "application/pdf",
      name: "b.pdf",
      size: 2048,
      contentSha: "sha-b",
      attachmentRefId: "presentation-b.pdf",
    },
  ]);
});

// A dehydrated image has no bytes on the wire at all. Its staged identity
// rides the item's client metadata, which recovery must read rather than
// dropping the tile.
test("recoverMutationComposition lifts a dehydrated image from item metadata", () => {
  const text = "see [image 2]";
  const record = mutationRecord(
    [
      { type: "text", text },
      {
        type: "image",
        mediaType: "image/png",
        metadata: { marker: "2", attachmentRefId: "ref-image", contentSha: "sha-image", size: "1234" },
      },
    ],
    { composerText: text },
  );

  expect(recoverMutationComposition(record).attachments).toEqual([
    { marker: 2, mediaType: "image/png", size: 1234, contentSha: "sha-image", attachmentRefId: "ref-image" },
  ]);
});

// Bytes that came back back the marker of their OWN kind. A file at marker 1
// is no evidence for an image at marker 1, so the image anchor stays missing
// and is restored as adopted.
test("recoverMutationComposition keeps an adopted [image 1] when only [file 1] is backed", () => {
  const text = "adopted [image 1] and [file 1]";
  const record = mutationRecord(
    [
      { type: "text", text },
      { type: "file", mediaType: "text/csv", name: "a.csv", data: "FILE_BYTES" },
    ],
    {
      composerText: text,
      attachments: [
        { presentationId: "presentation-a.csv", marker: 1, name: "a.csv", mediaType: "text/csv", kind: "file" },
      ],
      adoptedImageMarkers: [1],
    },
  );

  expect(recoverMutationComposition(record).adoptedImageMarkers).toEqual([1]);
});

// Renumbering is kind-qualified: the incoming image literal detaches the
// current image tile, and the file tile at the same number is a different
// attachment that no occurrence of "[image N]" names.
test("merge renumbers a colliding [image 1] without moving a [file 1] tile", () => {
  const current: ComposerComposition<InputAttachment> = {
    text: "[image 1] and [file 1]",
    attachments: [
      { marker: 1, mediaType: "image/png", data: "IMAGE", name: "a.png" },
      { marker: 1, kind: "file", mediaType: "text/csv", data: "FILE", name: "a.csv" },
    ],
    skillNames: [],
    commandNames: [],
  };
  const recovered = recoverMutationComposition(
    mutationRecord([{ type: "text", text: "queued [image 1] only" }], { composerText: "queued [image 1] only" }),
  );

  const merged = mergeComposerCompositions(current, recovered);

  expect(merged.attachments.map((item) => [item.kind ?? "image", item.marker])).toEqual([
    ["image", 2],
    ["file", 1],
  ]);
  expect(merged.text).toBe("[image 2] and [file 1]\n\nqueued [image 1] only");
});

// A recovered adoption may name a FILE anchor. Its provenance survives even
// though no image marker is adopted, and it moves off the number this side
// already spells.
test("merge keeps a recovered adopted [file 2] and renumbers it off a current literal", () => {
  const currentText = "mine [file 2]";
  const queuedText = "see [file 2]";
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [],
    skillNames: [],
    commandNames: [],
  };
  const queuedStart = queuedText.indexOf("[file 2]");
  const recovered = recoverMutationComposition(
    mutationRecord([{ type: "text", text: queuedText }], {
      composerText: queuedText,
      adoptedImageRanges: [{ kind: "file", marker: 2, start: queuedStart, end: queuedStart + "[file 2]".length }],
    }),
  );

  const merged = mergeComposerCompositions(current, recovered);

  expect(merged.text).toBe("mine [file 2]\n\nsee [file 1]");
  expect(merged.adoptedImageMarkers).toBeUndefined();
  const range = merged.adoptedImageRanges?.[0];
  if (range === undefined) throw new Error("expected the adopted file to keep its provenance");
  const start = merged.text.indexOf("[file 1]");
  expect(range).toEqual({ kind: "file", marker: 1, start, end: start + "[file 1]".length });
});

test("nextComposerImageMarker scans both image and file marker kinds", () => {
  expect(nextComposerImageMarker("a [image 1] [file 2]", [])).toBe(3);
});

// The recovered side's file tile collides with a CURRENT file tile at the same
// number. The recovered file takes a free file number and its text occurrence
// follows; the current file tile and the image tile beside it keep marker 1.
test("a colliding recovered [file 1] renumbers without detaching the current [file 1] or [image 1]", () => {
  const currentText = "[file 1] and [image 1]";
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [
      { marker: 1, kind: "file", mediaType: "text/csv", data: "CURRENT_FILE", name: "a.csv" },
      { marker: 1, mediaType: "image/png", data: "CURRENT_IMAGE", name: "a.png" },
    ],
    skillNames: [],
    commandNames: [],
  };
  const queuedText = "queued [file 1]";
  const recovered = recoverMutationComposition(
    mutationRecord(
      [
        { type: "text", text: queuedText },
        { type: "file", mediaType: "application/pdf", name: "b.pdf", data: "QUEUED_FILE" },
      ],
      {
        composerText: queuedText,
        attachments: [
          {
            presentationId: "presentation-b.pdf",
            marker: 1,
            name: "b.pdf",
            mediaType: "application/pdf",
            kind: "file",
          },
        ],
      },
    ),
  );

  const merged = mergeComposerCompositions(current, recovered);

  expect(merged.attachments.map((item) => [item.kind ?? "image", item.marker])).toEqual([
    ["file", 1],
    ["image", 1],
    ["file", 2],
  ]);
  expect(merged.text).toBe("[file 1] and [image 1]\n\nqueued [file 2]");
  expect(merged.adoptedImageMarkers).toBeUndefined();
});

// A recovered file tile colliding only with a current IMAGE tile still moves to
// a globally unused number: a staged marker is unique across kinds, so the web
// UI's kind-qualified keys never see two tiles at the same number.
test("a recovered [file 1] moves off a current [image 1] so staged markers stay unique across kinds", () => {
  const currentText = "[image 1]";
  const current: ComposerComposition<InputAttachment> = {
    text: currentText,
    attachments: [{ marker: 1, mediaType: "image/png", data: "CURRENT_IMAGE", name: "a.png" }],
    skillNames: [],
    commandNames: [],
  };
  const queuedText = "queued [file 1]";
  const recovered = recoverMutationComposition(
    mutationRecord(
      [
        { type: "text", text: queuedText },
        { type: "file", mediaType: "application/pdf", name: "b.pdf", data: "QUEUED_FILE" },
      ],
      {
        composerText: queuedText,
        attachments: [
          {
            presentationId: "presentation-b.pdf",
            marker: 1,
            name: "b.pdf",
            mediaType: "application/pdf",
            kind: "file",
          },
        ],
      },
    ),
  );

  const merged = mergeComposerCompositions(current, recovered);

  expect(merged.attachments.map((item) => [item.kind ?? "image", item.marker])).toEqual([
    ["image", 1],
    ["file", 2],
  ]);
  expect(merged.text).toBe("[image 1]\n\nqueued [file 2]");
});

test("detaching a current [image 1] for an incoming literal skips a sibling current [file 2] number", () => {
  const current: ComposerComposition<InputAttachment> = {
    text: "[image 1] and [file 2]",
    attachments: [
      { marker: 1, kind: "image", mediaType: "image/png", data: "CURRENT_IMAGE", name: "a.png" },
      { marker: 2, kind: "file", mediaType: "application/pdf", data: "CURRENT_FILE", name: "b.pdf" },
    ],
    skillNames: [],
    commandNames: [],
  };
  const recovered: RecoveredComposition<InputAttachment> = {
    text: "unrecorded [image 1]",
    attachments: [],
    skillNames: [],
    commandNames: [],
    imageReferences: "unavailable",
  };

  const merged = mergeComposerCompositions(current, recovered);

  expect(merged.attachments.map((item) => [item.kind ?? "image", item.marker])).toEqual([
    ["image", 3],
    ["file", 2],
  ]);
  expect(merged.text).toBe("[image 3] and [file 2]\n\nunrecorded [image 1]");
});

test("preserves original attachment markers with gaps when merging into an empty composer and renumbers only collisions", () => {
  // Empty composer recovering a message whose only attachment is numbered 2
  // (e.g. tile 1 was removed before send) keeps marker 2 intact.
  const recoveredGap = recoverMutationComposition(
    mutationRecord(
      [
        { type: "text", text: "see (attached file 2: notes.pdf)" },
        { type: "file", mediaType: "application/pdf", name: "notes.pdf", metadata: { marker: "2" } },
      ],
      {
        composerText: "see [file 2]",
        attachments: [
          {
            presentationId: "presentation-notes.pdf",
            marker: 2,
            name: "notes.pdf",
            mediaType: "application/pdf",
            kind: "file",
          },
        ],
      },
    ),
  );
  const intoEmpty = mergeComposerCompositions(
    { text: "", attachments: [], skillNames: [], commandNames: [] },
    recoveredGap,
  );
  expect(intoEmpty.text).toBe("see [file 2]");
  expect(intoEmpty.attachments.map((item) => [item.kind ?? "image", item.marker])).toEqual([["file", 2]]);

  // When destination already holds [image 1], recovered [image 1] collides and
  // moves to 3 while non-colliding recovered [file 2] keeps 2 without cascading.
  const current: ComposerComposition<InputAttachment> = {
    text: "draft [image 1]",
    attachments: [{ marker: 1, kind: "image", mediaType: "image/png", data: "CURRENT", name: "cur.png" }],
    skillNames: [],
    commandNames: [],
  };
  const recoveredMixed = recoverMutationComposition(
    mutationRecord(
      [
        { type: "text", text: "old [image 1] and [file 2]" },
        { type: "image", mediaType: "image/png", name: "old.png", data: "OLD_IMG", metadata: { marker: "1" } },
        { type: "file", mediaType: "application/pdf", name: "old.pdf", metadata: { marker: "2" } },
      ],
      {
        composerText: "old [image 1] and [file 2]",
        attachments: [
          { presentationId: "p-img", marker: 1, name: "old.png", mediaType: "image/png", kind: "image" },
          { presentationId: "p-pdf", marker: 2, name: "old.pdf", mediaType: "application/pdf", kind: "file" },
        ],
      },
    ),
  );
  const intoOccupied = mergeComposerCompositions(current, recoveredMixed);
  expect(intoOccupied.attachments.map((item) => [item.kind ?? "image", item.marker])).toEqual([
    ["image", 1],
    ["image", 3],
    ["file", 2],
  ]);
  expect(intoOccupied.text).toBe("draft [image 1]\n\nold [image 3] and [file 2]");
});
