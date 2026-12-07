import {
  type AttachmentKind,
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
import { type Mark, type Node as ProseMirrorNode, Schema } from "prosemirror-model";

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
   * staged but whose bytes this composer does not hold. Carried as a document
   * mark (stagedAnchor) rather than a number list alone, so it lives in the
   * editor's own history: deleting the occurrence removes it, and an undo that
   * restores the occurrence restores the provenance with it. A marker the
   * person types is an unmarked text node and never enters this set. */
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
   * Like the adopted side, this is stored in the ProseMirror document as a
   * `stagedImage` mark and serialized back into ranges by
   * `serializeSkillDocument`, so undo and ordinary edits keep exact positions.
   * `SkillEditor` syncs these marks in place (`addToHistory: false`) and
   * `sameEditorValue` ignores them so position updates never rebuild the
   * document or disturb undo history. */
  stagedImageRanges?: ImageMarkerRange[];
}

/** The DOM identity of an inline attachment-marker chip: which staged upload
 * the occurrence names, and of which kind. The mark spans exactly one marker
 * literal ("[image 1]", "[file 2]"), so the chip CSS in skilleditor.module.css
 * turns this span into the same capsule a slash-command or @file atom gets. */
function stagedMarkerDOMAttrs(mark: Mark): { "data-attachment-marker": string; "data-attachment-kind": string } {
  return {
    "data-attachment-marker": String(mark.attrs.marker),
    "data-attachment-kind": mark.attrs.kind === "file" ? "file" : "image",
  };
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
  },
  marks: {
    // An occurrence of a staged image marker this composer cannot back with
    // bytes. It exists only so ProseMirror's history carries the fact with the
    // text it belongs to: a deletion takes it away, an undo brings it back,
    // and a retyped marker is a fresh, unmarked node that sends as the literal
    // prose it is. inclusive: false so typing against the boundary never
    // adopts the person's own keystrokes.
    stagedAnchor: {
      attrs: { marker: {}, kind: { default: "image" } },
      inclusive: false,
      toDOM: (mark) => ["span", stagedMarkerDOMAttrs(mark), 0],
    },
    // An occurrence of a staged image marker this composer holds bytes for.
    // Like stagedAnchor, it rides ProseMirror's history so deleting a staged
    // marker and pressing Undo restores its provenance with the text, while
    // separately typed literals remain unmarked prose.
    stagedImage: {
      attrs: { marker: {}, kind: { default: "image" } },
      inclusive: false,
      toDOM: (mark) => ["span", stagedMarkerDOMAttrs(mark), 0],
    },
  },
});

export function stagedAnchorMark(marker: number, kind: AttachmentKind = "image"): Mark {
  return skillSchema.marks.stagedAnchor.create({ marker, kind });
}

export function stagedImageMark(marker: number, kind: AttachmentKind = "image"): Mark {
  return skillSchema.marks.stagedImage.create({ marker, kind });
}

/** One stagedAnchor-marked run of text that still IS the literal it names. */
export interface StagedAnchorSpan extends ImageMarkerRange {
  /** Document position of the run's first character. */
  from: number;
  /** Document position one past its last character. */
  to: number;
}

/** Records the stagedAnchor run `node` carries, at document `position` and
 * serialized offset `start`, when the whole node is text. */
function noteMarkSpans(
  node: ProseMirrorNode,
  position: number,
  start: number,
  markName: "stagedAnchor" | "stagedImage",
  spans: StagedAnchorSpan[],
): void {
  if (!node.isText) return;
  const run = node.text ?? "";
  for (const mark of node.marks) {
    if (mark.type.name !== markName) continue;
    const kind = mark.attrs.kind === "file" ? "file" : undefined;
    spans.push({
      marker: Number(mark.attrs.marker),
      ...(kind === undefined ? {} : { kind }),
      from: position,
      to: position + node.nodeSize,
      start,
      end: start + run.length,
    });
  }
}

/** Keeps only the spans whose slice of `text` is still exactly the literal
 * its marker names, or whose non-empty marked fragment sits inside a restored
 * complete literal of that same marker (for example, deleting `]` and typing
 * `]` back onto the marked `[image 1` fragment). */
function intactStagedAnchors(
  doc: ProseMirrorNode,
  text: string,
  spans: readonly StagedAnchorSpan[],
): StagedAnchorSpan[] {
  const kept: StagedAnchorSpan[] = [];
  const seen = new Set<string>();
  for (const span of spans) {
    if (span.end <= span.start) continue;
    const needle = markerText(span.marker, span.kind);
    const minStart = Math.max(0, span.end - needle.length);
    const maxStart = Math.min(span.start, text.length - needle.length);
    for (let start = minStart; start <= maxStart; start++) {
      const end = start + needle.length;
      if (text.slice(start, end) !== needle) continue;
      const key = `${span.kind ?? "image"}:${span.marker}:${start}:${end}`;
      if (seen.has(key)) break;
      seen.add(key);
      const from = start === span.start ? span.from : textOffsetToDocumentPosition(doc, start, 1);
      const to = end === span.end ? span.to : textOffsetToDocumentPosition(doc, end, -1);
      kept.push({
        marker: span.marker,
        ...(span.kind === undefined ? {} : { kind: span.kind }),
        start,
        end,
        from,
        to,
      });
      break;
    }
  }
  return kept;
}

/**
 * The document's own answer to "which marked occurrence is an anchor": every
 * run carrying a stagedAnchor mark whose text still spells exactly
 * `markerText(marker)`, with both its serialized offsets and its document
 * range.
 *
 * The mark alone is not enough. A mark outlives an edit that splits or
 * extends its run - delete one bracket of "[image 1]" and the fragment keeps
 * the mark, because ProseMirror never saw a reason to take it away - so a
 * consumer that trusted the mark would treat half a literal, or a literal
 * with prose welded to it, as a whole occurrence. Serialization already
 * refuses to call such a fragment adopted (a range whose slice is not
 * `markerText` names nothing), and the repair that deletes missing references
 * must refuse it too, or it deletes text the person edited. One finder, so
 * the two can never disagree about which occurrences those are.
 */
export function stagedAnchorSpans(doc: ProseMirrorNode): StagedAnchorSpan[] {
  const spans: StagedAnchorSpan[] = [];
  let text = "";
  doc.forEach((node, position) => {
    noteMarkSpans(node, position, text.length, "stagedAnchor", spans);
    text += node.isText ? (node.text ?? "") : atomLabel(node);
  });
  return intactStagedAnchors(doc, text, spans);
}

/** Text nodes for one run of prose, splitting out the exact occurrences the
 * caller adopted. `base` is the run's own UTF-16 offset in the whole
 * serialized text, so an adopted range names the occurrence in THIS run and
 * an identical literal beside it stays plain text. */
function textNodes(
  text: string,
  base: number,
  adopted: readonly ImageMarkerRange[],
  staged: readonly ImageMarkerRange[],
): ProseMirrorNode[] {
  if (text === "") return [];
  if (adopted.length === 0 && staged.length === 0) return [skillSchema.text(text)];
  const end = base + text.length;
  const here = [
    ...adopted
      .filter((range) => range.start >= base && range.end <= end)
      .map((range) => ({ ...range, mark: stagedAnchorMark(range.marker, range.kind) })),
    ...staged
      .filter((range) => range.start >= base && range.end <= end)
      .map((range) => ({ ...range, mark: stagedImageMark(range.marker, range.kind) })),
  ].sort((left, right) => left.start - right.start);
  if (here.length === 0) return [skillSchema.text(text)];
  const nodes: ProseMirrorNode[] = [];
  let start = 0;
  for (const range of here) {
    const localStart = range.start - base;
    const localEnd = range.end - base;
    if (localStart < start) continue;
    if (start < localStart) nodes.push(skillSchema.text(text.slice(start, localStart)));
    nodes.push(skillSchema.text(text.slice(localStart, localEnd), [range.mark]));
    start = localEnd;
  }
  if (start < text.length) nodes.push(skillSchema.text(text.slice(start)));
  return nodes;
}

/** An atom's serialized label: `/{name}` for skills and commands, the mention
 * text itself for files (its `name` already carries the `@` and any quotes). */
export function atomLabel(node: ProseMirrorNode): string {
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
  let text = "";
  const names: string[] = [];
  const commands: string[] = [];
  const mentions: ComposerMention[] = [];
  // The stagedAnchor spans are collected in the same pass that builds the
  // text: a second doc.forEach would walk the document again to rebuild the
  // very string this loop already has.
  const anchorSpans: StagedAnchorSpan[] = [];
  const stagedSpans: StagedAnchorSpan[] = [];
  doc.forEach((node, position) => {
    noteMarkSpans(node, position, text.length, "stagedAnchor", anchorSpans);
    noteMarkSpans(node, position, text.length, "stagedImage", stagedSpans);
    if (node.isText) {
      text += node.text ?? "";
    } else {
      const kind = atomKind(node);
      mentions.push({ kind, name: node.attrs.name, offset: text.length });
      text += atomLabel(node);
      // A file atom contributes editing identity only; it has no canonical
      // selection list, so its label never reaches skillNames or commandNames.
      if (kind === "command") commands.push(node.attrs.name);
      else if (kind === "skill") names.push(node.attrs.name);
    }
  });
  // The marks are the truth, but only where the run really is one whole marker
  // literal: an integrity edit can split or extend a run after a mark was set,
  // and a range whose slice is not markerText(marker) names an occurrence that
  // no longer exists. stagedAnchorSpans is that same judgement, shared with
  // the repair so a fragment the person edited is never called an anchor by
  // one and deleted by the other.
  const adoptedImageRanges = intactStagedAnchors(doc, text, anchorSpans).map(({ marker, kind, start, end }) => ({
    marker,
    ...(kind === undefined ? {} : { kind }),
    start,
    end,
  }));
  const adoptedImageMarkers = imageMarkerNumbersOf(adoptedImageRanges);
  const stagedImageRanges = intactStagedAnchors(doc, text, stagedSpans).map(({ marker, kind, start, end }) => ({
    marker,
    ...(kind === undefined ? {} : { kind }),
    start,
    end,
  }));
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
    const surviving = reconcileComposerMentions(value.text, text, documentMentions(value));
    const merged = [...surviving, ...restoredMentions].sort((left, right) => left.offset - right.offset);
    const skillNames = canonicalSkillNames(merged.filter((m) => m.kind === "skill").map((m) => m.name));
    const commandNames = canonicalSkillNames(merged.filter((m) => m.kind === "command").map((m) => m.name));
    return keep(
      serializeSkillDocument(parseSkillDocument({ ...adopted, text, skillNames, commandNames, mentions: merged })),
    );
  }
  if (!value.mentions) return keep(serializeSkillDocument(parseSkillDocument({ ...adopted, text })));
  const mentions = reconcileComposerMentions(value.text, text, value.mentions);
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
