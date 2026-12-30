import { useState } from "react";
import { Disclosure } from "../../../../widgets";
import { Diagnostics } from "../diagnostics";
import styles from "./ProviderWarnings.module.css";

export function ProviderWarnings({
  diagnostics,
  writesRefused = false,
}: {
  diagnostics: readonly string[];
  writesRefused?: boolean;
}) {
  const [open, setOpen] = useState(false);
  if (!diagnostics.length) return null;
  if (writesRefused) return <Diagnostics diagnostics={diagnostics} title="Provider settings are read-only" />;
  return (
    <Disclosure
      variant="quiet"
      summary={diagnostics.length === 1 ? "Provider warning" : "Provider warnings"}
      open={open}
      onOpenChange={setOpen}
      data-testid="diagnostics"
    >
      <ul className={styles.list}>
        {diagnostics.map((message, index) => (
          // biome-ignore lint/suspicious/noArrayIndexKey: the hub can repeat identical text
          <li key={index}>{message}</li>
        ))}
      </ul>
    </Disclosure>
  );
}
