/** The largest UTF-8 byte length a single transcript cache bridge frame may have. */
export const TRANSCRIPT_CACHE_MAX_CHUNK_BYTES = 256 * 1024;

/** The UTF-8 byte length of `text`, without allocating an encoded copy. */
export function utf8Length(text: string): number {
  let bytes = 0;
  for (let index = 0; index < text.length; ) {
    const codePoint = text.codePointAt(index) ?? 0;
    bytes += codePoint <= 0x7f ? 1 : codePoint <= 0x7ff ? 2 : codePoint <= 0xffff ? 3 : 4;
    index += codePoint > 0xffff ? 2 : 1;
  }
  return bytes;
}

/** Splits a string into pieces whose UTF-8 encoding fits `maxBytes`. */
function splitUtf8(text: string, maxBytes: number): string[] {
  const chunks: string[] = [];
  let start = 0;
  let bytes = 0;
  for (let index = 0; index < text.length; ) {
    const codePoint = text.codePointAt(index) ?? 0;
    const size = codePoint <= 0x7f ? 1 : codePoint <= 0x7ff ? 2 : codePoint <= 0xffff ? 3 : 4;
    if (index > start && bytes + size > maxBytes) {
      chunks.push(text.slice(start, index));
      start = index;
      bytes = 0;
    }
    bytes += size;
    index += codePoint > 0xffff ? 2 : 1;
  }
  if (start < text.length) chunks.push(text.slice(start));
  return chunks;
}

/** Builds chunk frames whose serialized UTF-8 bytes each fit `maxBytes`. */
export function chunkFrames(
  text: string,
  maxBytes: number,
  frame: (data: string, index: number, total: number) => Record<string, unknown>,
): Record<string, unknown>[] {
  let budget = maxBytes;
  for (;;) {
    const pieces = splitUtf8(text, budget);
    const frames = pieces.map((data, index) => frame(data, index, pieces.length));
    if (frames.every((value) => utf8Length(JSON.stringify(value)) <= maxBytes)) return frames;
    budget = Math.floor(budget / 2);
    if (budget < 1) throw new Error("transcript cache frame budget exhausted");
  }
}

/** The buffer key shared by a chunked request's nonce and id. */
export function chunkKey(docNonce: string, id: string): string {
  return JSON.stringify([docNonce, id]);
}
