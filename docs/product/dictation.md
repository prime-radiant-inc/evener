# Push-to-talk dictation

A paired client records a short utterance and asks its Hub for a text draft.
The client owns review, editing, cancellation and any subsequent send. A
transcription needs no session reference, voice binding or running agent.
Closing the draft has no effect on a session.

## Enable LunaRoute on the Hub

1. Check the Hub's [provider connections](../connecting-a-provider.md). Use
   the existing LunaRoute instance and its saved API key. If you need an
   instance, configure it in the Hub user's `providers.toml` and connect the
   key under that name in Settings. You can leave `whisper-large-v3` out of
   the model list. An explicit disable for that model blocks transcription.
   The default chat model does not choose the speech transport.

   ```toml
   [providers.lunaroute]
   base = "openai-compatible"
   base_url = "https://gw.lunaroute.com/v1"
   ```

2. Open **Settings → Hub** and choose your LunaRoute provider and
   `whisper-large-v3` as the dictation model. Save the selection. Dictation
   is off by default. The selection takes effect immediately and survives
   a restart. Turning it off leaves your chat models and credentials intact.
3. Reconnect the client. AppWire `initialize` advertises
   `features.speechTranscriptionV1: true` when the selected provider and
   credential are available. Discovery checks the configuration locally.
   It does not call the provider, run a credential command or verify quota.
   Record a short phrase and inspect the returned draft without sending it.

## Saved destination

Each Hub stores its provider name, exact model ID and revision in
`speech.json` under the Hub state root. The Hub resolves credentials from
the provider registry. Changing or removing a credential leaves the chosen
destination intact. If the provider becomes unavailable, repair that
connection or select another provider. The Hub never falls back to a chat
default. A damaged settings file disables the editor and dictation. Preserve
the file and restore a valid copy, or move it aside before restarting to
return to the off state.

An authenticated AppWire client reads `hub.speech` in
`evener/settings/overview`. The object contains `revision`, `provider`,
`model`, `available` and the optional resolved `wireModel`. If absent,
the Hub has no editable speech settings. Send `evener/settings/speech/set`
with `expectedRevision`, `provider` and `model` to replace the choice.
Two explicit empty strings turn dictation off. A conflicting edit returns
`CodeConflict`. Read the overview again before submitting another edit.
The Hub returns the saved settings and broadcasts
`evener/settings/speech/changed` when the revision changes. Re-read after
a storage error because the file may have been published before a sync
failed. Provider changes can alter availability without a new selection
revision. Refresh the overview after `evener/auth/updated`.

## Data flow

Enabling dictation allows authenticated clients to submit audio to the
configured provider, which may charge for requests. Recordings whose peak
amplitude stays below 0.5% of full scale return an empty draft locally to
avoid charging for silence. For other recordings, the Hub wraps the samples
in a WAV file in memory and posts it to the provider's
[`/audio/transcriptions` endpoint](https://docs.lunaroute.com/api/audio-transcriptions/)
using the selected model and JSON output. Provider credentials stay on the
Hub. The Hub requires HTTPS to the provider, allowing HTTP for a loopback IP.
It refuses redirects and makes no automatic retries.

The speech route bypasses the Hub's HTTP corpus recorder, including when
`EVENER_RECORD_HTTP` is enabled. The Hub does not journal, log or store the
clip or the draft. Responses carry `Cache-Control: no-store`. Audio leaves the
Hub for transcription and the provider's own data policies apply.

## Client contract

Send `POST /api/speech/transcribe` on the Hub listener with normal Hub
authentication. Paired clients use `Authorization: Bearer <credential>`, with the secret they got when they paired.
Use HTTPS or a direct connection whose local and remote addresses are
loopback or Tailscale addresses. A supplied Origin must match the request host.

Send raw, uncompressed mono signed 16-bit little-endian PCM at 16 kHz with
`Content-Type: application/octet-stream`. The body must contain whole samples
and be between 2 and 960,000 bytes inclusive (up to 30 seconds). Omit WAV
headers, session metadata and provider options. A successful response has
HTTP 200, an explicit `Content-Length` and only `{"text":"…"}`. Empty text
means the recording was quiet or the provider returned no speech. The Hub
trims surrounding whitespace. Uploads have a 30-second deadline and provider
calls have a 25-second deadline. Cancelling the request stops the Hub from
waiting on the provider. A credential command already running in the
registry finishes independently. The Hub checks cancellation and the
selected destination again before handing off audio. A destination change or provider reload
during upload or credential resolution invalidates the take. A failed
reload keeps an existing usable provider configuration active.

| HTTP | Meaning | Recovery |
| --- | --- | --- |
| 400, 413, 415 | Invalid, oversized or unsupported audio | Check the sample format, length and media type. Record again if needed. |
| 401, 403 | Hub authentication, transport or origin check failed | Check the paired connection and Hub address. Pair again if the Hub credential changed. |
| 429 | One recording is already in flight or the provider is rate limiting | Keep the draft or recording locally and offer a retry after the busy period. |
| 502, 504 | Provider rejected the request, returned an invalid response or timed out | Check the selected account, model access, quota and connectivity before retrying. The provider may already have processed the clip. |
| 503 | Transcription is unavailable | Verify the Hub dictation settings, authentication, provider configuration and saved credential. Reconnect after repairing the provider. |

Speech errors carry a short `code` field. Handle a Hub authentication failure
by HTTP status even when the response has no JSON body. An absent or false
feature flag means the client should keep typed entry available. A successful
provider reload or credential update is reflected on the next initialization.

## Local verification

Run `go test ./cmd/evener-hub -run '^TestSpeech' -count=1`. The tests use
temporary credentials and an in-process HTTP provider on loopback. They check
the full-size WAV, draft framing, privacy, admission, credential rotation and settings persistence
without a microphone, external calls or a live session.
