import {
  base64ByteLength,
  checkAttachmentCaps,
  estimatedInputAttachmentBytes,
  type InputAttachment,
  type InputItem,
  stripClientAttachmentMetadata,
} from "@evener/appwire-client";
import type { PendingPreviewAttachment } from "@evener/appwire-client/state/mutation";
import { HydrationError } from "@evener/appwire-client/state/mutation";
import nacl from "tweetnacl";
import type { MutationAttachment, MutationRecord } from "./mutationOutbox";

// A standard browser-safe (no Node Buffer) ArrayBuffer -> base64 conversion:
// chunked through String.fromCharCode so a large image does not blow the call
// stack by spreading every byte in one call.
const CHUNK_SIZE = 0x8000;

export function arrayBufferToBase64(buf: ArrayBuffer): string {
  const bytes = new Uint8Array(buf);
  let binary = "";
  for (let i = 0; i < bytes.length; i += CHUNK_SIZE) {
    binary += String.fromCharCode(...bytes.subarray(i, i + CHUNK_SIZE));
  }
  return btoa(binary);
}

export function base64ToBytes(data: string): Uint8Array<ArrayBuffer> {
  const binary = atob(data);
  const bytes = new Uint8Array(binary.length);
  for (let index = 0; index < binary.length; index++) bytes[index] = binary.charCodeAt(index);
  return bytes;
}

// The web is the one host holding staged bytes as a Blob, and the one host
// whose durable outbox therefore stores them. A composer's attachment reaches
// this module either with its bytes already base64 (a legacy caller, a recovery
// restore) or with the Blob a picker produced; the durable record always takes
// the Blob, and the wire always takes base64 with the client-only identity
// stripped back off.
export interface WebInputAttachment extends InputAttachment {
  blob?: Blob;
}

/** Byte size of a staged web attachment, from declared metadata, Blob, or base64 data. */
export function webAttachmentByteSize(attachment: { size?: number; blob?: Blob; data?: string }): number {
  return (
    attachment.size ?? attachment.blob?.size ?? (attachment.data === undefined ? 0 : base64ByteLength(attachment.data))
  );
}

function sha512Hex(bytes: Uint8Array): string {
  return Array.from(nacl.hash(bytes), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

/** SHA-512 of a string, for a caller that must recognize a composition again
 * without keeping a second copy of its text. */
export function computeTextDigest(text: string): string {
  return sha512Hex(Uint8Array.from(new TextEncoder().encode(text)));
}

// The durable record's attachment stages one Blob under a presentation id. The
// payload beside it names that id in metadata; hydration is the one place the
// two meet again, because the bytes never travel with the payload.
export async function computeBlobDigest(blob: Blob): Promise<string> {
  return sha512Hex(new Uint8Array(await blob.arrayBuffer()));
}

/** Read `source` once into a detached in-memory Blob snapshot and compute its
 * SHA-512 digest from those exact bytes, so moving or deleting a disk-backed
 * File after staging cannot break hydration at send time. */
export async function snapshotBlob(
  source: Blob,
  mediaType = source.type || "application/octet-stream",
): Promise<{ blob: Blob; contentSha: string }> {
  const buffer = await source.arrayBuffer();
  return {
    blob: new Blob([buffer], { type: mediaType }),
    contentSha: sha512Hex(new Uint8Array(buffer)),
  };
}

// The synchronous half of the same digest, for a caller that already holds the
// bytes as base64: a legacy composer submission then pays no promise at all
// before its durable row can be written.
export function computeBase64Digest(data: string): string {
  return sha512Hex(base64ToBytes(data));
}

// The wire's attachment items, from a durable record's staged bytes. Caps are
// checked against the declared sizes before any Blob is read, so an oversized
// payload fails closed without materializing its base64.
export async function hydrateInputAttachmentsForWire(
  attachments: readonly WebInputAttachment[],
): Promise<InputAttachment[]> {
  const rejection = checkAttachmentCaps(
    attachments.map((attachment) => ({
      kind: attachment.kind ?? "image",
      size: webAttachmentByteSize(attachment),
    })),
  );
  if (rejection !== undefined) {
    throw new HydrationError("permanent", `Attachments cannot be sent: ${rejection}`);
  }

  const hydrated: InputAttachment[] = [];
  for (const attachment of attachments) {
    let data = attachment.data;
    if (data === undefined) {
      if (attachment.blob === undefined) {
        throw new HydrationError("permanent", "Attachment bytes are not available");
      }
      try {
        data = arrayBufferToBase64(await attachment.blob.arrayBuffer());
      } catch {
        throw new HydrationError("permanent", "Attachment bytes could not be read");
      }
    }
    hydrated.push({
      marker: attachment.marker,
      ...(attachment.kind === undefined ? {} : { kind: attachment.kind }),
      mediaType: attachment.mediaType,
      data,
      ...(attachment.name === undefined || attachment.name === "" ? {} : { name: attachment.name }),
    });
  }
  return hydrated;
}

function attachmentForItem(
  item: InputItem,
  attachments: readonly MutationAttachment[],
): MutationAttachment | undefined {
  const reference = item.metadata?.attachmentRefId;
  if (reference !== undefined) {
    const byReference = attachments.find((attachment) => attachment.presentationId === reference);
    if (byReference !== undefined) return byReference;
  }
  const marker = Number(item.metadata?.marker);
  if (!Number.isFinite(marker)) return undefined;
  return attachments.find((attachment) => attachment.marker === marker && (attachment.kind ?? "image") === item.type);
}

// A durable record's payload, wire-ready: every dehydrated attachment placeholder
// regains its base64 bytes from the record's Blobs, and the client-only identity
// keys leave the metadata. A legacy row that already carries inline `data` needs
// nothing from the records and passes through with the same strip.
export async function hydrateMutationPayload(record: MutationRecord): Promise<Record<string, unknown>> {
  const rawInput = record.payload.input;
  if (!Array.isArray(rawInput)) return record.payload;
  const attachments = record.attachments ?? [];
  const items = rawInput as InputItem[];
  // The cap boundary is the payload's own resolved items, not the staging:
  // a legacy row carries bytes inline, and two items may name the same
  // attachment staging (which would otherwise count once).
  const rejection = checkAttachmentCaps(
    items
      .filter((item) => item.type === "image" || item.type === "file")
      .map((item) => {
        const attachment = item.data === undefined ? attachmentForItem(item, attachments) : undefined;
        const size =
          attachment?.size ??
          attachment?.blob?.size ??
          (item.data === undefined ? 0 : estimatedInputAttachmentBytes([item]));
        return { kind: item.type === "file" ? "file" : "image", size };
      }),
  );
  if (rejection !== undefined) {
    throw new HydrationError("permanent", `Attachments cannot be sent: ${rejection}`);
  }
  // A legacy row carries its bytes inline already; only the placeholders a
  // dehydrated payload wrote need the record's attachments, and reading an
  // attachment no item names would fail a row that can still dispatch.
  const needed = new Map<InputItem, MutationAttachment>();
  for (const item of items) {
    if ((item.type !== "image" && item.type !== "file") || item.data !== undefined) continue;
    const attachment = attachmentForItem(item, attachments);
    if (attachment === undefined) {
      throw new HydrationError("permanent", "Attachment bytes are not available");
    }
    needed.set(item, attachment);
  }
  const dataByAttachment = new Map<MutationAttachment, string>();
  if (needed.size > 0) {
    const staged = [...new Set(needed.values())];
    const hydrated = await hydrateInputAttachmentsForWire(staged);
    staged.forEach((attachment, index) => {
      const data = hydrated[index]?.data;
      if (data !== undefined) dataByAttachment.set(attachment, data);
    });
  }

  const input = items.map((item): InputItem => {
    if (item.type !== "image" && item.type !== "file") return item;
    let data = item.data;
    if (data === undefined) {
      const attachment = needed.get(item);
      data = attachment === undefined ? undefined : dataByAttachment.get(attachment);
    }
    if (data === undefined) {
      throw new HydrationError("permanent", "Attachment bytes are not available");
    }
    return {
      ...(stripClientAttachmentMetadata([{ ...item, data }])[0] as InputItem),
      ...(item.type === "file" && item.name === undefined ? { name: "file" } : {}),
    };
  });

  return { ...record.payload, input };
}

// One object URL per staging of bytes. The projection re-reads the same
// presentation id from IndexedDB on every refresh, and a fresh Blob object must
// not replace the URL the rendered row is already showing; `retainOnly` is what
// ends a URL, when its staging leaves the outbox, optimistic and recovery maps.
export class AttachmentPreviewUrlCache {
  readonly #served = new Map<string, { url: string; blob: Blob }>();

  get size(): number {
    return this.#served.size;
  }

  // An attachment that names bytes the cache already served - a promoted row
  // re-resolving the queue row's own preview - answers with that same URL, so
  // the identity is enough when the bytes are not staged beside it.
  resolve(attachment: PendingPreviewAttachment): string | undefined {
    const blob = attachment.blob as Blob | undefined;
    const existing = this.#served.get(attachment.presentationId);
    if (existing !== undefined) return existing.url;
    if (blob === undefined) return undefined;
    const url = URL.createObjectURL(blob);
    this.#served.set(attachment.presentationId, { url, blob });
    return url;
  }

  /** The bytes behind a URL this cache served, for a row that must carry them
   * into durable storage rather than resolve the URL again after a reload. */
  blob(presentationId: string): Blob | undefined {
    return this.#served.get(presentationId)?.blob;
  }

  retainOnly(livePresentationIds: ReadonlySet<string>): void {
    for (const [presentationId, served] of this.#served) {
      if (livePresentationIds.has(presentationId)) continue;
      URL.revokeObjectURL(served.url);
      this.#served.delete(presentationId);
    }
  }

  clear(): void {
    for (const served of this.#served.values()) URL.revokeObjectURL(served.url);
    this.#served.clear();
  }
}

// The cache the projection serves queue-row previews from, and the one place a
// promotion can ask for the bytes a preview URL was made from.
export const attachmentPreviewUrls = new AttachmentPreviewUrlCache();
