import Flag from "lucide-react/icons/flag";
import { ICON_STROKE } from "../../widgets/internal/iconStroke";

export interface GoalGlyphProps {
  className?: string;
}

// Evener has no dedicated goal kind in the shared ToolIcon enum. This flag is
// the icon family's, drawn at the 14px box and weight the transcript's tool
// kinds use, wherever session chrome or composer context needs to name a goal.
export function GoalGlyph({ className }: GoalGlyphProps) {
  return (
    <Flag
      className={className}
      size={14}
      strokeWidth={ICON_STROKE}
      nonScalingStroke
      aria-hidden="true"
      focusable="false"
      style={{ display: "block" }}
    />
  );
}
