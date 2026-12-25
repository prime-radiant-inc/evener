import type { ComposerMention, ImageMarkerRange } from "@evener/appwire-client";
import {
  type AttachmentRejection,
  checkAttachmentCaps,
  mergeComposerCompositions,
  recoverMutationComposition,
  refusedReplyText,
} from "@evener/appwire-client";
import { webAttachmentByteSize } from "../../../../stores/attachmentHydration";
import type { MutationAttachment, MutationRecoveryRecord } from "../../../../stores/mutationOutbox";
import type { PendingAttachment } from "../attachments/useAttachments";
import { parseSkillDocument, skillAtomMentions } from "../skillDocument";

export interface RecoveredComposerDraft {
  text: string;
  attachments: PendingAttachment[];
  // The record's canonical skill selections, deduplicated in catalog order.
  // A selection is never prose: the payload carried it as a {type: "skill",
  // name} input item, and restoring it puts the name back on the composer's
  // selection list rather than into the textarea.
  skillNames: string[];
  commandNames?: string[];
  mentions?: ComposerMention[];
  /** The markers this draft's text names that its own writer did not stage
   * (see ComposerComposition.adoptedImageMarkers). Carried through a merge so
   * the adopted occurrence stays distinguishable from an attachment-owned one
   * at the same number. */
  adoptedImageMarkers?: number[];
  /** Those same occurrences by exact UTF-16 position, so the repair offered
   * after a restore deletes the adopted spelling and not an identical literal
   * before it (see ComposerComposition.adoptedImageRanges). */
  adoptedImageRanges?: ImageMarkerRange[];
}

const unavailableImageReferences = new WeakSet<RecoveredComposerDraft>();

// The shared recovery owns portable record decoding: composer text and marker
// metadata identify associations, while the durable record's attachments hold
// the staged bytes as Blobs. This browser wrapper converts each association to
// a settled PendingAttachment tile - either kind - and keeps the browser's
// optional command-list shape.
export function recoveryComposerDraft(record: MutationRecoveryRecord): RecoveredComposerDraft {
  const recovered = recoverMutationComposition(record);
  // Mentions and adopted anchors hold offsets into the text; a form's reply has none.
  const formReply =
    record.recoveryKind !== "editing" && !recovered.mentions?.length && !recovered.adoptedImageRanges?.length;
  const draft: RecoveredComposerDraft = {
    text: formReply ? refusedReplyText(recovered.text) : recovered.text,
    attachments: recovered.attachments.map((attachment, index) => ({
      ...attachment,
      name: attachment.name ?? "image",
      pending: false,
      ...stagedBytes(record.attachments, attachment.attachmentRefId, attachment.marker, attachment.kind, index),
    })),
    skillNames: recovered.skillNames,
    ...(recovered.commandNames.length ? { commandNames: recovered.commandNames } : {}),
    ...(recovered.mentions ? { mentions: recovered.mentions } : {}),
    // An adopted anchor has no tile in `attachments` and never will: the bytes
    // never travelled with the text. Carrying the fact here is what keeps Send
    // refused until the person repairs the reference, on BOTH the automatic
    // and the explicit Edit restore.
    ...(recovered.adoptedImageMarkers?.length ? { adoptedImageMarkers: [...recovered.adoptedImageMarkers] } : {}),
    ...(recovered.adoptedImageRanges?.length
      ? { adoptedImageRanges: recovered.adoptedImageRanges.map((range) => ({ ...range })) }
      : {}),
  };
  if (recovered.imageReferences === "unavailable") unavailableImageReferences.add(draft);
  return draft;
}

/** Why a recovered draft's attachments cannot be loaded into a composer, or
 * undefined when they fit. Checked before the tiles are built so an oversized
 * record fails closed without degrading the messages around it. */
export function recoveredAttachmentsCapRejection(
  attachments: readonly PendingAttachment[],
): AttachmentRejection | undefined {
  return checkAttachmentCaps(
    attachments.map((attachment) => ({
      kind: attachment.kind ?? "image",
      size: webAttachmentByteSize(attachment),
    })),
  );
}

// The record's staged bytes for one recovered attachment. The payload names its
// staging by the presentation id in metadata; a record written before the
// payload was dehydrated names nothing, so kind and marker (then ordinal) pair
// it with the same attachment the shared decoder paired it with.
function stagedBytes(
  staged: readonly MutationAttachment[] | undefined,
  attachmentRefId: string | undefined,
  marker: number,
  kind: "image" | "file" | undefined,
  ordinal: number,
): Pick<PendingAttachment, "blob" | "size" | "contentSha" | "attachmentRefId"> {
  const attachmentKind = kind ?? "image";
  const match =
    (attachmentRefId === undefined
      ? undefined
      : staged?.find((candidate) => candidate.presentationId === attachmentRefId)) ??
    staged?.find((candidate) => candidate.marker === marker && (candidate.kind ?? "image") === attachmentKind) ??
    staged?.[ordinal];
  if (match === undefined) return {};
  return {
    ...(match.blob === undefined ? {} : { blob: match.blob }),
    ...(match.size === undefined ? {} : { size: match.size }),
    ...(match.contentSha === undefined ? {} : { contentSha: match.contentSha }),
    attachmentRefId: match.presentationId,
  };
}

// compositionIsEmpty reports whether a composition carries nothing the
// composer would show. Mount restoration and recovery persistence must agree
// on it: one decides whether a recovered record is a draft, the other decides
// whether an activated draft is an empty cleanup.
export function compositionIsEmpty(parts: {
  text: string;
  attachments: readonly unknown[];
  skillNames: readonly string[];
  commandNames?: readonly string[];
  mentions?: readonly unknown[];
}): boolean {
  return (
    parts.text.trim() === "" &&
    parts.attachments.length === 0 &&
    parts.skillNames.length === 0 &&
    (parts.commandNames?.length ?? 0) === 0 &&
    (parts.mentions?.length ?? 0) === 0
  );
}

// recoveredCompositionIsEmpty reports whether activating this draft would load
// nothing into the composer. A rejected drain with no input is the shape that
// matters: it is a notice (the pending stack shows the refusal and its reason),
// not a draft, and auto-activating it only flashes an empty composer before
// the persistence effect discards it again (lifecycle ruling 2026-11-09,
// issue #1436).
export function recoveredCompositionIsEmpty(draft: RecoveredComposerDraft): boolean {
  return compositionIsEmpty(draft);
}

export function mergeRecoveryComposerDraft(
  currentText: string,
  currentAttachments: PendingAttachment[],
  recovered: RecoveredComposerDraft,
  currentSkillNames: readonly string[] = [],
  currentCommandNames: readonly string[] = [],
  currentMentions?: readonly ComposerMention[],
  currentAdoptedImageMarkers?: readonly number[],
  currentAdoptedImageRanges?: readonly ImageMarkerRange[],
): RecoveredComposerDraft {
  // skillDocument is browser-owned parsing state. The shared merge accepts
  // explicit UTF-16 locations, so this wrapper fills either missing side with
  // the same parser the mounted browser composer uses before delegating.
  let currentLocations = currentMentions;
  let recoveredLocations = recovered.mentions;
  if (currentMentions || recovered.mentions) {
    currentLocations =
      currentMentions ??
      skillAtomMentions(
        parseSkillDocument({
          text: currentText,
          skillNames: [...currentSkillNames],
          commandNames: [...currentCommandNames],
        }),
      );
    recoveredLocations = recovered.mentions ?? skillAtomMentions(parseSkillDocument(recovered));
  }

  const merged = mergeComposerCompositions(
    {
      text: currentText,
      attachments: currentAttachments,
      skillNames: [...currentSkillNames],
      commandNames: [...currentCommandNames],
      ...(currentLocations !== undefined ? { mentions: [...currentLocations] } : {}),
      ...(currentAdoptedImageMarkers?.length ? { adoptedImageMarkers: [...currentAdoptedImageMarkers] } : {}),
      ...(currentAdoptedImageRanges?.length
        ? { adoptedImageRanges: currentAdoptedImageRanges.map((range) => ({ ...range })) }
        : {}),
    },
    {
      text: recovered.text,
      attachments: recovered.attachments,
      skillNames: recovered.skillNames,
      commandNames: recovered.commandNames ?? [],
      ...(recoveredLocations !== undefined ? { mentions: [...recoveredLocations] } : {}),
      ...(recovered.adoptedImageMarkers?.length ? { adoptedImageMarkers: [...recovered.adoptedImageMarkers] } : {}),
      ...(recovered.adoptedImageRanges?.length
        ? { adoptedImageRanges: recovered.adoptedImageRanges.map((range) => ({ ...range })) }
        : {}),
      imageReferences: unavailableImageReferences.has(recovered) ? "unavailable" : "recorded",
    },
  );

  return {
    text: merged.text,
    attachments: merged.attachments,
    skillNames: merged.skillNames,
    ...(merged.commandNames.length ? { commandNames: merged.commandNames } : {}),
    ...(merged.mentions ? { mentions: merged.mentions } : {}),
    ...(merged.adoptedImageMarkers?.length ? { adoptedImageMarkers: [...merged.adoptedImageMarkers] } : {}),
    ...(merged.adoptedImageRanges?.length
      ? { adoptedImageRanges: merged.adoptedImageRanges.map((range) => ({ ...range })) }
      : {}),
  };
}
