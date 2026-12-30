import Send from "lucide-react/icons/send";
import styles from "../../styles/actionSymbol.module.css";
import { ICON_STROKE } from "../internal/iconStroke";

// Send and Start share one paper airplane: the app's one "send it off" mark,
// from the icon family, in currentColor. The actionSymbol class owns the size,
// so it matches the Steer wheel, the Stop sign and the clip beside it in both
// pointer modes.
export function SendIcon() {
  return (
    <Send
      size={18}
      className={styles.symbol}
      strokeWidth={ICON_STROKE}
      nonScalingStroke
      aria-hidden="true"
      focusable="false"
    />
  );
}
