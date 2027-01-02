import type { AuthTestResponse, InstanceEntry } from "@evener/appwire-client";
import type { ReactNode, RefObject } from "react";
import { isIMECompositionKeydown, isTextEntryTarget } from "../../../../keybindings/dispatcher";
import { ResponsiveModal } from "../../../../shell/ResponsiveModal";
import type { ConnectionStoreState } from "../../../../stores/connection";
import { Button, Chip, InlineNotice, Input, OpenButton, PropertyList } from "../../../../widgets";
import {
  type ConnectionFact,
  ConnectionFacts,
  ConnectionSettingsDisclosure,
  connectionSettingsFields,
} from "./ConnectionFacts";
import type { FormError } from "./formError";
import { CODEX_AUTH_SCHEME } from "./oauthFlow";
import styles from "./ProviderConnection.module.css";
import {
  type ConnectionErrorReason,
  type ConnectionStatus,
  credentialValue,
  describeReviewChange,
  type EditingRow,
  needsConfiguration,
  type PendingReview,
  type SettingsDraft,
} from "./providerConnectionModel";

export interface ConnectionCardViewProps {
  name: string;
  row: InstanceEntry | undefined;
  adding: boolean;
  providerLabel: string;
  presentation: { label: string; keyUrl?: string; billing?: string } | undefined;
  status: ConnectionStatus;
  primaryLabel: string;
  modes: string[];
  json: boolean;
  storedMode: boolean;
  required: boolean;
  host: boolean;
  saved: boolean;
  storedAccess: boolean;
  configured: boolean;
  value: string;
  missingCredential: boolean;
  credentialCleared: boolean;
  newName: string;
  newBaseUrl: string;
  addVars: Record<string, string>;
  addVarRows: { key: string; label: string }[];
  editing: EditingRow;
  endpointDraft: string;
  endpointChanged: boolean;
  settingsOpen: boolean;
  settingsDraft: SettingsDraft;
  settingsVars: Record<string, string>;
  settingsVarRows: { key: string; label: string }[];
  busy: boolean;
  unavailable: boolean;
  writesRefused: boolean;
  instanceEditsBlocked: boolean;
  mutationsBlocked: boolean;
  confirmationOwed: boolean;
  retryScheduled: boolean;
  unverifiedCompletionBlocked: boolean;
  connection: ConnectionStoreState["state"];
  result: AuthTestResponse | null;
  review: PendingReview | null;
  error: FormError<ConnectionErrorReason> | null;
  errorRef: RefObject<HTMLDivElement | null>;
  onClose(): void;
  onChangeProvider(): void;
  onConnected(name?: string): void;
  onOpenSettings(): void;
  onLeave(callback: () => void): void;
  onSubmit(): void;
  onSaveEndpoint(): void;
  onSaveSettings(): void;
  onReloadConfirmation(): void;
  onReloadCreated(): void;
  onSignIn(): void;
  onUseReviewedAccess(target: InstanceEntry): void;
  onNewNameChange(next: string): void;
  onNewBaseUrlChange(next: string): void;
  onAddVarChange(key: string, next: string): void;
  onValueChange(next: string): void;
  onEndpointDraftChange(next: string): void;
  onOpenEndpointEditor(): void;
  onDiscardEndpointEdit(): void;
  onUseHostAccess(): void;
  onCancelKeyEdit(): void;
  onOpenKeyEditor(): void;
  onSettingsOpenChange(open: boolean): void;
  onSettingsVarChange(key: string, next: string): void;
  onSettingsFieldChange<K extends keyof SettingsDraft>(field: K, next: SettingsDraft[K]): void;
}

export function ConnectionCardView(props: ConnectionCardViewProps) {
  const {
    name,
    row,
    adding,
    providerLabel,
    presentation,
    status,
    primaryLabel,
    modes,
    json,
    storedMode,
    required,
    host,
    saved,
    storedAccess,
    configured,
    value,
    missingCredential,
    credentialCleared,
    newName,
    newBaseUrl,
    addVars,
    addVarRows,
    editing,
    endpointDraft,
    endpointChanged,
    settingsOpen,
    settingsDraft,
    settingsVars,
    settingsVarRows,
    busy,
    unavailable,
    writesRefused,
    instanceEditsBlocked,
    mutationsBlocked,
    confirmationOwed,
    retryScheduled,
    unverifiedCompletionBlocked,
    connection,
    result,
    review,
    error,
    errorRef,
    onClose,
    onChangeProvider,
    onConnected,
    onOpenSettings,
    onLeave,
    onSubmit,
    onSaveEndpoint,
    onSaveSettings,
    onReloadConfirmation,
    onReloadCreated,
    onSignIn,
    onUseReviewedAccess,
    onNewNameChange,
    onNewBaseUrlChange,
    onAddVarChange,
    onValueChange,
    onEndpointDraftChange,
    onOpenEndpointEditor,
    onDiscardEndpointEdit,
    onUseHostAccess,
    onCancelKeyEdit,
    onOpenKeyEditor,
    onSettingsOpenChange,
    onSettingsVarChange,
    onSettingsFieldChange,
  } = props;

  const addFacts = (): ConnectionFact[] => [
    {
      label: "Name",
      htmlFor: "connection-name",
      value: (
        <Input
          id="connection-name"
          value={newName}
          disabled={busy}
          fill
          onChange={(event) => onNewNameChange(event.target.value)}
        />
      ),
    },
    {
      label: "Endpoint URL",
      htmlFor: "connection-endpoint",
      value: (
        <div className={styles.mono}>
          <Input
            id="connection-endpoint"
            placeholder="https://…/v1"
            value={newBaseUrl}
            disabled={busy}
            fill
            onChange={(event) => onNewBaseUrlChange(event.target.value)}
          />
        </div>
      ),
    },
    ...addVarRows.map(({ key, label }) => ({
      label,
      htmlFor: `connection-var-${key}`,
      value: (
        <Input
          id={`connection-var-${key}`}
          value={addVars[key] ?? ""}
          disabled={busy}
          fill
          onChange={(event) => onAddVarChange(key, event.target.value)}
        />
      ),
    })),
    {
      label: json ? "Credential JSON" : "API key",
      htmlFor: "provider-credential",
      value: (
        <Input
          id="provider-credential"
          type="password"
          autoComplete="off"
          required={required}
          disabled={busy || !newBaseUrl.trim()}
          fill
          aria-describedby={missingCredential ? "provider-credential-error" : undefined}
          value={value}
          onChange={(event) => onValueChange(event.target.value)}
        />
      ),
      help: credentialCleared
        ? "The endpoint changed. Enter a credential for this URL or leave it empty to use host access."
        : "Optional. Leave it empty to use the key this host resolves.",
      notice: missingCredential ? (
        <InlineNotice tone="danger" id="provider-credential-error">
          Enter a credential, or use this host&apos;s access.
        </InlineNotice>
      ) : undefined,
    },
  ];

  const savedFacts = (): ConnectionFact[] => [
    {
      label: "Endpoint",
      value:
        editing === "endpoint" ? (
          <div className={styles.mono}>
            <Input
              id="connection-endpoint"
              aria-label="Endpoint URL"
              value={endpointDraft}
              disabled={busy}
              fill
              onChange={(event) => onEndpointDraftChange(event.target.value)}
            />
          </div>
        ) : (
          <span className={styles.monoValue}>{row?.baseUrl}</span>
        ),
      help:
        endpointChanged && row?.activeSource && row.activeSource !== "none"
          ? "After saving, requests to this URL may include your current credential. Check that you trust this destination."
          : undefined,
      actions:
        editing === "endpoint" ? (
          <Button variant="quiet" size="xs" disabled={busy} onClick={onDiscardEndpointEdit}>
            {endpointChanged ? "Discard edit" : "Cancel edit"}
          </Button>
        ) : (
          <Button variant="quiet" size="xs" disabled={instanceEditsBlocked} onClick={onOpenEndpointEditor}>
            Edit
          </Button>
        ),
    },
    ...(storedMode
      ? [
          {
            label: json ? "Credential JSON" : "API key",
            htmlFor: editing === "key" ? "provider-credential" : undefined,
            value:
              editing === "key" ? (
                <Input
                  id="provider-credential"
                  type="password"
                  autoComplete="off"
                  required={required}
                  disabled={busy}
                  fill
                  aria-describedby={missingCredential ? "provider-credential-error" : undefined}
                  value={value}
                  onChange={(event) => onValueChange(event.target.value)}
                />
              ) : (
                <span data-testid={saved || host ? "credential-saved" : undefined}>
                  {saved || host ? (host ? "Host access" : credentialValue(row)) : "Not set"}
                </span>
              ),
            help:
              editing === "key" ? (
                <>
                  {result || saved ? "The old key stops working when this saves. " : ""}
                  Or{" "}
                  <Button variant="link" disabled={busy} onClick={onUseHostAccess}>
                    use this host&apos;s access instead
                  </Button>
                  .
                  {host && (
                    <>
                      <br />
                      This connection will use whatever the host resolves. Authentication stays on.
                    </>
                  )}
                </>
              ) : endpointChanged ? (
                "Save or discard your endpoint edit before entering credentials."
              ) : undefined,
            notice: missingCredential ? (
              <InlineNotice tone="danger" id="provider-credential-error">
                Enter a credential, or use this host&apos;s access.
              </InlineNotice>
            ) : undefined,
            actions:
              editing === "key" ? (
                <Button variant="quiet" size="xs" disabled={busy} onClick={onCancelKeyEdit}>
                  Cancel edit
                </Button>
              ) : (
                <Button variant="quiet" size="xs" disabled={busy || endpointChanged} onClick={onOpenKeyEditor}>
                  {saved || host ? "Replace" : "Add key"}
                </Button>
              ),
          },
        ]
      : []),
    {
      label: "Status",
      value: (
        <span role="status" data-state={result?.status}>
          {status.row}
        </span>
      ),
    },
  ];

  const facts = adding ? addFacts() : savedFacts();
  const reviewDiff = review ? describeReviewChange(review) : null;
  // The footer's primary action. A check the host could not verify offers to
  // continue, except for Copilot setup, whose roster requirement gives it no
  // unverified completion. A verified account with no usable models is not an
  // unverified check and offers no bypass either. While waiting on a
  // destination review (and not editing the endpoint), the review card owns
  // the single primary action.
  let primaryAction: ReactNode = null;
  if (result?.status === "unsupported" && editing !== "endpoint") {
    if (!unverifiedCompletionBlocked) {
      primaryAction = (
        <Button
          data-action="continue-unverified"
          variant="secondary"
          disabled={busy}
          onClick={() => onLeave(() => onConnected(name))}
        >
          Continue without verification
        </Button>
      );
    }
  } else if (!review || editing === "endpoint") {
    primaryAction = (
      <Button
        type="submit"
        form="provider-connection-form"
        disabled={busy || unavailable || ((adding || editing === "endpoint") && writesRefused)}
      >
        {primaryLabel}
      </Button>
    );
  }

  return (
    <ResponsiveModal
      open
      onClose={() => onLeave(onClose)}
      title={adding ? "New connection" : row?.implicit === false ? name : providerLabel}
      footer={
        <>
          <Button variant="quiet" disabled={endpointChanged} onClick={() => onLeave(onChangeProvider)}>
            Change provider
          </Button>
          <Button variant="quiet" onClick={() => onLeave(onClose)}>
            {storedAccess ? "Close, access stays saved" : "Cancel"}
          </Button>
          {confirmationOwed ? (
            <Button disabled={busy} onClick={onReloadConfirmation}>
              Reload connection
            </Button>
          ) : (
            primaryAction
          )}
        </>
      }
    >
      <form
        id="provider-connection-form"
        className={styles.body}
        noValidate
        onSubmit={(event) => {
          event.preventDefault();
          if (editing === "endpoint") onSaveEndpoint();
          else onSubmit();
        }}
        onKeyDown={(event) => {
          if (event.key !== "Enter" || event.defaultPrevented) return;
          // Composition Enter confirms text, not a card save.
          if (isIMECompositionKeydown(event.nativeEvent)) return;
          const target = event.target;
          // Enter belongs to the editable field it was pressed in. A summary,
          // link, or button is a native control: intercepting it here would
          // submit the card (and could start a provider check) instead of
          // opening settings or following the link.
          if (!(target instanceof HTMLElement) || !isTextEntryTarget(target)) return;
          event.preventDefault();
          if (editing === "endpoint" && target.id === "connection-endpoint") {
            onSaveEndpoint();
            return;
          }
          // Enter belongs to the editor that has focus. A settings field must
          // save the settings it was typed into, not submit a check of the
          // configuration still on the wire.
          if (target.closest("[data-settings-editor]")) {
            onSaveSettings();
            return;
          }
          onSubmit();
        }}
      >
        <div className={styles.cardHead}>
          <span className={styles.providerName}>{providerLabel}</span>
          <Chip tone={status.tone} kind="connection-status">
            {status.label}
          </Chip>
        </div>

        <ConnectionFacts data-testid="connection-facts" rows={facts} />
        {writesRefused && (
          <p className={styles.note} data-state="writes-refused">
            Provider settings are read-only. Repair the host configuration to add or edit a connection.
          </p>
        )}

        {json && editing !== "key" && (
          <p className={styles.note}>
            Paste a service-account key or application_default_credentials.json. Existing Application Default
            Credentials can also be checked without replacing them.
          </p>
        )}

        {/* While an automatic retry for saved access or a destination review is
            pending, another acquisition is not what the flow needs: the card is
            waiting on recovery or explicit review first. */}
        {modes.includes("oauth") && !busy && !retryScheduled && !review && (
          <Button disabled={busy || unavailable || confirmationOwed || endpointChanged} onClick={onSignIn}>
            Sign in
          </Button>
        )}
        {presentation?.keyUrl && modes.includes("apiKey") && (
          <OpenButton href={presentation.keyUrl} word="Get an API key" />
        )}
        {presentation?.billing && (
          <p className={styles.note} data-testid="billing-note">
            {presentation.billing}
          </p>
        )}

        {review && reviewDiff && (
          <div className={styles.review} data-testid="access-review">
            <p>Review changed access before contacting the provider.</p>
            {reviewDiff.hiddenEndpointChanged && (
              <p className={styles.note} data-review-detail="hidden-endpoint">
                The displayed URL stayed the same, while hidden endpoint details such as query parameters or request
                paths changed.
              </p>
            )}
            <PropertyList
              eyebrowLabels
              rows={[
                {
                  label: "Was",
                  mono: true,
                  wrap: true,
                  value: (
                    <span data-destination="previous" className={styles.reviewValue}>
                      <span>{review.previous?.baseUrl ?? "Not configured"}</span>
                      {reviewDiff.details.map((detail) => (
                        <span key={detail.key} data-review-field={detail.key}>
                          {detail.label}: {detail.before}
                        </span>
                      ))}
                    </span>
                  ),
                },
                {
                  label: "Now",
                  mono: true,
                  wrap: true,
                  value: (
                    <span data-destination="current" className={styles.reviewValue}>
                      <span>{review.current.baseUrl}</span>
                      {reviewDiff.details.map((detail) => (
                        <span key={detail.key} data-review-field={detail.key}>
                          {detail.label}: {detail.after}
                        </span>
                      ))}
                    </span>
                  ),
                },
              ]}
            />
            <Button disabled={unavailable || confirmationOwed} onClick={() => onUseReviewedAccess(review.current)}>
              Use reviewed access and test
            </Button>
          </div>
        )}

        {configured && needsConfiguration(row) && (
          <div className={styles.noticeRow} data-testid="connection-configured">
            <InlineNotice
              tone="neutral"
              action={
                <Button variant="secondary" size="sm" disabled={busy} onClick={onReloadCreated}>
                  Reload
                </Button>
              }
            >
              Settings were saved, but this connection is not ready.
            </InlineNotice>
          </div>
        )}

        {error && (
          <InlineNotice tone="danger" tabIndex={-1} ref={errorRef} data-reason={error.reason}>
            {error.message}
          </InlineNotice>
        )}
        {retryScheduled && storedAccess && (
          <InlineNotice live="status" data-retry="scheduled">
            Access is saved. An automatic retry is scheduled; you can also retry now.
          </InlineNotice>
        )}
        {connection !== "ready" && (
          <p role="status" data-state="reconnecting">
            Waiting for the Evener host to reconnect.
          </p>
        )}

        {!adding && (
          <ConnectionSettingsDisclosure
            open={settingsOpen}
            onOpenChange={onSettingsOpenChange}
            data-testid="connection-settings"
            fields={
              settingsOpen
                ? connectionSettingsFields({
                    idPrefix: "connection",
                    variableRows: settingsVarRows,
                    values: {
                      vars: settingsVars,
                      ...settingsDraft,
                      codexClientVersion:
                        row?.auth === CODEX_AUTH_SCHEME ? settingsDraft.codexClientVersion : undefined,
                    },
                    disabled: instanceEditsBlocked,
                    copy: {
                      apiKeyEnvLabel: "API key env",
                      credentialHeaderPlaceholder: "Authorization=Bearer $VAR or $(get-token)",
                    },
                    onVariableChange: onSettingsVarChange,
                    onFieldChange: onSettingsFieldChange,
                  })
                : []
            }
            actions={
              <>
                <Button variant="quiet" size="sm" disabled={busy} onClick={() => onLeave(onOpenSettings)}>
                  Manage all connections
                </Button>
                <Button variant="secondary" size="sm" disabled={mutationsBlocked} onClick={onSaveSettings}>
                  Save settings
                </Button>
              </>
            }
          />
        )}
      </form>
    </ResponsiveModal>
  );
}
