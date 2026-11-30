import { fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { AttachControl } from "./AttachControl";

function inputRef(): { current: HTMLInputElement } {
  const input = document.createElement("input");
  return { current: input };
}

afterEach(() => {
  vi.restoreAllMocks();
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
