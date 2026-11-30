import type { RefObject } from "react";
import { IconButton, Menu, Tooltip } from "../../../../widgets";
import { AttachIcon } from "./AttachIcon";
import { openFilePicker, pickerLacksCamera } from "./imagePicker";

export interface AttachControlProps {
  /** The surface's hidden file input; all three doors open it. */
  inputRef: RefObject<HTMLInputElement | null>;
  testId: string;
  /** Hover text for the plain button. The menu form names its own items. */
  tooltip?: string;
}

/** The attach control of the two surfaces that stage attachments (the session
 * composer and the spawn prompt card). One press opens the browser's ordinary
 * file picker. Where that picker has no camera (pickerLacksCamera) the same
 * control opens a three-item menu instead, so a new photo is reachable without
 * a second button widening a control row that has no width to give on a
 * phone. */
export function AttachControl({ inputRef, testId, tooltip }: AttachControlProps) {
  if (pickerLacksCamera()) {
    return (
      <span data-testid={testId}>
        <Menu
          icon={<AttachIcon />}
          label="Attach files"
          variant="quiet"
          items={[
            { id: "files", label: "Choose files", onSelect: () => openFilePicker(inputRef.current, "files") },
            { id: "library", label: "Choose images", onSelect: () => openFilePicker(inputRef.current, "library") },
            { id: "camera", label: "Take photo", onSelect: () => openFilePicker(inputRef.current, "camera") },
          ]}
        />
      </span>
    );
  }
  const button = (
    <IconButton
      label="Attach files"
      icon={<AttachIcon />}
      variant="quiet"
      size="xs"
      type="button"
      data-testid={testId}
      onClick={() => openFilePicker(inputRef.current, "files")}
    />
  );
  return tooltip ? <Tooltip label={tooltip}>{button}</Tooltip> : button;
}
