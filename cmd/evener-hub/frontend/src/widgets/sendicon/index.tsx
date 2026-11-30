import styles from "../../styles/actionSymbol.module.css";

// Send and Start share one paper airplane: the app's one "send it off" mark,
// drawn on the composer glyphs' 14-unit stroke grid in currentColor. The
// actionSymbol class owns the size, so it matches the Steer wheel, the Stop
// sign and the clip beside it in both pointer modes.
export function SendIcon() {
  return (
    <svg
      viewBox="0 0 16 14"
      className={styles.symbol}
      aria-hidden="true"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      <path
        transform="translate(-0.25 1.25) scale(1.15 0.92)"
        d="M12.8 1.2 8.8 12.8 6.4 7.6 1.2 5.2Z M12.8 1.2 6.4 7.6"
      />
    </svg>
  );
}
