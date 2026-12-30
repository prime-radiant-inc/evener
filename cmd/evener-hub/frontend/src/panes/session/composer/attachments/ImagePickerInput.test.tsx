import { fireEvent, render, screen } from "@testing-library/react";
import { createRef } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { AttachControl } from "./AttachControl";
import { ImagePickerInput } from "./ImagePickerInput";
import { openFilePicker } from "./imagePicker";

afterEach(() => {
  vi.restoreAllMocks();
});

function inputRef(): { current: HTMLInputElement } {
  return { current: document.createElement("input") };
}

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
  const input = inputRef().current;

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

test("one press of the control opens the unrestricted picker", () => {
  const ref = inputRef();
  ref.current.setAttribute("accept", "image/*");
  ref.current.setAttribute("capture", "environment");
  const click = vi.spyOn(ref.current, "click").mockImplementation(() => {});
  render(<AttachControl inputRef={ref} testId="attach" />);

  const button = screen.getByRole("button");
  expect(button.tagName).toBe("BUTTON");
  expect(button.getAttribute("aria-label")).toBeTruthy();

  fireEvent.click(button);

  expect(screen.queryByRole("menu")).toBeNull();
  expect(ref.current.hasAttribute("accept")).toBe(false);
  expect(ref.current.hasAttribute("capture")).toBe(false);
  expect(click).toHaveBeenCalledTimes(1);
});

test("offers files, images, and the camera where the browser picker lacks a camera", () => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue(
    "Mozilla/5.0 (Linux; Android 14; Pixel) AppleWebKit/537.36 Chrome/120 Mobile",
  );
  const ref = inputRef();
  const click = vi.spyOn(ref.current, "click").mockImplementation(() => {});
  render(<AttachControl inputRef={ref} testId="attach" />);

  const trigger = screen.getByRole("button");
  fireEvent.click(trigger);
  expect(screen.getAllByRole("menuitem")).toHaveLength(3);

  const opened: { accept: string | null; capture: string | null }[] = [];
  for (let index = 0; index < 3; index += 1) {
    if (index > 0) fireEvent.click(trigger);
    fireEvent.click(screen.getAllByRole("menuitem")[index] as HTMLElement);
    opened.push({
      accept: ref.current.getAttribute("accept"),
      capture: ref.current.getAttribute("capture"),
    });
  }

  // Menu order is files, images, camera; only the camera open asks for it.
  expect(opened).toEqual([
    { accept: null, capture: null },
    { accept: "image/*", capture: null },
    { accept: "image/*", capture: "environment" },
  ]);
  expect(click).toHaveBeenCalledTimes(3);
});
