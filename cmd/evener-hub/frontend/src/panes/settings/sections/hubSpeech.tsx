import { friendlyErrorMessage, LOCAL_HOST, type SpeechSettings } from "@evener/appwire-client";
import { useEffect, useId, useState } from "react";
import { navigate } from "../../../shell/routing";
import { connectionStore, onConnectionNotification, useConnectionStore } from "../../../stores/connection";
import { useCredentialsStore } from "../../../stores/credentials";
import {
  applySpeechSettings,
  loadSettingsOverview,
  settingsOverviewStore,
  useSettingsOverviewStore,
} from "../../../stores/settingsOverview";
import surfaceStyles from "../../../styles/surface.module.css";
import { Button, Card, FormRow, InlineNotice, Input, Select, type SelectOption } from "../../../widgets";
import { settingsURL } from "../settingsHost";
import styles from "./hub.module.css";
import { SectionStatus } from "./sectionStatus";
import { useConnectedEffect } from "./useConnectedEffect";

const WHISPER = "whisper-large-v3";
type Draft = Pick<SpeechSettings, "revision" | "provider" | "model">;

export function HubSpeech({ saved }: { saved: SpeechSettings }) {
  const id = useId();
  const client = useConnectionStore((s) => s.client);
  const ready = useConnectionStore((s) => s.state === "ready");
  const { instances, fetch, error, listingFromPreviousConnection } = useCredentialsStore();
  const overviewError = useSettingsOverviewStore((s) => s.error);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [pending, setPending] = useState(false);
  const [failure, setFailure] = useState<string | null>(null);
  const { provider, model, revision } = draft ?? saved;
  const dirty = provider !== saved.provider || model !== saved.model;
  const conflict = dirty && revision !== saved.revision;

  // A notification or post-error refresh may confirm the edit before
  // the save returns. A matching draft must follow later Hub changes.
  useEffect(() => {
    if (!dirty) setDraft(null);
  }, [dirty]);

  useConnectedEffect(fetch, [fetch]);

  useEffect(
    () =>
      onConnectionNotification((n) => {
        if (n.method === "evener/auth/updated" && saved.provider) loadSettingsOverview();
      }),
    [saved.provider],
  );

  const options: SelectOption[] = [{ value: "", label: "Off" }];
  for (const row of instances) {
    // The default chat model can use a different protocol. The Hub
    // validates the selected speech model's own transport on save.
    if (row.hidden || row.disabled) continue;
    options.push({ value: row.name, label: row.name });
  }
  const missing = !options.some((option) => option.value === provider);
  if (missing) options.push({ value: provider, label: provider, disabled: true });

  function edit(provider: string, model: string, base = revision) {
    setFailure(null);
    setDraft(provider === saved.provider && model === saved.model ? null : { provider, model, revision: base });
  }

  async function save() {
    if (!client) return;
    setPending(true);
    setFailure(null);
    try {
      const result = await client.request("evener/settings/speech/set", {
        provider,
        model,
        expectedRevision: revision,
      });
      if (client !== connectionStore.getState().client) return;
      applySpeechSettings(result);
      setDraft(null);
    } catch (err) {
      if (client !== connectionStore.getState().client) return;
      setFailure(friendlyErrorMessage(err));
      // A write can land even if its reply fails. Reconcile without retrying it.
      await settingsOverviewStore.getState().refresh();
    } finally {
      setPending(false);
    }
  }

  const invalid =
    provider !== "" &&
    (!model || model.trim() !== model || model.includes("*") || missing || listingFromPreviousConnection);
  return (
    <section className={styles.speech} aria-labelledby={id}>
      <h3 id={id} className={`${surfaceStyles.settingsSectionHeading} ${surfaceStyles.settingsSectionHeadingBody}`}>
        Dictation
      </h3>
      <Card data-settings-surface="" variant="outlined">
        <div className={styles.speech}>
          <SectionStatus
            reason={!saved.provider ? "speech-off" : saved.available ? "speech-configured" : "speech-unavailable"}
          >
            {!saved.provider ? (
              "Dictation is off."
            ) : (
              <>
                {saved.available ? "Configured" : "Unavailable"} · {saved.provider}/{saved.model}
                {saved.wireModel && saved.wireModel !== saved.model && <> · Sent as {saved.wireModel}</>}
                {saved.available
                  ? ". Transcription access has not been verified."
                  : ". Check the provider, model and credential."}
              </>
            )}
          </SectionStatus>
          <FormRow
            label="Provider on this Hub"
            htmlFor={`${id}-provider`}
            help="The Hub sends recordings from paired devices to this provider, which may charge for transcription."
          >
            <Select
              id={`${id}-provider`}
              value={provider}
              options={options}
              disabled={pending}
              onChange={(event) => {
                const next = event.target.value;
                edit(next, next === "" ? "" : model || (next === "lunaroute" ? WHISPER : ""));
              }}
            />
          </FormRow>
          {provider && (
            <FormRow label="Transcription model ID" htmlFor={`${id}-model`}>
              <Input
                id={`${id}-model`}
                value={model}
                autoComplete="off"
                autoCapitalize="none"
                spellCheck={false}
                disabled={pending}
                onChange={(event) => edit(provider, event.target.value)}
              />
              {model !== WHISPER && (
                <div>
                  <Button variant="link" disabled={pending} onClick={() => edit(provider, WHISPER)}>
                    Use LunaRoute preset ({WHISPER})
                  </Button>
                </div>
              )}
            </FormRow>
          )}
          {error && (
            <InlineNotice
              tone="danger"
              action={
                <Button variant="link" onClick={() => void fetch()}>
                  Retry
                </Button>
              }
            >
              {error}
            </InlineNotice>
          )}
          {overviewError && (
            <InlineNotice
              tone="danger"
              action={
                <Button variant="link" onClick={() => void settingsOverviewStore.getState().refresh()}>
                  Refresh
                </Button>
              }
            >
              {overviewError}
            </InlineNotice>
          )}
          {conflict && !pending ? (
            <InlineNotice data-reason="speech-changed">
              Another client changed dictation. Review the saved choice above before replacing it.
              <div className={styles.actions}>
                <Button size="sm" onClick={() => edit(saved.provider, saved.model)}>
                  Use saved settings
                </Button>
                <Button size="sm" onClick={() => edit(provider, model, saved.revision)}>
                  Keep my edits
                </Button>
              </div>
            </InlineNotice>
          ) : (
            failure && <InlineNotice tone="danger">{failure}</InlineNotice>
          )}
          <div className={styles.actions}>
            <Button
              variant="primary"
              size="sm"
              disabled={!ready || pending || !dirty || invalid || conflict}
              onClick={() => void save()}
            >
              {pending ? "Saving…" : "Save dictation"}
            </Button>
            <Button
              variant="link"
              onClick={() => navigate(settingsURL("credentials", LOCAL_HOST), { carrySettingsHost: false })}
            >
              Providers &amp; credentials
            </Button>
          </div>
        </div>
      </Card>
    </section>
  );
}
