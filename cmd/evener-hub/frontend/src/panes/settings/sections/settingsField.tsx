import type { ReactNode } from "react";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./settingsField.module.css";

const CLASS = {
  dim: requireClass(styles.dim, "settingsField.module.css", "dim"),
  code: requireClass(styles.code, "settingsField.module.css", "code"),
};

/** A secondary value, such as the index size or hub commit. */
export function FieldDim({ children }: { children: ReactNode }) {
  return <span className={CLASS.dim}>{children}</span>;
}

/** An inline monospace mention (a path, a filename, a hub.toml key) within
 * help text or a value - e.g. General's "Edit `~/.config/evener/hub.toml`..." copy. */
export function Code({ children }: { children: ReactNode }) {
  return <code className={CLASS.code}>{children}</code>;
}
