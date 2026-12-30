import { type ACPPermission, sessionActionError } from "@evener/appwire-client";
import { useState } from "react";
import { useClient } from "../../shell/clientContext";
import { useConnectionStore } from "../../stores/connection";
import { Button, InlineNotice } from "../../widgets";
import { SkipDecision } from "./SkipDecision";
import styles from "./session.module.css";

// The conversation stays mounted while the virtual list recycles the card.
// A late failure can only update the request that initiated it.
export function useACPPermissionCard(sessionRef: string, card: ACPPermission | undefined) {
  const [decision, setDecision] = useState<{
    sessionRef: string;
    requestId: string;
    sent: string | undefined;
    error: string;
  }>();
  if (!card) return null;
  const current = decision?.sessionRef === sessionRef && decision.requestId === card.requestId ? decision : undefined;
  return (
    <ACPPermissionCard
      key={card.requestId}
      sessionRef={sessionRef}
      card={card}
      sent={current?.sent}
      error={current?.error}
      onSend={(optionId) => setDecision({ sessionRef, requestId: card.requestId, sent: optionId, error: "" })}
      onError={(error) =>
        setDecision((prior) =>
          prior?.sessionRef === sessionRef && prior.requestId === card.requestId
            ? { ...prior, sent: undefined, error }
            : prior,
        )
      }
    />
  );
}

function ACPPermissionCard({
  sessionRef,
  card,
  sent,
  error,
  onSend,
  onError,
}: {
  sessionRef: string;
  card: ACPPermission;
  sent: string | undefined;
  error: string | undefined;
  onSend(optionId: string): void;
  onError(error: string): void;
}) {
  const client = useClient();
  const ready = useConnectionStore((state) => state.state === "ready");
  async function select(optionId: string) {
    if (!ready || sent !== undefined) return;
    onSend(optionId);
    try {
      await client.request("evener/acp/permission/resolve", { ref: sessionRef, requestId: card.requestId, optionId });
    } catch (err) {
      onError(sessionActionError("Could not send permission choice", err));
    }
  }
  return (
    <section className={styles.permission} aria-label="ACP permission">
      <div className={styles.permissionLabel} role="status">
        {!ready
          ? "Waiting for connection"
          : sent !== undefined
            ? `Sending ${card.options.find((o) => o.optionId === sent)?.name ?? "choice"}…`
            : "Permission requested"}
      </div>
      <h3>{card.title}</h3>
      <div className={styles.permissionChoices}>
        {card.options.map((option) => (
          <Button
            key={option.optionId}
            variant={sent === option.optionId ? "primary" : "secondary"}
            wrap
            disabled={!ready || sent !== undefined}
            onClick={() => void select(option.optionId)}
          >
            {option.name}
          </Button>
        ))}
        <SkipDecision disabled={sent !== undefined} />
      </div>
      {error && (
        <InlineNotice tone="danger" live="alert">
          <p>{error}</p>
        </InlineNotice>
      )}
    </section>
  );
}
