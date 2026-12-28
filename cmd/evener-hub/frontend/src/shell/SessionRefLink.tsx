import { paneToURL } from "./routing";
import styles from "./SessionRefLink.module.css";
import { openSessionByRef } from "./sessionPlacement";

export interface SessionRefLinkProps {
  sessionRef: string;
  label?: string;
}

export function SessionRefLink({ sessionRef, label }: SessionRefLinkProps) {
  const trimmed = sessionRef.trim();
  if (trimmed === "") return null;
  const href = paneToURL("session", { ref: trimmed }) ?? undefined;
  return (
    <a
      className={label === undefined ? styles.ref : styles.link}
      href={href}
      onClick={(event) => {
        if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) {
          return;
        }
        event.preventDefault();
        openSessionByRef(trimmed);
      }}
    >
      {label ?? trimmed}
    </a>
  );
}
