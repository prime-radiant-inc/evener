import type { AttachmentKind } from "./attachmentLimits";
import { type ComposerMention, canonicalSkillNames, type InputAttachment } from "./composerInput";
import type { MutationAttachmentRef, MutationRecord } from "./state/mutation/records";
import {
  type AttachmentMarkerRange,
  adoptedMarkerRanges,
  attachmentMarkerKey,
  attachmentMarkerPattern,
  attachmentMarkerRanges,
  imageMarkerNumbersOf,
  markerText,
  parseAttachmentMarkerKey,
  validMarkerRanges,
} from "./textareaMarkers";
import type { InputItem } from "./types.gen";

export interface ComposerComposition<A extends { marker: number; kind?: AttachmentKind }> {
  text: string;
  attachments: A[];
  skillNames: string[];
  commandNames: string[];
  mentions?: ComposerMention[];
  /**
   * Markers whose occurrences in THIS text came from another writer's draft
   * rather than from this composition's own staging. They belong to no
   * attachment here: the bytes never travelled with the text, so a tile at the
   * same number is a different image (see the web composer's
   * unbackedImageMarkersIn). A merge must leave them alone when it detaches a
   * tile from a number an incoming literal also spells, or the renumber would
   * rewrite the adopted prose into a reference carrying somebody else's bytes.
   *
   * Image markers only, for compatibility with records that predate file
   * attachments; a file adoption is named by adoptedImageRanges alone.
   */
  adoptedImageMarkers?: readonly number[];
  /**
   * Those same occurrences by EXACT UTF-16 position. A number alone cannot
   * tell an adopted "[image 1]" from an identical literal the person typed
   * beside it, so the repair offered on restore would delete the first
   * spelling. Absent on records written before ranges existed; a reader then
   * marks every occurrence of an adopted number, exactly as those builds did.
   * A range's kind separates an adopted "[image 1]" from a "[file 1]".
   */
  adoptedImageRanges?: readonly AttachmentMarkerRange[];
}

export interface RecoveredComposition<A extends { marker: number; kind?: AttachmentKind }>
  extends ComposerComposition<A> {
  imageReferences: "recorded" | "unavailable";
}

function recordInput(record: MutationRecord): InputItem[] {
  return Array.isArray(record.payload.input) ? (record.payload.input as InputItem[]) : [];
}

function inputNames(input: readonly InputItem[], type: "skill" | "command"): string[] {
  return canonicalSkillNames(
    input.flatMap((item) => (item.type === type && typeof item.name === "string" ? [item.name] : [])),
  );
}

function inputText(input: readonly InputItem[]): { text: string; mentions?: ComposerMention[] } {
  const items = input.filter(
    (item): item is InputItem & { text: string } => item.type === "text" && typeof item.text === "string",
  );
  const text = items.map((item) => item.text).join("\n");
  if (!items.some((item) => item.mentions !== undefined)) return { text };

  let itemOffset = 0;
  const mentions: ComposerMention[] = [];
  for (const [index, item] of items.entries()) {
    if (index > 0) itemOffset += 1;
    for (const mention of item.mentions ?? []) {
      if (mention.kind !== "skill" && mention.kind !== "command") continue;
      mentions.push({ kind: mention.kind, name: mention.name, offset: itemOffset + mention.offset });
    }
    itemOffset += item.text.length;
  }
  return { text, mentions };
}

function numericMetadata(value: string | undefined): number | undefined {
  if (value === undefined) return undefined;
  const number = Number(value);
  return Number.isFinite(number) ? number : undefined;
}

// A marker is a positive whole number; a size is any non-negative byte count.
// An empty string parses as 0, which is a real size but never a marker.
function metadataMarker(value: string | undefined): number | undefined {
  const number = numericMetadata(value);
  return number !== undefined && Number.isSafeInteger(number) && number >= 1 ? number : undefined;
}

function metadataSize(value: string | undefined): number | undefined {
  const number = numericMetadata(value);
  return number !== undefined && number >= 0 ? number : undefined;
}

/** One input item as the composer staged it.
 *
 * An inline item still carries its bytes. A dehydrated one carries only
 * identity: the outbox ref names the staged bytes, and the item's client
 * metadata carries the marker and content hash the wire hydration boundary
 * would otherwise have dropped. */
function recoveredAttachment(
  item: InputItem,
  ref: MutationAttachmentRef | undefined,
  ordinal: number,
): InputAttachment | undefined {
  const metadata = item.metadata;
  const kind: AttachmentKind | undefined = item.type === "file" ? "file" : undefined;
  const marker = ref?.marker ?? metadataMarker(metadata?.marker) ?? ordinal;
  const mediaType =
    item.mediaType ?? ref?.mediaType ?? (item.type === "file" ? "application/octet-stream" : "image/png");
  const name = item.name ?? ref?.name;
  if (typeof item.data === "string") {
    return {
      marker,
      ...(kind === undefined ? {} : { kind }),
      mediaType,
      data: item.data,
      ...(name === undefined ? {} : { name }),
    };
  }
  const size = ref?.size ?? metadataSize(metadata?.size);
  const contentSha = ref?.contentSha ?? (metadata?.contentSha === "" ? undefined : metadata?.contentSha);
  const attachmentRefId =
    (metadata?.attachmentRefId === "" ? undefined : metadata?.attachmentRefId) ?? ref?.presentationId;
  if (ref === undefined && attachmentRefId === undefined && contentSha === undefined && size === undefined) {
    // A dataless item with no identity at all is not a staged attachment: the
    // record holds nothing to pair with a tile.
    return undefined;
  }
  return {
    marker,
    ...(kind === undefined ? {} : { kind }),
    mediaType,
    ...(name === undefined ? {} : { name }),
    ...(size === undefined ? {} : { size }),
    ...(contentSha === undefined ? {} : { contentSha }),
    ...(attachmentRefId === undefined ? {} : { attachmentRefId }),
  };
}

export function recoverMutationComposition<A extends MutationAttachmentRef = MutationAttachmentRef>(
  record: MutationRecord<A>,
): RecoveredComposition<InputAttachment> {
  const input = recordInput(record);
  const fallback = inputText(input);
  let ordinal = 0;
  const attachments = input.flatMap((item): InputAttachment[] => {
    if (item.type !== "image" && item.type !== "file") return [];
    const index = ordinal++;
    const recovered = recoveredAttachment(item, record.attachments[index], index + 1);
    return recovered === undefined ? [] : [recovered];
  });
  const hasComposerSnapshot = record.composerText !== undefined;
  const mentions = hasComposerSnapshot ? record.composerMentions : fallback.mentions;
  const adoption = adoptedInRecord(record, hasComposerSnapshot, attachments);

  return {
    text: record.composerText ?? fallback.text,
    attachments,
    skillNames: inputNames(input, "skill"),
    commandNames: inputNames(input, "command"),
    ...(mentions !== undefined ? { mentions: mentions.map((mention) => ({ ...mention })) } : {}),
    ...(adoption.markers.length > 0 ? { adoptedImageMarkers: adoption.markers } : {}),
    ...(adoption.ranges.length > 0 ? { adoptedImageRanges: adoption.ranges } : {}),
    imageReferences: hasComposerSnapshot ? "recorded" : "unavailable",
  };
}

function attachmentKindOf(kind: AttachmentKind | undefined): AttachmentKind {
  return kind ?? "image";
}

function keyKind(key: string): AttachmentKind {
  return parseAttachmentMarkerKey(key).kind;
}

function keyMarker(key: string): number {
  return parseAttachmentMarkerKey(key).marker;
}

/** The adopted anchors this record's composition carries.
 *
 * The durable provenance is the one fact that survives a reload; a record an
 * older build wrote has none, and its markers are prose (the same rule the
 * draft's own stagedImageMarkers follows). Intersected with what the text
 * still spells and with the attachments that did NOT travel: a marker this
 * record holds bytes for is backed here, so the reader has no missing
 * reference to refuse - which is also what keeps a legitimate recovered tile
 * sendable. Backing is matched by KIND and number: a file at marker 1 says
 * nothing about an image at marker 1. */
function adoptedInRecord(
  record: MutationRecord,
  hasComposerSnapshot: boolean,
  attachments: readonly InputAttachment[],
): { markers: number[]; ranges: AttachmentMarkerRange[] } {
  const adopted = record.adoptedImageMarkers;
  const storedRanges = record.adoptedImageRanges;
  if ((adopted === undefined || adopted.length === 0) && (storedRanges === undefined || storedRanges.length === 0)) {
    return { markers: [], ranges: [] };
  }
  // Without a composer snapshot the text is the wire's own translation, so no
  // occurrence in it is the anchor anybody staged.
  if (!hasComposerSnapshot) return { markers: [], ranges: [] };
  const text = record.composerText ?? "";
  const backed = new Set(attachments.map((attachment) => attachmentMarkerKey(attachment.kind, attachment.marker)));
  // Ranges first: an occurrence a tile backs is not missing here, so its range
  // is dropped - and dropping ONE spelling's range must not fall back to
  // marking every occurrence of that number.
  // adoptedMarkerRanges already validates every range against `text`.
  const ranges = adoptedMarkerRanges(text, adopted, storedRanges).filter(
    (range) => !backed.has(attachmentMarkerKey(range.kind, range.marker)),
  );
  return {
    markers: imageMarkerNumbersOf(ranges),
    ranges,
  };
}

interface MarkerShift {
  offset: number;
  delta: number;
}

type MarkersByKind = Map<AttachmentKind, Set<number>>;

function kindMarkers(markers: MarkersByKind, kind: AttachmentKind): Set<number> {
  let set = markers.get(kind);
  if (set === undefined) {
    set = new Set();
    markers.set(kind, set);
  }
  return set;
}

function markerNumbersByKind(text: string): MarkersByKind {
  const markers: MarkersByKind = new Map();
  for (const range of attachmentMarkerRanges(text)) {
    kindMarkers(markers, attachmentKindOf(range.kind)).add(range.marker);
  }
  return markers;
}

/** The numbers in use per kind: what `text` spells, what `attachments` carry,
 * and the literal keys another writer's draft names. */
function usedMarkers(
  text: string,
  attachments: readonly { marker: number; kind?: AttachmentKind }[],
  keys: Iterable<string>,
): MarkersByKind {
  const markers = markerNumbersByKind(text);
  for (const attachment of attachments) {
    kindMarkers(markers, attachmentKindOf(attachment.kind)).add(attachment.marker);
  }
  for (const key of keys) {
    kindMarkers(markers, keyKind(key)).add(keyMarker(key));
  }
  return markers;
}

/** Where `offset` lands after every shift that starts before it. A shift AT the
 * offset is excluded: it describes a literal rewritten from that point on, so
 * the offset already sits after the change. */
function foldedShift(offset: number, shifts: readonly MarkerShift[]): number {
  return shifts.filter((shift) => shift.offset < offset).reduce((delta, shift) => delta + shift.delta, 0);
}

function nextUnusedMarker(used: Set<number>): number {
  let marker = 1;
  while (used.has(marker)) marker += 1;
  used.add(marker);
  return marker;
}

/** Rewrite marker occurrences one at a time, letting `choose` decide each one
 * from its kind, number and exact position. A shift is recorded only where a
 * replacement actually happened, at the offset it replaced, so mention and
 * adopted-range offsets move by the edits the text really took. */
function remapAttachmentOccurrences(
  text: string,
  choose: (kind: AttachmentKind, marker: number, start: number, end: number) => number | undefined,
): { text: string; shifts: MarkerShift[] } {
  const shifts: MarkerShift[] = [];
  let out = "";
  let last = 0;
  let changed = false;
  for (const match of text.matchAll(attachmentMarkerPattern())) {
    const kind = match[1] as AttachmentKind;
    const marker = Number(match[2]);
    const start = match.index ?? 0;
    const end = start + match[0].length;
    const target = choose(kind, marker, start, end);
    if (target === undefined) continue;
    const replacement = markerText(target, kind);
    if (replacement === match[0]) continue;
    out += text.slice(last, start) + replacement;
    last = end;
    changed = true;
    if (replacement.length !== match[0].length)
      shifts.push({ offset: start, delta: replacement.length - match[0].length });
  }
  if (!changed) return { text, shifts: [] };
  return { text: out + text.slice(last), shifts };
}

function remapAttachmentMarkers(
  text: string,
  mapping: ReadonlyMap<string, number>,
): { text: string; shifts: MarkerShift[] } {
  return remapAttachmentOccurrences(text, (kind, marker) => mapping.get(attachmentMarkerKey(kind, marker)));
}

/** The occurrences `ranges` locate, keyed by kind+number and position, and the
 * kind+number pairs they locate at all. A pair with a located occurrence has
 * prose beside it that a rename must leave alone; a pair with no located
 * occurrence at all came from a caller that named no positions, and only then
 * does that pair fall back to a number-wide rewrite. */
function locatedOccurrences(
  text: string,
  ranges: readonly AttachmentMarkerRange[],
): { keys: Set<string>; pairs: Set<string> } {
  const valid = validMarkerRanges(text, ranges);
  const keys = new Set<string>();
  const pairs = new Set<string>();
  for (const range of valid) {
    const pair = attachmentMarkerKey(range.kind, range.marker);
    keys.add(`${pair}:${range.start}:${range.end}`);
    pairs.add(pair);
  }
  return { keys, pairs };
}

/** Rename the adopted occurrences only where `ranges` locates them.
 *
 * An adopted pair can be spelled twice in one text: once by the anchor whose
 * bytes are gone, once by prose the person typed beside it. The provenance
 * record says WHICH spelling is the anchor, so a rename that keeps the pair
 * meaningful moves that occurrence and leaves the person's text exactly as
 * they wrote it. A pair-wide rewrite would silently change their prose and
 * shift every mention past it by the wrong amount.
 *
 * The located pairs distinguish the two caller generations: a pair no range
 * locates has no position to respect (a record from before ranges existed),
 * and every occurrence of it is the anchor, as those builds read it. */
function remapAdoptedOccurrences(
  text: string,
  ranges: readonly AttachmentMarkerRange[],
  mapping: ReadonlyMap<string, number>,
): { text: string; shifts: MarkerShift[] } {
  if (mapping.size === 0) return { text, shifts: [] };
  const located = locatedOccurrences(text, ranges);
  return remapAttachmentOccurrences(text, (kind, marker, start, end) => {
    const pair = attachmentMarkerKey(kind, marker);
    const target = mapping.get(pair);
    if (target === undefined) return undefined;
    if (located.pairs.has(pair) && !located.keys.has(`${pair}:${start}:${end}`)) return undefined;
    return target;
  });
}

function shiftedMentions(
  mentions: readonly ComposerMention[] | undefined,
  shifts: readonly MarkerShift[],
  appendOffset = 0,
): ComposerMention[] {
  return (mentions ?? []).map((mention) => ({
    ...mention,
    offset: mention.offset + appendOffset + foldedShift(mention.offset, shifts),
  }));
}

/** An adopted range after a rename rewrote the text it names.
 *
 * A rename only rewrites digits, so a same-width rename leaves every offset
 * alone; a width change contributes a shift at its own offset, folded in
 * exactly as a mention's offset is. The range's own pair is looked up in
 * `remapping`, and its end is recomputed from the new literal's length -
 * which is why a shift AT the range's start is excluded rather than added. */
function shiftedAdoptedRanges(
  before: string,
  after: string,
  ranges: readonly AttachmentMarkerRange[],
  remapping: ReadonlyMap<string, number>,
  shifts: readonly MarkerShift[],
): AttachmentMarkerRange[] {
  const valid = validMarkerRanges(before, ranges);
  if (valid.length === 0) return [];
  const shifted = valid.map((range) => {
    const marker = remapping.get(attachmentMarkerKey(range.kind, range.marker)) ?? range.marker;
    const start = range.start + foldedShift(range.start, shifts);
    const end = start + markerText(marker, range.kind).length;
    return range.kind === undefined ? { marker, start, end } : { kind: range.kind, marker, start, end };
  });
  return validMarkerRanges(after, shifted);
}

export function mergeComposerCompositions<A extends { marker: number; kind?: AttachmentKind }>(
  current: ComposerComposition<A>,
  recovered: RecoveredComposition<A>,
): ComposerComposition<A> {
  let currentText = current.text;
  let currentAttachments = [...current.attachments];
  let currentMentions = current.mentions?.map((mention) => ({ ...mention }));
  // This side's adopted occurrences by position, carried through every rewrite
  // below. A range the rewrites do not touch keeps its offset; a rename moves
  // it; an occurrence the rewrite does not spell in its new text is dropped
  // by validMarkerRanges.
  let currentAdoptedRanges = adoptedMarkerRanges(current.text, current.adoptedImageMarkers, current.adoptedImageRanges);
  const currentAdoptedKeys = new Set(
    currentAdoptedRanges.map((range) => attachmentMarkerKey(range.kind, range.marker)),
  );
  const recoveredAttachmentKeys = new Set(
    recovered.attachments.map((attachment) => attachmentMarkerKey(attachment.kind, attachment.marker)),
  );
  const literalKeys = new Set(
    attachmentMarkerRanges(recovered.text)
      .map((range) => attachmentMarkerKey(range.kind, range.marker))
      .filter((key) => recovered.imageReferences === "unavailable" || !recoveredAttachmentKeys.has(key)),
  );

  if (literalKeys.size > 0) {
    const used = usedMarkers(currentText, currentAttachments, literalKeys);
    const spentNumbers = new Set<number>([...kindMarkers(used, "image"), ...kindMarkers(used, "file")]);
    const currentMapping = new Map<string, number>();
    for (const attachment of currentAttachments) {
      const key = attachmentMarkerKey(attachment.kind, attachment.marker);
      if (literalKeys.has(key) && !currentMapping.has(key)) {
        const next = nextUnusedMarker(spentNumbers);
        kindMarkers(used, attachmentKindOf(attachment.kind)).add(next);
        currentMapping.set(key, next);
      }
    }
    if (currentMapping.size > 0) {
      // Only an occurrence this composition's own staging wrote belongs to the
      // tile being detached. An adopted occurrence at the same pair is another
      // writer's prose: leaving it spelled keeps the send-time check refusing
      // THAT occurrence, and keeps an incoming literal's repair from deleting
      // the wrong text. The tile still moves, so an incoming literal can never
      // be paired with this tile's bytes.
      const ownedMapping = new Map([...currentMapping].filter(([key]) => !currentAdoptedKeys.has(key)));
      const remapped = remapAttachmentMarkers(currentText, ownedMapping);
      const before = currentText;
      currentText = remapped.text;
      currentMentions = shiftedMentions(currentMentions, remapped.shifts);
      currentAdoptedRanges = shiftedAdoptedRanges(
        before,
        currentText,
        currentAdoptedRanges,
        new Map(),
        remapped.shifts,
      );
      currentAttachments = currentAttachments.map((attachment) => {
        const marker = currentMapping.get(attachmentMarkerKey(attachment.kind, attachment.marker));
        return marker === undefined ? attachment : { ...attachment, marker };
      });
    }
  }

  // An adopted occurrence at a pair an incoming literal also spells is the one
  // case a number cannot settle: the text would hold two occurrences of
  // "[image N]" with different owners, and the repair that removes the missing
  // one would find whichever came first. The adopted occurrence has no bytes
  // anywhere, so its number carries no meaning worth keeping - move it to a
  // free one. The refusal follows it there, and the incoming prose keeps the
  // number it actually names. The pair's kind keeps a "[file 1]" from forcing
  // an unrelated "[image 1]" move.
  const spelledHere = markerNumbersByKind(currentText);
  const adoptedCollisions = new Set(
    [...currentAdoptedKeys].filter(
      (key) => literalKeys.has(key) && kindMarkers(spelledHere, keyKind(key)).has(keyMarker(key)),
    ),
  );
  let adoptedAfterMerge = new Set(currentAdoptedKeys);
  if (adoptedCollisions.size > 0) {
    // The ranges are already in the current text's coordinates, which is the
    // text the rename reads.
    const used = usedMarkers(currentText, currentAttachments, literalKeys);
    const adoptedMapping = new Map<string, number>();
    for (const key of adoptedCollisions) {
      adoptedMapping.set(key, nextUnusedMarker(kindMarkers(used, keyKind(key))));
    }
    // The rename may move only the occurrence the provenance located. A
    // literal the person typed at the same number is their prose: rewriting it
    // would change their text, and a shift the text did not take would move
    // every mention past it by a length nobody typed.
    const remapped = remapAdoptedOccurrences(currentText, currentAdoptedRanges, adoptedMapping);
    const before = currentText;
    currentText = remapped.text;
    currentMentions = shiftedMentions(currentMentions, remapped.shifts);
    currentAdoptedRanges = shiftedAdoptedRanges(
      before,
      currentText,
      currentAdoptedRanges,
      adoptedMapping,
      remapped.shifts,
    );
    adoptedAfterMerge = new Set(
      [...currentAdoptedKeys].map((key) => {
        const marker = adoptedMapping.get(key);
        return marker === undefined ? key : attachmentMarkerKey(keyKind(key), marker);
      }),
    );
  }

  const used = usedMarkers(currentText, currentAttachments, literalKeys);
  // A staged attachment's number is unique across the whole composition, not
  // per kind: a recovered "[file 1]" and a staged "[image 1]" must not share a
  // number, because the web UI keys tiles by kind and number together.
  const spentNumbers = new Set<number>([...kindMarkers(used, "image"), ...kindMarkers(used, "file")]);
  const recoveredMapping = new Map<string, number>();
  // Preserve each recovered attachment's original marker whenever it does not
  // collide with the destination draft or an earlier recovered attachment, so
  // editing a delivery-uncertain row with a gap in its numbering keeps the
  // same composition and original clientMutationId on unchanged resend.
  for (const attachment of recovered.attachments) {
    const key = attachmentMarkerKey(attachment.kind, attachment.marker);
    if (recoveredMapping.has(key)) continue;
    if (Number.isInteger(attachment.marker) && attachment.marker >= 1 && !spentNumbers.has(attachment.marker)) {
      spentNumbers.add(attachment.marker);
      recoveredMapping.set(key, attachment.marker);
    }
  }
  const recoveredAttachments = recovered.attachments.map((attachment) => {
    const key = attachmentMarkerKey(attachment.kind, attachment.marker);
    let marker = recoveredMapping.get(key);
    if (marker === undefined) {
      marker = nextUnusedMarker(spentNumbers);
      recoveredMapping.set(key, marker);
    }
    kindMarkers(used, attachmentKindOf(attachment.kind)).add(marker);
    return { ...attachment, marker };
  });
  // The recovered side's OWN adoption travels with its own text: those
  // occurrences are ones that side's writer could not back, so they take the
  // same renumbering its attachments took. A pair this side already spells -
  // in its text or as a tile's marker - belongs to this side's occurrence, so
  // the recovered one moves off it, the mirror of the current side's rule.
  const recoveredRanges = adoptedMarkerRanges(
    recovered.text,
    recovered.adoptedImageMarkers,
    recovered.adoptedImageRanges,
  );
  const recoveredAdoptedKeys = new Set<string>();
  if (recovered.imageReferences === "recorded") {
    const recoveredSpelled = markerNumbersByKind(recovered.text);
    const currentUsed = usedMarkers(currentText, currentAttachments, []);
    const handledKeys = new Set<string>();
    for (const range of recoveredRanges) {
      const key = attachmentMarkerKey(range.kind, range.marker);
      if (handledKeys.has(key)) continue;
      handledKeys.add(key);
      if (!kindMarkers(recoveredSpelled, keyKind(key)).has(keyMarker(key))) continue;
      // Its bytes travelled with this record, so nothing is missing here.
      if (recoveredMapping.has(key)) continue;
      const kind = keyKind(key);
      const spent = kindMarkers(currentUsed, kind);
      const target = spent.has(keyMarker(key)) ? nextUnusedMarker(kindMarkers(used, kind)) : keyMarker(key);
      kindMarkers(currentUsed, kind).add(target);
      kindMarkers(used, kind).add(target);
      recoveredMapping.set(key, target);
      recoveredAdoptedKeys.add(attachmentMarkerKey(kind, target));
    }
  }
  // The recovered side renumbers through the same rule as the current side:
  // its own adoption may only move the occurrences its record located. A tile
  // marker in the same map is rewritten everywhere, because each of its
  // spellings is that tile's anchor; an adopted pair with no located
  // occurrence at all (a record from before ranges existed) keeps the
  // number-wide reading, which is what those builds did.
  const remappedRecovered =
    recovered.imageReferences === "recorded"
      ? remapAdoptedOccurrences(recovered.text, recoveredRanges, recoveredMapping)
      : { text: recovered.text, shifts: [] };
  const appendOffset = currentText.length > 0 && remappedRecovered.text.length > 0 ? currentText.length + 2 : 0;
  const text =
    currentText.length > 0 && remappedRecovered.text.length > 0
      ? `${currentText}\n\n${remappedRecovered.text}`
      : currentText || remappedRecovered.text;
  const hasMentions = current.mentions !== undefined || recovered.mentions !== undefined;
  const mentions = hasMentions
    ? [...(currentMentions ?? []), ...shiftedMentions(recovered.mentions, remappedRecovered.shifts, appendOffset)]
    : undefined;

  // Adoption is scoped to the side that supplied its occurrence. A dormant
  // record on this side - an anchor the person removed while the record kept
  // its provenance for an undo - names an occurrence THIS text no longer has,
  // so it must never latch onto one the recovered message brought: that prose
  // is somebody else's, and the repair that deletes the "missing" reference
  // would delete the queued text instead. Keeping each side's record to its
  // own occurrences is what makes the refusal follow the anchor rather than
  // the number.
  const currentSpelled = markerNumbersByKind(currentText);
  const imageMarkers = [
    ...[...adoptedAfterMerge]
      .filter((key) => keyKind(key) === "image" && kindMarkers(currentSpelled, "image").has(keyMarker(key)))
      .map((key) => keyMarker(key)),
    ...[...recoveredAdoptedKeys].filter((key) => keyKind(key) === "image").map((key) => keyMarker(key)),
  ];
  const adoptedImageMarkers = [...new Set(imageMarkers)].sort((left, right) => left - right);
  // The ranges, from the same two sides. The recovered side's are first
  // expressed in ITS OWN text (renumbered with its attachments and adoption),
  // then moved past the join - which is the only step that changes their
  // offsets without changing their text. A file adoption keeps its range even
  // when no image marker is adopted, so the bare markers stay image-only.
  const recoveredOwnedRanges =
    recovered.imageReferences === "recorded"
      ? shiftedAdoptedRanges(
          recovered.text,
          remappedRecovered.text,
          recoveredRanges.filter((range) => {
            const key = attachmentMarkerKey(range.kind, range.marker);
            const target = recoveredMapping.get(key) ?? range.marker;
            return recoveredAdoptedKeys.has(attachmentMarkerKey(range.kind, target));
          }),
          recoveredMapping,
          remappedRecovered.shifts,
        )
      : [];
  const adoptedRanges = validMarkerRanges(text, [
    ...currentAdoptedRanges.filter((range) =>
      kindMarkers(currentSpelled, attachmentKindOf(range.kind)).has(range.marker),
    ),
    ...recoveredOwnedRanges.map((range) => ({
      ...range,
      start: range.start + appendOffset,
      end: range.end + appendOffset,
    })),
  ]);
  return {
    text,
    attachments: [...currentAttachments, ...recoveredAttachments],
    skillNames: canonicalSkillNames([...current.skillNames, ...recovered.skillNames]),
    commandNames: canonicalSkillNames([...current.commandNames, ...recovered.commandNames]),
    ...(mentions !== undefined ? { mentions } : {}),
    ...(adoptedImageMarkers.length > 0 ? { adoptedImageMarkers } : {}),
    ...(adoptedRanges.length > 0 ? { adoptedImageRanges: adoptedRanges } : {}),
  };
}

export function nextComposerImageMarker(
  text: string,
  attachments: readonly { marker: number }[],
  highWaterMark = 0,
  reservedMarkers: readonly number[] = [],
): number {
  // A reserved number is one a staged image may not take: the draft's own
  // dormant adoption record still names it, so a new tile there would be
  // refused as the missing image it is not. Reservations are skipped, never
  // claimed.
  const used = new Set([
    ...attachmentMarkerRanges(text).map((range) => range.marker),
    ...attachments.map((attachment) => attachment.marker),
    ...reservedMarkers,
  ]);
  let marker = Math.max(highWaterMark, ...attachments.map((attachment) => attachment.marker), 0) + 1;
  while (used.has(marker)) marker += 1;
  return marker;
}
