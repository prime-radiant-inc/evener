# Cloud providers reference

Azure, Amazon Bedrock, Google Vertex and Google AI setup. For the file format and credential order, use `use_skill(skill_name="operating-evener", doc="references/provider-config.md")`. The user enters keys and credential JSON themselves, in **Settings → Providers & credentials** or through their secret manager; do not ask for them in the chat.

## Cloud transports: Azure, Bedrock, Vertex

These presets use SSE streaming and do not require request signing.

**Azure.** `base_url = https://{AZURE_RESOURCE_NAME}.openai.azure.com/openai/v1`;
`auth = header`, `auth_header = api-key` (Entra bearer tokens work through
`auth = bearer` with the token supplied through `api_key`); no `api-version` parameter on
v1. `model` in the request body is the **deployment name**. A deployment row
uses `alias_of` to pull catalog facts — and, when the row sets no protocol or
transport of its own, the target's protocol and endpoint too:

```toml
[providers.azure]
api_key = "$AZURE_API_KEY"
[providers.azure.vars]
AZURE_RESOURCE_NAME = "contoso-prod"
[providers.azure.models."gpt55-prod"]
alias_of = "gpt-5.5"          # facts from the catalog row; wire id stays gpt55-prod; Responses endpoint
[providers.azure.models."claude-prod"]
alias_of = "claude-opus-4-5"  # facts, the anthropic protocol, the Foundry /anthropic/v1 endpoint, and the Opus 4.5 glob pin follow the target
```

**Bedrock.** `amazon-bedrock` uses Anthropic's Messages API on
`bedrock-mantle` (`https://bedrock-mantle.{AWS_REGION}.api.aws/anthropic/v1`),
bearer token via `x-api-key`. Use unprefixed Claude IDs from Mantle's own
`/v1/models` catalog. The `global.`/`us.`/`eu.`/`jp.`/`au.` inference-profile IDs
resolve for metadata and remain accepted as explicit references, but are hidden
from `evener models list`. They address `bedrock-runtime`'s
`InvokeModel`/`Converse` path, not the Mantle endpoint. Catalog resolution alone
does not prove endpoint access. Mantle's OpenAI-shaped models use a separate
bearer-auth preset. Token counting is an estimate.

**Vertex.** Host is derived from location: `global` →
`aiplatform.googleapis.com`; `us`/`eu` → the `.rep.` regional host; anything
else → `{loc}-aiplatform.googleapis.com`. `auth = gcp-adc`: application-default
credentials on the host, or a **credential JSON stored under the instance
name** (a service-account key or an `application_default_credentials.json`,
pasted in the hub's instance sheet or written into `credentials.toml`; other credential types, such as `external_account`,
are refused), which outranks the ADC file. Requests authenticated with user credentials — an
`authorized_user` ADC file or a stored `authorized_user` JSON — carry
`x-goog-user-project` = `GOOGLE_VERTEX_PROJECT`, which such credentials need
for calls that have no project in their path (the model listing).
Service-account credentials are attributed to their own project and send no
such header. `google-vertex-anthropic` uses the `vertex-anthropic`
transport preset (`:rawPredict`/`:streamRawPredict`, `body.anthropic_version =
"vertex-2023-10-16"`).

## Google and Vertex Interactions API

`google` and `google-vertex` use Google's Interactions API (`POST /interactions`).

- **Storage:** Evener sends `"store": false`, so conversations are not kept as stored Interactions state. A `google-compatible` gateway must serve `POST {BASE_URL}/interactions`; if it rejects `store`, set `"store" = false` under `[providers.<name>.fields]`, and the gateway's own retention policy applies.
- **Grounding:** `web_search` is off for both, and Evener sessions never enable Google Search grounding.
- **Vertex AI IAM prerequisites:** Vertex `/interactions` requires the
  `aiplatform.interactions.create` IAM permission on
  `projects/{project}/locations/{location}` (included in `roles/aiplatform.user`
  and `roles/aiplatform.admin`). Custom ADC roles that previously granted only
  `aiplatform.endpoints.predict` (for legacy `generateContent`) fail with HTTP
  403 `PERMISSION_DENIED` until `aiplatform.interactions.create` is added.
- **Vertex AI supported models and regional residency:** Vertex `/interactions`
  supports Gemini 3.1+/4 text-chat models (`gemini-3.1-pro-preview`,
  `gemini-3.1-flash-lite`, `gemini-3.5*`–`gemini-3.8*`, `gemini-4*`), and
  rejects `gemini-1*`, `gemini-2*`, `gemini-3-flash-preview`, and
  `gemini-3-pro-preview` (hidden from `google-vertex` listings and refused at
  switch/startup/call time; `google` continues serving `gemini-3-flash-preview`).
  `google-vertex`'s `models_endpoint` lists `GET
  {host}/v1beta1/publishers/google/models` (kept to supported `gemini-*` text
  ids excluding `tts`, `embedding`, `image`, `live`, `transcribe`, `translate`,
  `omni`, `audio`). Vertex `/interactions` also requires `GOOGLE_VERTEX_LOCATION`
  to be `global`, `us` (United States multi-region residency), or `eu` (European
  Union multi-region residency) — single-region locations such as `us-central1`
  or `europe-west1` warn at resolve time and 404 at call time. **Residency
  notice:** switching from a single-region location (especially non-US/non-EU
  locations such as `europe-west2`, `europe-west6`, `asia-*`, `australia-*`,
  `northamerica-*`, `southamerica-*`, `me-*`, or `africa-*`) to `us`, `eu`, or
  `global` (`global` carries no data-residency guarantee) changes your
  geographic data-residency boundary.
- **Legacy `providers.toml` migrations (after the Interactions cutover):**
  Legacy camelCase `generateContent` keys and endpoint overrides are rejected
  at load or call time rather than silently ignored:
  - Remove `:generateContent` or `:streamGenerateContent` `endpoint` /
    `stream_endpoint` overrides on `ProtocolGoogle` (call-time `ConfigurationError`).
  - Migrate `[providers.<name>.body]` legacy keys (`"generationConfig.*"`,
    `"safetySettings"`, `"toolConfig"`, `"cachedContent"`, `"contents"`,
    `"systemInstruction"`) to snake_case `"generation_config.*"`,
    `"safety_settings"`, or remove them (`ConfigurationError` if left).
  - Migrate `[providers.<name>.fields]` to quoted snake_case Interactions keys
    (dotted keys **must** be quoted because `fields` is a flat `map[string]bool`,
    not nested TOML tables):

    | Legacy key | Interactions key | Notes |
    |---|---|---|
    | `"generationConfig.temperature"` | `"generation_config.temperature"` | |
    | `"generationConfig.topP"` | `"generation_config.top_p"` | |
    | `"generationConfig.stopSequences"` | `"generation_config.stop_sequences"` | |
    | `"generationConfig.thinkingConfig" = false` | `"generation_config.thinking_level" = false` **and** `"generation_config.thinking_summaries" = false` | replace with both keys |
    | `"toolConfig"` | `"generation_config.tool_choice"` | |
    | `"safetySettings"` | `safety_settings` | `google-vertex` defaults `safety_settings = false` |
    | `labels` | `labels` | unchanged |
    | `"cachedContent"` | *(remove)* | no Interactions field; replaced by implicit caching and `previous_interaction_id` |

    ```toml
    [providers.my-google.fields]
    "generation_config.temperature" = false
    "generation_config.thinking_level" = false
    "generation_config.thinking_summaries" = false
    "generation_config.tool_choice" = true
    safety_settings = false
    store = false
    ```
- **Retiring `google-vertex-express` (migrations):** `google-vertex-express`,
  `GOOGLE_VERTEX_API_KEY`, and `GOOGLE_VERTEX_EXPRESS_BASE_URL` are retired.
  Pre-cutover `providers.toml` entries fail load with
  `providers.<name>: base "google-vertex-express" is not a registry id` (on
  custom child stanzas) or `providers.google-vertex-express: no protocol` (on
  bare override stanzas), and `default = "google-vertex-express"` must be
  updated to a surviving instance. Never put literal secret key values in
  `providers.toml`; because a custom `base_url` stops `api_key_env`
  inheritance, bind credentials explicitly with `api_key_env` or store them
  under `<name>` in **Settings → Providers & credentials** (for OAuth CLI
  sign-in on Codex or Copilot, use `evener openai` or `evener github-copilot`):
  1. **Keep a projectless Vertex Express API key** via a custom
     `google-compatible` stanza pointing at Vertex's `v1beta1` Express
     `/interactions` base URL (note `models_endpoint = "-"` carries no inherited
     catalog rows, so define `default_model` and static `alias_of` rows):
     ```toml
     [providers.vertex-express]
     base = "google-compatible"
     base_url = "https://aiplatform.googleapis.com/v1beta1/locations/global"
     auth = "header"
     auth_header = "x-goog-api-key"
     api_key_env = ["GOOGLE_VERTEX_API_KEY"]
     models_endpoint = "-"
     default_model = "gemini-3.8-flash"

     [providers.vertex-express.models."gemini-3.8-flash"]
     alias_of = "google/gemini-3.8-flash"
     ```
     Resume stopped saved sessions from the CLI with
     `evener --resume <session-id> --model vertex-express/gemini-3.8-flash`
     (the Hub UI picker switches models only while a session's daemon is already running).
  2. **Use a project-scoped Vertex API key** via a custom `google-vertex` stanza
     (`POST https://aiplatform.googleapis.com/v1/projects/{GOOGLE_VERTEX_PROJECT}/locations/global/interactions`):
     ```toml
     [providers.vertex-key]
     base = "google-vertex"
     auth = "header"
     auth_header = "x-goog-api-key"
     api_key_env = ["GOOGLE_VERTEX_API_KEY"]

     [providers.vertex-key.vars]
     GOOGLE_VERTEX_PROJECT = "my-project"
     GOOGLE_VERTEX_LOCATION = "global"
     ```
  3. **Use Google AI Studio (`google`):** issue a separate Google AI Studio key
     (`GEMINI_API_KEY` or `GOOGLE_API_KEY`, distinct from a Google Cloud Express
     key) and use the built-in `google` instance (`--model google/gemini-3.8-flash`).

