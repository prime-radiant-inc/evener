import {
  base64ByteLength,
  checkAttachmentCaps,
  estimatedInputAttachmentBytes,
  type InputAttachment,
  type InputItem,
  stripClientAttachmentMetadata,
} from "@evener/appwire-client";
import { HydrationError } from "@evener/appwire-client/state/mutation";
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

function digestToHex(digest: ArrayBuffer): string {
  return Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

// The durable record's attachment stages one Blob under a presentation id. The
// payload beside it names that id in metadata; hydration is the one place the
// two meet again, because the bytes never travel with the payload.
export async function computeBlobSha256(blob: Blob): Promise<string> {
  const bytes = new Uint8Array(await blob.arrayBuffer());
  const subtle = globalThis.crypto?.subtle;
  if (subtle !== undefined) {
    return digestToHex(await subtle.digest("SHA-256", bytes));
  }
  // SubtleCrypto exists only in a secure context; a page served over plain
  // HTTP still has to name the bytes it staged, and a non-cryptographic digest
  // would not pair a restored tile with its bytes anywhere else.
  return sha256Hex(bytes);
}

/** Read `source` once into a detached in-memory Blob snapshot and compute its
 * SHA-256 from those exact bytes, so moving or deleting a disk-backed File
 * after staging cannot break hydration at send time. */
export async function snapshotBlob(
  source: Blob,
  mediaType = source.type || "application/octet-stream",
): Promise<{ blob: Blob; contentSha: string }> {
  const buffer = await source.arrayBuffer();
  const bytes = new Uint8Array(buffer);
  const subtle = globalThis.crypto?.subtle;
  const contentSha = subtle !== undefined ? digestToHex(await subtle.digest("SHA-256", bytes)) : sha256Hex(bytes);
  return {
    blob: new Blob([buffer], { type: mediaType }),
    contentSha,
  };
}

// The synchronous half of the same hash, for a caller that already holds the
// bytes as base64: a legacy composer submission then pays no promise at all
// before its durable row can be written.
export function computeBase64Sha256(data: string): string {
  return sha256Hex(base64ToBytes(data));
}

const SHA256_K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5, 0xd807aa98,
  0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174, 0xe49b69c1, 0xefbe4786,
  0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da, 0x983e5152, 0xa831c66d, 0xb00327c8,
  0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967, 0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13,
  0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85, 0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819,
  0xd6990624, 0xf40e3585, 0x106aa070, 0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a,
  0x5b9cca4f, 0x682e6ff3, 0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7,
  0xc67178f2,
]);

function rotateRight(value: number, count: number): number {
  return (value >>> count) | (value << (32 - count));
}

function sha256Hex(bytes: Uint8Array): string {
  const padded = new Uint8Array(Math.ceil((bytes.length + 9) / 64) * 64);
  padded.set(bytes);
  padded[bytes.length] = 0x80;
  const view = new DataView(padded.buffer);
  const bitLength = bytes.length * 8;
  view.setUint32(padded.length - 8, Math.floor(bitLength / 0x100000000));
  view.setUint32(padded.length - 4, bitLength >>> 0);

  const words = new Uint32Array(64);
  let h0 = 0x6a09e667;
  let h1 = 0xbb67ae85;
  let h2 = 0x3c6ef372;
  let h3 = 0xa54ff53a;
  let h4 = 0x510e527f;
  let h5 = 0x9b05688c;
  let h6 = 0x1f83d9ab;
  let h7 = 0x5be0cd19;

  for (let offset = 0; offset < padded.length; offset += 64) {
    for (let index = 0; index < 16; index += 1) words[index] = view.getUint32(offset + index * 4);
    for (let index = 16; index < 64; index += 1) {
      const w15 = words[index - 15] ?? 0;
      const w2 = words[index - 2] ?? 0;
      const s0 = rotateRight(w15, 7) ^ rotateRight(w15, 18) ^ (w15 >>> 3);
      const s1 = rotateRight(w2, 17) ^ rotateRight(w2, 19) ^ (w2 >>> 10);
      words[index] = ((words[index - 16] ?? 0) + s0 + (words[index - 7] ?? 0) + s1) >>> 0;
    }

    let a = h0;
    let b = h1;
    let c = h2;
    let d = h3;
    let e = h4;
    let f = h5;
    let g = h6;
    let h = h7;

    for (let index = 0; index < 64; index += 1) {
      const s1 = rotateRight(e, 6) ^ rotateRight(e, 11) ^ rotateRight(e, 25);
      const choice = (e & f) ^ (~e & g);
      const t1 = (h + s1 + choice + (SHA256_K[index] ?? 0) + (words[index] ?? 0)) >>> 0;
      const s0 = rotateRight(a, 2) ^ rotateRight(a, 13) ^ rotateRight(a, 22);
      const majority = (a & b) ^ (a & c) ^ (b & c);
      const t2 = (s0 + majority) >>> 0;
      h = g;
      g = f;
      f = e;
      e = (d + t1) >>> 0;
      d = c;
      c = b;
      b = a;
      a = (t1 + t2) >>> 0;
    }

    h0 = (h0 + a) >>> 0;
    h1 = (h1 + b) >>> 0;
    h2 = (h2 + c) >>> 0;
    h3 = (h3 + d) >>> 0;
    h4 = (h4 + e) >>> 0;
    h5 = (h5 + f) >>> 0;
    h6 = (h6 + g) >>> 0;
    h7 = (h7 + h) >>> 0;
  }

  return [h0, h1, h2, h3, h4, h5, h6, h7].map((word) => word.toString(16).padStart(8, "0")).join("");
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
  readonly #urls = new Map<string, string>();

  get size(): number {
    return this.#urls.size;
  }

  resolve(attachment: MutationAttachment): string | undefined {
    const blob = attachment.blob as Blob | undefined;
    if (blob === undefined) return undefined;
    const existing = this.#urls.get(attachment.presentationId);
    if (existing !== undefined) return existing;
    const url = URL.createObjectURL(blob);
    this.#urls.set(attachment.presentationId, url);
    return url;
  }

  retainOnly(livePresentationIds: ReadonlySet<string>): void {
    for (const [presentationId, url] of this.#urls) {
      if (livePresentationIds.has(presentationId)) continue;
      URL.revokeObjectURL(url);
      this.#urls.delete(presentationId);
    }
  }

  clear(): void {
    for (const url of this.#urls.values()) URL.revokeObjectURL(url);
    this.#urls.clear();
  }
}
