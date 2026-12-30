import Octagon from "lucide-react/icons/octagon";
import styles from "../../../styles/actionSymbol.module.css";
import { ICON_STROKE } from "../../../widgets/internal/iconStroke";

// The composer's Stop sign: the icon family's octagon, in currentColor like
// the Send plane and the Steer wheel beside it. The actionSymbol class owns
// the size.
export function StopIcon() {
  return (
    <Octagon
      size={18}
      className={styles.symbol}
      strokeWidth={ICON_STROKE}
      nonScalingStroke
      aria-hidden="true"
      focusable="false"
    />
  );
}
