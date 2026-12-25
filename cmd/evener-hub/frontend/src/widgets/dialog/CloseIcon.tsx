// Shared close-button glyph for OverlayPanel (Dialog and, via it, Sheet),
// every other icon-only close/dismiss control, and the 10px remove controls
// that used to each draw their own private cross (Chip, CollectionEditor,
// AttachmentTile).
//
// A plain inline SVG rather than a text glyph so it matches the app's icon
// language (see button gallery's DotIcon) instead of relying on a
// typographic character's cross-font rendering.
//
import X from "lucide-react/icons/x";
import { ICON_STROKE } from "../internal/iconStroke";

// One definition at every size. The glyph comes from the icon family, whose
// stroke is specified in RENDERED pixels and exempted from the grid's own
// scaling, so the close buttons' 14px box and the remove controls' 10px box
// paint the same 1.5px line - the reason the old 10px remove glyphs kept a
// separate 12-grid path instead of reusing this one.
const DEFAULT_SIZE = 14;

export interface CloseIconProps {
  /** Box edge in px. 14px is the close buttons' size; the 10px remove
   * controls pass 10. The rendered stroke stays 1.5px at either size. */
  size?: number;
}

export function CloseIcon({ size = DEFAULT_SIZE }: CloseIconProps = {}) {
  return <X size={size} strokeWidth={ICON_STROKE} nonScalingStroke aria-hidden="true" focusable="false" />;
}
