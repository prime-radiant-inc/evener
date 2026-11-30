// The one hidden file input each attachment surface owns serves both kinds of
// attachment: ordinary files, existing images, and a new photo. The `accept`
// attribute narrows a pick to images for the two image doors, and `capture`
// is what tells a phone browser to open its camera instead of its picker, so
// it is set for exactly the open that asked for the camera and cleared for
// every other, on the same element.

export type PickerSource = "files" | "library" | "camera";

export function openFilePicker(input: HTMLInputElement | null, source: PickerSource): void {
  if (!input) return;
  if (source === "files") {
    input.removeAttribute("accept");
    input.removeAttribute("capture");
  } else {
    input.setAttribute("accept", "image/*");
    if (source === "camera") input.setAttribute("capture", "environment");
    else input.removeAttribute("capture");
  }
  input.click();
}

/** Whether the browser's own picker for an image-only input leaves out the
 * camera, so the attach control has to offer it. That is Android: Chrome there
 * opens the system photo picker, which only browses existing pictures. iOS
 * Safari's picker already lists "Take Photo" beside the library, and a desktop
 * browser ignores `capture` altogether, so neither gains a second control. */
export function pickerLacksCamera(): boolean {
  return typeof navigator !== "undefined" && /\bAndroid\b/.test(navigator.userAgent);
}
