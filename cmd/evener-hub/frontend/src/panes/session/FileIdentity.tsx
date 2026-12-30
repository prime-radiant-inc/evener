import { fileExtensionLabel, formatBytes } from "@evener/appwire-client";
import styles from "./fileidentity.module.css";

// Keep the filename intact, including the suffix that distinguishes copies.
// Drafts stack the metadata beneath the name. Delivered files wrap as needed.
export function FileIdentity({
  name,
  size,
  draft = false,
}: {
  name: string;
  size?: number | undefined;
  draft?: boolean;
}) {
  return (
    <>
      <span className={styles.metadata}>{fileExtensionLabel(name, 4) ?? "FILE"}</span>
      <span className={draft ? styles.draftName : styles.name} title={name}>
        {name}
      </span>
      {size !== undefined && <span className={styles.metadata}>{formatBytes(size)}</span>}
    </>
  );
}
