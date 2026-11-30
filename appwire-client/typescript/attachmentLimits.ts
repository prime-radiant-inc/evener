// Attachment size/count/type limits shared by every composer that stages
// images or files for a send (spec §1): max 8 attachments combined, max 8 MiB
// per inline image, max 20 MiB per file and cumulatively across files, and max
// 64 MiB across all attachments. The count cap is CUMULATIVE across the whole
// composer session (paste + drag + file-picker share one running total) -
// callers pass the count already reserved so far, not a fresh read of "how
// many are there right now", since a batch (e.g. dropping several files at
// once) must count each prior file in the SAME batch too.
export type AttachmentKind = "image" | "file";

export const MAX_ATTACHMENTS = 8;
export const MAX_IMAGE_BYTES = 8 * 1024 * 1024;
export const MAX_ATTACHMENT_BYTES = MAX_IMAGE_BYTES;
export const MAX_FILE_BYTES = 20 * 1024 * 1024;
export const MAX_TOTAL_FILE_BYTES = 20 * 1024 * 1024;
export const MAX_TOTAL_ATTACHMENT_BYTES = 64 * 1024 * 1024;

// A composer that decodes an image before sending it bounds the decode with
// the source's own bytes and pixels: far above a camera photo, and a ceiling
// on the memory the decode takes.
export const MAX_IMAGE_SOURCE_BYTES = 25 * 1024 * 1024;
export const MAX_SOURCE_BYTES = MAX_IMAGE_SOURCE_BYTES;
export const MAX_SOURCE_PIXELS = 8064 * 6048;

// The decoded result is redrawn with its long edge at most this many pixels
// and encoded as JPEG at this quality: a camera photo comes out a few MB,
// well inside MAX_ATTACHMENT_BYTES.
export const MAX_IMAGE_LONG_EDGE = 2048;
export const IMAGE_JPEG_QUALITY = 0.85;

export interface RejectableFile {
  type: string;
  size: number;
  name: string;
}

/** Why an attachment was refused, for each composer to put in its own words. */
export type AttachmentRejection = "notImage" | "tooMany" | "tooLarge" | "totalFileTooLarge" | "totalTooLarge";

/** Bytes already staged, so an admission check sees one running budget. */
export interface AttachmentBudget {
  count: number;
  fileBytes: number;
  totalBytes: number;
}

const RASTER_IMAGE_MEDIA_TYPES = new Set(["image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp"]);
const HEIC_IMAGE_MEDIA_TYPES = new Set(["image/heic", "image/heif"]);

/**
 * Whether a media type is a raster image a client can normalize and send
 * inline. HEIC/HEIF are raster too, but only a client that can convert them
 * (iOS' expo-image-manipulator) opts in.
 */
export function isRasterImageMediaType(mediaType: string, options?: { includeHeic?: boolean }): boolean {
  const normalized = mediaType.trim().toLowerCase();
  if (RASTER_IMAGE_MEDIA_TYPES.has(normalized)) return true;
  return options?.includeHeic === true && HEIC_IMAGE_MEDIA_TYPES.has(normalized);
}

/**
 * The kind a picked file starts as. A raster source within the decode bound is
 * attempted as an image; everything else, including an oversized raster and a
 * non-raster image such as SVG, goes straight to a file.
 */
export function classifyAttachmentKind(
  file: { type: string; size: number },
  options?: { includeHeic?: boolean },
): AttachmentKind {
  if (isRasterImageMediaType(file.type, options) && file.size <= MAX_IMAGE_SOURCE_BYTES) return "image";
  return "file";
}

function sizeLimit(kind: AttachmentKind): number {
  return kind === "file" ? MAX_FILE_BYTES : MAX_IMAGE_BYTES;
}

function usableSize(size: number | undefined): number {
  if (!Number.isFinite(size)) return 0;
  return Math.max(0, size ?? 0);
}

/**
 * The fail-closed batch check: a whole payload is sendable only when its count,
 * each item's own limit, cumulative file bytes, and cumulative attachment bytes
 * all fit. Used at submit and hydration boundaries.
 */
export function checkAttachmentCaps(
  items: readonly { kind?: AttachmentKind; size: number }[],
): AttachmentRejection | undefined {
  if (items.length > MAX_ATTACHMENTS) return "tooMany";
  let fileBytes = 0;
  let totalBytes = 0;
  for (const item of items) {
    const kind = item.kind ?? "image";
    const size = usableSize(item.size);
    if (size > sizeLimit(kind)) return "tooLarge";
    if (kind === "file") fileBytes += size;
    totalBytes += size;
  }
  if (fileBytes > MAX_TOTAL_FILE_BYTES) return "totalFileTooLarge";
  if (totalBytes > MAX_TOTAL_ATTACHMENT_BYTES) return "totalTooLarge";
  return undefined;
}

// admissionRejection is the check a file faces before it is staged at all:
// the count cap counting those already reserved, and the running budgets. A
// raster source within MAX_IMAGE_SOURCE_BYTES is decoded and scaled after
// admission, so only a file is measured against the per-item and cumulative
// file limits here; an oversized raster classifies as a file and fails those.
// Any file type is admissible, so the legacy "notImage" rejection is no longer
// produced.
export function admissionRejection(
  file: { type: string; size?: number },
  reservedCount: number,
  budget?: Partial<AttachmentBudget>,
  options?: { includeHeic?: boolean },
): AttachmentRejection | undefined {
  if (reservedCount >= MAX_ATTACHMENTS) return "tooMany";
  const size = usableSize(file.size);
  const kind = classifyAttachmentKind({ type: file.type, size }, options);
  if (kind === "file") {
    if (size > sizeLimit(kind)) return "tooLarge";
    if (usableSize(budget?.fileBytes) + size > MAX_TOTAL_FILE_BYTES) return "totalFileTooLarge";
    if (usableSize(budget?.totalBytes) + size > MAX_TOTAL_ATTACHMENT_BYTES) return "totalTooLarge";
  }
  return undefined;
}

// sizeRejection is the size check alone, for the bytes that will be sent: a
// caller that scales an image first (the phone) measures the result. A file
// measures against the file cap instead of the inline-image cap.
export function sizeRejection(bytes: number, kind: AttachmentKind = "image"): AttachmentRejection | undefined {
  return bytes > sizeLimit(kind) ? "tooLarge" : undefined;
}

// rejectionReason returns undefined when `file` is acceptable, or the web
// composer's words for the limit it broke, which it shows after "Couldn't
// attach": the bare filename for the legacy non-image refusal, else the
// filename and the limit.
// Admission comes first, so a file that breaks both count and size reports the
// count.
export function rejectionReason(
  file: RejectableFile,
  reservedCount: number,
  budget?: Partial<AttachmentBudget>,
  options?: { includeHeic?: boolean },
): string | undefined {
  const name = file.name || "unknown";
  const kind = classifyAttachmentKind({ type: file.type, size: file.size }, options);
  // Admission exempts a raster that will be scaled, but a caller passing bytes
  // it is about to send still measures them: keep the raw-size check.
  switch (admissionRejection(file, reservedCount, budget, options) ?? sizeRejection(file.size, kind)) {
    case "notImage":
      return name;
    case "tooMany":
      return `${name} (maximum ${MAX_ATTACHMENTS} attachments)`;
    case "tooLarge": {
      return kind === "file" ? `${name} (maximum 20 MB)` : `${name} (maximum 8 MB)`;
    }
    case "totalFileTooLarge":
      return `${name} (maximum 20 MB total for files)`;
    case "totalTooLarge":
      return `${name} (maximum 64 MB total)`;
    case undefined:
      return undefined;
  }
}

// fitImageDimensions is the size an image is redrawn at before encoding: its
// long edge capped to MAX_IMAGE_LONG_EDGE and the short edge scaled by the
// same ratio, rounded to whole pixels and never below one. An image that
// already fits is still rounded and clamped to whole pixels.
export function fitImageDimensions(width: number, height: number): { width: number; height: number } {
  const safeW = Math.max(1, Math.round(width));
  const safeH = Math.max(1, Math.round(height));
  const longEdge = Math.max(safeW, safeH);
  if (longEdge <= MAX_IMAGE_LONG_EDGE) return { width: safeW, height: safeH };
  return {
    width: Math.max(1, Math.round((safeW * MAX_IMAGE_LONG_EDGE) / longEdge)),
    height: Math.max(1, Math.round((safeH * MAX_IMAGE_LONG_EDGE) / longEdge)),
  };
}
