import type { ChangeEvent, RefObject } from "react";

export interface ImagePickerInputProps {
  /** The surface's hidden file input; AttachControl clicks it and the picker
   * fills it. */
  inputRef: RefObject<HTMLInputElement | null>;
  onFiles: (files: File[]) => void;
}

/** The hidden file input shared by the two surfaces that stage attachments
 * (the session composer and the spawn prompt card). AttachControl opens it,
 * and a pick lands here. It carries no `accept` of its own: the control sets
 * one for the image doors and clears it for the files door. The value is
 * cleared after every change so re-picking the same file still fires change. */
export function ImagePickerInput({ inputRef, onFiles }: ImagePickerInputProps) {
  function handleChange(event: ChangeEvent<HTMLInputElement>): void {
    const files = Array.from(event.target.files ?? []);
    if (files.length > 0) onFiles(files);
    event.target.value = "";
  }

  return <input ref={inputRef} type="file" multiple hidden onChange={handleChange} />;
}
