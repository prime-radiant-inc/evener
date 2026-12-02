import { expect, test } from "vitest";
import { chunkFrames, chunkKey, TRANSCRIPT_CACHE_MAX_CHUNK_BYTES, utf8Length } from "./transcriptCacheFrames";

test("counts UTF-8 bytes without splitting surrogate pairs", () => {
  expect(utf8Length("abc")).toBe(3);
  expect(utf8Length("é")).toBe(2);
  expect(utf8Length("😀")).toBe(4);
});

test("splits on code point boundaries and keeps every frame within the cap", () => {
  const cap = 128;
  const text = "a😀é".repeat(40);
  const frames = chunkFrames(text, cap, (data, index, total) => ({ type: "chunk", index, total, data }));
  expect(frames.length).toBeGreaterThan(1);
  expect(frames.map((frame) => frame.data).join("")).toBe(text);
  for (const frame of frames) {
    expect(utf8Length(JSON.stringify(frame))).toBeLessThanOrEqual(cap);
    expect(utf8Length(frame.data as string)).toBeLessThanOrEqual(cap);
  }
});

test("defaults the frame cap to 256 KiB", () => {
  expect(TRANSCRIPT_CACHE_MAX_CHUNK_BYTES).toBe(256 * 1024);
});

test("keys a chunk buffer by nonce and id together", () => {
  expect(chunkKey("n1", "r1")).not.toBe(chunkKey("n1", "r2"));
  expect(chunkKey("n1", "r1")).not.toBe(chunkKey("n2", "r1"));
});
