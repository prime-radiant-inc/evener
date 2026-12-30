import type { AttachmentKind } from "./attachmentLimits";
import { translateAttachmentMarkers } from "./attachmentMarkers";
import { completeFileMentionAt } from "./fileMention";
import type { TextSplice } from "./textareaMarkers";
import type { InputItem } from "./types.gen";

/** Editing-only identity and UTF-16 position on a text item, never activation
 * authority. A `file` mention's `name` is its full serialized label (leading
 * `@` and any quotes included); it never leaves the client on the wire, whose
 * server side accepts only skill and command mention kinds. */
export interface ComposerMention {
  kind: "skill" | "command" | "file";
  name: string;
  offset: number;
}

/** Serialized label length: `/{name}` for a skill or command, the full mention
 * text for a file (its `name` already carries the `@` and any quotes). */
function mentionLabelLength(mention: ComposerMention): number {
  return mention.kind === "file" ? mention.name.length : mention.name.length + 1;
}

/** Length of the leading UTF-16 run two serialized values share. */
export function sharedPrefixLength(before: string, after: string): number {
  const limit = Math.min(before.length, after.length);
  let index = 0;
  while (index < limit && before[index] === after[index]) index++;
  return index;
}

/** Length of the trailing UTF-16 run two values share, past `prefix`. */
export function sharedSuffixLength(before: string, after: string, prefix: number): number {
  const limit = Math.min(before.length, after.length) - prefix;
  let count = 0;
  while (count < limit && before[before.length - 1 - count] === after[after.length - 1 - count]) count++;
  return count;
}

const skillTokenCharacter = /[\p{L}\p{N}_./:-]/u;
const skillSentenceTerminator = /[.:]/;

/** Whether a character continues a skill reference rather than bounding one. */
export function isSkillTokenCharacter(character: string): boolean {
  return skillTokenCharacter.test(character);
}

/** Return the longest-first name spelled as a complete reference at this offset. */
export function completeSkillReferenceAt(text: string, offset: number, names: readonly string[]): string | undefined {
  if (text[offset] !== "/" || (offset > 0 && skillTokenCharacter.test(text.charAt(offset - 1)))) return undefined;
  return names.find((candidate) => {
    const end = offset + candidate.length + 1;
    return (
      text.startsWith(`/${candidate}`, offset) &&
      (end === text.length ||
        !skillTokenCharacter.test(text.charAt(end)) ||
        (skillSentenceTerminator.test(text.charAt(end)) && !skillTokenCharacter.test(text.charAt(end + 1))))
    );
  });
}

function hasCompleteComposerReference(text: string, mention: ComposerMention): boolean {
  const end = mention.offset + mentionLabelLength(mention);
  const complete =
    mention.kind === "file"
      ? completeFileMentionAt(text, mention.offset, mention.name)
      : completeSkillReferenceAt(text, mention.offset, [mention.name]) === mention.name;
  return mention.offset >= 0 && complete && end <= text.length;
}

/** Shift existing identities across a text splice, dropping edited labels, never selecting new prose. */
export function reconcileComposerMentions(
  before: string,
  after: string,
  mentions: readonly ComposerMention[],
  splice?: TextSplice,
): ComposerMention[] {
  // A whole-draft prepend can share its leading slash with the old first label.
  // Prefer append when both interpretations fit, retaining the original identities.
  const prepended = splice === undefined && !after.startsWith(before) && after.endsWith(before);
  const prefix = splice ? splice.start : prepended ? 0 : sharedPrefixLength(before, after);
  const oldEnd = splice ? splice.end : before.length - sharedSuffixLength(before, after, prefix);
  const delta = splice ? splice.insertedLength - (splice.end - splice.start) : after.length - before.length;
  return mentions.flatMap((item) => {
    if (item.offset + mentionLabelLength(item) <= prefix)
      return hasCompleteComposerReference(after, item) ? [item] : [];
    if (item.offset >= oldEnd) {
      const shifted = { ...item, offset: item.offset + delta };
      return hasCompleteComposerReference(after, shifted) ? [shifted] : [];
    }
    return [];
  });
}

/**
 * A staged attachment. Marker identifies its editing anchor in `metadata`;
 * kind distinguishes a vision image from a file carried as bytes. In a
 * dehydrated copy `data` is absent and the client-only identity keys travel in
 * metadata until the wire hydration boundary strips them.
 */
export interface InputAttachment {
  marker: number;
  kind?: AttachmentKind;
  mediaType: string;
  data?: string;
  name?: string;
  size?: number;
  contentSha?: string;
  attachmentRefId?: string;
  // The daemon projection's attachment reference (the materialized upload
  // path on the serving host) and content hash. They let a row staged on
  // another client fetch its bytes on demand; wire hydration strips both from
  // file items.
  path?: string;
  sha?: string;
}

/**
 * Metadata keys that are local outbox identity: a request drops them because
 * the daemon derives each from the bytes it stages. A daemon's pending
 * projection states `size` back on the file items it returns, and its file
 * ingress accepts that key.
 */
export const CLIENT_ATTACHMENT_METADATA_KEYS = ["attachmentRefId", "contentSha", "size"] as const;

/**
 * Canonicalize skill names: trimmed, empty entries dropped, and duplicates
 * collapsed preserving first-seen order. Skill names reach the composer from
 * drafts, recovery records and queue projections, any of which can carry a
 * stray space, an empty string or a repeat; the wire must never receive an
 * empty or duplicated canonical name, so every path that assembles a selection
 * list goes through this one definition.
 */
export function canonicalSkillNames(names: readonly string[] | undefined): string[] {
  const out: string[] = [];
  for (const raw of names ?? []) {
    const name = raw.trim();
    if (name === "" || out.includes(name)) continue;
    out.push(name);
  }
  return out;
}

function assembleInput(
  text: string,
  attachments: readonly InputAttachment[] | undefined,
  skillNames: readonly string[] | undefined,
  commandNames: readonly string[] | undefined,
  mentions: readonly ComposerMention[] | undefined,
  dehydrated: boolean,
): InputItem[] {
  const input: InputItem[] = [];
  if (text.trim()) {
    // The wire's server side validates mention kinds as skill or command
    // only, so a file mention (editing-layer identity) never rides a text
    // item off the client. Filter before deciding whether the field exists:
    // emitting `mentions: []` for a file-only draft would make its input
    // differ from the plain-text recovery of the same text, and the outbox
    // would mint a fresh mutation identity for the unchanged resend.
    const wireMentions = mentions?.filter((item) => item.kind !== "file");
    input.push({
      type: "text",
      text,
      ...(wireMentions?.length ? { mentions: wireMentions.map((item) => ({ ...item })) } : {}),
    });
  }
  for (const attachment of attachments ?? []) {
    input.push(buildAttachmentItem(attachment, dehydrated));
  }
  for (const name of canonicalSkillNames(skillNames)) {
    input.push({ type: "skill", name });
  }
  for (const name of canonicalSkillNames(commandNames)) {
    input.push({ type: "command", name });
  }
  return input;
}

function translateAndAssembleInput(
  text: string,
  attachments: readonly InputAttachment[] | undefined,
  skillNames: readonly string[] | undefined,
  commandNames: readonly string[] | undefined,
  mentions: readonly ComposerMention[] | undefined,
  dehydrated: boolean,
): InputItem[] {
  const translated = translateAttachmentMarkers(text, attachments);
  const translatedMentions = mentions?.map((mention) => ({
    ...mention,
    offset: translateAttachmentMarkers(text.slice(0, mention.offset), attachments).length,
  }));
  return assembleInput(translated, attachments, skillNames, commandNames, translatedMentions, dehydrated);
}

/**
 * Preserve editing anchors when assembling durable recovery input. Canonical
 * skill selections append AFTER the ordinary text/attachment conversion, in
 * selection order: a skill item is canonical-only ({type: "skill", name}), so
 * the user's original prose rides its own item and a selection never
 * replaces or edits it (docs/appwire-protocol.md's "Explicit skill and command input").
 */
export function buildInput(
  text: string,
  attachments?: readonly InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
): InputItem[] {
  return assembleInput(text, attachments, skillNames, commandNames, mentions, false);
}

function attachmentMetadata(attachment: InputAttachment, dehydrated: boolean): Record<string, string> {
  const metadata: Record<string, string> = { marker: String(attachment.marker) };
  if (!dehydrated) return metadata;
  if (attachment.attachmentRefId !== undefined) metadata.attachmentRefId = attachment.attachmentRefId;
  if (attachment.contentSha !== undefined) metadata.contentSha = attachment.contentSha;
  if ((attachment.kind ?? "image") === "file" && attachment.sha !== undefined) metadata.sha = attachment.sha;
  if (attachment.size !== undefined) metadata.size = String(attachment.size);
  return metadata;
}

function buildAttachmentItem(attachment: InputAttachment, dehydrated: boolean): InputItem {
  const kind = attachment.kind ?? "image";
  const item: InputItem = { type: kind, mediaType: attachment.mediaType };
  if (!dehydrated && attachment.data !== undefined) item.data = attachment.data;
  if (dehydrated && kind === "file" && attachment.path !== undefined) item.path = attachment.path;
  if (kind === "file") {
    const name = attachment.name?.trim();
    item.name = name ? name : "file";
  } else if (attachment.name !== undefined) {
    item.name = attachment.name;
  }
  item.metadata = attachmentMetadata(attachment, dehydrated);
  return item;
}

/**
 * The payload persisted to a dehydrated outbox: the same items as buildInput
 * with attachment bytes omitted and the client-only identity
 * (`attachmentRefId`, `contentSha`, `size`) carried in metadata. A file also
 * carries its projected staged path and content hash for on-demand reads.
 */
export function buildDehydratedInput(
  text: string,
  attachments?: readonly InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
): InputItem[] {
  return assembleInput(text, attachments, skillNames, commandNames, mentions, true);
}

/** Translate editing anchors only at the send, steer, queue or drain boundary. */
export function buildComposerInput(
  text: string,
  attachments?: readonly InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
): InputItem[] {
  return translateAndAssembleInput(text, attachments, skillNames, commandNames, mentions, false);
}

/** The dehydrated form of buildComposerInput: markers translated, bytes omitted. */
export function buildDehydratedComposerInput(
  text: string,
  attachments?: readonly InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
): InputItem[] {
  return translateAndAssembleInput(text, attachments, skillNames, commandNames, mentions, true);
}

/**
 * The wire boundary: drop the local outbox identity keys from attachment
 * metadata while keeping the editing marker the daemon pairs with its scratch
 * manifest. Metadata left empty is omitted entirely.
 */
export function stripClientAttachmentMetadata(input: readonly InputItem[]): InputItem[] {
  return input.map((item) => {
    const next: InputItem = { ...item };
    // A file projection's display-only path and content hash leave with the
    // client identity keys: the wire carries the bytes, and the daemon
    // re-derives both from them.
    if (item.type === "file") delete next.path;
    if (item.metadata === undefined) return next;
    const metadata = { ...item.metadata };
    for (const key of CLIENT_ATTACHMENT_METADATA_KEYS) delete metadata[key];
    if (item.type === "file") delete metadata.sha;
    if (Object.keys(metadata).length === 0) delete next.metadata;
    else next.metadata = metadata;
    return next;
  });
}

/** Whether a request carries any file attachment. */
export function inputHasFileItems(input: readonly InputItem[] | undefined): boolean {
  return (input ?? []).some((item) => item.type === "file");
}

/** Whether a request carries any image attachment. */
export function inputHasImageItems(input: readonly InputItem[] | undefined): boolean {
  return (input ?? []).some((item) => item.type === "image");
}

/** Exact decoded byte length of an unpadded or padded base64 string. */
export function base64ByteLength(data: string): number {
  if (data === "") return 0;
  const padding = data.endsWith("==") ? 2 : data.endsWith("=") ? 1 : 0;
  return Math.max(0, Math.floor((data.length * 3) / 4) - padding);
}

/**
 * The attachment payload size a request will carry, for upload-timeout
 * routing and fail-closed caps. A dehydrated item declares its size in
 * metadata; a hydrated one is measured from its base64 bytes.
 */
export function estimatedInputAttachmentBytes(input: readonly InputItem[] | undefined): number {
  let total = 0;
  for (const item of input ?? []) {
    if (item.type !== "image" && item.type !== "file") continue;
    const declaredSize = item.metadata?.size === undefined ? undefined : Number(item.metadata.size);
    if (declaredSize !== undefined && Number.isFinite(declaredSize) && declaredSize >= 0) {
      total += declaredSize;
    } else if (item.data !== undefined) {
      total += base64ByteLength(item.data);
    }
  }
  return total;
}

// Text going back into a draft: after exactly one blank line (the draft's
// own trailing whitespace dropped), or in place of a blank draft. "prefix"
// puts it in front with no separator, for the web palette's slash-command
// insert: a command parses only at the start of the draft. Shared so the web
// and the phone put a queued message back into the composer the same way
// (spec 8.5: "after a blank line ... as the web does").
export function mergeDraftText(existing: string, addition: string, placement: "append" | "prefix" = "append"): string {
  if (placement === "prefix") return `${addition}${existing}`;
  return existing.trim() === "" ? addition : `${existing.replace(/\s+$/, "")}\n\n${addition}`;
}

/**
 * Turns a raw text-selection string into a markdown blockquote: outer
 * whitespace-only lines are dropped, every remaining line gets its own
 * "> " prefix (an internal blank line becomes a bare "> "), and the block
 * ends with one blank line so it reads as its own paragraph once appended
 * after whatever the composer draft already holds. An empty/whitespace-only
 * selection formats to "" - callers never insert a lone blank block.
 */
export function formatQuoteBlock(selectedText: string): string {
  const trimmed = selectedText.trim();
  if (trimmed === "") return "";
  const lines = trimmed.split(/\r\n|\n/);
  return `${lines.map((line) => `> ${line}`).join("\n")}\n\n`;
}
