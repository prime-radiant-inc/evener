// @vitest-environment node
import { describe, expect, test } from "vitest";
import {
  type AttachmentKind,
  admissionRejection,
  checkAttachmentCaps,
  classifyAttachmentKind,
  fitImageDimensions,
  IMAGE_JPEG_QUALITY,
  isRasterImageMediaType,
  MAX_ATTACHMENT_BYTES,
  MAX_ATTACHMENTS,
  MAX_FILE_BYTES,
  MAX_IMAGE_BYTES,
  MAX_IMAGE_LONG_EDGE,
  MAX_IMAGE_SOURCE_BYTES,
  MAX_SOURCE_BYTES,
  MAX_SOURCE_PIXELS,
  MAX_TOTAL_ATTACHMENT_BYTES,
  MAX_TOTAL_FILE_BYTES,
  rejectionReason,
  sizeRejection,
} from "./attachmentLimits";

// parity-m5-composer.md §G: max 8 attachments, max 8 MiB per file, the
// 8-count cap cumulative across the whole composer session (paste + drag +
// picker share one running total). rejectionReason takes the count already
// reserved so far as an explicit input rather than reading global state,
// so it stays a pure function the ingestion loop can call once per file.

test("accepts a normal in-limits image", () => {
  expect(rejectionReason({ type: "image/png", size: 1024, name: "shot.png" }, 0)).toBeUndefined();
});

test("accepts non-image attachments now that files share the composer", () => {
  expect(rejectionReason({ type: "application/pdf", size: 1024, name: "doc.pdf" }, 0)).toBeUndefined();
  expect(rejectionReason({ type: "text/csv", size: 10, name: "rows.csv" }, 0)).toBeUndefined();
  expect(rejectionReason({ type: "image/svg+xml", size: 10, name: "icon.svg" }, 0)).toBeUndefined();
  expect(rejectionReason({ type: "", size: 10, name: "blob" }, 0)).toBeUndefined();
  expect(rejectionReason({ type: "", size: 0, name: "empty" }, 0)).toBeUndefined();
});

test("rejects the file once the 8-image cap is already reserved", () => {
  expect(rejectionReason({ type: "image/png", size: 1024, name: "ninth.png" }, MAX_ATTACHMENTS)).toBeDefined();
  expect(admissionRejection({ type: "image/png" }, MAX_ATTACHMENTS)).toBe("tooMany");
});

test("accepts the 8th image (reservedCount 7, zero-indexed) - the cap rejects only the 9th onward", () => {
  expect(rejectionReason({ type: "image/png", size: 1024, name: "eighth.png" }, MAX_ATTACHMENTS - 1)).toBeUndefined();
});

test("exempts a raster image from the per-item cap at admission", () => {
  expect(admissionRejection({ type: "image/png", size: MAX_ATTACHMENT_BYTES + 1 }, 0)).toBeUndefined();
  // A caller passing the bytes it is about to send still measures them raw.
  expect(rejectionReason({ type: "image/png", size: MAX_ATTACHMENT_BYTES + 1, name: "big.png" }, 0)).toBeDefined();
  expect(sizeRejection(MAX_ATTACHMENT_BYTES + 1)).toBe("tooLarge");
});

test("accepts a file exactly at the 8 MB boundary", () => {
  expect(rejectionReason({ type: "image/png", size: MAX_ATTACHMENT_BYTES, name: "exact.png" }, 0)).toBeUndefined();
});

test("count cap is checked before the size cap", () => {
  // A file that is BOTH over the count cap AND oversized reports the count
  // rejection, not the size one.
  expect(admissionRejection({ type: "application/pdf", size: MAX_FILE_BYTES + 1 }, MAX_ATTACHMENTS)).toBe("tooMany");
  expect(admissionRejection({ type: "application/pdf", size: MAX_FILE_BYTES + 1 }, 0)).toBe("tooLarge");
  expect(
    rejectionReason({ type: "application/pdf", size: MAX_FILE_BYTES + 1, name: "x.pdf" }, MAX_ATTACHMENTS),
  ).toBeDefined();
});

// The two checks behind rejectionReason, for a caller that makes them at
// different moments: the phone admits a picked image by type and count, and
// measures its size only after scaling it (#3166).
test("admits an image by type and count alone, whatever its size", () => {
  expect(admissionRejection({ type: "image/png" }, 0)).toBeUndefined();
  expect(admissionRejection({ type: "text/plain" }, 0)).toBeUndefined();
  expect(admissionRejection({ type: "image/png" }, MAX_ATTACHMENTS)).toBe("tooMany");
  expect(admissionRejection({ type: "text/plain" }, MAX_ATTACHMENTS)).toBe("tooMany");
});

test("measures size alone, up to and including the limit", () => {
  expect(sizeRejection(MAX_ATTACHMENT_BYTES)).toBeUndefined();
  expect(sizeRejection(MAX_ATTACHMENT_BYTES + 1)).toBe("tooLarge");
  expect(sizeRejection(MAX_FILE_BYTES, "file")).toBeUndefined();
  expect(sizeRejection(MAX_FILE_BYTES + 1, "file")).toBe("tooLarge");
});

// --- Unified attachment limits ---------------------------------------------
// Spec §1: images up to 8 MiB post-encode, files up to 20 MiB each and 20 MiB
// cumulative, 8 attachments combined, 64 MiB combined bytes.

test("pins the shared image and file limits", () => {
  expect(MAX_ATTACHMENTS).toBe(8);
  expect(MAX_IMAGE_BYTES).toBe(8 * 1024 * 1024);
  expect(MAX_ATTACHMENT_BYTES).toBe(MAX_IMAGE_BYTES);
  expect(MAX_IMAGE_SOURCE_BYTES).toBe(25 * 1024 * 1024);
  expect(MAX_SOURCE_BYTES).toBe(MAX_IMAGE_SOURCE_BYTES);
  expect(MAX_FILE_BYTES).toBe(20 * 1024 * 1024);
  expect(MAX_TOTAL_FILE_BYTES).toBe(20 * 1024 * 1024);
  expect(MAX_TOTAL_ATTACHMENT_BYTES).toBe(64 * 1024 * 1024);
});

test("recognizes raster image media types", () => {
  for (const mediaType of ["image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp"]) {
    expect(isRasterImageMediaType(mediaType)).toBe(true);
  }
  for (const mediaType of ["image/svg+xml", "image/tiff", "application/pdf", "text/csv", ""]) {
    expect(isRasterImageMediaType(mediaType)).toBe(false);
  }
  expect(isRasterImageMediaType("IMAGE/PNG")).toBe(true);
});

test("treats HEIC/HEIF as non-inline files in the web raster classifier", () => {
  expect(isRasterImageMediaType("image/heic")).toBe(false);
  expect(isRasterImageMediaType("image/heif")).toBe(false);
});

test("classifies a raster source within the decode bound as an image", () => {
  expect(classifyAttachmentKind({ type: "image/png", size: 0 })).toBe("image");
  expect(classifyAttachmentKind({ type: "image/jpeg", size: MAX_IMAGE_SOURCE_BYTES })).toBe("image");
});

test("classifies oversized rasters and every non-raster as files", () => {
  expect(classifyAttachmentKind({ type: "image/png", size: MAX_IMAGE_SOURCE_BYTES + 1 })).toBe("file");
  expect(classifyAttachmentKind({ type: "image/svg+xml", size: 10 })).toBe("file");
  expect(classifyAttachmentKind({ type: "application/pdf", size: 10 })).toBe("file");
  expect(classifyAttachmentKind({ type: "", size: 0 })).toBe("file");
  expect(classifyAttachmentKind({ type: "image/heic", size: 10 })).toBe("file");
});

const capItem = (kind: AttachmentKind, size: number) => ({ kind, size });

test("allows eight images at the per-image cap, exactly the combined byte cap", () => {
  const items = Array.from({ length: MAX_ATTACHMENTS }, () => capItem("image", MAX_IMAGE_BYTES));
  expect(checkAttachmentCaps(items)).toBeUndefined();
});

test("rejects more than eight attachments", () => {
  const items = Array.from({ length: MAX_ATTACHMENTS + 1 }, () => capItem("file", 1));
  expect(checkAttachmentCaps(items)).toBe("tooMany");
});

test("rejects an item over its own size cap", () => {
  expect(checkAttachmentCaps([capItem("image", MAX_IMAGE_BYTES + 1)])).toBe("tooLarge");
  expect(checkAttachmentCaps([capItem("file", MAX_FILE_BYTES + 1)])).toBe("tooLarge");
  expect(checkAttachmentCaps([capItem("image", MAX_IMAGE_BYTES)])).toBeUndefined();
  expect(checkAttachmentCaps([capItem("file", MAX_FILE_BYTES)])).toBeUndefined();
});

test("rejects cumulative file bytes over the file budget", () => {
  expect(checkAttachmentCaps([capItem("file", 11 * 1024 * 1024), capItem("file", 11 * 1024 * 1024)])).toBe(
    "totalFileTooLarge",
  );
});

test("rejects combined attachment bytes over the total budget", () => {
  const images = Array.from({ length: 7 }, () => capItem("image", MAX_IMAGE_BYTES));
  expect(checkAttachmentCaps([...images, capItem("file", 9 * 1024 * 1024)])).toBe("totalTooLarge");
});

test("admits a non-image file up to its own cap and the file budget", () => {
  expect(admissionRejection({ type: "application/pdf", size: 1024 }, 0)).toBeUndefined();
  expect(admissionRejection({ type: "application/pdf", size: MAX_FILE_BYTES }, 0)).toBeUndefined();
  expect(admissionRejection({ type: "application/pdf", size: MAX_FILE_BYTES + 1 }, 0)).toBe("tooLarge");
});

test("admits a raster up to the source bound and rejects one past it as a file", () => {
  // A camera photo above the 8 MiB inline cap is decoded and scaled later.
  expect(admissionRejection({ type: "image/jpeg", size: 12 * 1024 * 1024 }, 0)).toBeUndefined();
  expect(admissionRejection({ type: "image/png", size: MAX_IMAGE_BYTES }, 0)).toBeUndefined();
  expect(admissionRejection({ type: "image/jpeg", size: MAX_IMAGE_SOURCE_BYTES }, 0)).toBeUndefined();
  // Past the source bound it is a file, and files cap at 20 MiB.
  expect(admissionRejection({ type: "image/jpeg", size: MAX_IMAGE_SOURCE_BYTES + 1 }, 0)).toBe("tooLarge");
});

test("rejects a file that would push the running file budget over its cap", () => {
  // The budget is the bytes already reserved; the new file adds its own size.
  expect(admissionRejection({ type: "text/csv", size: 5 * 1024 * 1024 }, 0, { fileBytes: 15 * 1024 * 1024 })).toBe(
    undefined,
  );
  expect(admissionRejection({ type: "text/csv", size: 5 * 1024 * 1024 }, 0, { fileBytes: 15 * 1024 * 1024 + 1 })).toBe(
    "totalFileTooLarge",
  );
});

test("rejects a raw file that would push the combined running budget over its cap while admitting raster images for encoding", () => {
  expect(
    admissionRejection({ type: "application/pdf", size: 5 * 1024 * 1024 }, 0, { totalBytes: 60 * 1024 * 1024 }),
  ).toBe("totalTooLarge");
  expect(
    admissionRejection({ type: "application/pdf", size: 4 * 1024 * 1024 }, 0, { totalBytes: 60 * 1024 * 1024 }),
  ).toBeUndefined();
  // Raster images within MAX_IMAGE_SOURCE_BYTES encode before being charged to the combined send cap.
  expect(
    admissionRejection({ type: "image/png", size: 9 * 1024 * 1024 }, 7, { totalBytes: 60 * 1024 * 1024 }),
  ).toBeUndefined();
});

test("reports a running-budget breach through rejectionReason", () => {
  expect(
    rejectionReason({ type: "text/csv", size: 6 * 1024 * 1024, name: "rows.csv" }, 0, {
      fileBytes: 15 * 1024 * 1024,
    }),
  ).toBeDefined();
  expect(
    rejectionReason({ type: "application/pdf", size: 6 * 1024 * 1024, name: "report.pdf" }, 0, {
      totalBytes: 60 * 1024 * 1024,
    }),
  ).toBeDefined();
  expect(rejectionReason({ type: "text/csv", size: 1024, name: "rows.csv" }, 0, { fileBytes: 1024 })).toBeUndefined();
});

// Composers that decode an image before sending it bound the decode with the
// source's own bytes and pixels, then scale the result and encode it. These
// shared values keep the phone and the web composer on the same bounds.
test("pins the shared source and encoding limits", () => {
  expect(MAX_SOURCE_BYTES).toBe(25 * 1024 * 1024);
  expect(MAX_SOURCE_PIXELS).toBe(8064 * 6048);
  expect(MAX_IMAGE_LONG_EDGE).toBe(2048);
  expect(IMAGE_JPEG_QUALITY).toBe(0.85);
});

describe("fitImageDimensions caps the long edge and clamps to whole pixels", () => {
  test.each([
    {
      title: "fits a landscape image's long edge to the shared cap",
      width: 4032,
      height: 3024,
      expected: { width: 2048, height: 1536 },
    },
    {
      title: "fits a portrait image's long edge to the shared cap",
      width: 3024,
      height: 4032,
      expected: { width: 1536, height: 2048 },
    },
    {
      title: "fits a square image to the shared cap on both edges",
      width: 4096,
      height: 4096,
      expected: { width: 2048, height: 2048 },
    },
    {
      title: "leaves an 800x600 image that already fits its dimensions",
      width: 800,
      height: 600,
      expected: { width: 800, height: 600 },
    },
    {
      title: "leaves a 2048x1536 image untouched at the shared cap",
      width: 2048,
      height: 1536,
      expected: { width: 2048, height: 1536 },
    },
    {
      title: "clamps a zero-sized image to one pixel on both edges",
      width: 0,
      height: 0,
      expected: { width: 1, height: 1 },
    },
    {
      title: "clamps a non-positive edge to one pixel and keeps the other edge",
      width: -5,
      height: 100,
      expected: { width: 1, height: 100 },
    },
    {
      title: "rounds fractional dimensions to whole pixels",
      width: 800.4,
      height: 600.6,
      expected: { width: 800, height: 601 },
    },
    {
      title: "never scales a 10000x1 image's short edge below one pixel",
      width: 10000,
      height: 1,
      expected: { width: 2048, height: 1 },
    },
    {
      title: "never scales a 1x10000 image's short edge below one pixel",
      width: 1,
      height: 10000,
      expected: { width: 1, height: 2048 },
    },
  ])("$title", ({ width, height, expected }) => {
    expect(fitImageDimensions(width, height)).toEqual(expected);
  });
});

test("fits a landscape image's long edge to the shared cap", () => {
  expect(fitImageDimensions(4032, 3024)).toEqual({ width: 2048, height: 1536 });
});

test("fits a portrait image's long edge to the shared cap", () => {
  expect(fitImageDimensions(3024, 4032)).toEqual({ width: 1536, height: 2048 });
});

test("fits a square image to the shared cap on both edges", () => {
  expect(fitImageDimensions(4096, 4096)).toEqual({ width: 2048, height: 2048 });
});

test("leaves an image that already fits its dimensions", () => {
  expect(fitImageDimensions(800, 600)).toEqual({ width: 800, height: 600 });
  expect(fitImageDimensions(2048, 1536)).toEqual({ width: 2048, height: 1536 });
});

test("clamps a zero-sized image to one pixel on both edges", () => {
  expect(fitImageDimensions(0, 0)).toEqual({ width: 1, height: 1 });
});

test("clamps a non-positive edge to one pixel and keeps the other edge", () => {
  expect(fitImageDimensions(-5, 100)).toEqual({ width: 1, height: 100 });
});

test("rounds fractional dimensions to whole pixels", () => {
  expect(fitImageDimensions(800.4, 600.6)).toEqual({ width: 800, height: 601 });
});

test("never scales an edge below one pixel", () => {
  expect(fitImageDimensions(10000, 1)).toEqual({ width: 2048, height: 1 });
  expect(fitImageDimensions(1, 10000)).toEqual({ width: 1, height: 2048 });
});
