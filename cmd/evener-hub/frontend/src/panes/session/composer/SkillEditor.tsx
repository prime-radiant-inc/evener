import {
  adoptedMarkerRanges,
  completeFileMentionAt,
  fileMentionExtendsAt,
  isFileMentionSuffixBoundary,
  isValidFileMentionBoundary,
  validMarkerRanges,
} from "@evener/appwire-client";
import { baseKeymap, deleteSelection } from "prosemirror-commands";
import { closeHistory, history, redo, undo } from "prosemirror-history";
import { keymap } from "prosemirror-keymap";
import { Fragment, type Node as ProseMirrorNode } from "prosemirror-model";
import { type Command, EditorState, Plugin, TextSelection } from "prosemirror-state";
import { Mapping } from "prosemirror-transform";
import { EditorView } from "prosemirror-view";
import { forwardRef, type HTMLAttributes, useImperativeHandle, useLayoutEffect, useRef } from "react";
import { flushSync } from "react-dom";
import { hasClipboardFiles } from "./attachments/clipboard";
import { sameImageRanges, sameMarkers, sameMentions, sameStrings } from "./selection";
import {
  atomKind,
  atomLabel,
  atomLabelLength,
  completeSkillReferenceAt,
  documentPositionToTextOffset,
  sharedPrefixLength as documentSharedPrefixLength,
  sharedSuffixLength as documentSharedSuffixLength,
  isSkillTokenCharacter,
  parseSkillDocument,
  type SkillEditorValue,
  serializeSkillDocument,
  skillSchema,
  stagedAnchorMark,
  stagedAnchorSpans,
  stagedImageMark,
  textOffsetToDocumentPosition,
} from "./skillDocument";
import styles from "./skilleditor.module.css";

export type { SkillEditorValue } from "./skillDocument";

export interface SkillEditorHandle {
  focus(): void;
  /** UTF-16 offset in serialized text. */
  getCursor(): number;
  getSelection(): { start: number; end: number };
  setSelection(start: number, end?: number): void;
  /** False when the editor could not take the insertion (an active IME
   * composition), so the caller does not dismiss its own affordance for a skill
   * that never landed. */
  insertSkill(start: number, end: number, name: string): boolean;
  insertCommand(start: number, end: number, name: string): boolean;
  /** Inserts one file-mention atom whose name is the full mention text
   * (`@path` or `@"path with spaces"`), with the same contract as insertSkill. */
  insertFile(start: number, end: number, name: string): boolean;
  /** Replaces UTF-16 range [start, end) with plain text in one undoable step. */
  replaceTextRange(start: number, end: number, text: string, caretOffset?: number): boolean;
  /** Deletes every occurrence the document marks as an adopted anchor - or
   * only those naming `markers` - in ONE transaction, and reports how many
   * occurrences it removed. The marks are the exact occurrences, so an
   * identical literal beside one of them is untouched. */
  removeStagedAnchors(markers?: readonly number[]): number;
}

export interface SkillEditorProps {
  value: SkillEditorValue;
  onChange(
    value: SkillEditorValue,
    cursor: number,
    meta?: { isPaste?: boolean; replacedRange?: { start: number; end: number } },
  ): void;
  onSelectionChange?: (cursor: number) => void;
  onKeyDown?: HTMLAttributes<HTMLDivElement>["onKeyDown"];
  onPaste?: HTMLAttributes<HTMLDivElement>["onPaste"];
  onFocus?: HTMLAttributes<HTMLDivElement>["onFocus"];
  onBlur?: HTMLAttributes<HTMLDivElement>["onBlur"];
  placeholder?: string;
  minLines?: number;
  /**
   * Bumped by the caller whenever the incoming value is authoritative - a draft
   * or recovery arriving from storage. Such a value rebuilds the document, so
   * every complete reference it selects becomes a chip again. A programmatic
   * edit is not authoritative: it patches, and what it inserts stays prose.
   */
  restoreEpoch?: number;
  "aria-label"?: string;
  "aria-describedby"?: string;
  "aria-controls"?: string;
  "aria-activedescendant"?: string;
  skillDetails?(name: string): string;
  commandDetails?(name: string): string;
}

function deleteAtom(direction: -1 | 1): Command {
  return (state, dispatch) => {
    if (!state.selection.empty) return deleteSelection(state, dispatch);
    const { $from } = state.selection;
    const adjacent = direction === -1 ? $from.nodeBefore : $from.nodeAfter;
    if (!adjacent || adjacent.isText) return false;
    const from = direction === -1 ? $from.pos - adjacent.nodeSize : $from.pos;
    dispatch?.(closeHistory(state.tr.delete(from, from + adjacent.nodeSize)));
    return true;
  };
}

/** Each atom's UTF-16 offset in the serialized text, with its doc position. */
function skillAtomOffsets(
  doc: ProseMirrorNode,
): { offset: number; pos: number; name: string; kind: "skill" | "command" | "file"; length: number }[] {
  const atoms: { offset: number; pos: number; name: string; kind: "skill" | "command" | "file"; length: number }[] = [];
  let offset = 0;
  doc.forEach((node, pos) => {
    if (node.isText) offset += node.nodeSize;
    else {
      atoms.push({ offset, pos, name: node.attrs.name, kind: atomKind(node), length: atomLabelLength(node) });
      offset += atomLabelLength(node);
    }
  });
  return atoms;
}

// A chip is a whole reference or it is nothing: typing a token character
// straight against its label (`/skill-1d`, `BEFORE_/skill-1`, `@docs/a.mdx`)
// makes text the parser no longer reads as that mention, so the atom would
// survive on screen and then be dropped, without warning, by the next
// re-derivation - another write, a remount, a recovery. Separate the two
// instead, in the same edit, so the label stays whole and nothing the user
// typed is lost. Only the side the typed run actually collided with gains a
// space; characters that already bound the reference (`/skill-1,`,
// `@docs/a.md.`) are left exactly as typed. A file chip's suffix side
// distinguishes a pick from a keystroke: a fresh pick answers the splice's
// own suffix rule so the commit stays byte-identical to the plain splice
// (`(@pick)—then`, `@pick...then`), while text the person just typed against
// an existing pill answers the parser's own scan (`.bak` separates, a
// sentence-ending period stays adjacent), and untouched surroundings keep
// the judgment the edit that produced them already earned.
const skillIntegrity = new Plugin({
  appendTransaction: (transactions, oldState, newState) => {
    if (!transactions.some((transaction) => transaction.docChanged)) return null;
    const text = serializeSkillDocument(newState.doc).text;
    const oldText = serializeSkillDocument(oldState.doc).text;
    // Surviving pills are identified by position: a pre-edit atom's position
    // mapped through this batch is the same atom's position now, so a fresh
    // pick - nothing maps onto it - can never be mistaken for a surviving
    // pill of the same name, and vice versa.
    const survivorMapping = new Mapping();
    for (const transaction of transactions) survivorMapping.appendMapping(transaction.mapping);
    const survivors = new Map<number, { offset: number; name: string }>();
    for (const old of skillAtomOffsets(oldState.doc)) {
      if (old.kind === "file") survivors.set(survivorMapping.map(old.pos, 1), { offset: old.offset, name: old.name });
    }
    const suffixBlockedFiles = new Set<number>();
    const broken: Array<{ pos: number; offset: number; kind: "skill" | "command" | "file"; name: string }> = [];
    for (const atom of skillAtomOffsets(newState.doc)) {
      if (atom.kind !== "file") {
        if (completeSkillReferenceAt(text, atom.offset, [atom.name]) !== atom.name) broken.push(atom);
        continue;
      }
      const survivor = survivors.get(atom.pos);
      if (survivor === undefined || survivor.name !== atom.name) {
        if (!completeFileMentionAt(text, atom.offset, atom.name)) broken.push(atom);
        continue;
      }
      const prefixBlocked = atom.offset > 0 && !isValidFileMentionBoundary(text.charAt(atom.offset - 1));
      // A surviving pill separates only when its suffix went from bounded to
      // extending: the pick earned the spacing its surroundings already
      // carry, so an edit inside an already-extending suffix (a committed
      // ellipsis) keeps it, while `.bak` built one keystroke at a time
      // crosses the line and separates.
      const suffixBlocked =
        !fileMentionExtendsAt(oldText, survivor.offset, survivor.name) &&
        fileMentionExtendsAt(text, atom.offset, atom.name);
      if (suffixBlocked) suffixBlockedFiles.add(atom.pos);
      if (prefixBlocked || suffixBlocked) broken.push(atom);
    }
    if (broken.length === 0) return null;
    // Deliberately NOT closeHistory: the separator exists only because of the
    // edit that broke the reference, so it belongs to that edit's history
    // event. As its own event, one undo would revert only the space - leaving
    // `/skill-1d`, which this plugin would immediately re-separate, making undo
    // look like a no-op and the typed character unreachable.
    const tr = newState.tr;
    // Back to front, and each atom's own trailing side before its leading one,
    // so an insertion never invalidates a position still to be used. Two atoms
    // that end up adjacent share one boundary, and one space is all it needs:
    // a second insert at the same position would leave the user with whitespace
    // they never typed.
    const spaced = new Set<number>();
    // A leading separator inserted exactly at the caret must leave the caret
    // on the typed-text side: the default mapping puts it beside the chip, so
    // the next keystroke lands between the separator and the chip and the
    // user's word splits apart ("go" becoming "g o" before the label).
    let pinCaretAt: number | null = null;
    const caretPos = newState.selection.empty ? newState.selection.from : null;
    for (const atom of broken.reverse()) {
      const prefixBlocked =
        atom.offset > 0 &&
        (atom.kind === "file"
          ? !isValidFileMentionBoundary(text.charAt(atom.offset - 1))
          : isSkillTokenCharacter(text.charAt(atom.offset - 1)));
      const separated = prefixBlocked ? `${text.slice(0, atom.offset)} ${text.slice(atom.offset)}` : text;
      const recheckOffset = atom.offset + (prefixBlocked ? 1 : 0);
      // A file atom's suffix side was judged against the pre-edit pair in the
      // detection pass: the prefix fix never changes the text after the
      // label, so the precomputed verdict stands and a pick's bounding
      // punctuation is never re-separated. A skill atom's suffix verdict
      // stays a recheck on the prefix-fixed text so a both-sides collision
      // still separates each side.
      const suffixBlocked =
        atom.kind === "file"
          ? suffixBlockedFiles.has(atom.pos)
          : completeSkillReferenceAt(separated, recheckOffset, [atom.name]) !== atom.name;
      if (suffixBlocked && !spaced.has(atom.pos + 1)) {
        tr.insertText(" ", atom.pos + 1);
        spaced.add(atom.pos + 1);
      }
      if (prefixBlocked && !spaced.has(atom.pos)) {
        tr.insertText(" ", atom.pos);
        spaced.add(atom.pos);
        if (caretPos === atom.pos) pinCaretAt = atom.pos;
      }
    }
    if (pinCaretAt !== null) tr.setSelection(TextSelection.create(tr.doc, tr.mapping.map(pinCaretAt, -1)));
    return tr;
  },
});

/** Whether a serialized offset falls strictly inside an atom's own label. */
function atomInteriorAt(doc: ProseMirrorNode, offset: number): boolean {
  return skillAtomOffsets(doc).some((atom) => offset > atom.offset && offset < atom.offset + atom.length);
}

/** Marks a transaction that applies the controlled value rather than an edit. */
const externalSync = "skillEditorExternalSync";

/** Length of the leading run two serialized values share. */
function sharedPrefixLength(before: string, after: string): number {
  return documentSharedPrefixLength(before, after);
}

/** Length of the trailing run two serialized values share, past `prefix`. */
function sharedSuffixLength(before: string, after: string, prefix: number): number {
  return documentSharedSuffixLength(before, after, prefix);
}

function createState(value: SkillEditorValue): EditorState {
  const newline: Command = (state, dispatch) => {
    dispatch?.(state.tr.insertText("\n"));
    return true;
  };
  return EditorState.create({
    doc: parseSkillDocument(value),
    plugins: [
      history(),
      skillIntegrity,
      keymap({
        "Mod-z": undo,
        "Mod-Shift-z": redo,
        "Mod-y": redo,
        Enter: newline,
        "Shift-Enter": newline,
        Backspace: deleteAtom(-1),
        Delete: deleteAtom(1),
      }),
      keymap(baseKeymap),
    ],
  });
}

function updateDetails(dom: HTMLElement, name: string, props: SkillEditorProps) {
  // A file chip's label is its own human-readable mention text, so the label
  // doubles as its description; skills and commands append their details.
  if (dom.dataset.fileName !== undefined) {
    dom.title = name;
    dom.setAttribute("aria-label", name);
    return;
  }
  const details =
    (dom.dataset.commandName !== undefined ? props.commandDetails?.(name) : props.skillDetails?.(name)) ?? name;
  dom.title = details;
  dom.setAttribute("aria-label", `/${name}: ${details}`);
}

/** RFC 2483 text/uri-list: one URI per line, `#` comment lines ignored. */
function uriListText(uriList: string): string {
  return uriList
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line !== "" && !line.startsWith("#"))
    .join(" ");
}

function createAtomView(node: ProseMirrorNode, kind: "skill" | "command" | "file", props: SkillEditorProps) {
  const dom = document.createElement("span");
  const chipClass = styles.skill ?? "";
  dom.className = kind === "file" && styles.file ? `${chipClass} ${styles.file}` : chipClass;
  if (kind === "file") dom.dataset.fileName = node.attrs.name;
  else dom.dataset[kind === "skill" ? "skillName" : "commandName"] = node.attrs.name;
  dom.dataset.testid = `composer-${kind}-chip`;
  dom.setAttribute("contenteditable", "false");
  dom.setAttribute("role", "note");
  dom.textContent = atomLabel(node);
  updateDetails(dom, node.attrs.name, props);
  return { dom };
}

/** Whether two values carry the same adoption: the same numbers AND the same
 * occurrences. Two values that agree on the numbers but disagree on WHICH
 * spelling is adopted are different values, and applying one over the other
 * must move the mark. */
function sameAdoption(
  a: Pick<SkillEditorValue, "adoptedImageMarkers" | "adoptedImageRanges">,
  b: Pick<SkillEditorValue, "adoptedImageMarkers" | "adoptedImageRanges">,
): boolean {
  return (
    sameMarkers(a.adoptedImageMarkers ?? [], b.adoptedImageMarkers ?? []) &&
    sameImageRanges(a.adoptedImageRanges ?? [], b.adoptedImageRanges ?? [])
  );
}

/** Applies both `stagedAnchor` and `stagedImage` marks in place on `tr` without
 * rebuilding the document, so earlier prose edits stay in ProseMirror's undo
 * history when an attachment replaces a selected missing reference. */
function syncImageMarks(tr: EditorState["tr"], value: SkillEditorValue): void {
  const text = serializeSkillDocument(tr.doc).text;
  if (tr.doc.rangeHasMark(0, tr.doc.content.size, skillSchema.marks.stagedAnchor)) {
    tr.removeMark(0, tr.doc.content.size, skillSchema.marks.stagedAnchor);
  }
  if (tr.doc.rangeHasMark(0, tr.doc.content.size, skillSchema.marks.stagedImage)) {
    tr.removeMark(0, tr.doc.content.size, skillSchema.marks.stagedImage);
  }
  for (const range of adoptedMarkerRanges(text, value.adoptedImageMarkers, value.adoptedImageRanges)) {
    const from = textOffsetToDocumentPosition(tr.doc, range.start, 1);
    const to = textOffsetToDocumentPosition(tr.doc, range.end, -1);
    if (from < to) tr.addMark(from, to, stagedAnchorMark(range.marker, range.kind));
  }
  for (const range of validMarkerRanges(text, value.stagedImageRanges)) {
    const from = textOffsetToDocumentPosition(tr.doc, range.start, 1);
    const to = textOffsetToDocumentPosition(tr.doc, range.end, -1);
    if (from < to) tr.addMark(from, to, stagedImageMark(range.marker, range.kind));
  }
}

function sameEditorValue(a: SkillEditorValue, b: SkillEditorValue): boolean {
  return (
    a.text === b.text &&
    sameStrings(a.skillNames, b.skillNames) &&
    sameStrings(a.commandNames ?? [], b.commandNames ?? []) &&
    sameMentions(a.mentions ?? [], b.mentions ?? []) &&
    // The adoption is part of the value the editor is rendering: the document
    // carries those marks, so a value that names them is not the same value as
    // one that does not. Without this, every keystroke would re-apply the
    // caller's value as a non-echo replace and rebuild the document.
    //
    // The staged occurrences are NOT compared: they say where an occurrence
    // is, not what the document shows. Comparing them would make every
    // keystroke's new position read as a change and re-apply the caller's
    // value over the document, which ends the session's undo history.
    sameAdoption(a, b)
  );
}

function insertAtom(
  view: EditorView | null,
  start: number,
  end: number,
  name: string,
  kind: "skill" | "command" | "file",
): boolean {
  if (!view || view.composing) return false;
  const { doc } = view.state;
  const from = textOffsetToDocumentPosition(doc, start);
  const to = textOffsetToDocumentPosition(doc, end, 1);
  const suffix = doc.textBetween(to, doc.content.size);
  // Ask the mention's own rules whether the label already reads as whole with
  // nothing added - punctuation that bounds it needs no separator
  // (`/review,`, `@docs/a.md. `, a dot before a non-token character). A file
  // insert uses the splice's own trailing-space rule, so the serialized text
  // stays byte-identical to what spliceFileMention would have produced; only
  // text that would join the label (or an empty suffix) gets a space.
  const bounded =
    suffix !== "" &&
    (kind === "file"
      ? isFileMentionSuffixBoundary(suffix.charAt(0))
      : completeSkillReferenceAt(`/${name}${suffix}`, 0, [name]) === name);
  const separator = bounded ? "" : " ";
  const content = [skillSchema.nodes[kind].create({ name })];
  if (separator) content.push(skillSchema.text(separator));
  const inserted = content.reduce((size, node) => size + node.nodeSize, 0);
  const tr = closeHistory(view.state.tr.replaceWith(from, to, content));
  tr.setSelection(TextSelection.create(tr.doc, from + inserted));
  view.dispatch(tr);
  view.focus();
  return true;
}

/** Every document range covered by a marked run that still spells one whole
 * marker literal, narrowed to the numbers `markers` names (all of them when
 * the list is absent). The exact-literal test is stagedAnchorSpans', the same
 * one serialization applies - a marked fragment the person edited ("[image 1"
 * after deleting one bracket) is not an anchor there, so it is not one here
 * either, and the repair leaves it and everything between it and the next
 * anchor exactly where they are. */
function stagedAnchorDocRanges(doc: ProseMirrorNode, markers?: readonly number[]): { from: number; to: number }[] {
  const wanted = markers === undefined ? undefined : new Set(markers);
  return stagedAnchorSpans(doc)
    .filter((span) => wanted === undefined || wanted.has(span.marker))
    .map((span) => ({ from: span.from, to: span.to }));
}

/** A controlled value boundary around a persistent real ProseMirror editor. */
export const SkillEditor = forwardRef<SkillEditorHandle, SkillEditorProps>(function SkillEditor(props, ref) {
  const host = useRef<HTMLDivElement>(null);
  const viewRef = useRef<EditorView | null>(null);
  const latest = useRef(props);
  const appliedRestoreRef = useRef(props.restoreEpoch ?? 0);
  useLayoutEffect(() => {
    latest.current = props;
  });

  useImperativeHandle(
    ref,
    () => ({
      focus: () => viewRef.current?.focus(),
      getCursor: () => {
        const view = viewRef.current;
        // `selection.from` is the lower offset, which is what the textarea's
        // `selectionStart` reported. `head` is the focus end, so a forward
        // non-collapsed selection would anchor attachment-marker stripping at
        // the wrong end of the range.
        return view ? documentPositionToTextOffset(view.state.doc, view.state.selection.from) : 0;
      },
      getSelection: () => {
        const view = viewRef.current;
        return view
          ? {
              start: documentPositionToTextOffset(view.state.doc, view.state.selection.from),
              end: documentPositionToTextOffset(view.state.doc, view.state.selection.to),
            }
          : { start: 0, end: 0 };
      },
      setSelection: (start, end = start) => {
        const view = viewRef.current;
        if (!view) return;
        const from = textOffsetToDocumentPosition(view.state.doc, start);
        const to = start === end ? from : textOffsetToDocumentPosition(view.state.doc, end, 1);
        view.dispatch(
          view.state.tr.setSelection(TextSelection.create(view.state.doc, from, to)).setMeta(externalSync, true),
        );
      },
      insertSkill: (start, end, name) => insertAtom(viewRef.current, start, end, name, "skill"),
      insertCommand: (start, end, name) => insertAtom(viewRef.current, start, end, name, "command"),
      insertFile: (start, end, name) => insertAtom(viewRef.current, start, end, name, "file"),
      replaceTextRange: (start, end, replacementText, caretOffset = replacementText.length) => {
        const view = viewRef.current;
        if (!view || view.composing) return false;
        const { doc } = view.state;
        const from = textOffsetToDocumentPosition(doc, start);
        const to = textOffsetToDocumentPosition(doc, end, 1);
        const tr = closeHistory(view.state.tr.insertText(replacementText, from, to));
        tr.setSelection(TextSelection.create(tr.doc, from + caretOffset));
        view.dispatch(tr);
        view.focus();
        return true;
      },
      removeStagedAnchors: (markers) => {
        const view = viewRef.current;
        if (!view || view.composing) return 0;
        const ranges = stagedAnchorDocRanges(view.state.doc, markers);
        if (ranges.length === 0) return 0;
        // ONE transaction. Every range is a marked literal, and an unmarked
        // node is never touched - so a literal "[image 1]" beside an adopted
        // "[image 1]" survives a repair that removes the adopted one. Back to
        // front, so an earlier deletion never moves a later position; the
        // atoms BETWEEN the ranges are outside every replaced span and keep
        // their identity, which is what a text-splice repair could not do.
        const tr = closeHistory(view.state.tr);
        for (const range of ranges.reverse()) tr.delete(range.from, range.to);
        view.dispatch(tr);
        view.focus();
        return ranges.length;
      },
    }),
    [],
  );

  useLayoutEffect(() => {
    if (!host.current) return;
    const view = new EditorView(
      { mount: host.current },
      {
        state: createState(latest.current.value),
        dispatchTransaction: (transaction) => {
          const next = view.state.apply(transaction);
          view.updateState(next);
          view.dom.dataset.empty = String(view.state.doc.content.size === 0);
          if (transaction.docChanged && !transaction.getMeta(externalSync)) {
            let replacedRange: { start: number; end: number } | undefined;
            if (transaction.mapping.maps.length === 1) {
              transaction.mapping.maps[0]?.forEach((from, to) => {
                if (from < to) {
                  replacedRange = {
                    start: documentPositionToTextOffset(transaction.before, from),
                    end: documentPositionToTextOffset(transaction.before, to),
                  };
                }
              });
            }
            latest.current.onChange(
              serializeSkillDocument(view.state.doc),
              documentPositionToTextOffset(view.state.doc, view.state.selection.head),
              { isPaste: Boolean(transaction.getMeta("paste")), replacedRange },
            );
          } else if (transaction.selectionSet && !transaction.docChanged && !transaction.getMeta(externalSync)) {
            latest.current.onSelectionChange?.(documentPositionToTextOffset(view.state.doc, view.state.selection.head));
          }
        },
        nodeViews: {
          skill: (node) => createAtomView(node, "skill", latest.current),
          command: (node) => createAtomView(node, "command", latest.current),
          file: (node) => createAtomView(node, "file", latest.current),
        },
        // Never parse clipboard HTML, even if it contains our data attributes.
        // iOS "Copy Link" clipboards carry an empty text/plain with the URL in
        // text/uri-list, and HTML-only clipboards carry it in their text; only
        // a slice's TEXT may reach the document, never its nodes or marks, so
        // a forged skill/command chip or staged anchor cannot be pasted in.
        // Universal Clipboard transfers still in flight can present empty
        // flavors and an empty slice; that paste deliberately inserts nothing.
        handlePaste: (_view, event, slice) => {
          const data = event.clipboardData;
          let text = data?.getData("text/plain") ?? "";
          // A file paste is staged as an attachment; its URL flavor names that
          // file, so inserting it as prose would show the same content twice.
          if (!text && !hasClipboardFiles(data)) {
            text = uriListText(data?.getData("text/uri-list") ?? "");
            if (!text) text = slice.content.textBetween(0, slice.content.size, "\n");
          }
          text = text.replace(/\r\n?/g, "\n");
          if (text)
            view.dispatch(
              closeHistory(view.state.tr.replaceSelectionWith(skillSchema.text(text), false))
                .setMeta("paste", true)
                .setMeta("uiEvent", "paste"),
            );
          return true;
        },
        clipboardTextSerializer: (slice) => slice.content.textBetween(0, slice.content.size, ""),
      },
    );
    viewRef.current = view;
    return () => {
      viewRef.current = null;
      view.destroy();
    };
  }, []);

  useLayoutEffect(() => {
    const view = viewRef.current;
    if (!view) return;
    const current = serializeSkillDocument(view.state.doc);
    // Compare the serialized boundary BEFORE parsing. A plain pasted /name must
    // not become an atom just because an earlier mention selected that name.
    const echo = sameEditorValue(current, props.value);
    // Consumed on every pass, even when the value already matches: a restore
    // whose value happens to equal what is on screen is still spent, and leaving
    // it pending would make the next ordinary patch look authoritative.
    const authoritative = (props.restoreEpoch ?? 0) !== appliedRestoreRef.current;
    appliedRestoreRef.current = props.restoreEpoch ?? 0;
    const apply = (transaction: typeof view.state.tr) =>
      view.dispatch(transaction.setMeta("addToHistory", false).setMeta(externalSync, true));
    if (!echo) {
      const prefix = sharedPrefixLength(current.text, props.value.text);
      const end = current.text.length - sharedSuffixLength(current.text, props.value.text, prefix);
      // A boundary strictly inside an atom cannot be mapped to a position that
      // replaces that atom, and the value as a whole is authoritative whenever
      // the caller marked it a restore or it replaces everything - a goal
      // command, a cleared submission. Both cases rebuild from the value; only
      // a partial, unmarked change is a patch, and what it inserts is plain
      // text: a spliced command or quote that happens to spell a selected name
      // must not become an activation the user never chose.
      const splitsAtom = atomInteriorAt(view.state.doc, prefix) || atomInteriorAt(view.state.doc, end);
      if (authoritative || splitsAtom || (prefix === 0 && end === current.text.length)) {
        const replacement = parseSkillDocument(props.value);
        if (!replacement.eq(view.state.doc))
          apply(view.state.tr.replaceWith(0, view.state.doc.content.size, replacement.content));
      } else {
        const from = textOffsetToDocumentPosition(view.state.doc, prefix, 1);
        const to = textOffsetToDocumentPosition(view.state.doc, end, -1);
        const inserted = props.value.text.slice(prefix, props.value.text.length - (current.text.length - end));
        const tr = view.state.tr.replaceWith(from, to, inserted ? skillSchema.text(inserted) : Fragment.empty);
        syncImageMarks(tr, props.value);
        apply(tr);
      }
      // The applied value is not the last word: the integrity plugin separates
      // a chip from a token this change just joined to it, and the echo is
      // suppressed for an external value. Reporting what the document actually
      // became keeps the composer's text, its draft and the screen saying the
      // same thing.
      const settled = serializeSkillDocument(view.state.doc);
      if (!sameEditorValue(settled, props.value)) {
        latest.current.onChange(settled, documentPositionToTextOffset(view.state.doc, view.state.selection.head));
      }
    } else if (!sameImageRanges(current.stagedImageRanges ?? [], props.value.stagedImageRanges ?? [])) {
      const tr = view.state.tr;
      syncImageMarks(tr, props.value);
      if (tr.docChanged) apply(tr);
    }
    view.setProps({
      attributes: {
        class: styles.editor ?? "",
        role: "textbox",
        "aria-multiline": "true",
        "aria-label": props["aria-label"] ?? "Message",
        ...(props["aria-describedby"] ? { "aria-describedby": props["aria-describedby"] } : {}),
        ...(props["aria-controls"] ? { "aria-controls": props["aria-controls"] } : {}),
        ...(props["aria-activedescendant"] ? { "aria-activedescendant": props["aria-activedescendant"] } : {}),
        "data-placeholder": props.placeholder ?? "",
        "data-empty": String(view.state.doc.content.size === 0),
      },
    });
    view.dom.style.minHeight = `${props.minLines ?? 2}lh`;
    for (const dom of view.dom.querySelectorAll<HTMLElement>(
      "[data-skill-name], [data-command-name], [data-file-name]",
    )) {
      updateDetails(dom, dom.dataset.skillName ?? dom.dataset.commandName ?? dom.dataset.fileName ?? "", props);
    }
  });

  return (
    // biome-ignore lint/a11y/useSemanticElements: Native text inputs cannot contain ProseMirror's indivisible inline skill nodes.
    <div
      ref={host}
      className={styles.editor}
      role="textbox"
      tabIndex={0}
      contentEditable
      aria-multiline="true"
      onKeyDownCapture={(event) => {
        if (!viewRef.current?.composing && !event.nativeEvent.isComposing && event.keyCode !== 229)
          props.onKeyDown?.(event);
      }}
      onPasteCapture={(event) => {
        // Attachment markers and their restored cursor must reach the view
        // before its native paste handler inserts the text portion.
        flushSync(() => props.onPaste?.(event));
      }}
      onFocus={props.onFocus}
      onBlur={props.onBlur}
    />
  );
});
