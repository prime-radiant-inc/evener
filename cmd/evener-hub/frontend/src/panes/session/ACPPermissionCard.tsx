import { type ACPPermission, sessionActionError } from "@evener/appwire-client";
import { useState } from "react";
import { useClient } from "../../shell/clientContext";
import { useConnectionStore } from "../../stores/connection";
import { Button, InlineNotice } from "../../widgets";
import { SkipDecision } from "./SkipDecision";
import styles from "./session.module.css";

export function ACPPermissionCard({ sessionRef, card }: { sessionRef: string; card: ACPPermission }) {
  const client = useClient();
  const ready = useConnectionStore((state) => state.state === "ready");
  const [sent, setSent] = useState(false);
  const [error, setError] = useState("");
  async function select(optionId: string) {
    if (!ready || sent) return;
    setSent(true);
    setError("");
    try {
      await client.request("evener/acp/permission/resolve", { ref: sessionRef, requestId: card.requestId, optionId });
    } catch (err) {
      setSent(false);
      setError(sessionActionError("Could not send permission choice", err));
    }
  }
  return (
    <section className={styles.permission} aria-label="ACP permission">
      <div className={styles.permissionLabel}>ACP permission</div>
      <h3>{card.title}</h3>
      <div className={styles.permissionChoices}>
        {card.options.map((option) => (
          <Button key={option.optionId} wrap disabled={!ready || sent} onClick={() => void select(option.optionId)}>
            {option.name}
          </Button>
        ))}
        <SkipDecision disabled={sent} />
      </div>
      {error && (
        <InlineNotice tone="danger" live="alert">
          <p>{error}</p>
        </InlineNotice>
      )}
    </section>
  );
}
