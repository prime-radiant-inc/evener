// The image-attach control's glyph, shared by the two surfaces that stage
// attachments through useAttachments: the session composer and the spawn
// pane's prompt card. A paperclip rather than a plus - the control attaches a
// file, and the plus reads as "add another something" at this size.
//
// Drawn from the icon family in currentColor so it inherits the button
// variant's own color.
import Paperclip from "lucide-react/icons/paperclip";
import symbolStyles from "../../../../styles/actionSymbol.module.css";
import { ICON_STROKE } from "../../../../widgets/internal/iconStroke";

export function AttachIcon() {
  return (
    <Paperclip
      size={18}
      className={symbolStyles.symbol}
      strokeWidth={ICON_STROKE}
      nonScalingStroke
      aria-hidden="true"
      focusable="false"
    />
  );
}
