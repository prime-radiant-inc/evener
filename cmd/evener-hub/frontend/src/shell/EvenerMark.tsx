import { ToolIcon } from "../widgets";
import styles from "./evenerMark.module.css";

export interface EvenerMarkProps {
  className?: string;
  testId?: string;
}

/** The evener mark on its accent tile: the same ToolIcon glyph the transcript's
 * agent avatar wears, reused wherever the docked rail header is hidden. */
export function EvenerMark({ className, testId }: EvenerMarkProps) {
  return (
    <span className={className ? `${styles.mark} ${className}` : styles.mark} aria-hidden="true" data-testid={testId}>
      <ToolIcon kind="mark" />
    </span>
  );
}
