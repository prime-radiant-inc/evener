# providers.toml and credentials

The file format for custom connections, how it loads, and which credential wins. Inspect first with `use_skill(skill_name="operating-evener", doc="references/providers.md")`.

The file is `providers.toml` in the Evener config directory (normally `~/.config/evener`), or the path in `EVENER_PROVIDERS_CONFIG`; an empty value there means no user file. `credentials.toml` is its sibling unless `EVENER_CREDENTIALS_CONFIG` names another. The user enters keys themselves; do not ask for one in the chat or write a literal key into a file. Keep every entry the user did not ask to change.

## providers.toml

The hub notices edits within about five seconds. While a file cannot load, the hub keeps its last good configuration, shows the error and refuses to write. A single broken `[providers.<name>]` entry is isolated and reported while the others keep working; a TOML syntax error, an unknown top-level key or the old `[instances.*]` schema fails the whole file (`evener migrate --dry-run --verbose` converts the old one).

```toml
default = "groq"

[providers.groq]                        # name matches a registry id → inherits it
api_key  = "$GROQ_API_KEY"              # optional; registry says GROQ_API_KEY already
protocol = "openai-responses"           # override the registry default (openai-chat)

[providers.work]                        # name differs → say what it is based on
base     = "openai"
base_url = "https://gw.example.com/v1"
protocol = "openai-chat"
surface  = "generic"                     # the gateway serves non-OpenAI models
headers  = { "X-Portkey-Provider" = "openai" }
credential_headers = { "Authorization" = "Bearer $PORTKEY_API_KEY" }   # required: a gateway never inherits OpenAI's key
[providers.work.fields]
stream_options = false                   # this gateway rejects stream_options
[providers.work.models."glm-5.2-nvfp4"]
context_window    = 1048576
max_output_tokens = 131072
effort_values     = ["high", "max"]      # implies the effort control
default_effort    = "high"               # what it runs at with nothing configured
thinking_format   = "zai"
[providers.work.models."deepseek-4.1-flash"]
protocol          = "openai-chat"        # pin this one row to /chat/completions when the gateway's /responses rejects it
compaction_threshold = 250000            # auto-compact history at 250K tokens while keeping the physical context_window intact

[providers.local]
base     = "openai-compatible"           # protocol-only pseudo-provider
base_url = "http://localhost:8080/v1"
auth     = "none"

[providers.bedrock]
base = "amazon-bedrock"
[providers.bedrock.vars]
AWS_REGION = "us-east-1"

[providers.vertex]
base = "google-vertex-anthropic"
[providers.vertex.vars]
GOOGLE_VERTEX_PROJECT  = "my-project"
GOOGLE_VERTEX_LOCATION = "global"
```

An entry whose name matches a built-in id inherits it; any other name needs `base`. `openai-compatible`, `anthropic-compatible` and `google-compatible` are the bases for an unlisted endpoint. `disabled = true` hides an instance from default selection and new launches without deleting it; an explicit `instance/model` still works.

## Keys

Instance level: `base`, `inherit_models`, `inherit_models_matching`, `api_key`, `api_key_env`, `headers`, `credential_headers`, `surface`, `family`, `default_model`, `cheap_model`, `disabled`, `protocol`. Transport: `transport`, `base_url`, `host_rule`, `auth`, `auth_header`, `endpoint`, `stream_endpoint`, `models_endpoint`, `codex_client_version`, `count_tokens_endpoint`, `vars`, `vars_env`, `body`. Every capability key is accepted by its snake_case name at instance level or under `[providers.<name>.models."<id or glob>"]`, which also takes `alias_of`, `wire_id`, `family`, `protocol`, `surface`, `headers`, `disabled` and the transport keys. A top-level `[models."<glob>"]` table is accepted too.

`inherit_models_matching = ["<glob>"]` keeps only the matching inherited models; the entry's own rows stay.

Load rules, enforced with errors that name the instance and key:

- names are lowercase, no slash, unique; `base` must name a registry id;
  `alias_of` must name an existing non-alias row.
- an unknown key anywhere is a load error naming it — a leftover
  `thinking_levels` or `compat` from the old schema is never silently
  ignored.
- `protocol` must be registered; `surface` one of the four values; `auth` ∈
  `bearer | optional-bearer | header | none | gcp-adc | oauth-openai-codex |
  oauth-github-copilot`.
- `fields` keys must be in the resolved protocol's prunable set (a typo
  guard); `thinking_format`, `thinking_shape`, `thinking_display` (`""` or
  `summarized`), `max_tokens_field`, `cache_control`, `reasoning_field`,
  `reasoning_summary` (`none`, `auto`, or `detailed`), `host_rule`, and
  `image_detail` are validated against their vocabularies (`image_detail` is the wire detail an
  image part carries: both builders send the part's own detail, else the row's
  value — defaulting to `high` on the Responses side — and drop the field
  outright for `omit`; the Chat Completions builder additionally maps
  `original` to `high` and drops any value its wire does not accept, because
  that wire allows only `auto|low|high`); `reasoning_controls` entries must be
  `effort`/`budget_tokens`/`toggle`; `effort_values` entries must be
  non-empty, and `"off"` is rejected. `default_effort` must be one of the six
  tiers or `none` — the clamp passes an unrankable level straight through, so
  a typo that parsed would ride the request to the provider.
- `compaction_threshold` must be in `[4096, 2147483647]`, and `context_window`,
  `max_input_tokens`, and `max_output_tokens` must not exceed `2147483647`.
  When a resolved `compaction_threshold` is greater than or equal to the model's
  positive input ceiling (`min(context_window, max_input_tokens)`), resolution clears
  it and records a warning rather than failing configuration load.
- `$ENV`/`${ENV}`/`$$` expansion in `api_key`, `credential_headers`, and
  `vars` happens at resolve time, so one instance's missing variable never
  blocks another. An unset variable in `api_key` yields an empty
  `Credential` with a `Warnings: no credential (<NAME> unset)` entry, and the
  error is deferred to the first request. In `headers` an unset variable
  **drops the header**, and an empty string removes an inherited header of that name.
- credential inheritance **stops at the endpoint**: an instance whose literal
  `base_url` differs from its base's does not inherit the base's
  `APIKeyEnv`, so a gateway never receives a vendor key by accident.
- hub rewrites go through the registry's config writer, which writes exactly
  the entries it's given — a resolved credential is never persisted, only
  what the user authored.
- when both `auth = bearer` and a credential header are set, the header
  wins. The credential follows the header the instance's merged transport
  names — `credential_headers.Authorization` for the bearer schemes, the
  `auth_header` entry for header auth, case-insensitive — so a row that
  overrides `auth_header` moves the credential slot with it.

The current schema rejects `type`, `api_style`, `quirks`, `[instances.*]`, and
`compat`; `evener migrate` converts old files.

## Credential resolution order

1. the credential header the launch's transport names —
   `credential_headers.Authorization` for the bearer schemes, the
   `auth_header` entry for header auth, case-insensitive (it also
   suppresses a derived key)
2. the instance's own `api_key` (literal, variable reference, or command expression)
3. the credentials-store file entry under the instance name
4. environment: the instance's resolved `APIKeyEnv`, then `<NAME>_API_KEY`
   under the uppercase rule **only for instance names that are not registry
   ids** (so `[providers.anthropic] base_url = gateway` cannot pick up
   `ANTHROPIC_API_KEY` through the name layer — and, symmetrically, an
   instance named `togetherai` does not gain a `TOGETHERAI_API_KEY` fallback
   just because its name matches the registry id; see the built-in provider table in `references/providers.md`)
5. `oauth-openai-codex` and `oauth-github-copilot` ignore all of the above and
   use their own OAuth records: `auth/<instance>.json` and
   `auth/github-copilot/<instance>.json` respectively.
   `gcp-adc` consults only step 3 — a credential JSON stored under the
   instance name — and otherwise application-default credentials (the
   `GOOGLE_APPLICATION_CREDENTIALS` variable or the well-known file); it
   never reads `api_key_env` or a `<NAME>_API_KEY` variable. A store entry
   under a `gcp-adc` instance that is not a credential JSON Evener can use —
   invalid JSON, a type other than `service_account` / `authorized_user`
   (for example a stale API key, or an `external_account` configuration), or
   a JSON missing the fields its type needs to mint a token (`client_email`
   and `private_key`, or `client_id`, `client_secret` and `refresh_token`),
   or a service-account key whose `private_key` is not a PEM or
   PKCS#8/PKCS#1 RSA key, a `token_uri` other than Google's own
   (`https://oauth2.googleapis.com/token` or the legacy
   `https://accounts.google.com/o/oauth2/token`, where the refresh token or
   the signed assertion is sent), a top-level `installed`/`web` block (an
   OAuth client configuration, not a credential), or a value of the wrong
   type in any field Google's parser decodes, external-account fields
   included (for example a numeric `quota_project_id`) — is ignored with a
   warning naming the remedy, and resolution falls through to
   application-default credentials. The gate reads these fields the way
   Google's library does, matching key names case-insensitively.

An authored auth-slot header or `api_key` is terminal: if its reference is missing or expands empty, resolution reports no credential rather than falling through to a stored or environment key. A header occupying the auth slot wins before an `api_key` command is evaluated. `auth = "none"` does not fill an auth slot, although explicitly configured credential headers can still be sent.


## Endpoint changes and vendor keys

A custom instance with a literal `base_url` different from its base stops inheriting the base's `api_key_env`. Its own `api_key_env` still applies. Copying the base's resolved URL or curated default URL is not considered a different endpoint, even when an environment override exists. This rule limits inherited key variables; it does not erase an explicitly authored key, credential header, or instance-store entry. Inspect the destination and credential source before a live request.

## Command expressions

`api_key` and `credential_headers` accept `$NAME`, `${NAME:-default}` and `$(command)`; `$$` is a literal `$`. The command runs in the user's shell with no TTY, closed stdin and a 30-second timeout, and its trimmed output is the value. Results are cached until a minute before a JWT expiry, or five minutes. A failed command leaves the credential empty and reports its stderr. `headers` and `vars` refuse commands. A `$(...)` ends at the first unbalanced `)`, quotes included, so wrap a complex command in a script.

```toml
[providers.pass-store]
base = "openai"
api_key = '''$(pass show llm-gateway/token)'''
```

## Protocols

| Protocol | Endpoint | Models endpoint | Token counting |
| --- | --- | --- | --- |
| `openai-chat` | `/chat/completions` | `/models` | unsupported |
| `openai-responses` | `/responses` | `/models` | `/responses/input_tokens` on the `openai` instance |
| `anthropic` | `/messages` | `/models` | `/messages/count_tokens` |
| `google` | `/interactions` | `/models` | unsupported |

Base URLs include their version segment (`…/v1`), except DeepSeek's. **Surface** (`openai`, `anthropic`, `google`, `generic`) is separate from protocol: it picks the project instruction files, tool names and prompt sections. Set it when a gateway serves another vendor's models. To send Anthropic-style tool calls through OpenRouter:

```toml
[providers.orclaude]
base     = "openrouter"
protocol = "anthropic"
[providers.orclaude.models."minimax/*"]
surface  = "anthropic"
```
