import styles from "../../../styles/actionSymbol.module.css";

// The composer's Stop sign: an octagon on the same 14-unit grid, stroke
// weight and currentColor as the Send plane and the Steer wheel beside it.
// The actionSymbol class owns the size.
export function StopIcon() {
  return (
    <svg
      viewBox="0 0 14 14"
      className={styles.symbol}
      aria-hidden="true"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinejoin="round"
    >
      <path d="M4.2 1.3h5.6l2.9 2.9v5.6l-2.9 2.9H4.2l-2.9-2.9V4.2z" />
    </svg>
  );
}
