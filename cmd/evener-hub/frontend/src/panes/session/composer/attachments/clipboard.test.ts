import { expect, test } from "vitest";
import { filesFromClipboard, hasClipboardFiles } from "./clipboard";

function makeItem(kind: string, type: string, file: File | null): DataTransferItem {
  return { kind, type, getAsFile: () => file } as unknown as DataTransferItem;
}

test("returns an empty array for null clipboardData", () => {
  expect(filesFromClipboard(null)).toEqual([]);
});

test("extracts a single pasted image file", () => {
  const file = new File(["x"], "shot.png", { type: "image/png" });
  const clipboardData = { items: [makeItem("file", "image/png", file)] } as unknown as DataTransfer;
  expect(filesFromClipboard(clipboardData)).toEqual([file]);
});

test("a text-only paste yields no files", () => {
  const clipboardData = { items: [makeItem("string", "text/plain", null)] } as unknown as DataTransfer;
  expect(filesFromClipboard(clipboardData)).toEqual([]);
});

test("a mixed file + text paste extracts every file and leaves text items alone", () => {
  const image = new File(["x"], "mix.png", { type: "image/png" });
  const pdf = new File(["x"], "doc.pdf", { type: "application/pdf" });
  const clipboardData = {
    items: [
      makeItem("string", "text/plain", null),
      makeItem("file", "image/png", image),
      makeItem("file", "application/pdf", pdf),
    ],
  } as unknown as DataTransfer;
  expect(filesFromClipboard(clipboardData)).toEqual([image, pdf]);
});

test("a pasted non-image document is an attachment too", () => {
  const pdf = new File(["x"], "doc.pdf", { type: "application/pdf" });
  const csv = new File(["x"], "rows.csv", { type: "text/csv" });
  const clipboardData = {
    items: [makeItem("file", "application/pdf", pdf), makeItem("file", "text/csv", csv)],
  } as unknown as DataTransfer;
  expect(filesFromClipboard(clipboardData)).toEqual([pdf, csv]);
});

test("multiple pasted files are all extracted, in order", () => {
  const a = new File(["x"], "a.png", { type: "image/png" });
  const b = new File(["x"], "b.png", { type: "image/png" });
  const clipboardData = {
    items: [makeItem("file", "image/png", a), makeItem("file", "image/png", b)],
  } as unknown as DataTransfer;
  expect(filesFromClipboard(clipboardData)).toEqual([a, b]);
});

test("a file-kind item whose getAsFile() returns null is skipped without throwing", () => {
  const clipboardData = { items: [makeItem("file", "image/png", null)] } as unknown as DataTransfer;
  expect(filesFromClipboard(clipboardData)).toEqual([]);
});

test("hasClipboardFiles is false for null clipboardData", () => {
  expect(hasClipboardFiles(null)).toBe(false);
});

test("hasClipboardFiles sees a non-empty files list", () => {
  const file = new File(["x"], "shot.png", { type: "image/png" });
  const clipboardData = { files: [file], items: [] } as unknown as DataTransfer;
  expect(hasClipboardFiles(clipboardData)).toBe(true);
});

test("hasClipboardFiles sees a file-kind item even when the files list is empty", () => {
  const file = new File(["x"], "shot.png", { type: "image/png" });
  const clipboardData = { files: [], items: [makeItem("file", "image/png", file)] } as unknown as DataTransfer;
  expect(hasClipboardFiles(clipboardData)).toBe(true);
});

test("hasClipboardFiles is false for text-only clipboards and tolerates missing lists", () => {
  const textOnly = { items: [makeItem("string", "text/plain", null)] } as unknown as DataTransfer;
  expect(hasClipboardFiles(textOnly)).toBe(false);
  expect(hasClipboardFiles({} as unknown as DataTransfer)).toBe(false);
});

test("filesFromClipboard falls back to the files list when items carries none", () => {
  const file = new File(["x"], "shot.png", { type: "image/png" });
  const clipboardData = { files: [file], items: [] } as unknown as DataTransfer;
  expect(filesFromClipboard(clipboardData)).toEqual([file]);
  expect(hasClipboardFiles(clipboardData)).toBe(true);
});

test("filesFromClipboard prefers items and never duplicates a file present in both lists", () => {
  const file = new File(["x"], "shot.png", { type: "image/png" });
  const clipboardData = { files: [file], items: [makeItem("file", "image/png", file)] } as unknown as DataTransfer;
  expect(filesFromClipboard(clipboardData)).toEqual([file]);
});
