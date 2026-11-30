import { fireEvent, render } from "@testing-library/react";
import { createRef } from "react";
import { expect, test, vi } from "vitest";
import { ImagePickerInput } from "./ImagePickerInput";
import { openFilePicker } from "./imagePicker";

test("the shared input is multiple, hidden, and carries no accept restriction", () => {
  const { container } = render(<ImagePickerInput inputRef={createRef<HTMLInputElement>()} onFiles={() => {}} />);
  const input = container.querySelector('input[type="file"]') as HTMLInputElement;

  expect(input.multiple).toBe(true);
  expect(input.hidden).toBe(true);
  expect(input.hasAttribute("accept")).toBe(false);
  expect(container.querySelectorAll('input[type="file"]')).toHaveLength(1);
});

test("reports PDFs, CSVs, and images picked in one gesture", () => {
  const onFiles = vi.fn();
  const { container } = render(<ImagePickerInput inputRef={createRef<HTMLInputElement>()} onFiles={onFiles} />);
  const files = [
    new File(["x"], "doc.pdf", { type: "application/pdf" }),
    new File(["x"], "rows.csv", { type: "text/csv" }),
    new File(["x"], "shot.png", { type: "image/png" }),
  ];

  fireEvent.change(container.querySelector('input[type="file"]') as HTMLInputElement, {
    target: { files },
  });

  expect(onFiles).toHaveBeenCalledWith(files);
});

test("openFilePicker toggles accept and capture for the files, library, and camera doors", () => {
  const input = document.createElement("input");

  openFilePicker(input, "library");
  expect(input.getAttribute("accept")).toBe("image/*");
  expect(input.hasAttribute("capture")).toBe(false);

  openFilePicker(input, "camera");
  expect(input.getAttribute("accept")).toBe("image/*");
  expect(input.getAttribute("capture")).toBe("environment");

  openFilePicker(input, "files");
  expect(input.hasAttribute("accept")).toBe(false);
  expect(input.hasAttribute("capture")).toBe(false);
});

test("openFilePicker tolerates a missing input", () => {
  expect(() => openFilePicker(null, "files")).not.toThrow();
});

test("reports the picked files through the shared change handler", () => {
  const inputRef = createRef<HTMLInputElement>();
  const onFiles = vi.fn();
  const { container } = render(<ImagePickerInput inputRef={inputRef} onFiles={onFiles} />);
  const file = new File(["x"], "picked.png", { type: "image/png" });

  fireEvent.change(container.querySelector('input[type="file"]') as HTMLInputElement, {
    target: { files: [file] },
  });

  expect(onFiles).toHaveBeenCalledWith([file]);
  // AttachControl reaches the picker by clicking this ref's element.
  expect(inputRef.current).toBe(container.querySelector('input[type="file"]'));
});

test("clears the input's value so re-picking the identical file fires change again", () => {
  const onFiles = vi.fn();
  const { container } = render(<ImagePickerInput inputRef={createRef<HTMLInputElement>()} onFiles={onFiles} />);
  const input = container.querySelector('input[type="file"]') as HTMLInputElement;

  fireEvent.change(input, { target: { files: [new File(["x"], "again.png", { type: "image/png" })] } });

  expect(input.value).toBe("");
});

test("an empty pick reports nothing", () => {
  const onFiles = vi.fn();
  const { container } = render(<ImagePickerInput inputRef={createRef<HTMLInputElement>()} onFiles={onFiles} />);

  fireEvent.change(container.querySelector('input[type="file"]') as HTMLInputElement, { target: { files: [] } });

  expect(onFiles).not.toHaveBeenCalled();
});
