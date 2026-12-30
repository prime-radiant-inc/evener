import {
  adoptedMarkerRanges,
  attachmentMarkerRanges,
  type ComposerMention,
  canonicalSkillNames,
  completeFileMentionAt,
  completeSkillReferenceAt,
  type ImageMarkerRange,
  imageMarkerNumbersOf,
  markerText,
  reconcileComposerMentions,
  reconcileMarkerRanges,
  sharedPrefixLength,
  sharedSuffixLength,
  type TextSplice,
  validMarkerRanges,
} from "@evener/appwire-client";
import { type Node as ProseMirrorNode, Schema } from "prosemirror-model";

export {
  completeSkillReferenceAt,
  type ImageMarkerRange,
  isSkillTokenCharacter,
  sharedPrefixLength,
  sharedSuffixLength,
} from "@evener/appwire-client";

export interface SkillEditorValue {
  text: string;
  skillNames: string[];
  commandNames?: string[];
  mentions?: ComposerMention[];
  /** The "[image N]" occurrences in `text` whose image this value's writer
   * staged but whose bytes this composer does not hold. Carried as an
   * attachment atom (staged: false) rather than a number list alone, so it
   * lives in the editor's own history: deleting the occurrence removes it,
   * and an undo that restores the occurrence restores the provenance with
   * it. A marker the person types is a plain text node and never enters this
   * set. */
  adoptedImageMarkers?: number[];
  /** Those same occurrences by EXACT UTF-16 position. A number alone cannot
   * distinguish an adopted "[image 1]" from an identical literal beside it, so
   * the repair that offers to delete the missing reference would delete the
   * first spelling - the person's own prose. Derived from the marks on every
   * serialize, so it agrees with the document; `adoptedImageMarkers` stays as
   * the marker-number view of the same set for readers that only ask whether
   * any occurrence of a number is unbacked. */
  adoptedImageRanges?: ImageMarkerRange[];
  /** The "[image N]" occurrences this composer STAGED itself, by exact UTF-16
   * position - the mirror fact to `adoptedImageRanges`, for anchors whose bytes
   * this source still holds.
   *
   * A number alone cannot say WHICH spelling a staging gesture wrote. The
   * record outlives the bytes: a reload holds no tiles, so a record naming only
   * a number makes a reader mark every occurrence of it, including a literal
   * the person typed beside the anchor - and one repair press then deletes
   * their prose. Naming the occurrence keeps the two apart.
   *
   * Like the adopted side, this is stored in the ProseMirror document as
   * attachment atoms (staged: true) and serialized back into ranges by
   * `serializeSkillDocument`, so undo and ordinary edits keep exact positions.
   * `SkillEditor` reconciles the atoms in place (`addToHistory: false`) and
   * `sameEditorValue` ignores them so position updates never rebuild the
   * document or disturb undo history. */
  stagedImageRanges?: ImageMarkerRange[];
}

/** Flat inline content: newlines are text, and skills occupy one document position. */
export const skillSchema = new Schema({
  nodes: {
    doc: { content: "inline*", whitespace: "pre" },
    text: { group: "inline" },
    command: {
      inline: true,
      group: "inline",
      atom: true,
      selectable: false,
      attrs: { name: {} },
      toDOM: (node) => [
        "span",
        { "data-command-name": node.attrs.name, contenteditable: "false" },
        `/${node.attrs.name}`,
      ],
      leafText: (node) => `/${node.attrs.name}`,
    },
    skill: {
      inline: true,
      group: "inline",
      atom: true,
      selectable: false,
      attrs: { name: {} },
      toDOM: (node) => [
        "span",
        { "data-skill-name": node.attrs.name, contenteditable: "false" },
        `/${node.attrs.name}`,
      ],
      leafText: (node) => `/${node.attrs.name}`,
    },
    // A file inclusion picked from the @ completion menu. Its serialized label
    // is the whole mention text (`@path`, or `@"path with spaces"`), so the
    // submitted text is exactly what a plain splice would have produced. The
    // label rides attrs.name for uniformity with skill/command atoms; only the
    // label length differs (no added slash), which atomLabelLength owns.
    file: {
      inline: true,
      group: "inline",
      atom: true,
      selectable: false,
      attrs: { name: {} },
      toDOM: (node) => ["span", { "data-file-name": node.attrs.name, contenteditable: "false" }, node.attrs.name],
      leafText: (node) => node.attrs.name,
    },
    // An inline reference to one recorded attachment occurrence. It is an
    // indivisible atom like the other chips, so the caret cannot enter it and
    // Backspace removes it whole; its serialized label is the exact marker
    // literal, so wire text, drafts and queue entries stay byte-identical to
    // what a plain splice produced. The node view hides the label's brackets
    // and capitalizes the rest, so the chip reads "Image 1" while its DOM
    // text remains the wire literal copy and serialization report.
    attachment: {
      inline: true,
      group: "inline",
      atom: true,
      selectable: false,
      attrs: { marker: {}, kind: { default: "image" }, staged: { default: true } },
      toDOM: (node) => [
        "span",
        {
          "data-attachment-marker": String(node.attrs.marker),
          "data-attachment-kind": attachmentKindOf(node),
          contenteditable: "false",
        },
        atomLabel(node),
      ],
      leafText: atomLabel,
    },
  },
});

/** The attachment kind an atom's attrs name: "image" unless they say "file". */
export function attachmentKindOf(node: ProseMirrorNode): "image" | "file" {
  return node.attrs.kind === "file" ? "file" : "image";
}

/** An attachment atom for one recorded occurrence. `staged` says whether
 * this composer holds the bytes the occurrence names; an adopted occurrence
 * (staged: false) names an upload some other writer staged. */
export function attachmentNode(range: ImageMarkerRange, staged: boolean): ProseMirrorNode {
  return skillSchema.nodes.attachment.create({
    marker: range.marker,
    ...(range.kind === "file" ? { kind: "file" } : {}),
    staged,
  });
}

/** One attachment atom in the document: its identity, the document position
 * of the atom node itself, and the UTF-16 span its serialized literal
 * occupies. */
export interface AttachmentAtomSpan extends ImageMarkerRange {
  /** Whether this composer holds the bytes the occurrence names. */
  staged: boolean;
  /** Document position of the atom node. */
  pos: number;
}

/** The serialized text of `doc` plus every attachment atom's span and every
 * skill/command/file atom's mention, from one walk so the three can never
 * disagree; an atom is whole by construction, so unlike the old marks there
 * is no fragment to judge. */
export function attachmentSnapshot(doc: ProseMirrorNode): {
  text: string;
  spans: AttachmentAtomSpan[];
  mentions: ComposerMention[];
} {
  const spans: AttachmentAtomSpan[] = [];
  const mentions: ComposerMention[] = [];
  let text = "";
  doc.forEach((node, position) => {
    if (node.isText) {
      text += node.text ?? "";
      return;
    }
    if (node.type.name === "attachment") {
      const label = markerText(Number(node.attrs.marker), attachmentKindOf(node));
      spans.push({
        marker: Number(node.attrs.marker),
        ...(node.attrs.kind === "file" ? { kind: "file" as const } : {}),
        staged: node.attrs.staged !== false,
        pos: position,
        start: text.length,
        end: text.length + label.length,
      });
      text += label;
      return;
    }
    mentions.push({ kind: atomKind(node), name: node.attrs.name, offset: text.length });
    text += atomLabel(node);
  });
  return { text, spans, mentions };
}

/** Every attachment atom with its serialized span, in document order. */
export function attachmentAtomSpans(doc: ProseMirrorNode): AttachmentAtomSpan[] {
  return attachmentSnapshot(doc).spans;
}

/** The recorded attachment occurrences in `adopted` and `staged` as one
 * list, in serialized order. A span both records claim belongs to the one
 * that backs it: staged wins. */
export function recordedAttachmentSpans(
  adopted: readonly ImageMarkerRange[],
  staged: readonly ImageMarkerRange[],
): Array<ImageMarkerRange & { staged: boolean }> {
  const recorded = new Map<string, ImageMarkerRange & { staged: boolean }>();
  for (const range of adopted) recorded.set(`${range.start}:${range.end}`, { ...range, staged: false });
  for (const range of staged) recorded.set(`${range.start}:${range.end}`, { ...range, staged: true });
  return [...recorded.values()].sort((left, right) => left.start - right.start);
}

/** Nodes for one run of prose, replacing the exact occurrences the caller
 * recorded with attachment atoms. `base` is the run's own UTF-16 offset in
 * the whole serialized text, so a recorded range names the occurrence in
 * THIS run and an identical literal beside it stays plain text. */
function textNodes(
  text: string,
  base: number,
  adopted: readonly ImageMarkerRange[],
  staged: readonly ImageMarkerRange[],
): ProseMirrorNode[] {
  if (text === "") return [];
  const end = base + text.length;
  const recorded = recordedAttachmentSpans(
    adopted.filter((range) => range.start >= base && range.end <= end),
    staged.filter((range) => range.start >= base && range.end <= end),
  );
  if (recorded.length === 0) return [skillSchema.text(text)];
  const nodes: ProseMirrorNode[] = [];
  let start = 0;
  for (const occurrence of recorded) {
    const localStart = occurrence.start - base;
    const localEnd = occurrence.end - base;
    if (start < localStart) nodes.push(skillSchema.text(text.slice(start, localStart)));
    nodes.push(attachmentNode(occurrence, occurrence.staged));
    start = localEnd;
  }
  if (start < text.length) nodes.push(skillSchema.text(text.slice(start)));
  return nodes;
}

/** An atom's serialized label: `/{name}` for skills and commands, the mention
 * text itself for files (its `name` already carries the `@` and any quotes),
 * and the exact marker literal for attachments. */
export function atomLabel(node: ProseMirrorNode): string {
  if (node.type.name === "attachment") {
    return markerText(Number(node.attrs.marker), attachmentKindOf(node));
  }
  return node.type.name === "file" ? node.attrs.name : `/${node.attrs.name}`;
}

/** The UTF-16 length an atom occupies in serialized text. */
export function atomLabelLength(node: ProseMirrorNode): number {
  return atomLabel(node).length;
}

/** The ComposerMention kind of a skill, command, or file atom. */
export function atomKind(node: ProseMirrorNode): ComposerMention["kind"] {
  return node.type.name === "skill" ? "skill" : node.type.name === "command" ? "command" : "file";
}

/** Only complete visible mentions in skillNames become atoms; never append hidden selections. */
export function parseSkillDocument(value: SkillEditorValue): ProseMirrorNode {
  const skills = canonicalSkillNames(value.skillNames);
  const commands = canonicalSkillNames(value.commandNames);
  // A value carrying exact ranges names the occurrences it means; one from an
  // older build carries only numbers, and then every occurrence of a number is
  // adopted - the reading those builds implemented.
  const adopted = adoptedMarkerRanges(value.text, value.adoptedImageMarkers, value.adoptedImageRanges);
  const staged = validMarkerRanges(value.text, value.stagedImageRanges);
  const names = [...new Set([...skills, ...commands])].sort((a, b) => b.length - a.length);
  // A file atom exists only where a recorded mention says one was picked: a
  // typed or pasted `@path` is never a pill, exactly like typed `/names`.
  const files = new Map<number, string>();
  for (const mention of value.mentions ?? []) {
    if (mention.kind === "file" && !files.has(mention.offset)) files.set(mention.offset, mention.name);
  }
  const usedSkills = new Set<string>();
  const nodes: ProseMirrorNode[] = [];
  let textStart = 0;
  for (let offset = 0; offset < value.text.length; offset++) {
    const fileLabel = files.get(offset);
    if (
      fileLabel !== undefined &&
      value.text.startsWith(fileLabel, offset) &&
      completeFileMentionAt(value.text, offset, fileLabel)
    ) {
      nodes.push(...textNodes(value.text.slice(textStart, offset), textStart, adopted, staged));
      nodes.push(skillSchema.nodes.file.create({ name: fileLabel }));
      // The loop's own increment moves past the label, as the skill branch's
      // name-length skip does for its longer-by-one serialized form.
      offset += fileLabel.length - 1;
      textStart = offset + 1;
      continue;
    }
    const name = completeSkillReferenceAt(value.text, offset, names);
    if (!name) continue;
    const mention = value.mentions?.find((item) => item.offset === offset && item.name === name);
    if (value.mentions && !mention) continue;
    const kind =
      mention?.kind ??
      (skills.includes(name) && (!commands.includes(name) || !usedSkills.has(name)) ? "skill" : "command");
    if (!(kind === "skill" ? skills : commands).includes(name)) continue;
    nodes.push(...textNodes(value.text.slice(textStart, offset), textStart, adopted, staged));
    const type = kind === "skill" ? skillSchema.nodes.skill : skillSchema.nodes.command;
    nodes.push(type.create({ name }));
    if (kind === "skill") usedSkills.add(name);
    offset += name.length;
    textStart = offset + 1;
  }
  nodes.push(...textNodes(value.text.slice(textStart), textStart, adopted, staged));
  return skillSchema.nodes.doc.create(null, nodes);
}

/** Serialize text and active metadata from the same document, in mention order. */
export function serializeSkillDocument(doc: ProseMirrorNode): SkillEditorValue {
  // The snapshot's one walk already assembled the text, the attachment spans,
  // and the mentions; this only splits what it found into the value's fields.
  const { text, spans, mentions } = attachmentSnapshot(doc);
  const adopted: ImageMarkerRange[] = [];
  const stagedRanges: ImageMarkerRange[] = [];
  for (const span of spans) {
    const range: ImageMarkerRange = {
      marker: span.marker,
      ...(span.kind === undefined ? {} : { kind: span.kind }),
      start: span.start,
      end: span.end,
    };
    (span.staged ? stagedRanges : adopted).push(range);
  }
  const commands = mentions.filter((mention) => mention.kind === "command").map((mention) => mention.name);
  const names = mentions.filter((mention) => mention.kind === "skill").map((mention) => mention.name);
  // An atom is whole by construction, so the ranges are exactly the atoms the
  // document holds - there is no fragment to refuse, and every occurrence a
  // record names but the document no longer spells is already gone with its
  // atom.
  const adoptedImageRanges = adopted;
  const adoptedImageMarkers = imageMarkerNumbersOf(adoptedImageRanges);
  const stagedImageRanges = stagedRanges;
  const value = {
    text,
    skillNames: canonicalSkillNames(names),
    ...(adoptedImageMarkers.length ? { adoptedImageMarkers } : {}),
    ...(adoptedImageRanges.length ? { adoptedImageRanges } : {}),
    ...(stagedImageRanges.length ? { stagedImageRanges } : {}),
  };
  // Names alone suffice only when every matching reference is an actual skill
  // atom. Keep locations when commands, file atoms, or same-spelling prose need
  // distinct intent, including after deletion of the final command. The
  // re-parse carries the document's own adoption so a marked occurrence
  // cannot read as prose the parse would have re-derived differently.
  const needsMentions =
    commands.length > 0 ||
    mentions.some((mention) => mention.kind === "file") ||
    (value.skillNames.length > 0 && !parseSkillDocument(value).eq(doc));
  return {
    ...value,
    ...(commands.length ? { commandNames: canonicalSkillNames(commands) } : {}),
    ...(needsMentions ? { mentions } : {}),
  };
}

/** Mentions of every active skill/command/file atom inside `value`, in document order. */
function documentMentions(value: SkillEditorValue): ComposerMention[] {
  const mentions: ComposerMention[] = [];
  let offset = 0;
  parseSkillDocument(value).forEach((node) => {
    if (node.isText) {
      offset += (node.text ?? "").length;
      return;
    }
    // An attachment atom is not a mention; it contributes its literal to the
    // text the same way, but carries no selection identity.
    if (node.type.name === "attachment") {
      offset += atomLabelLength(node);
      return;
    }
    mentions.push({ kind: atomKind(node), name: node.attrs.name, offset });
    offset += atomLabelLength(node);
  });
  return mentions;
}

/** Skill and command locations a submission or a durable record carries,
 * judged on the document with file pills rendered as prose. A durable record
 * never carries file identity, so the row a recovery restores holds exactly
 * that degraded document: deciding locations the same way here keeps an
 * unchanged resend byte-identical to the original send, so the outbox
 * replays it under the same mutation identity instead of delivering twice.
 * Names alone still re-derive an unambiguous pill on that restore, so the
 * degraded judgment is also the restore-safe one. Drafts keep the raw list
 * from updateDetails: there the file entry exists to survive the reload. */
export function submissionMentions(value: SkillEditorValue): ComposerMention[] | undefined {
  const wireMentions = value.mentions?.filter((mention) => mention.kind !== "file");
  const degraded: SkillEditorValue = { ...value, mentions: wireMentions?.length ? wireMentions : undefined };
  const mentions = documentMentions(degraded);
  const needsMentions =
    mentions.some((mention) => mention.kind === "command") ||
    (degraded.skillNames.length > 0 &&
      !parseSkillDocument({ ...degraded, mentions: undefined }).eq(parseSkillDocument(degraded)));
  return needsMentions ? mentions : undefined;
}

/** Active skill/command atoms wholly contained within `[start, end)`, with offsets relative to `start`.
 * A file atom never travels: the queue's server-side state validates mention
 * kinds as skill or command only, and the atom's text already carries the
 * inclusion itself, so a queued entry restored into a composer reads the
 * mention as ordinary text. */
export function extractMentionsInRange(value: SkillEditorValue, start: number, end: number): ComposerMention[] {
  if (end <= start) return [];
  const captured: ComposerMention[] = [];
  for (const mention of documentMentions(value)) {
    if (mention.kind === "file") continue;
    const mentionEnd = mention.offset + mention.name.length + 1;
    if (mention.offset >= start && mentionEnd <= end) {
      captured.push({ kind: mention.kind, name: mention.name, offset: mention.offset - start });
    }
  }
  return captured;
}

/** Shift existing atom identities across a plain-text splice without selecting new prose. */
export function patchSelectionText(
  value: SkillEditorValue,
  text: string,
  splice?: TextSplice,
  stagedAdded?: readonly ImageMarkerRange[],
  restoredMentions?: readonly ComposerMention[],
): SkillEditorValue {
  // The adoption is re-derived from the marks, so a splice that removes or
  // moves an adopted occurrence has to move its range too: without this the
  // patched document would mark whatever now sits at the old offset, or mark
  // all of a number's occurrences when the stale range came up empty.
  const ranges = reconcileAdoptionAcrossSplice(value, text, splice);
  // The staged occurrences move by the same rule, and the ones this write
  // inserted arrive at the coordinates the caller reported.
  const stagedImageRanges = validMarkerRanges(text, [
    ...reconcileMarkerRanges(
      value.text,
      text,
      value.stagedImageRanges ?? [],
      ...inferredBoundaries(value.text, text, splice),
      splice,
    ),
    ...(stagedAdded ?? []),
  ]);
  const imageMarkers = imageMarkerNumbersOf(ranges);
  const adopted: SkillEditorValue = { ...value, adoptedImageRanges: ranges };
  // Omit the legacy list when this value carries no image anchor, including a
  // stale list inherited through the spread above.
  if (imageMarkers.length > 0) adopted.adoptedImageMarkers = imageMarkers;
  else delete adopted.adoptedImageMarkers;
  // Re-attach the reconciled staged ranges onto the serialized value so
  // `SkillEditor` syncs the updated `stagedImage` marks in place.
  const keep = (patched: SkillEditorValue): SkillEditorValue =>
    stagedImageRanges.length === 0 ? patched : { ...patched, stagedImageRanges };
  if (restoredMentions && restoredMentions.length > 0) {
    const surviving = reconcileComposerMentions(value.text, text, documentMentions(value), splice);
    const merged = [...surviving, ...restoredMentions].sort((left, right) => left.offset - right.offset);
    const skillNames = canonicalSkillNames(merged.filter((m) => m.kind === "skill").map((m) => m.name));
    const commandNames = canonicalSkillNames(merged.filter((m) => m.kind === "command").map((m) => m.name));
    return keep(
      serializeSkillDocument(parseSkillDocument({ ...adopted, text, skillNames, commandNames, mentions: merged })),
    );
  }
  if (!value.mentions) {
    const mentions = reconcileComposerMentions(value.text, text, documentMentions(value), splice);
    return keep(serializeSkillDocument(parseSkillDocument({ ...adopted, text, mentions })));
  }
  const mentions = reconcileComposerMentions(value.text, text, value.mentions, splice);
  return keep(serializeSkillDocument(parseSkillDocument({ ...adopted, text, mentions })));
}

/** The shared prefix/suffix a reconcile falls back on when the caller has no
 * exact splice to describe its edit. */
function inferredBoundaries(before: string, after: string, splice?: TextSplice): [number, number] {
  if (splice !== undefined) return [0, 0];
  const prefix = sharedPrefixLength(before, after);
  return [prefix, sharedSuffixLength(before, after, prefix)];
}

/** The marker occurrences a splice INSERTED, by the position they now occupy.
 *
 * A staging gesture is the one write that both puts "[image N]" into the text
 * and holds the bytes it names, so it is the one write that can say a new
 * occurrence is staged rather than typed. The inserted span is
 * `splice.start .. splice.start + insertedLength` in the NEW text; every
 * literal wholly inside it was written by this call. Without a splice there is
 * nothing the caller performed and nothing to claim.
 */
export function stagedImageRangesAddedBy(after: string, splice?: TextSplice): ImageMarkerRange[] {
  if (splice === undefined || splice.insertedLength <= 0) return [];
  // Scan only the span this call wrote: a literal the person typed outside it
  // is not this call's, so there is nothing to filter.
  return attachmentMarkerRanges(after.slice(splice.start, splice.start + splice.insertedLength)).map((range) => ({
    marker: range.marker,
    ...(range.kind === "file" ? { kind: range.kind } : {}),
    start: range.start + splice.start,
    end: range.end + splice.start,
  }));
}

/** The adoption a plain-text splice leaves behind, from the value's own pair -
 * or from the caller's exact `splice` when the caller performed the edit and
 * knows the span it replaced. */
function reconcileAdoptionAcrossSplice(value: SkillEditorValue, text: string, splice?: TextSplice): ImageMarkerRange[] {
  // The ranges this value actually names in its own text: an explicit range
  // list when it has one, otherwise every occurrence of an adopted number.
  const current = adoptedMarkerRanges(value.text, value.adoptedImageMarkers, value.adoptedImageRanges);
  if (current.length === 0) return [];
  const [prefix, suffix] = inferredBoundaries(value.text, text, splice);
  return reconcileMarkerRanges(value.text, text, current, prefix, suffix, splice);
}

/**
 * The serialized text with every atom's label blanked to spaces, same length,
 * so offsets stay valid. A chip DISPLAYS `/name` but is not text the user
 * typed: scanning the raw serialization lets a chip at the end of the draft
 * read as a slash command someone just started.
 */
export function maskSkillAtoms(value: SkillEditorValue): string {
  let text = "";
  parseSkillDocument(value).forEach((node) => {
    text += node.isText ? node.text : " ".repeat(atomLabelLength(node));
  });
  return text;
}

/**
 * The text with a canonical reference appended for every name it does not
 * already spell out. A queued entry can carry a selection with no prose to hang
 * it on, and the composer shows a selection as its own `/<name>` in the
 * sentence - so the reference is written out rather than the selection dropped.
 */
export function materializeSkillReferences(text: string, names: readonly string[]): string {
  const present = new Set(serializeSkillDocument(parseSkillDocument({ text, skillNames: [...names] })).skillNames);
  const missing = names.filter((name) => !present.has(name));
  if (missing.length === 0) return text;
  // The text is kept exactly as it is - only the join to the appended
  // references is decided here, so trailing whitespace the user typed survives.
  const joiner = text === "" || /\s$/.test(text) ? "" : " ";
  return `${text}${joiner}${missing.map((name) => `/${name}`).join(" ")}`;
}

/** A queue selection may lack a visible label, so restore one of its own kind. */
export function materializeSelectionReferences(value: SkillEditorValue): SkillEditorValue {
  let current = serializeSkillDocument(parseSkillDocument(value));
  for (const kind of ["skill", "command"] as const) {
    const wanted = kind === "skill" ? value.skillNames : value.commandNames;
    for (const name of canonicalSkillNames(wanted)) {
      const present = kind === "skill" ? current.skillNames : (current.commandNames ?? []);
      if (present.includes(name)) continue;
      const joiner = current.text === "" || /\s$/.test(current.text) ? "" : " ";
      const offset = current.text.length + joiner.length;
      const mentions = current.mentions ?? skillAtomMentions(parseSkillDocument(current));
      current = serializeSkillDocument(
        parseSkillDocument({
          text: `${current.text}${joiner}/${name}`,
          skillNames: kind === "skill" ? [...current.skillNames, name] : current.skillNames,
          commandNames: kind === "command" ? [...(current.commandNames ?? []), name] : current.commandNames,
          mentions: [...mentions, { kind, name, offset }],
          // Appending a reference must not retire the anchors this value
          // already carried as unbacked.
          ...(current.adoptedImageMarkers ? { adoptedImageMarkers: current.adoptedImageMarkers } : {}),
          ...(current.adoptedImageRanges ? { adoptedImageRanges: current.adoptedImageRanges } : {}),
        }),
      );
    }
  }
  return current;
}

export function skillAtomMentions(doc: ProseMirrorNode): ComposerMention[] {
  const mentions: ComposerMention[] = [];
  let offset = 0;
  doc.forEach((node) => {
    if (node.isText) offset += node.nodeSize;
    else if (node.type.name === "attachment") offset += atomLabelLength(node);
    else {
      mentions.push({ kind: atomKind(node), name: node.attrs.name, offset });
      offset += atomLabelLength(node);
    }
  });
  return mentions;
}

/** Map a UTF-16 serialized offset to a flat document position; bias snaps atom interiors. */
export function textOffsetToDocumentPosition(doc: ProseMirrorNode, offset: number, bias: -1 | 1 = -1): number {
  let textOffset = 0;
  let result = doc.content.size;
  doc.forEach((node, position) => {
    const length = node.isText ? node.nodeSize : atomLabelLength(node);
    if (offset >= textOffset && offset <= textOffset + length) {
      if (node.isText) {
        result = position + offset - textOffset;
      } else {
        const afterAtom = offset !== textOffset && (offset === textOffset + length || bias === 1);
        result = position + (afterAtom ? 1 : 0);
      }
    }
    textOffset += length;
  });
  return offset < 0 ? 0 : result;
}

/** Map a flat document position to its UTF-16 offset in serialized text. */
export function documentPositionToTextOffset(doc: ProseMirrorNode, position: number): number {
  let offset = 0;
  doc.forEach((node, start) => {
    if (position <= start) return;
    offset += node.isText ? Math.min(position - start, node.nodeSize) : atomLabelLength(node);
  });
  return offset;
}
