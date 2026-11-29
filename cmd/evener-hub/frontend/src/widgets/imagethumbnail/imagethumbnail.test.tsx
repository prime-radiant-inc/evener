import { fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, test, vi } from "vitest";
import { ImageThumbnail, resetImageThumbnailSizeCacheForTests } from "./index";

afterEach(() => {
  resetImageThumbnailSizeCacheForTests();
});

test("the image is one button that opens the larger view", async () => {
  const user = userEvent.setup();
  const onOpen = vi.fn();
  render(<ImageThumbnail src="data:," alt="Chart" onOpen={onOpen} />);
  await user.click(screen.getByRole("button", { name: "Chart" }));
  expect(onOpen).toHaveBeenCalledTimes(1);
});

test("a label names the trigger when the image's alt text is decorative", () => {
  render(<ImageThumbnail src="data:," alt="" label="View shot.png" onOpen={() => {}} />);
  expect(screen.getByRole("button", { name: "View shot.png" })).toBeTruthy();
});

test("the caption renders inside the trigger", () => {
  render(
    <ImageThumbnail
      src="data:,"
      alt="Chart"
      caption="shot.png"
      captionTestId="caption"
      triggerTestId="thumb"
      onOpen={() => {}}
    />,
  );
  const button = screen.getByTestId("thumb");
  expect(button.tagName).toBe("BUTTON");
  expect(button.querySelector('[data-testid="caption"]')?.textContent).toBe("shot.png");
});

test("the frame and the trigger carry their own test ids", () => {
  render(<ImageThumbnail src="data:," alt="Chart" frameTestId="tile" triggerTestId="thumb" onOpen={() => {}} />);
  expect(screen.getByTestId("tile").contains(screen.getByTestId("thumb"))).toBe(true);
});

test("a placeholder replaces the trigger while the overlay keeps its node", () => {
  const { rerender } = render(
    <ImageThumbnail placeholder={<div data-testid="slot" />} overlay={<span data-testid="overlay" />} />,
  );
  const overlay = screen.getByTestId("overlay");
  expect(screen.getByTestId("slot")).toBeTruthy();

  rerender(<ImageThumbnail src="data:," alt="Chart" overlay={<span data-testid="overlay" />} onOpen={() => {}} />);

  expect(screen.getByRole("button", { name: "Chart" })).toBeTruthy();
  expect(screen.getByTestId("overlay")).toBe(overlay);
});

test("width and height reserve the box only when both are given", () => {
  const { rerender } = render(<ImageThumbnail src="data:," alt="Chart" width={96} height={96} onOpen={() => {}} />);
  let img = screen.getByRole("button", { name: "Chart" }).querySelector("img");
  expect(img?.getAttribute("width")).toBe("96");
  expect(img?.getAttribute("height")).toBe("96");

  rerender(<ImageThumbnail src="data:," alt="Chart" onOpen={() => {}} />);
  img = screen.getByRole("button", { name: "Chart" }).querySelector("img");
  expect(img?.hasAttribute("width")).toBe(false);
  expect(img?.hasAttribute("height")).toBe(false);
});

test("an image that fails to load reports it instead of throwing", () => {
  const onImageError = vi.fn();
  render(<ImageThumbnail src="data:," alt="Chart" onOpen={() => {}} onImageError={onImageError} />);
  const img = screen.getByRole("button", { name: "Chart" }).querySelector("img");
  if (!img) throw new Error("no image rendered");
  fireEvent.error(img);
  expect(onImageError).toHaveBeenCalledTimes(1);
});

// --- remount-before-decode reservation -------------------------------------

function currentImage(): HTMLImageElement {
  const img = screen.getByRole("button").querySelector("img");
  if (!(img instanceof HTMLImageElement)) throw new Error("no image rendered");
  return img;
}

/** jsdom decodes no bytes: stand in for the browser's post-decode reporting,
 * then deliver the load event the widget listens for. */
function loadWithGeometry(
  img: HTMLImageElement,
  natural: { width: number; height: number },
  rendered: { width: number; height: number },
): void {
  Object.defineProperty(img, "naturalWidth", { value: natural.width, configurable: true });
  Object.defineProperty(img, "naturalHeight", { value: natural.height, configurable: true });
  vi.spyOn(img, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 0, rendered.width, rendered.height));
  fireEvent.load(img);
}

test("a fixed width and height box ignores the cached dimensions", () => {
  const src = "/doc/image?path=chart.png";
  const first = render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  loadWithGeometry(currentImage(), { width: 1200, height: 800 }, { width: 600, height: 400 });
  first.unmount();

  render(<ImageThumbnail src={src} alt="Chart" width={96} height={96} onOpen={() => {}} />);
  const img = currentImage();
  expect(img.getAttribute("width")).toBe("96");
  expect(img.getAttribute("height")).toBe("96");
  expect(img.style.width).toBe("");
  expect(img.style.aspectRatio).toBe("");
  expect(img.style.maxWidth).toBe("");
});

test("a fixed-size thumbnail never teaches the shared cache its smaller box", () => {
  const src = "/doc/image?path=pinned.png";
  const first = render(<ImageThumbnail src={src} alt="Chart" width={96} height={96} onOpen={() => {}} />);
  loadWithGeometry(currentImage(), { width: 1200, height: 800 }, { width: 96, height: 96 });
  first.unmount();

  render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  const img = currentImage();
  expect(img.style.width).toBe("");
  expect(img.style.aspectRatio).toBe("");
  expect(img.style.maxWidth).toBe("");
});

test("a remounted image reserves its last rendered box until it loads", () => {
  const src = "/doc/image?path=chart.png";
  const first = render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  expect(currentImage().style.width).toBe("");
  loadWithGeometry(currentImage(), { width: 1200, height: 800 }, { width: 600, height: 400 });
  first.unmount();

  render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  const reserved = currentImage();
  expect(reserved.getAttribute("width")).toBeNull();
  expect(reserved.getAttribute("height")).toBeNull();
  expect(reserved.style.width).toBe("600px");
  expect(reserved.style.aspectRatio).toBe("1200 / 800");
  // The reservation adds no constraint the loaded image lacks, so the caller's
  // own class caps both states.
  expect(reserved.style.maxWidth).toBe("");

  loadWithGeometry(reserved, { width: 1200, height: 800 }, { width: 600, height: 400 });

  const cleared = currentImage();
  expect(cleared.style.width).toBe("");
  expect(cleared.style.aspectRatio).toBe("");
  expect(cleared.style.maxWidth).toBe("");
});

test("a mutable image URL refreshes the cache when it reloads at new dimensions", () => {
  const src = "/doc/image?path=live.png";
  const first = render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  loadWithGeometry(currentImage(), { width: 1200, height: 800 }, { width: 600, height: 400 });
  first.unmount();

  const second = render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  loadWithGeometry(currentImage(), { width: 400, height: 800 }, { width: 200, height: 400 });
  second.unmount();

  render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  const reserved = currentImage();
  expect(reserved.style.width).toBe("200px");
  expect(reserved.style.aspectRatio).toBe("400 / 800");
});

test("a remounted image records the box it occupies after the reservation clears", () => {
  const src = "/doc/image?path=narrow.png";
  const first = render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  loadWithGeometry(currentImage(), { width: 1200, height: 800 }, { width: 600, height: 400 });
  first.unmount();

  const second = render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  const reserved = currentImage();
  expect(reserved.style.width).toBe("600px");
  Object.defineProperty(reserved, "naturalWidth", { value: 1200, configurable: true });
  Object.defineProperty(reserved, "naturalHeight", { value: 800, configurable: true });
  // The pending box is the cached reservation; the loaded box is the caller's
  // class-sized image, which a narrow pane makes narrower. jsdom reports what
  // the test says, so report the loaded size only once the inline reservation
  // is gone.
  vi.spyOn(reserved, "getBoundingClientRect").mockImplementation(
    () => new DOMRect(0, 0, reserved.style.width === "" ? 200 : 600, reserved.style.width === "" ? 133 : 400),
  );
  fireEvent.load(reserved);
  second.unmount();

  render(<ImageThumbnail src={src} alt="Chart" onOpen={() => {}} />);
  const remounted = currentImage();
  expect(remounted.style.width).toBe("200px");
  expect(remounted.style.aspectRatio).toBe("1200 / 800");
});
