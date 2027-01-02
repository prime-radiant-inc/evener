import { Button, CloseIcon, IconButton, InlineNotice } from "../../widgets";
import { CLASS } from "./spawnClasses";

export interface SpawnNoticesProps {
  staleNotice: string | null;
  onDismissStaleNotice: () => void;
  memoryOffUnoffered: boolean;
  onClearMemoryChoice: () => void;
  providerRequired: boolean;
  providerSetupIsLocal: boolean;
  providerSetupError: boolean;
  remoteSourceLabel: string;
  onOpenProviderSetup: () => void;
  onRetryProviderSetup: () => void;
}

export function SpawnNotices({
  staleNotice,
  onDismissStaleNotice,
  memoryOffUnoffered,
  onClearMemoryChoice,
  providerRequired,
  providerSetupIsLocal,
  providerSetupError,
  remoteSourceLabel,
  onOpenProviderSetup,
  onRetryProviderSetup,
}: SpawnNoticesProps) {
  return (
    <>
      {staleNotice !== null && (
        <InlineNotice
          action={
            <IconButton
              label="Dismiss notice"
              icon={<CloseIcon />}
              variant="quiet"
              size="sm"
              onClick={onDismissStaleNotice}
            />
          }
        >
          Discarded last-used model {staleNotice} — no longer offered by this hub.
        </InlineNotice>
      )}
      {memoryOffUnoffered && (
        <InlineNotice
          action={
            <Button
              variant="quiet"
              size="sm"
              type="button"
              data-testid="spawn-memory-clear"
              onClick={onClearMemoryChoice}
            >
              Clear the Memory choice
            </Button>
          }
        >
          The chosen host can't turn memory off for this session.
        </InlineNotice>
      )}

      <div className={CLASS.promptIntro} data-testid="spawn-prompt-intro">
        <h2 className={CLASS.promptHeading}>New session</h2>
      </div>

      {providerRequired && (
        <InlineNotice
          data-testid="spawn-provider-prerequisite"
          action={
            <>
              {providerSetupIsLocal && (
                <Button variant="primary" onClick={onOpenProviderSetup}>
                  Connect provider
                </Button>
              )}
              <Button variant="quiet" onClick={onRetryProviderSetup}>
                Retry provider check
              </Button>
            </>
          }
        >
          {providerSetupIsLocal
            ? "Sign in to a provider or add an API key to start a session."
            : `No provider is configured on ${remoteSourceLabel}. Configure one on that host to use a model.`}
        </InlineNotice>
      )}
      {providerSetupError && (
        <InlineNotice
          tone="danger"
          live="status"
          action={
            <>
              <Button onClick={onRetryProviderSetup}>Retry provider check</Button>
              {providerSetupIsLocal && (
                <Button variant="quiet" onClick={onOpenProviderSetup}>
                  Review providers
                </Button>
              )}
            </>
          }
        >
          Could not check provider configuration.
        </InlineNotice>
      )}
    </>
  );
}
