import styles from "../../../styles/actionSymbol.module.css";

// The composer's Steer verb, drawn in the app's stroke grammar (14-unit grid,
// currentColor, 1.3 stroke) so it reads as a peer of the attach clip and the
// Send arrow beside it. The rim, the filled hub and three spokes keep the
// wheel legible at the 20px touch size; the actionSymbol class owns the size.
export function SteerIcon() {
  return (
    <svg
      viewBox="0 0 14 14"
      className={styles.symbol}
      aria-hidden="true"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      <circle cx="7" cy="7" r="4.9" />
      <circle cx="7" cy="7" r="1.5" fill="currentColor" stroke="none" />
      <path d="M5.5 7H2.1M8.5 7h3.9M7 8.5v3.4" />
    </svg>
  );
}
