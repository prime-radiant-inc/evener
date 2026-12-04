// @vitest-environment node

import type { InputItem } from "@evener/appwire-client";
import { HydrationError, projectPendingMessages } from "@evener/appwire-client/state/mutation";
import { afterEach, describe, expect, test, vi } from "vitest";
import {
  AttachmentPreviewUrlCache,
  computeBlobDigest,
  hydrateInputAttachmentsForWire,
  hydrateMutationPayload,
  type WebInputAttachment,
} from "./attachmentHydration";
import type { MutationAttachment, MutationOutboxRecord, MutationRecord } from "./mutationOutbox";

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

function blobOf(text: string, mediaType = "text/plain"): Blob {
  return new Blob([text], { type: mediaType });
}

function attachment(overrides: Partial<MutationAttachment> = {}): MutationAttachment {
  return {
    presentationId: "presentation-1",
    marker: 1,
    kind: "image",
    name: "pic.png",
    mediaType: "image/png",
    size: 5,
    blob: blobOf("hello", "image/png"),
    ...overrides,
  };
}

function record(input: InputItem[], attachments: MutationAttachment[] = []): MutationRecord {
  return {
    targetRef: "ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", input },
    attachments,
    optimisticDisplay: { method: "turn/start", input },
    version: 1,
    clientMutationId: "mutation-1",
    intentSequence: 0,
    createdAt: 0,
  };
}

function imageItem(metadata: Record<string, string> = {}): InputItem {
  return { type: "image", mediaType: "image/png", name: "pic.png", metadata };
}

describe("computeBlobDigest", () => {
  test("hashes blob bytes to lowercase hex SHA-512 identically with or without SubtleCrypto", async () => {
    const helloDigest =
      "9b71d224bd62f3785d96d46ad3ea3d73319bfbc2890caadae2dff72519673ca72323c3d99ba5c11d7c7acc6e14b8c5da0c4663475c2e5c3adef46f73bcdec043";
    expect(await computeBlobDigest(blobOf("hello"))).toBe(helloDigest);
    expect(await computeBlobDigest(blobOf(""))).toBe(
      "cf83e1357eefb8bdf1542850d66d8007d620e4050b5715dc83f4a921d36ce9ce47d0d13c5d85f2b0ff8318d2877eec2f63b931bd47417a81a538327af927da3e",
    );
    vi.stubGlobal("crypto", { ...globalThis.crypto, subtle: undefined });
    expect(await computeBlobDigest(blobOf("hello"))).toBe(helloDigest);
  });
});

describe("hydrateMutationPayload", () => {
  test("hydrates image and file placeholders from their blobs and keeps only the marker metadata", async () => {
    const image = attachment({ presentationId: "image-ref", contentSha: "image-sha" });
    const file = attachment({
      presentationId: "file-ref",
      marker: 2,
      kind: "file",
      name: "doc.pdf",
      mediaType: "application/pdf",
      size: 3,
      contentSha: "file-sha",
      blob: blobOf("abc", "application/pdf"),
    });
    const payload = await hydrateMutationPayload(
      record(
        [
          { type: "text", text: "hello" },
          imageItem({
            marker: "1",
            attachmentRefId: "image-ref",
            contentSha: "image-sha",
            size: "5",
          }),
          {
            type: "file",
            mediaType: "application/pdf",
            name: "doc.pdf",
            metadata: { marker: "2", attachmentRefId: "file-ref", contentSha: "file-sha", size: "3" },
          },
        ],
        [image, file],
      ),
    );

    const input = payload.input as InputItem[];
    expect(input).toEqual([
      { type: "text", text: "hello" },
      { type: "image", mediaType: "image/png", name: "pic.png", data: "aGVsbG8=", metadata: { marker: "1" } },
      { type: "file", mediaType: "application/pdf", name: "doc.pdf", data: "YWJj", metadata: { marker: "2" } },
    ]);
    const wire = JSON.stringify(payload);
    expect(wire).not.toContain("attachmentRefId");
    expect(wire).not.toContain("contentSha");
    expect(wire).not.toContain('"size"');
  });

  test("passes a legacy record carrying inline data through cleanly", async () => {
    const payload = await hydrateMutationPayload(
      record([
        {
          type: "image",
          mediaType: "image/png",
          data: "aGVsbG8=",
          name: "pic.png",
          metadata: { marker: "1", attachmentRefId: "legacy-ref", contentSha: "legacy-sha", size: "5" },
        },
      ]),
    );

    expect(payload.input).toEqual([
      { type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png", metadata: { marker: "1" } },
    ]);
  });

  test("finds the attachment by marker and kind when the payload carries no ref", async () => {
    const payload = await hydrateMutationPayload(
      record([imageItem({ marker: "1" })], [attachment({ presentationId: "unreferenced" })]),
    );
    expect((payload.input as InputItem[])[0]?.data).toBe("aGVsbG8=");
  });

  test("a legacy inline payload still dispatches when a staged Blob cannot be read", async () => {
    const unreadable = attachment({ presentationId: "legacy-ref", blob: { size: 5 } as unknown as Blob });
    const payload = await hydrateMutationPayload(
      record(
        [
          {
            type: "image",
            mediaType: "image/png",
            data: "aGVsbG8=",
            name: "pic.png",
            metadata: { marker: "1", attachmentRefId: "legacy-ref" },
          },
        ],
        [unreadable],
      ),
    );
    expect((payload.input as InputItem[])[0]?.data).toBe("aGVsbG8=");
  });

  test("rejects an attachment with no bytes as a permanent hydration failure", async () => {
    const missing = attachment({ blob: undefined as unknown as Blob });
    await expect(hydrateMutationPayload(record([imageItem({ marker: "1" })], [missing]))).rejects.toMatchObject({
      name: "HydrationError",
      kind: "permanent",
    });
  });

  test("rejects a dehydrated item no attachment answers for as a permanent hydration failure", async () => {
    const unmatched = attachment({ presentationId: "other", marker: 2 });
    const failure = hydrateMutationPayload(record([imageItem({ marker: "1" })], [unmatched]));
    await expect(failure).rejects.toBeInstanceOf(HydrationError);
    await expect(failure).rejects.toMatchObject({ kind: "permanent" });
  });

  test("rejects more attachments than the cap allows", async () => {
    const many = Array.from({ length: 9 }, (_, index) =>
      attachment({ presentationId: `p${index}`, marker: index + 1, size: 1, blob: blobOf("x") }),
    );
    const items = many.map((staged) =>
      imageItem({ marker: String(staged.marker), attachmentRefId: staged.presentationId }),
    );
    await expect(hydrateMutationPayload(record(items, many))).rejects.toMatchObject({
      name: "HydrationError",
      kind: "permanent",
    });
  });

  test("rejects cumulative file bytes over the file budget", async () => {
    const files = [1, 2].map((marker) =>
      attachment({
        presentationId: `p${marker}`,
        marker,
        kind: "file",
        name: `doc-${marker}.bin`,
        mediaType: "application/octet-stream",
        size: 20 * 1024 * 1024,
        blob: blobOf("x"),
      }),
    );
    const items = files.map((staged) => ({
      type: "file" as const,
      mediaType: staged.mediaType,
      name: staged.name,
      metadata: { marker: String(staged.marker), attachmentRefId: staged.presentationId },
    }));
    await expect(hydrateMutationPayload(record(items, files))).rejects.toMatchObject({
      name: "HydrationError",
      kind: "permanent",
    });
  });

  test("rejects total attachment bytes over the combined budget", async () => {
    const images = Array.from({ length: 6 }, (_, index) =>
      attachment({
        presentationId: `i${index}`,
        marker: index + 1,
        size: 8 * 1024 * 1024,
        blob: blobOf("x"),
      }),
    );
    const file = attachment({
      presentationId: "f1",
      marker: 7,
      kind: "file",
      name: "doc.bin",
      mediaType: "application/octet-stream",
      size: 18 * 1024 * 1024,
      blob: blobOf("x"),
    });
    const items: InputItem[] = [
      ...images.map((staged) => imageItem({ marker: String(staged.marker), attachmentRefId: staged.presentationId })),
      {
        type: "file",
        mediaType: file.mediaType,
        name: file.name,
        metadata: { marker: String(file.marker), attachmentRefId: file.presentationId },
      },
    ];
    await expect(hydrateMutationPayload(record(items, [...images, file]))).rejects.toMatchObject({
      name: "HydrationError",
      kind: "permanent",
    });
  });
});

describe("hydrateInputAttachmentsForWire", () => {
  test("returns only wire attachment fields", async () => {
    const wire: WebInputAttachment[] = await hydrateInputAttachmentsForWire([attachment()]);
    expect(wire).toEqual([{ marker: 1, kind: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png" }]);
  });
});

describe("AttachmentPreviewUrlCache", () => {
  function objectUrls() {
    let next = 0;
    const create = vi.spyOn(URL, "createObjectURL").mockImplementation(() => `blob:preview-${++next}`);
    const revoke = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);
    return { create, revoke };
  }

  test("keeps one object URL per presentation id", async () => {
    const { create } = objectUrls();
    const cache = new AttachmentPreviewUrlCache();
    const staged = attachment({ presentationId: "p1" });
    const first = cache.resolve(staged);
    const again = cache.resolve(attachment({ presentationId: "p1", blob: blobOf("different bytes", "image/png") }));

    expect(first).toBe("blob:preview-1");
    expect(again).toBe(first);
    expect(create).toHaveBeenCalledTimes(1);
    // The bytes a promotion carries must be the ones this URL serves, not a
    // later staging that happened to reuse the id.
    expect(cache.blob("p1")).toBe(staged.blob);
  });

  test("revokes URLs whose presentation id left the live set, and clear revokes the rest", () => {
    const { revoke } = objectUrls();
    const cache = new AttachmentPreviewUrlCache();
    const first = cache.resolve(attachment({ presentationId: "p1" }));
    const second = cache.resolve(attachment({ presentationId: "p2", marker: 2 }));
    if (first === undefined || second === undefined) throw new Error("preview URLs were not created");

    cache.retainOnly(new Set(["p2"]));
    expect(revoke).toHaveBeenCalledWith(first);
    expect(revoke).not.toHaveBeenCalledWith(second);
    expect(cache.blob("p1")).toBeUndefined();

    cache.retainOnly(new Set(["p2"]));
    expect(revoke).toHaveBeenCalledTimes(1);

    cache.clear();
    expect(revoke).toHaveBeenCalledWith(second);
    expect(cache.blob("p2")).toBeUndefined();
  });

  test("answers undefined for an attachment with no bytes", () => {
    const { create } = objectUrls();
    const cache = new AttachmentPreviewUrlCache();
    expect(cache.resolve(attachment({ blob: undefined as unknown as Blob }))).toBeUndefined();
    expect(create).not.toHaveBeenCalled();
  });

  test("resolves an attachment identity whose URL is already cached", () => {
    objectUrls();
    const cache = new AttachmentPreviewUrlCache();
    const created = cache.resolve(attachment({ presentationId: "p1" }));

    expect(cache.resolve({ presentationId: "p1", marker: 1, name: "pic.png", mediaType: "image/png" })).toBe(created);
    expect(
      cache.resolve({ presentationId: "p2", marker: 2, name: "other.png", mediaType: "image/png" }),
    ).toBeUndefined();
  });
});

describe("a promoted preview resolves through the URL the queue row resolved", () => {
  function objectUrls() {
    let next = 0;
    vi.spyOn(URL, "createObjectURL").mockImplementation(() => `blob:preview-${++next}`);
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);
  }

  // What promoteQueuedAsSteer writes for a preview it holds no bytes for: the
  // attachment's identity and nothing else.
  function promotedRecord(): MutationOutboxRecord {
    const input: InputItem[] = [
      {
        type: "image",
        mediaType: "image/png",
        name: "shot.png",
        metadata: { marker: "1", attachmentRefId: "image-1", contentSha: "sha-image" },
      },
    ];
    return {
      version: 1,
      clientMutationId: "promote-preview",
      targetRef: "ref_a",
      method: "turn/promoteQueuedAsSteer",
      payload: { ref: "ref_a", input, clientMutationId: "promote-preview" },
      attachments: [],
      optimisticDisplay: { method: "turn/promoteQueuedAsSteer", input },
      intentSequence: 0,
      createdAt: 0,
      state: "submitting",
    };
  }

  test("keeps the thumbnail the queue row already served", () => {
    objectUrls();
    const cache = new AttachmentPreviewUrlCache();
    const queueUrl = cache.resolve(attachment({ presentationId: "image-1" }));
    if (queueUrl === undefined) throw new Error("queue preview URL was not created");

    const rows = projectPendingMessages({
      ref: "ref_a",
      outbox: [promotedRecord()],
      optimistic: [],
      recovery: [],
      model: undefined,
      isOwnMutationRecord: () => true,
      resolveAttachmentPreviewUrl: (candidate) => cache.resolve(candidate),
    });

    expect(rows[0]?.images).toEqual([
      { src: queueUrl, name: "shot.png", attachmentRefId: "image-1", contentSha: "sha-image" },
    ]);
  });

  test("keeps only the count when this client never resolved the attachment", () => {
    objectUrls();
    const cache = new AttachmentPreviewUrlCache();

    const rows = projectPendingMessages({
      ref: "ref_a",
      outbox: [promotedRecord()],
      optimistic: [],
      recovery: [],
      model: undefined,
      isOwnMutationRecord: () => true,
      resolveAttachmentPreviewUrl: (candidate) => cache.resolve(candidate),
    });

    expect(rows[0]?.images).toEqual([]);
    expect(rows[0]?.imageCount).toBe(1);
  });
});

describe("hydrateMutationPayload caps over payload items", () => {
  test("counts duplicate attachmentRefId references against the file budget", async () => {
    const staged = attachment({
      presentationId: "file-ref",
      marker: 1,
      kind: "file",
      name: "big.bin",
      mediaType: "application/octet-stream",
      size: 11 * 1024 * 1024,
      blob: blobOf("small", "application/octet-stream"),
    });
    const item: InputItem = {
      type: "file",
      mediaType: "application/octet-stream",
      name: "big.bin",
      metadata: { marker: "1", attachmentRefId: "file-ref", size: String(11 * 1024 * 1024) },
    };

    await expect(hydrateMutationPayload(record([item, { ...item }], [staged]))).rejects.toBeInstanceOf(HydrationError);
  });

  test("counts duplicate attachmentRefId references against the attachment count", async () => {
    const staged = attachment({ presentationId: "file-ref", marker: 1, kind: "file", size: 1 });
    const item: InputItem = {
      type: "file",
      mediaType: "application/octet-stream",
      name: "one.bin",
      metadata: { marker: "1", attachmentRefId: "file-ref", size: "1" },
    };
    const items = Array.from({ length: 9 }, () => ({ ...item }));

    await expect(hydrateMutationPayload(record(items, [staged]))).rejects.toBeInstanceOf(HydrationError);
  });

  test("fails closed on a legacy inline image past the image cap", async () => {
    const data = "A".repeat(Math.ceil(((8 * 1024 * 1024 + 2) * 4) / 3));
    const item: InputItem = { type: "image", mediaType: "image/png", name: "inline.png", data };

    await expect(hydrateMutationPayload(record([item]))).rejects.toBeInstanceOf(HydrationError);
  });

  test("wraps a local Blob read failure before dispatch as a permanent HydrationError", async () => {
    const broken = new Blob([new Uint8Array([1, 2, 3])], { type: "application/pdf" });
    broken.arrayBuffer = () => Promise.reject(new DOMException("file moved", "NotReadableError"));
    const staged = attachment({ presentationId: "moved-ref", marker: 1, kind: "file", size: 3, blob: broken });

    await expect(
      hydrateInputAttachmentsForWire([
        { marker: 1, kind: "file", name: "moved.pdf", mediaType: "application/pdf", size: 3, blob: broken },
      ]),
    ).rejects.toMatchObject({ name: "HydrationError", kind: "permanent" });
    await expect(
      hydrateMutationPayload(
        record(
          [
            {
              type: "file",
              mediaType: "application/pdf",
              name: "moved.pdf",
              metadata: { marker: "1", attachmentRefId: "moved-ref", size: "3" },
            },
          ],
          [staged],
        ),
      ),
    ).rejects.toMatchObject({ name: "HydrationError", kind: "permanent" });
  });
});
