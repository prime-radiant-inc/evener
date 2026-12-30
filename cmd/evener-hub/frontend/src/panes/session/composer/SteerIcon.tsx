import SteeringWheel from "lucide-react/icons/steering-wheel";
import styles from "../../../styles/actionSymbol.module.css";
import { ICON_STROKE } from "../../../widgets/internal/iconStroke";

// The composer's Steer verb, the icon family's steering wheel in currentColor
// like the clip and the Send plane beside it. The actionSymbol class owns the
// size, so it matches the two beside it in both pointer modes.
export function SteerIcon() {
  return (
    <SteeringWheel
      size={18}
      className={styles.symbol}
      strokeWidth={ICON_STROKE}
      nonScalingStroke
      aria-hidden="true"
      focusable="false"
    />
  );
}
