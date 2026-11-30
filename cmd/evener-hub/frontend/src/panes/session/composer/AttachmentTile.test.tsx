import { render, waitFor } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { AttachmentTile } from "./AttachmentTile";
import type { PendingAttachment } from "./attachments/useAttachments";

afterEach(() => {
  vi.restoreAllMocks();
});

function imageItem(overrides: Partial<PendingAttachment> = {}): PendingAttachment {
  return {
    marker: 1,
    kind: "image",
    name: "shot.png",
    mediaType: "image/png",
    blob: new Blob([new Uint8Array([1, 2, 3])], { type: "image/png" }),
    size: 3,
    contentSha: "sha",
    pending: false,
    ...overrides,
  };
}

function fileItem(overrides: Partial<PendingAttachment> = {}): PendingAttachment {
  return {
    marker: 2,
    kind: "file",
    name: "quarterly-report.pdf",
    mediaType: "application/pdf",
    blob: new File([new Uint8Array([1, 2, 3])], "quarterly-report.pdf", { type: "application/pdf" }),
    size: 2048,
    contentSha: "sha",
    pending: false,
    ...overrides,
  };
}

test("a file tile renders inside the attachment shell with extension, name, and size", () => {
  const item = fileItem();
  const { getByTestId, rerender } = render(<AttachmentTile item={item} onRemove={() => {}} />);

  const tile = getByTestId("attachment-tile");
  const body = getByTestId("attachment-file");
  expect(tile.contains(body)).toBe(true);

  const spans = Array.from(body.querySelectorAll("span"));
  expect(body.textContent).toContain(item.name);
  expect(spans[0]?.textContent).toBe(item.name.split(".").pop()?.toUpperCase());
  const sizeText = spans[2]?.textContent ?? "";
  expect(sizeText).not.toBe("");

  // Size metadata comes from the item, not fixed copy: a different size
  // renders different text.
  rerender(<AttachmentTile item={fileItem({ size: 3 * 1024 * 1024 })} onRemove={() => {}} />);
  const resized = Array.from(getByTestId("attachment-file").querySelectorAll("span"));
  expect(resized[2]?.textContent).not.toBe(sizeText);
});

test("an image tile draws its encoded blob and revokes the object URL on unmount", async () => {
  const create = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:tile");
  const revoke = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
  const { container, unmount } = render(<AttachmentTile item={imageItem()} onRemove={() => {}} />);

  await waitFor(() => expect(container.querySelector("img")?.getAttribute("src")).toBe("blob:tile"));
  expect(create).toHaveBeenCalledTimes(1);

  unmount();
  expect(revoke).toHaveBeenCalledWith("blob:tile");
});

test("a legacy inline image draws its data URL without creating an object URL", () => {
  const create = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:tile");
  const { container } = render(
    <AttachmentTile item={imageItem({ blob: undefined, data: "AQID", contentSha: undefined })} onRemove={() => {}} />,
  );

  expect(container.querySelector("img")?.getAttribute("src")).toBe("data:image/png;base64,AQID");
  expect(create).not.toHaveBeenCalled();
});

test("keyboard focus on the remove button survives an image-to-file fallback", () => {
  const { getByRole, rerender } = render(
    <AttachmentTile item={imageItem({ pending: true, blob: undefined })} onRemove={() => {}} />,
  );
  const remove = getByRole("button", { name: "Remove shot.png" });
  remove.focus();
  expect(document.activeElement).toBe(remove);

  rerender(<AttachmentTile item={fileItem({ marker: 1, name: "shot.png" })} onRemove={() => {}} />);

  const after = getByRole("button", { name: "Remove shot.png" });
  expect(after).toBe(remove);
  expect(document.activeElement).toBe(after);
});

test("a file tile omits an unknown size but still renders a genuine zero", () => {
  const { getByTestId, rerender } = render(<AttachmentTile item={fileItem({ size: undefined })} onRemove={() => {}} />);
  expect(getByTestId("attachment-file").querySelectorAll("span")).toHaveLength(2);

  rerender(<AttachmentTile item={fileItem({ size: 0 })} onRemove={() => {}} />);
  expect(Array.from(getByTestId("attachment-file").querySelectorAll("span"))[2]?.textContent).toBe("0 B");
});
