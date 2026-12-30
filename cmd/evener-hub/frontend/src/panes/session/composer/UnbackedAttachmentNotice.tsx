import { type AttachmentMarkerRange, markerText } from "@evener/appwire-client";
import type { JSX } from "react";
import { Button, InlineNotice } from "../../../widgets";

/** Text that refers to an attachment whose bytes are not here, and the repair
 * that takes the reference out. live is "off" because this is a standing
 * property of the draft, not news arriving after it rendered. */
export function UnbackedAttachmentNotice({
  references,
  acceptsAttachments,
  onRemove,
  "data-testid": testId,
}: {
  references: readonly AttachmentMarkerRange[];
  acceptsAttachments: boolean;
  onRemove: () => void;
  "data-testid": string;
}): JSX.Element {
  return (
    <InlineNotice
      tone="danger"
      live="off"
      data-testid={testId}
      action={
        <Button size="sm" type="button" onClick={onRemove}>
          Remove the reference
        </Button>
      }
    >
      {`The attachment reference ${references
        .map((range) => markerText(range.marker, range.kind))
        .join(", ")} referred to here is not attached in this composer. `}
      {acceptsAttachments
        ? "Attach the replacement beside it first, then use Remove the reference once the preview appears, before sending."
        : "Remove the reference to send your text."}
    </InlineNotice>
  );
}
