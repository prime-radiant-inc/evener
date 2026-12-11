import { paneToURL } from "../../shell/routing";
import { openSessionByRef } from "../../shell/sessionPlacement";
import styles from "./schedulesPane.module.css";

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
      className={styles.sessionLink}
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
