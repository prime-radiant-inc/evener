# Provider and model reference

Use this reference to choose an instance, explain a model's resolved settings, or configure an endpoint. For your first credential, follow [Connecting a provider](connecting-a-provider.md). For launch-file scopes, use [Configuration](configuration.md).

## Inspect before changing a provider

Run on the execution host:

```sh
EVENER_OFFLINE=1 evener providers list
EVENER_OFFLINE=1 evener models inspect openai/gpt-5.6
```

The first command reports instances and credential sources. The second explains the endpoint, protocol, model facts, and provenance with secrets masked; it does not prove live access. Review custom URLs and errors before sharing output. `--check`, `probe`, and `models refresh` contact remote services, and `probe --write` changes configuration.

Read [reference syntax](#reference-syntax-and-model-lookup) for model names, [providers.toml](#providerstoml) for authoring, and [credential resolution](#credential-resolution-order) before routing through a gateway. The exact registry implementation lives in [llm/registry](../llm/registry).

## Concepts

Five nouns. Only the first is code.

| Noun | What it is | Where it lives |
|---|---|---|
| **Protocol** | A wire format: how to encode a request body, decode a stream, list models, count tokens. Exactly one Go package each. | `llm/providers/{chatcompletions,responses,anthropic,google}` |
| **Transport** | How to reach an endpoint: auth scheme, URL templates, constant headers and body fields. | `registry.Transport` |
| **Provider** | A named endpoint definition: id, display name, transport, default protocol, surface, family default, caps, models. | `registry.Provider` |
| **Model** | A row under a provider: id, family, limits, cost, modalities, reasoning facts, caps, surface, optional protocol/transport override. | `registry.Model` |
| **Surface** | The agent-facing vendor family a model was trained for: which project doc files to read, which tool names to offer, which prompt sections apply. One of `openai`, `anthropic`, `google`, `generic`. Never changes the wire shape — that's the protocol's job. | `registry.Model.Surface`, `registry.Provider.Surface` |

**Resolution** merges the layered `Provider` records and produces one
`Resolved` record per `instance/model` reference (`(*registry.Registry).Resolve`).
Everything downstream — the agent's `provider.Profile`, the request builder,
the CLI — reads `Resolved` and nothing else.

**Caps** is one flat struct shared by every protocol (`registry.Caps`).
Fields a protocol doesn't use are ignored. `Fields map[string]bool` is a
denylist ("send this optional wire field or not") for the handful of
transforms that can't be expressed any other way.

### Why keyed by provider name, not endpoint

Choose the provider record for the service's behavior, and use `base_url` for
its address. A proxy URL does not identify the provider behind it. For example,
a gateway instance with `base = "openai"` inherits OpenAI behavior even at a custom
URL; `fields` can disable unsupported optional fields. For an unlisted endpoint,
use `openai-compatible`, `anthropic-compatible`, or `google-compatible` for the
matching protocol's baseline capabilities and `generic` surface.

### Why Surface is separate from Protocol and Provider

Claude served by OpenRouter over the Chat Completions protocol still wants
`CLAUDE.md` and the Anthropic tool set; a Llama served by Azure wants
neither. Kimi and MiniMax route over the anthropic protocol because their
native tool-call format is Anthropic's, and they want the Anthropic tool set
for the same reason — the curated overlay pins `surface = "anthropic"` on
their rows because their models.dev `family` doesn't otherwise imply it (the
`kimi-for-coding` and `minimax` rows in the table below). To route Anthropic-style
tool calls through OpenRouter, define a user entry with
`base = "openrouter", protocol = "anthropic"` and a model glob pinning
`surface = "anthropic"` (the `orclaude` recipe in
["Upgrading from the old schema"](internals/llm-provider-config-and-launch.md#upgrading-from-the-old-schema)).
Surface is derived from the model row's family, with overlay pins where a
vendor wants a surface its family doesn't imply, so it survives any routing;
the provider's surface applies only where the row says nothing at all (no
family, or a model released this morning on an implicit provider).

## Request lifecycle

```mermaid
flowchart LR
  Ref[Instance/model reference] --> Resolve[Registry resolves layered facts]
  Resolve --> Profile[Agent profile selects tools and instructions]
  Profile --> Shape[Client shapes request]
  Shape --> Protocol[Protocol encodes request]
  Protocol --> Endpoint[Configured HTTP endpoint]
```

The registry supplies the instance, model facts, protocol, and surface. The profile uses those facts for agent behavior; the protocol owns the wire format. Changing a URL alone does not infer a different model family.

`resp.Provider` and error labels are stamped back to the instance name
centrally, in `llm.Client`, not by each protocol package.

### Responses function-call identity

The Responses adapter settles repeated records in the provider's final output
with the same explicit `call_id` into one tool call at its first position.
Later records can fill in an omitted item ID, tool name or arguments. The
decoded call retains the first supplied argument bytes. Warm and cold replay
follow the existing request and transcript encoding rules. Records with distinct
or absent call IDs remain separate even when they share an item ID. The
terminal's own text, refusal or finished call wins. When it supplies no answer,
recovery keeps streamed completions in order, including calls whose ID came from
an item ID, but not a call the terminal marks unfinished, and never for a
filtered response, whose answer was retracted. Two records that both carry a
call ID name the same call only when those match, so a shared item ID never
disowns a call the terminal left alone. Recovery keeps a phase the terminal
stated on an empty message and a search only it reported. Streamed reasoning
items settle their completion from their own item status or matching terminal
repeat, while terminal-only reasoning items without an item status inherit the
response-wide `incomplete` status. Live decoding and API-log
recomputation apply the same rule.

An explicit incomplete response settles the output, including an empty result.
If the adapter supplies no settled tool calls, streamed argument deltas remain partial.
Explicitly unfinished function items remain available as raw provider events.
An empty final output at `max_output_tokens` recovers the streamed text and
reasoning, while `content_filter` leaves the answer empty because the provider
retracted it.

Responses replay preserves assistant item order and groups same-phase text across omitted parts.

## Image recovery

If a model rejects image input, Evener keeps the original attachments in the
transcript. It never retries without an image you supplied in the current turn,
including one added through steering. Later turns omit older attachments only
for the provider and model that refused them. Switching to an image-capable
model makes the originals available again.

If only earlier turns contain images, as can happen after a restart, Evener
retries once without those images. An unsupported format, an image-count limit
or an unrelated bad request does not disable attachment replay. Tool-result
images have separate recovery.

The [Chat Completions adapter](../llm/providers/chatcompletions/image_recovery.go)
owns JPEG normalization recovery for browser, native, CLI and tool images using
that protocol. [S15](product/subsystems.md#capabilities-and-configuration) owns this
shared behavior, not a client-side resubmission loop. Ordinary accepted requests
are unchanged.

```mermaid
flowchart TD
  Original[Send original request] --> Rejected{HTTP 400 or 422 image normalization rejection}
  Rejected -->|No| Existing[Existing success or failure handling]
  Rejected -->|Yes| Repair[Build private sRGB PNG copy or safe ICC-only JPEG fallback]
  Repair -->|Changed| Retry[Retry same endpoint and model]
  Repair -->|Unchanged| Existing
  Retry -->|Accepted| Continue[Continue same turn]
  Retry -->|Managed image rejected again or expanded PNG gets 413| Final[Try distinct profile-free JPEG from original]
  Retry -->|Other failure| Existing
  Final -->|Changed and smaller when required| Last[One final same-model attempt]
  Final -->|No usable change| Existing
  Last -->|Accepted| Continue
  Last -->|Rejected| Existing
```

Both `Complete` and `Stream` repair only a definite HTTP rejection before a stream
is exposed. There are at most **two repair resends**, on the same endpoint and
model, and no identical-body resend. A started stream is never replayed. Each HTTP
exchange retains API-attempt accounting; cancellation stops new attempts and image
work, including expiration of the active attempt's configured request deadline.
An attempt timeout remains eligible for configured retries while the caller's
context is live; an expired caller deadline ends the retry chain.
If an expanded PNG gets HTTP 413 and there is no distinct smaller fallback,
the adapter returns the **original image rejection**, not that repair-only 413.
Existing configured model fallback can then run without forced history compaction.

The [portable repair helper](../llm/internal/imagerepair/icc.go) supports a bounded
**ICC v4 input/display RGB matrix/TRC subset with XYZ D50 PCS**, including supported
Display P3 and sRGB profiles. It accepts validated `curv` curves (identity, gamma or
monotone sampled tables) and `para` types 0–4. It does not select transforms by
profile name. Conversion uses relative colorimetry, without black-point
compensation or perceptual LUTs, and clips out-of-sRGB-gamut colors. Untagged RGB
JPEGs use conventional sRGB interpretation. Clean PNG output applies all eight EXIF
orientations and keeps visual dimensions, without resizing. No CGO, new dependency,
Python, ImageMagick or system color library is required at runtime.

Unsupported profiles, including ICC v2, LUT-based and non-RGB profiles, and
contradictory or malformed profiles can take the safe ICC-only fallback. This
removes only ICC APP2 segments, retaining compressed image data, EXIF and unrelated
metadata. It is **not color conversion**. The adapter places a fixed color-fidelity
caveat beside each unmanaged image and returns `image_color_unmanaged` in
`llm.Response.Warnings` on success. After successful model settlement the session
publishes that code with provider source through existing `events.WarningData`
diagnostics for all clients. These are live notices, not durable transcript warning
entries, and do not require user action.

Recovery limits are **32 MiB encoded JPEG**, **16 million decoded pixels per
image**, **1 MiB aggregate ICC per image**, and **64 MiB encoded PNG**, with an
aggregate **32 million decoded pixels per repair attempt**. Exhausting a decode
budget still permits safe metadata-only repair. These bounds limit repair, not
acceptance of the original request.

Repairs affect only disposable copies of final provider-bound messages, after
overlays and transport preparation. Original attachments, input/history, caller
objects, registry options, text, tools and image order remain intact. Subsequent
calls start from the original images again. MPF/multipicture and concatenated JPEGs
remain byte-for-byte unchanged in both paths. There is no image deletion, remote
URL fetching, new filesystem read or persistent repair cache. Other protocols,
remote image URLs and unsupported image formats keep their existing behavior.

### Vision model routing

When a tool result carries media that the active session model does not read natively, Evener can describe it through a vision side-channel. Configure the route at launch with `--vision-model` or at runtime with `thread/vision-model/set`:

- `""` (empty, default) — uses the active session model (skipped when the active session model already receives the tool-result media natively).
- `off`, `none`, or `disabled` (case-insensitive, slash-free) — disables the vision side-channel.
- `<model>` — bare model ID resolved against the active instance, following runtime model switches.
- `<provider>/<model>` — pins both instance and model.

Vision side-channel requests cap reasoning effort at `low` (clamped to the vision route's supported ladder, independent of the session's task reasoning effort).

### Chat Completions native tool-result images

On the `openai-chat` protocol, an uncatalogued model whose `input_modalities` are unknown skips the preemptive vision side-channel and tries delivering tool-result images natively once. If the provider rejects native image input, Evener latches that `(instance, model)` route as native-image-unsupported for the session and falls back to the vision side-channel (when enabled) rather than retrying native image delivery. Raster tool-result images that cannot be wire-encoded — including legacy rasters above 16 megapixels — are omitted from the outbound request copy with a short text note while the transcript keeps the original bytes intact.

## Document delivery (PDFs)

A `read_file` of a PDF never renders pages into pixels locally: the file's raw
bytes travel to the vision model as a base64 document part
(`agent/session_tools_vision.go`; `input_file`/`file` parts per protocol), and
**rendering the document is the provider's job**. Consequences:

- A provider or gateway that cannot render PDF documents fails the side-channel
  call; the session then steers the agent to "use OCR or inspect the source
  data". There is no renderer to install locally that changes this.
- On the `openai-chat` protocol the document part is a gateway extension; a
  backend that ignores it sees no image at all, and the model honestly reports
  an empty view.
- A PDF a **tool** returns reaches an Anthropic model natively: the request
  builder puts a `document` block inside `tool_result` content, and the
  describing side-channel is skipped for a row that declares pdf input
  (`llm.DeliversToolResultMedia`). The Responses, Google and chat tool-result
  shapes carry no document, so those routes keep the side-channel (#4465).
- When a task needs visual PDF reading on a provider without document support,
  rasterize the pages to JPEG before reading them — that is the supported path,
  not a workaround for a defect.

## Request timeouts

Each request carries an `llm.AdapterTimeout`. `AdapterTimeout.Request` is the
wall-clock ceiling for **one HTTP attempt**, not for the surrounding logical
provider call. It starts before the request is sent and applies to the whole
non-streaming response or to the complete streaming lifetime, including
response headers and body consumption, when explicitly configured positive.
There is no default total attempt ceiling. `StreamRead` defaults to ten minutes
of byte inactivity for streaming and non-streaming response bodies; incoming
bytes reset the timer even without a complete SSE line or event. The standard
transport's response-header timer uses the shortest positive `Request`,
`StreamRead`, or existing caller header timeout.

The retry loops own the logical call separately: a retry gets a fresh request
context and therefore a fresh `Request` ceiling. This keeps per-attempt
liveness independent from any rate-limit wall budget (including the rate-limit
retry policy when that policy is enabled). A caller cancellation is never
reclassified as an adapter timeout; the earliest caller deadline still wins.
Caller HTTP client and transport limits remain authoritative. An existing
header timeout that is shorter than or equal to the adapter bound remains
caller-owned rather than being classified as an adapter response-header timeout.

## Layers

Every layer is a set of `Provider` records in the same schema, applied in
this order:

| # | Layer | Source | Refreshable |
|---|---|---|---|
| 1 | **Upstream snapshot** | `llm/registry/data/models.dev.json.gz`, the raw models.dev catalog, converted at load | `make refresh-model-catalog` |
| 2 | **Upstream cache** | `<state-root>/catalog/models.dev.json` plus a sibling `models.dev.meta.json` (etag, fetched-at), same converter | background, every 24h |
| 3 | **Curated overlay** | `llm/registry/data/providers_overlay.toml`, hand-maintained | ships with the release |
| 4 | **User config** | `<config-root>/providers.toml`; `credentials.toml` is its sibling; OAuth records live at `auth/<instance>.json` for Codex and `auth/github-copilot/<instance>.json` for Copilot under the state root | by the user, the hub, or `evener providers add`/`probe --write` |
| live | **Live listing** | the instance's models endpoint | per process, cached |

Layer 2 replaces layer 1 wholesale when its fetched-at timestamp is newer
than the embedded snapshot's; the two are never merged. Layers 3 and 4
overlay field-wise, and later always wins regardless of level: a curated
provider glob beats an upstream row fact, and a user-layer instance-wide
`context_window` rewrites every row of that instance.

Model visibility and fact precedence are separate. A non-empty usable live
listing makes the visible ID set **live IDs + exact curated-overlay rows +
exact user-config rows**; snapshot/cache-only IDs disappear. If the endpoint
is unsupported, errors, times out, or returns no usable chat rows, the visible
set falls back to **snapshot/cache + curated overlay + user config**. The
rows of a models listing decode independently: a row whose shape the reader
cannot decode is dropped while its siblings load, so one alien row cannot
fail the refresh, and a body whose every row fails to decode counts as no
usable rows and takes the same fallback. The
original fetch error remains available to diagnostics while callers such as
the hub picker can still display the fallback. A successful response remains
a live endpoint and credential signal even when every row is unusable and the
visible IDs fall back. A caller-cancelled hub prefetch does not erase a
previously healthy live snapshot.

An authoritative live listing (the GitHub Copilot account roster) replaces the
visible set instead of adding to it: bundled, curated and user rows the roster
omits are not visible, and an empty roster lists nothing.

For facts on a visible ID, the live layer sits between the curated overlay and
the user config. It supplies `Tools`, `InputModalities`, `ContextWindow`,
`MaxOutputTokens`, `EffortValues`, `DefaultEffort`, `Cost`, `Reasoning`, plus
`ThinkingAlwaysOn` (only when OpenRouter's `reasoning.mandatory` is `true`)
and, from a gateway's per-model compat block, `ReasoningControls`,
`ThinkingFormat`, and `MaxTokensField`.
`InputModalities` comes from OpenRouter's `architecture.input_modalities`, or,
when that list carries no entry, from a gateway's `capabilities.vision` (an
advertised vision capability is `["text", "image"]`); the Codex backend states
the list itself. `Tools` comes from OpenRouter's `supported_parameters` or a
gateway's per-model `capabilities.tools` verdict; an explicit verdict wins
over the parameter-list inference in both directions. `Reasoning` and
`EffortValues` come from OpenRouter's `supported_parameters` /
`reasoning.supported_efforts`, the `supported_reasoning_levels` an
OpenAI-compatible listing row may publish in the Codex backend's spelling
(effort objects or plain strings, `ultra` — the client's delegation preset —
dropped) with its `default_reasoning_level` becoming the row's
`DefaultEffort`, a plain top-level `reasoning` boolean verdict, or a
gateway's own per-model facts: a `capabilities.reasoning` verdict, and the
`client_compat.pi.thinkingLevelMap` ladder (lunaroute's shape), where a
level mapped to a string is supported, a
null is not, and levels sharing a wire value are advertised once. The ladder
is ordered as the picker shows it, with an off level first when `off` maps to
`none`. A published map with no usable level is the gateway stating that the
model takes no effort control, so it clears any inherited ladder; a
`capabilities.reasoning: false` verdict states no ladder at all. A boolean
`reasoning` verdict is recorded in both directions too — `true` marks a
reasoning model, `false` a non-reasoning one that carries no ladder — and a
shape the reader cannot read states nothing. A usable
ladder is itself evidence the model tunes effort and raises a verdict inferred
from a provider-wide parameter list. A model whose listing carries no map at
all keeps whatever ladder its curated row supplies, and an uncatalogued one
resolves with none, so the request builder sends no effort name it cannot
vouch for.
The boolean verdict is a fact of the row itself: within the row it is the
last word, but the gateway's own per-model facts still apply after it, so an
explicit `capabilities.reasoning` verdict overrides it and a usable
`client_compat.pi.thinkingLevelMap` may raise it, the way either raises a
parameter-list inference.
`MaxOutputTokens` reads the row's `top_provider.max_completion_tokens`, the
top-level `max_completion_tokens` or `max_output_tokens`, a server's
`limits.max_output_tokens`, or the OpenAI listing's `max_output_tokens` /
`output_token_limit`.
A catalog cap at or above the window is junk and clears at resolution; a
live cap equal to the window is the endpoint's own statement and stays,
while a cap above the window clears from every layer.

The same per-model block states two wire-shaping facts, applied through the
live layer on every protocol though only the two OpenAI-shaped listings report
them: `thinkingFormat` becomes the row's `ThinkingFormat` dialect, and
`maxTokensField` its `MaxTokensField` spelling. A value outside the load-time
vocabulary is dropped rather than carried, because an unknown dialect writes no
reasoning control at all and an unknown output spelling reaches no field. An
explicit `capabilities.reasoning: false` wins over both.


The live layer overrides catalog and curated facts but **never a field the
user layer (layer 4) set**. Beyond the facts listed above it touches no other
cap. Live rows matching the non-chat pattern list (`embedding`, `whisper`,
`tts`, `dall-e`, `moderation`, `audio`, `transcribe`, `image`, `realtime`,
`davinci`, `babbage`, `sora`) are unusable for model selection and are
dropped.

## Instances

An **instance** is a named, usable provider. Instances come from two places:

- **Explicit** — every `[providers.X]` entry in `providers.toml`.
- **Implicit** — every curated `implicit = true` overlay row that is not
  shadowed by an explicit entry of the same name, is not `Hidden`, and whose
  credential resolves without network access.

The credential test depends on the transport's auth scheme, never on
inherited key variables from another scheme:

- `bearer` / `header` — a credentials-store entry for the id, or one of the
  provider's own `APIKeyEnv` variables set.
- `oauth-openai-codex` — the instance's OAuth record, and nothing else.
- `oauth-github-copilot` — the instance's GitHub Copilot record at
  `<state-root>/auth/github-copilot/<instance>.json`, and nothing else. A
  record that exists but cannot launch (corrupt, wrong scheme, refresh
  rejected, refresh expired) keeps the instance listed for inspection
  without making it an automatic default.
- `gcp-adc` — a credentials-store entry under the instance name (a credential
  JSON), `GOOGLE_APPLICATION_CREDENTIALS`, or the well-known ADC file (never
  a live metadata-server probe at load time).
- `none` / `optional-bearer` — only the base URL needs to resolve.

"Not `Hidden`" means the base URL template resolves, which means the cloud
providers need their location/region variables as well as their credential:
`google-vertex*` needs `GOOGLE_VERTEX_PROJECT` and `GOOGLE_VERTEX_LOCATION`;
`azure*` needs `AZURE_RESOURCE_NAME`; `amazon-bedrock` needs `AWS_REGION`.

Nothing else conjures an instance from the environment alone — `GITHUB_TOKEN`,
`HF_TOKEN`, or `DATABRICKS_TOKEN` in a shell must not produce a
`github-copilot`, `huggingface`, or `databricks` instance. `github-copilot`
exists only while its own record exists; no ambient GitHub token substitutes
for that record, and only a launchable record can become an automatic default.
A fresh install writes no starter `providers.toml`: the hub and CLI compute
the same implicit set from the environment and the credentials store, and the
file is created only on the first write (**Settings → Providers & credentials**, or `evener
providers add`); every write is dry-parsed first, so a config the registry
couldn't read back is refused rather than written.

### The default instance

`default` from `providers.toml` when set; else the first instance, explicit
or implicit, that has a `DefaultModel`, in this ranking: the curated
`default_order` below (an explicit entry sharing a curated implicit id keeps
that id's rank — a shadowing entry the hub or `probe --write` creates changes
fields, not rank), then every other explicit instance by sorted name.
`openai-codex` precedes `openai` in `default_order`, preserving "stored OAuth
beats API key."

A `default` naming neither an explicit instance nor a curated implicit id is
a load error. A `default` naming a curated implicit id whose credential
doesn't resolve here (or that's hidden for an unset variable) is a warning
that falls through to the ranking, so `evener models inspect` and a shell
without the key keep working. When no instance exists at all, resolving a
bare model id fails with:

```
no default instance: set `default` in providers.toml or export a provider key
```

When instances exist but none has a default model, the error names the
first ranked instance and lists every instance without one, for example:

```
azure has no default model; pass `azure/<model>` or set `default` (instances without one: azure, ollama)
```

### Resolving without a credential

Instance existence and resolvability are separate. `Resolve` succeeds for
any explicit instance, any implicit instance, or any curated implicit
provider id even with no credential configured — the record carries
`Warnings: no credential` (omitted for `none`/`optional-bearer` instances)
and an empty `Credential`. The "no credential for `<instance>`" error fires
only at the first request. This is what makes `evener models inspect
openai/gpt-5.6` work on a machine with no key set.

## The implicit provider list

`default_order` from the curated overlay, in order. This is also the ranking
`### The default instance` above uses.

| id | key var(s) | base-URL var (default) | notes |
|---|---|---|---|
| `anthropic` | `ANTHROPIC_API_KEY` | `ANTHROPIC_BASE_URL` (`https://api.anthropic.com/v1`) | surface `anthropic`, family `claude`; `default_model = claude-opus-5`, `cheap_model = claude-haiku-4-5` |
| `openai-codex` | none — OAuth only, `api_key_env = []` so a bare `OPENAI_API_KEY` never yields this instance | `OPENAI_CODEX_BASE_URL` (`https://chatgpt.com/backend-api/codex`) | see [The Codex transport](#the-codex-transport) below; `default_model = gpt-5.6`, `cheap_model = gpt-5.6-luna` |
| `github-copilot` | none — OAuth only, `api_key_env = []` so `GITHUB_TOKEN` and other ambient GitHub variables never yield this instance | `GITHUB_COPILOT_BASE_URL` (`https://api.githubcopilot.com`) | see [GitHub Copilot subscriptions](#github-copilot-subscriptions) below; ranks after `openai-codex` and before `openai`; `default_model = gpt-5.6-sol`, `cheap_model = claude-haiku-5.5` |
| `openai` | `OPENAI_API_KEY` | `OPENAI_BASE_URL` (`https://api.openai.com/v1`) | surface `openai`; `default_model = gpt-5.6`, `cheap_model = gpt-4.1-nano`; `strict_tools = true` (strict JSON-schema tool calls on the native Responses path). A tool is certified for strict mode only when **every** node of its schema can be verified: every object explicitly sets `additionalProperties: false` (an omission is implicitly open, and closing it would forbid every key the object never declared), every object's `required` names only keys it declares, and every node states a constraint at all — an empty schema, an array without `items`, and an open object with no declared properties all admit values the projection cannot bound, so all are refused; so is a typeless node whose only keywords annotate it (`description`, `title`) or bound one type (`minLength: 0`, `pattern: ""`), because such a node still accepts every value of every other type. Root-level `anyOf` falls back to non-strict per OpenAI's root-schema rule, while a property-level `anyOf` qualifies for strict mode when every branch is strict-expressible and the emitted schema satisfies the resolved route's requirements (on Codex Responses Lite, where every node requires an explicit `type`, unions that need a container or multi-type enclosing `type` fall back to `strict: false` with that enclosing type stated). A tool with a documented-optional argument is also sent non-strict, because strict mode would make that argument mandatory. So is a shape the projection cannot verify: a nullable `["object", "null"]` type list that is not already strict-valid, anything behind a `$ref` or `$defs`, a `properties` on a node the rewrite does not treat as an object — only a literal `type: "object"` is closed, and any other node's declared properties reach the provider unchecked — and a schema-valued `additionalProperties` whose nested object leaves one of its own properties optional, which strict enforcement still validates. Every refused tool keeps its advertised schema and is sent with `strict: false` on any route whose catalog states the capability (including `strict_tools = false`, because the native endpoint normalizes an omitted flag into strict enforcement), with one exception that changes no accepted value: a typeless node whose closed value set (`enum` or `const`) or union (`anyOf`/`oneOf`) implies a guaranteed type gets that type stated, because the provider requires an explicit type on every node even when strict enforcement is off, and one typeless node rejects the whole request |
| `google` | `GEMINI_API_KEY`, then `GOOGLE_API_KEY` | `GOOGLE_BASE_URL` (`https://generativelanguage.googleapis.com/v1beta`) | surface `google`; Interactions API (`POST /interactions`); `default_model = gemini-3.8-flash`, `cheap_model = gemini-3.5-flash-lite`, `web_search = false` by default |
| `groq` | `GROQ_API_KEY` | `GROQ_BASE_URL` (`https://api.groq.com/openai/v1`) | `default_model = openai/gpt-oss-120b`, `cheap_model = llama-3.1-8b-instant` |
| `zai` | `ZHIPU_API_KEY` | `ZAI_BASE_URL` (`https://api.z.ai/api/paas/v4`) | `thinking_format = zai`; `default_model = glm-5.3`, `cheap_model = glm-4.7-flash` |
| `deepseek` | `DEEPSEEK_API_KEY` | `DEEPSEEK_BASE_URL` (`https://api.deepseek.com` — no version segment, a documented exception) | `thinking_format = deepseek`; `default_model = deepseek-v4-pro`, `cheap_model = deepseek-v4-flash` |
| `openrouter` | `OPENROUTER_API_KEY` | `OPENROUTER_BASE_URL` (`https://openrouter.ai/api/v1`) | `thinking_format = openrouter`; `default_model = anthropic/claude-opus-5`, `cheap_model = google/gemini-2.5-flash-lite` |
| `xai` | `XAI_API_KEY` | `XAI_BASE_URL` (`https://api.x.ai/v1`) | `default_model = grok-4.6`, `cheap_model = grok-4.3` |
| `mistral` | `MISTRAL_API_KEY` | `MISTRAL_BASE_URL` (`https://api.mistral.ai/v1`) | `default_model = mistral-medium-latest`, `cheap_model = ministral-3b-latest` |
| `cerebras` | `CEREBRAS_API_KEY` | `CEREBRAS_BASE_URL` (`https://api.cerebras.ai/v1`) | `default_model = gpt-oss-120b`, `cheap_model = gpt-oss-120b` |
| `togetherai` | `TOGETHER_API_KEY` — **not** `TOGETHERAI_API_KEY`; the instance id and the key variable don't match | `TOGETHERAI_BASE_URL` (`https://api.together.ai/v1`) | registry id is `togetherai` (no dash), not `together`; `default_model = moonshotai/Kimi-K3`, `cheap_model = openai/gpt-oss-20b` |
| `moonshotai` | `MOONSHOT_API_KEY` | `MOONSHOTAI_BASE_URL` (`https://api.moonshot.ai/v1`) | `default_model = kimi-k3`, `cheap_model = kimi-k2.6` |
| `kimi-for-coding` | `KIMI_API_KEY` (meaning changed at the flag day — see ["Upgrading from the old schema"](internals/llm-provider-config-and-launch.md#upgrading-from-the-old-schema)) | `KIMI_FOR_CODING_BASE_URL` (`https://api.kimi.com/coding/v1`) | anthropic protocol, surface `anthropic`; sends `Headers["User-Agent"] = "claude-cli/2.1.177 (external, cli)"` (Kimi's coding-plan endpoint 403s any other User-Agent); `default_model = k3`, `cheap_model = kimi-for-coding` |
| `minimax` | `MINIMAX_API_KEY` | `MINIMAX_BASE_URL` (`https://api.minimax.io/anthropic/v1`) | anthropic protocol, surface `anthropic`; `default_model = MiniMax-M3`, `cheap_model = MiniMax-M3.1-Flash` |
| `zai-coding-plan` | `ZHIPU_API_KEY` (the same key as `zai`) | `ZAI_CODING_PLAN_BASE_URL` (`https://api.z.ai/api/coding/paas/v4`) | `thinking_format = zai`; `default_model = glm-5.3`, `cheap_model = glm-5.3-flash` |
| `google-vertex-anthropic` | none — `gcp-adc`, or a credential JSON stored under the instance name (see below) | n/a — host derived from `GOOGLE_VERTEX_LOCATION` | also needs `GOOGLE_VERTEX_PROJECT` to exist at all; surface `anthropic`, family `claude`; `default_model = claude-opus-5`, `cheap_model = claude-haiku-4-5@20251001` |
| `google-vertex` | none — `gcp-adc`, or a credential JSON stored under the instance name (see below) | n/a — same host derivation | also needs `GOOGLE_VERTEX_PROJECT`; surface `google`; Vertex Interactions API (`POST .../interactions`, Gemini 3.1+/4); `default_model = gemini-3.8-flash`, `cheap_model = gemini-3.5-flash-lite`, `web_search = false` by default |
| `amazon-bedrock` | `AWS_BEARER_TOKEN_BEDROCK` | n/a — host built from `AWS_REGION` | surface `anthropic`, family `claude`; `default_model = anthropic.claude-opus-5`, `cheap_model = anthropic.claude-haiku-4-5` (unprefixed — see [Cloud transports](#cloud-transports-azure-bedrock-vertex) below) |
| `azure` | `AZURE_API_KEY` | n/a — needs `AZURE_RESOURCE_NAME` | no curated `default_model` (deployment names are per-tenant) — a bare `azure` reference can't resolve without one, and a real deployment needs its own `providers.toml` row (`alias_of`; see [Cloud transports](#cloud-transports-azure-bedrock-vertex) below). With just the key and resource name set, `azure` still exists as an instance, addressable as `azure/<deployment>` |
| `ollama` | none required; `auth = optional-bearer`, `OLLAMA_API_KEY` optional | `OLLAMA_HOST` (default `localhost`, normalized by the `ollama-host` rule) or `OLLAMA_BASE_URL` (wins when set) | no curated `default_model` — see [`ollama.md`](ollama.md) for the "never the default" rule; no curated window: a live-only model with no listed window budgets against the assumed window (see [`ollama.md`](ollama.md#context-length)) |

Three protocol-only implicit providers are also defined with `implicit = true` (outside `default_order` and with no curated `default_model`). Each uses `auth = "optional-bearer"`, `surface = "generic"`, and activates automatically whenever its required base-URL variable is set:

| id | protocol | optional key var | required base-URL var |
|---|---|---|---|
| `openai-compatible` | `openai-chat` | `OPENAI_COMPATIBLE_API_KEY` | `OPENAI_COMPATIBLE_BASE_URL` |
| `anthropic-compatible` | `anthropic` | `ANTHROPIC_COMPATIBLE_API_KEY` | `ANTHROPIC_COMPATIBLE_BASE_URL` |
| `google-compatible` | `google` | `GOOGLE_COMPATIBLE_API_KEY` | `GOOGLE_COMPATIBLE_BASE_URL` |

A handful of other overlay-defined providers exist but are **not** implicit —
they're usable only through an explicit `providers.toml` entry with
`base = "<id>"`: `azure-cognitive-services` (the Azure AI Services host
form), `moonshotai-cn`, `zhipuai`, `zhipuai-coding-plan`, `minimax-cn`,
`minimax-coding-plan`, `minimax-cn-coding-plan`. They carry the same
protocol/caps corrections as their implicit siblings, and several of them —
`zhipuai`, `moonshotai-cn`, `minimax-cn` — do
resolve a base URL and a credential straight from models.dev with no
curated pin at all. What none of the seven carries is a curated
`default_model`, so none of them is ever the automatic default.

## Reference syntax and model lookup

A reference is `instance/model`, split on the **first** slash — the model
half may itself contain slashes (`groq/openai/gpt-oss-120b`,
`openrouter/anthropic/claude-opus-5`). A bare model id with no slash
resolves against the default instance. There's no suffix parsing:
`claude-sonnet-4-5[1m]` is an ordinary alias row in the curated overlay, not
parsed suffix magic. Dated rows use their catalog spelling
(`vertex/claude-sonnet-4-5@20250929`). Id comparison is case-sensitive.

Within the merged provider record, in this order — the first hit wins:

1. exact id in the instance's own `models`
2. exact id in the provider's merged `models`
3. cloud region prefix stripped (`us.`, `eu.`, `apac.`, `au.`, `jp.`, `global.`)
4. dated family suffix removed (`-YYYYMMDD`, `-YYYYMMDD-v<N>`, `-YYYYMMDD-v<N>:<M>`, `@YYYYMMDD`)
5. live listing (provider-level caps only)
6. unknown — synthesized (below)

No substring or longest-prefix matching anywhere.

### Unknown models

A model id matching nothing is still resolvable: it's synthesized from
provider-level caps, matching glob rows, and the provider's surface and
family. `Warnings` carries `model not in catalog`; the wire id is the
reference verbatim. The synthesized row inherits any context window from
provider-level capabilities or matching glob rows. Only when the resolved row
has no window does the agent budget compaction against an assumed 128K window
and warn once to declare `context_window`. A live listing or user row can supply
a model-specific window. Catalog and declared windows remain authoritative. The anthropic
protocol's required `max_tokens` falls back to 32000.
This is how a model released this morning works before the cache refreshes.
**Exception:** the `oauth-openai-codex` transport enforces a model
allowlist — an unknown id there is a resolve error, not a synthesized row.

## Reasoning and thinking dialects

`Reasoning = false` empties `ReasoningControls`/`EffortValues`, sends no
reasoning field on any protocol, and drops replayed thinking from history.
Otherwise `ReasoningControls` says what the model accepts, `ThinkingShape`
says how the anthropic and google protocols spell it, and `ThinkingFormat`
says how the openai-chat protocol spells it.
A row is *effort-capable* when `effort` is
in its `ReasoningControls` — every row gets this unless it explicitly lists
controls without `effort` (a toggle-only or budget-only row).

**openai-chat.** Effort-capability controls which reasoning fields are sent:

| `thinking_format` | when an effort is set | with `ThinkingAlwaysOn` and no effort |
|---|---|---|
| `openai` (default) | `reasoning_effort: <wire>` when the ladder vouches for the level, else nothing | `reasoning_effort: medium` clamped to `EffortValues` when the ladder lists a level, else nothing |
| `openrouter` | `reasoning: {effort: <wire>}` — the vouch-gate exception below, except on a row whose gateway states the no-effort verdict, which gets `{enabled: true}` | `reasoning: {enabled: true}` |
| `zai` | always `thinking: {type: enabled, clear_thinking: false}`; plus `reasoning_effort: <wire>` when the ladder vouches | `thinking: {type: enabled, clear_thinking: false}` |
| `deepseek` | always `thinking: {type: enabled}`; plus `reasoning_effort: <wire>` when the ladder vouches | `thinking: {type: enabled}` |
| `together` | always `reasoning: {enabled: true}`; plus `reasoning_effort: <wire>` when the ladder vouches | `reasoning: {enabled: true}` |
| `qwen` | `enable_thinking: true` | `enable_thinking: true` |
| `qwen-chat-template` | `chat_template_kwargs: {enable_thinking: true, preserve_thinking: true}` | same |
| `chat-template` | `chat_template_kwargs: <ChatTemplateKwargs>` (omitted when empty) | same |
| `string-thinking` | `thinking: <wire>` when the ladder vouches, else nothing | `thinking: "medium"` when the ladder lists a level, else nothing |

An explicit `none` is the user turning thinking off. The `openai` (and
default) dialect sends `reasoning_effort: none`, `openrouter` sends
`reasoning: {effort: none}`, and the Responses builder sends
`reasoning: {effort: none}` — each only where the model's `effort_values`
lists the off level (gpt-5.1 and later). Every other dialect and the
anthropic and google protocols have no value that says off, so they omit the
control. An off never falls through to the `ThinkingAlwaysOn` column: those
shapes switch thinking on, which would invert what the user asked for.

**The vouch gate.** A field that spells the level is written only when the
row's `effort_values` ladder lists a rankable level (`llm.VouchedEffort`); a
level the ladder cannot vouch for is omitted, not sent, so an uncatalogued
model cannot 400 a provider that rejects it. Two exemptions keep working:
`openrouter` passes the requested effort through unconditionally because
OpenRouter normalizes the level itself and its model listing often omits
supported efforts; and rows that map the effort to a numeric budget (Anthropic
`budget_tokens`/`budget+effort`) still consume the
effort even with an empty ladder, because the row declares that control. On
the Responses protocol the encrypted-reasoning `include` and a configured
summary survive an unvouched effort: no level is sent, but replay stays intact.

**Responses history.** The transcript preserves the order, type, and exact text
of reasoning `content` and `summary` parts, including blanks with usable output.
A finished item replays as plaintext by default when it carries those native
typed parts, and is dropped when the row declares `reasoning: false`. An item
the provider cut off is marked `ResponsesIncomplete` and never rides back. Across
a fallback to another instance, a completed foreign turn keeps that plaintext
while its reasoning item `id` and opaque `encrypted_content` blob stay with the
instance that issued them.

Responses Lite rejects nonempty reasoning `content` on input. The encoder
omits that field and keeps the item's typed summary or encrypted payload.
If neither remains, it skips the item. The local token estimate counts only
the parts sent. The transcript keeps the original parts for targets that
accept them.

**The no-effort verdict.** A gateway can state per model that it accepts no
effort parameter at all (`supportsReasoningEffort: false` in its
`client_compat` block). That is narrower than "the model does not reason", and
narrower than the catalog's toggle-only rows, whose provider translates a level
into a budget. The verdict records `Caps.EffortParameterUnsupported` and
derivation clears the ladder, so `EffortCapable` answers false and no dialect
spells a level. Everything else about thinking survives: an effort-only Claude
row keeps its `adaptive` shape, a budget row keeps `budget_tokens` and its
derived shape, Google's Interactions `generation_config` keeps `thinking_summaries`, and the
Responses builder keeps its summary and encrypted-reasoning `include`. The
value travels through the live layer, alias seeding, and `Provider` views like
the other compat facts, and a gateway stating `true` clears a rejection an
alias target or a curated row supplied.

**anthropic.** `ThinkingShape` picks one of three bodies: `adaptive` →
`thinking: {type: adaptive}` plus `display`, sent whenever `ThinkingAlwaysOn`
or an effort is set, plus `output_config.effort` only when the caller set one
and the ladder vouches for it; `budget` → `thinking: {type: enabled,
budget_tokens}`, only when an effort is set; `budget+effort` (Opus 4.5, Kimi
K3) → both. An unset shape sends no thinking object at all.

**google.** On the Interactions API (`POST /interactions`), reasoning uses
`generation_config.thinking_level` (`minimal`, `low`, `medium`, `high`, `xhigh`)
and `generation_config.thinking_summaries` (`"auto"` or `"none"`). The registry
derives `ThinkingShape = "level"` only when `effort` is vouched by non-alias
catalog/layer evidence (or curated in `providers_overlay.toml`, including
Gemini 2.5 rows on the Gemini Developer API). A model row may also set
`thinking_shape = "level"` directly; any unrecognized shape (such as `"budget"`)
omits `thinking_level` while still sending `thinking_summaries`. Setting an
explicit off effort (`none`) omits `thinking_level` and sends
`thinking_summaries = "none"`. Clearing `fields."generation_config.thinking_level"`
or `fields."generation_config.thinking_summaries"` on a row prunes the
corresponding field; clearing both disables Interactions thinking controls.

**Replay.** Chat replays its full-history display reasoning by default. A
`reasoning = false` row sends none; `thinking_as_text` merges it into content.
Scalar replay writes back to whichever field the reasoning arrived
on — `reasoning_content`, `reasoning`, or `reasoning_text` as a plain string
field, or `reasoning_details` as OpenRouter's array form. The value comes from
models.dev's `interleaved.field` when the catalog states one, else the field
the text actually arrived on, else `reasoning_content`.

When a Chat response, streaming or not, includes scalar and structured reasoning,
the adapter keeps its scalar text and wire field for scalar replay. A catalog
field override still selects the replay field. The assembled text is used for
display, array replay and thinking-as-text. The local token estimate counts
the text selected for replay.

The local estimate charges populated signed text through its detail and adds
assembled text when replay includes it as ordinary content or in the array.

What changed structurally: `thinking_format` is now a `Caps` field set in
`providers.toml`/the curated overlay (a provider- or model-level TOML key),
not a `[instances.X.compat]` table entry. There's no separate `thinking_levels`
per-model map anymore — a wire-spelled `effort_values` ladder on a model row
drives the clamp-and-vouch behavior: a below-range request raises to the
lowest supported value, the top tier resolves to the model's own spelling, and
a level the ladder does not list sends no effort name at all.

## `providers.toml`

The hub observes external edits on its five-second notice interval. A valid
repair is adopted automatically and updates open provider settings and launch
forms. While an edit cannot load, the hub retains its active configuration,
shows the specific load error, and refuses instance writes to preserve the
edited bytes. New launches, model lists and credential checks use a private
copy of the last successfully loaded user file until the source is repaired;
new children then return to the source file. Credential-store selection keeps
project overrides: a nonempty override selects that store, while an empty or
whitespace override selects the original provider file's sibling store.
Copies are kept beside the source
so they retain its directory visibility, and are removed after the owning child
or probe exits. Creating a copy needs a writable config directory; if the hub
exits before its detached child, the copy can remain. An invalid file at startup uses implicit instances until repaired. A launch
before the next notice tick can still encounter the edited source before the
hub observes its invalidity.

When `providers.toml` parses cleanly as schema 2 but an individual
`[providers.<name>]` stanza fails load or validation (for example, an unknown
`base` ID, missing protocol or base URL, invalid field key, or invalid user
alias), `registry.Load` isolates only that provider instead of failing the
whole file. Healthy providers stay usable and editable, registry warnings
report the broken entry, a `default` naming it falls back automatically,
matching OAuth records are preserved, and direct lookups or launches targeting
the broken name return its `ProviderLoadError` (shadowing any curated implicit
provider of the same name). `evener/instance/list` also returns isolated
broken entries with `hidden: true` and `loadError`, so web and native Settings
can show the specific load error, change `base` (via `evener/instance/edit`),
or remove the broken stanza and its credentials (via `evener/instance/remove`)
without hand-editing `providers.toml`. Hub Settings writes still validate the
targeted provider after reload and roll back any edit that would break it.
File-level TOML syntax errors, unknown schema keys, and pre-registry schemas
remain whole-file load errors.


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
credential_headers = { "Authorization" = "Bearer $PORTKEY_KEY" }   # required: a gateway never inherits OpenAI's key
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

`[providers.work]` above is also the pattern for a gateway that needs
per-model overrides (a custom `compaction_threshold`/`context_window`/`effort_values`/
`default_effort`/`thinking_format` on one model ID). In the web UI, `Settings -> Providers & credentials`
exposes these per-model overrides and custom model creation inside each connection's `InstanceSheet` (`Models -> Configure`).

Key mapping: `base`, `inherit_models`, `inherit_models_matching`, `api_key`,
`api_key_env`, `headers`, `credential_headers`, `surface`, `family`,
`default_model`, `cheap_model`, `disabled` →
`Provider`; `transport`, `base_url`, `host_rule`, `auth`, `auth_header`,
`endpoint`, `stream_endpoint`, `models_endpoint`, `codex_client_version`, `count_tokens_endpoint`,
`vars`, `vars_env`, `body` → `Provider.Transport`; `protocol` →
`Provider.Protocol`; every `Caps` field by its snake_case name at the
instance level → `Provider.Caps`, or inside
`[providers.X.models."<id or glob>"]` → `Model.Caps` (plus `alias_of`,
`wire_id`, `family`, `protocol`, `surface`, `headers`, `disabled`, and the transport keys
there too). A top-level `[models."<glob>"]` table is accepted in both the
curated overlay and `providers.toml`.

`inherit_models_matching = ["<glob>", …]` keeps only the inherited rows
whose id matches a glob (`*` as in `[providers.X.models."<glob>"]`); the
provider's own rows are always kept (for example, narrowing an inherited catalog
to `gemini-*` rows).

Auxiliary calls (session naming, summarization) resolve an explicitly
configured route first, then the instance's `cheap_model`, and otherwise run
on the active instance and model.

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
`compat`. For replacements and changes to missing-variable handling, see
["Upgrading from the old schema"](internals/llm-provider-config-and-launch.md#upgrading-from-the-old-schema).

### Credential resolution order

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
   just because its name matches the registry id; see the table above)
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

### Endpoint inheritance safeguard

A custom instance with a literal `base_url` different from its base stops inheriting the base's `api_key_env`. Its own `api_key_env` still applies. Copying the base's resolved URL or curated default URL is not considered a different endpoint, even when an environment override exists. This rule limits inherited key variables; it does not erase an explicitly authored key, credential header, or instance-store entry. Inspect the destination and credential source before a live request.

Source: [`effectiveAPIKeyEnv`](../llm/registry/instances.go).

## Cloud transports: Azure, Bedrock, Vertex

These presets use SSE streaming and do not require request signing.

**Azure.** `base_url = https://{AZURE_RESOURCE_NAME}.openai.azure.com/openai/v1`;
`auth = header`, `auth_header = api-key` (Entra bearer tokens work through
`auth = bearer` with the token in `api_key`); no `api-version` parameter on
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
bearer-auth preset. Token counting is estimate-only — exact counting is
tracked as
[issue #565](https://github.com/prime-radiant-inc/evener/issues/565).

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

**Google / Vertex Interactions API, storage, IAM, and residency.** Both `google`
and `google-vertex` speak Google's Interactions API (`POST /interactions` and
`POST .../projects/{project}/locations/{location}/interactions`).

- **Storage (`store = false` default) and retention windows:** Evener sends
  `"store": false` by default on unanchored `/interactions` requests so
  conversations stay stateless and are not retained as stored Interactions
  state. Direct `llm.Client` callers that opt into `store = true` (or
  `previous_interaction_id` chaining) are subject to distinct upstream retention
  windows:
  - **Gemini Developer API (`google`):** 55-day Paid Tier default (customizable
    to 7, 14, 28, or 55 days), 1-day Free Tier default, plus separate
    abuse-monitoring rules.
  - **Vertex AI (`google-vertex`):** 7-day interaction retention.
  - **Custom `google-compatible` gateways:** must serve
    `POST {BASE_URL}/interactions`. If a gateway rejects the `"store"` field,
    set `"store" = false` under `[providers.<name>.fields]` to omit `"store"`
    and delegate retention to that gateway's own policy.
- **Grounding with Google Search (`web_search = false` default):** Both `google`
  and `google-vertex` default `web_search = false`. Built-in `Session` never
  enables Google Grounding (nor does `cmd/llmcall --web-search`, which rejects
  `ProtocolGoogle` targets before HTTP). Direct `llm.Client` callers may opt in
  via `web_search = true` in `providers.toml`, subject to Google's Search
  Suggestions display, storage (`store = true` with
  `generation_config.tool_choice = "validated"` when combined with function
  tools), and non-replay obligations under Gemini Developer API or Vertex AI
  Service Specific Terms.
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

## The Codex transport

`openai-codex` — `base = "openai"`, OAuth-only credential — is the one
transport with behavior beyond authentication:

- the OAuth record is per instance, at `auth/<instance>.json` under the state
  root, so `openai-codex` reads `auth/openai-codex.json`.
- `evener openai login`, `status`, and `logout` all default `--instance` to
  `openai-codex`.
- a stray record — `auth/<name>.json` where `<name>` isn't on the Codex
  transport (or doesn't exist as an instance) — produces a one-line startup
  notice naming the file, remedied with `evener openai logout --instance
  <name>` after confirming that the record is no longer needed.
- `openai/…` still means the platform API unless the user explicitly writes
  `[providers.openai] base = "openai-codex"`.
- model discovery sends the required `client_version` query parameter, defaulting
  to `0.888.0`. A Codex provider can override it with
  `codex_client_version = "<version>"`; providers with `base = "openai-codex"`
  inherit the default. In the provider editor, **Codex client version** in the
  connection settings edits the authored override. Leaving it blank restores the
  default. This setting changes model discovery only, not completion requests.
- the backend enforces a model allowlist: an unknown id is a resolve error,
  not a synthesized row (the exception in [Unknown models](#unknown-models)
  above). Launch and resume resolve the reference again after applying the
  instance's live listing when the bundled rows reject it, so a model the
  backend serves but the catalog lags — including a restarted session's
  persisted model — starts instead of failing the roster check. The hub's
  launch check reads the same live listing for an ordinary instance and leaves
  a command-credentialed instance's unlisted Codex id to the child, whose
  credential alone may be minted; its resume credential gate likewise leaves
  the model verdict to the child. An id the live listing does not name either
  is still a resolve error.

The curated catalog includes `openai-codex/gpt-6-astra` (`default_effort = "low"`, `max_output_tokens = 128000`), `openai-codex/gpt-6-luna` (`default_effort = "medium"`), `openai-codex/gpt-6.1-sol` (`default_effort = "low"`), and `openai-codex/gpt-6.1-sol-1m` (`alias_of = "gpt-6.1-sol"`, `wire_id = "gpt-6.1-sol"`, `context_window = 872000`), including on named instances with `base = "openai-codex"`; discovery is not required to select them. The `gpt-6*` glob sets a default subscription context of 272,000 tokens (overridden to 872,000 on `gpt-6.1-sol-1m`). Live discovery can override that value and the default reasoning effort; the public API's larger context window is not the subscription default.

The `gpt-6*` rows use Responses Lite: the routing header is set, tools and instructions are sent as developer input items, and `reasoning.context = "all_turns"` preserves reasoning across tool turns. Images use `detail = "original"`. `parallel_tool_calls` is false on this route. These settings follow the [Codex request builder](https://github.com/openai/codex/blob/459a79eb85400af759e9220c7bafb4429ae07516/codex-rs/core/src/client.rs#L907).

The selectable reasoning efforts are `low`, `medium`, `high`, `xhigh`, and `max`; reasoning cannot be disabled. Codex discovery also advertises `ultra`, but Evener omits it: it is a [Codex delegation preset](https://github.com/openai/codex/blob/459a79eb85400af759e9220c7bafb4429ae07516/codex-rs/core/src/client.rs#L186), not an API effort. These rows do not change the instance's default or cheap model.

## GitHub Copilot subscriptions

`github-copilot` is a curated implicit instance for a GitHub Copilot
subscription. It reads one OAuth record and nothing else: `api_key_env` is
empty, so `GITHUB_TOKEN`, `GH_TOKEN`, `COPILOT_GITHUB_TOKEN`, or a personal
access token never authenticates it. A missing record hides the instance; an
existing record that cannot launch (corrupt, wrong scheme, refresh rejected,
refresh expired) stays listed in Settings without becoming an automatic
default. An explicit `default = "github-copilot"` stays authoritative and
reports the sign-in warning. The instance ranks after `openai-codex` and
before `openai`.

### Tool schemas on Gemini models

Copilot serves its Gemini models over Chat Completions. That request validator
rejects a tool schema carrying `anyOf` at the root or under a property with
`invalid request body`; it accepts `oneOf` in both positions and accepts `anyOf`
under `not`. The overlay row `[providers."github-copilot".models."gemini-*"]`
sets `tool_schema_anyof_as_one_of`, so the Chat Completions builder sends each
`anyOf` outside a `not` subschema as a `oneOf`. A node that already carries a
`oneOf` keeps it: the converted list becomes the node's `oneOf` and the original
moves into an `allOf`, preserving both "exactly one" constraints. The caller's
schema is never mutated; the emitted copy is what the request carries and what
the local tool-schema estimate prices.

### Sign-in and records

Sign in on the execution host. Login is device-only and needs no client
secret:

```sh
evener github-copilot login
evener github-copilot status
evener github-copilot logout
```

Each command accepts `--state-dir` to override the state root and `--instance`
to name an instance other than `github-copilot`. `--dir` is accepted as a
working-directory hint; it does not change the state root. `login` prints the
verification URL and user code, then exits when GitHub authorizes it. `status`
is local and makes no network request. `logout` deletes the local record,
including a corrupt one; it does not revoke the authorization remotely.

One record per instance lives at
`<state-root>/auth/github-copilot/<instance>.json`, written with mode 0600
under the `oauth-github-copilot` scheme. That namespace is separate from the
Codex records at `auth/<instance>.json`: a Copilot record cannot authenticate
Codex and a Codex record cannot authenticate Copilot. A custom Copilot
instance needs its own login and its own record.

The record holds the GitHub access token plus the short-lived Copilot session
token. Evener renews the session token five minutes before it expires. When
GitHub returns an expiring access token, Evener refreshes that five minutes
early too and keeps the rotated pair. Login, refresh, rejection handling, and
logout take a per-record inter-process lock; a refresh re-reads the record and
saves only while the generation it read is still current. Two processes
therefore redeem a rotating token once, and a stale writer cannot overwrite a
newer login or resurrect a logged-out record. A request that fails
authentication retries once, and only when the stored record generation
changed under it; a stream already exposed is never replayed.

Sign-in requests `read:user` for a github.com account and nothing broader.
The CLI and the hub read and write the same record, so either one's sign-in
serves the other. A running hub adopts an external login, logout, or account
switch on its notice sweep, reloads the registry, drops only that instance's
live model rows, and emits one `evener/auth/updated` notice, all without a
restart; a token renewal under the same account is quiet. Renaming or removing
a custom Copilot instance moves or deletes its record.

### Account model discovery

The account's live roster is authoritative for this instance. Evener reads
each row's `supported_endpoints`, `model_picker_enabled`, policy state,
family, limits, and tool/reasoning/vision capabilities. Rows the account hides
from its picker or disables by policy are dropped before listing. Each
remaining row selects one protocol: an advertised `/v1/messages` on a
Claude-family row uses the `anthropic` protocol at `/v1/messages` with count
tokens unsupported, otherwise `/responses` uses `openai-responses`, otherwise
`/chat/completions` uses `openai-chat`. A row with no endpoint metadata keeps
the Chat Completions default; a row whose endpoints Evener cannot speak is
dropped. A user-authored protocol or transport override on the row still
wins.

An authoritative roster replaces the bundled catalog: a model the roster
omits is not offered and a session refuses to start on it, and an empty,
all-unsupported, or all-disabled roster lists no models. A successful model
list proves that listing request only. It does not prove generation access,
quota, billing state, or that every request to a listed model succeeds.

Images are enabled only for the exact model `claude-haiku-5.5`, and only when
the account advertises vision for it. Every other row is text-only even when
the account advertises vision; `claude-haiku-5.5` is the image path proven
live for this provider.

Copilot rows carry no monetary `Cost`, whether from the bundled catalog or
the account roster. Evener therefore shows no dollar price or dollar-cost
estimate for subscription usage; an absent price is not a zero price. Plan
and quota are separate facts, and a model's presence in the roster does not
promise every generation or unlimited quota.

The Responses route always sends full conversation history. Evener clears
`store`, `previous_response_id`, and `conversation` on a Copilot row, so a
public OpenAI continuation anchor never reaches the subscription endpoint.

### Compatibility boundary

Evener speaks the Copilot HTTP API directly. It uses the public Copilot OAuth
client identity that the Pi coding agent uses, with the VS Code-compatible
editor and integration headers that identity needs. This is a temporary
compatibility path, not a GitHub partnership or approval. Evener uses no
Copilot SDK or CLI, and the raw inference contract behind it is not a stable
public contract.

The provider serves github.com accounts through the default endpoint or
`GITHUB_COPILOT_BASE_URL`. It does not support GitHub Enterprise Server,
personal-access-token login, account-discovered API hosts, Copilot's `/auto`
router, model-policy writes, or remote OAuth revocation.

An empty or unsupported roster cannot complete guided Copilot setup: the
check reports that the credentials work but the account offers no models
Evener can use, and Copilot gets no "continue without verification" action.
Signing in again, or with an account whose plan offers a supported model,
returns the instance to useful operation.

## The fields denylist and `evener models inspect`

`Fields map[string]bool` in `Caps` answers "send this optional wire field or
not," keyed by JSON path, merged key-wise across layers. Every key must be
in the row's resolved-protocol prunable set — an unknown key is a load-time
typo-guard error, not a silent no-op.

`evener models inspect <ref>` prints the full `Resolved` record with
provenance per field, the pruned-field list the protocol would apply, and
the request skeleton (endpoint, auth scheme, headers with secrets masked).
It works with no credential configured. When the instance can answer, inspect
first applies the instance's live model listing, so the record shows the window
a session on it would budget against. `live_listing` (`applied` or
`unavailable`) says whether that happened, and `context_window_verified` is true
only when the live listing or `providers.toml` supplied the window; a catalog
figure or an absent window is unverified. `provenance.ContextWindow` names the
layer.

## Commands: `evener models` and `evener providers`

- `evener models list [--provider X] [--all]` — resolved rows with protocol,
  surface, context, where the context figure came from and whether it is
  verified, output cap, cost, effort ladder, compaction threshold (`compact=<tokens>` in `NOTES`), and warnings. `--provider` naming
  an instance applies that instance's live listing first; the unscoped list is
  registry-only and marks every unlisted window unverified. Hidden
  providers, hidden rows, and rows without `tool_call` need `--all`.
- `evener models inspect <ref>` — see above.
- `evener models refresh [--force]` — fetch models.dev into the runtime
  cache now, and print the diff.
- `evener providers list [--check]` — instances (explicit and implicit),
  base, protocol, endpoint, credential source, and live reachability with
  `--check`.
- `evener providers probe <instance> [--write]` — `GET` the models endpoint
  when supported, then a minimal request against `/responses` and
  `/chat/completions` (OpenAI protocols only), reporting which succeed.
  `--write` records the working protocol into `providers.toml`; discovered
  models are printed, never written. The runtime never probes on its own.
- `evener providers add <name> --base X [--base-url …] [--protocol …]
  [--var K=V] [--api-key-env NAME] [--credential-header K=V] [--surface S]`
  — writes the entry, then runs `probe --write` unless `--no-probe`; when no
  credential would resolve, it still writes the entry, skips the probe, and
  prints what to set. Secrets never go on the command line:
  `--credential-header` enforces a stricter grammar than the hub's own
  instance form does. Every whitespace-separated token must be an auth-scheme
  word (`Bearer`, …) or a run of `$VARIABLE` references, with at least one
  reference required, so a literal secret smuggled beside a reference
  (`Bearer sk-live-abc$X`) is rejected. The hub's form only checks that the
  value contains a `$` somewhere, which that same smuggled value would
  pass — the CLI is stricter because an argv is world-readable and lands in
  shell history.

## Errors

| Signal | Kind | What the user sees |
|---|---|---|
| 413 in any form; codes `context_length_exceeded`/`request_too_large`; a matching 400 message; Anthropic's "prompt is too long" | `KindContextLength` | non-retryable, provider message verbatim |
| HTTP 402 Payment Required; `usage_limit_reached`, `insufficient_quota`, Kimi's quota 403, the 429 "usage limit" phrase; hard zero-quota rejections (`QuotaFailure` with `quotaValue: 0`, `"limit: 0"` alongside `"quota"`, or `"exceeded your current quota"`); `400`/`422` quota or billing messages | `KindQuotaExceeded` | non-retryable; carries the reset time only when the provider supplies one (hard zero-quota and spent-billing errors carry no reset time and fail immediately) |
| `rate_limit_exceeded` on 429, or any other 429 | `KindRateLimit` | retryable, honors `retry-after`/`x-ratelimit-reset-*` |
| an error frame delivered on an HTTP 200 stream (flat `error` event, `response.failed`, or a gateway's `{"error": {...}}` wrap of an upstream rejection) | typed by the frame's own status | decoded and classified as if the gateway had returned that status as its response code: retryable when the wrapped status is retryable (a 5xx or statusless wrap), non-retryable when it names a permanent cause; the empty-stream sentinel stays armed for a 200 stream that closes without a single recognized event, which is permanent |
| an unrecognized/unsupported request parameter | `KindInvalidRequest` | the hint names the fix: if the bad parameter is the max-tokens field's spelling, `Hint: set max_tokens_field = "<the other spelling>"`; if it's a field the row prunes, `Hint: run evener models inspect <ref> and set fields.<name> = false`; otherwise a generic hint to run `inspect` and compare the pruned-field list against the provider's documentation |

The provider's own message is always included verbatim alongside the hint.

### Quota wait

In a long-lived `evener serve` session, when a model call hits `KindQuotaExceeded` with a future reset time, the call pauses automatically inside the turn until the reset instead of failing the turn immediately. The wait wakes early if you switch models (retrying immediately on the new model while preserving the current turn's user images) or send a steer/message (retrying once with the steer). Stopping or closing the session cancels the wait as an ordinary cancellation.

One-shot CLI runs (`evener [flags] 'prompt'` and delegates under them) and any `KindQuotaExceeded` error with no future reset time (including hard zero-quota rejections) never wait and fail fast.

## Wire protocols

| Protocol | Endpoint | Stream endpoint | Models endpoint | Count-tokens endpoint |
|---|---|---|---|---|
| `openai-chat` | `/chat/completions` | same (stream flag in body) | `/models` | unsupported |
| `openai-responses` | `/responses` | same | `/models` | `/responses/input_tokens` on the `openai` instance |
| `anthropic` | `/messages` | same | `/models` | `/messages/count_tokens` |
| `google` | `/interactions` | `/interactions` (`stream: true`) | `/models` | unsupported |

Every curated base URL carries its version segment (`…/v1`,
`…/anthropic/v1`, `…/paas/v4`); DeepSeek's `https://api.deepseek.com` is a
documented exception.

## Switching providers happens at the session, not the profile

`agent/provider.Profile` wraps one `Resolved` record and knows only its own
instance. The **session** owns cross-instance switching, via a resolver
injected at construction (cycle-free: `cmd/evener` builds the closure;
`agent` just holds the field):

- `SessionConfig.ResolveProfile func(ref string) (*provider.Profile, error)`,
  wired in `cmd/evener/serve.go` + `run.go`.
- `Session.resolveProfileForRef(base, ref)`: when `base.CrossProviderRef(ref)`
  reports the reference names another instance (the prefix differs from the
  current instance, and the current instance doesn't itself serve the whole
  ref as a namespaced model id — an OpenRouter id like
  `anthropic/claude-opus-5` stays on the `openrouter` instance) **and** a
  resolver is set, the resolver is called and `s.profile` is swapped
  (preserving communicate/allowed-decisions overrides, and re-running
  provider-specific tool registration via `reapplyProviderSpecificTools`).
  Otherwise, `profile.WithModel(ref)` handles it within the current instance.
- `SetModel`, explicit delegate model arguments, and `model_fallbacks` route
  through this. Plugin-agent `model` metadata is different: it's advisory,
  checked only against models the current instance already serves, and never
  switches instances — an unavailable plugin model falls through to the
  explicit delegate model and then the parent model.
- A runtime switch requested while a turn is running is queued and applied at
  the turn boundary, not refused: the running turn finishes on the model it
  started with, and the next turn (typically the message the user was typing
  when they picked) runs on the new one. Acceptance is visible at once: the
  pick broadcasts `thread/model/changed` and `thread/read` reports the
  accepted model, so the composer reflects the pick while the turn is still
  running. The boundary then commits the switch — `thread/model/changed`
  again, plus the transcript's model-switch marker. Validation that needs a
  settled history — unrepresentable-content checks — re-runs there; a switch
  that fails it is dropped with a transcript warning instead of being
  retried, and a corrective `thread/model/changed` names the model actually
  running so the composer does not keep the rejected pick's label.
- The cross-instance fallback guard compares `Surface()`, not a behavior tag:
  a `model_fallbacks` entry that would switch to a different surface fails
  fast (prompt and tool surfaces differ too much to fall back silently);
  same-surface is allowed.

## Tool choice: Evener never forces it

Agent requests use `tool_choice: auto` for gateway compatibility. Forcing a tool
call can prevent some models from stopping. Runtime nudges enforce required
reporting when a model returns bare text, including reminding delegates to call
`communicate` before ending their turn.

The regression test `TestProcessInput_ToolChoiceIsNeverForced` and its
[experiment notes](../agent/session_dod_definition_test.go) cover the request
setting; `TestBareText_RedirectsToCommunicate` covers the reporting nudge.
The general-purpose `llm/` library still supports `required` for other callers.

## Reasoning effort

One per-session knob ordered `minimal < low < medium < high < xhigh < max` —
distinct ascending tiers, not aliases, which the per-model clamp resolves to
the nearest level the model advertises. The vocabulary and its helpers
(`ClampReasoningEffort`, `NormalizeReasoningEffort`, `ReasoningEffortRank`)
live in `llm/types.go`; `none` and its aliases (`off`, `null`, `false`, `0`)
are the explicit off, which is distinct from leaving the knob unset.

**What a request carries.** One rule in `agent`
(`resolveRequestEffort`, `agent/session_model_call.go`) decides it for the
primary request and every fallback:

| configured | model | on the request |
|---|---|---|
| anything | `reasoning = false` | nothing |
| an explicit off | any reasoning model | `none`, never replaced by a default and never clamped into a tier; the builder sends it on a model whose ladder lists an off level and omits the control otherwise |
| a level | any reasoning model | that level, clamped to the model's ladder |
| nothing | a model that states a `default_effort` | that default, clamped |
| nothing | any other reasoning model | `medium`, clamped |

A reasoning model therefore reasons at `medium` unless something says
otherwise, which is why adaptive Claude's rows state `default_effort =
"high"`: that is Anthropic's own default when `output_config.effort` is
omitted, and taking `medium` instead would be a silent downgrade. Rows whose
provider default was dynamic (Gemini 2.5, the budget-shaped Claude 4.5
generation, the zai and qwen thinking toggles) do move to `medium`. Set
`--reasoning-effort none` to turn thinking off: on a model whose ladder lists
the off level that reaches the wire, and on any other model it means no
reasoning control at all, so the provider decides.

**Supported effort levels.** When a model lists supported levels, Evener clamps
requests to that list; for example, `xhigh` becomes `high` on a model capped at
`high`. Missing level metadata does not have one universal result. Most named-level
fields are omitted, but OpenRouter passes explicit effort through, and Google's
level-shaped models pass it through when no supported-level list is supplied.
Budget-shaped thinking can still use effort to size its token budget. See
[Reasoning and thinking dialects](#reasoning-and-thinking-dialects) for each mapping.

**Provider mapping.** The openai-chat dialects send the `reasoning_effort`
enum (see [Reasoning and thinking dialects](#reasoning-and-thinking-dialects)
above). On the anthropic protocol, a row whose `ThinkingShape` is `adaptive`
(e.g. Opus 4.6, Sonnet 4.6, and later) sends `output_config.effort`; a row
whose shape is `budget` or `budget+effort` (e.g. Opus 4.5, `kimi-for-coding`)
maps the effort to `thinking.budget_tokens`.
That derived budget is clamped to leave the one token of headroom the
protocol's `max_tokens > budget_tokens` contract requires, so an effort whose
table budget meets the row's output cap (max and xhigh map to 131072 —
`kimi-for-coding` k3's cap) still yields a sendable request instead of a
pre-dispatch `max_output_tokens` budget error.

**Setting it.** Launch: `--reasoning-effort`, `EVENER_REASONING_EFFORT`,
`reasoning_effort` in `launch.toml`, or the spawn-form effort chip
(per-model levels). Runtime: the web `⌘K`
"Set reasoning effort" command → the `thread/reasoning-effort/set` appwire
method → `Session.SetReasoningEffort`, validated and clamped against the
*current* model's ladder before it's applied. A successful change broadcasts
`thread/reasoning-effort/changed` (mirrored by `thread/model/set` →
`thread/model/changed` for a runtime model switch itself) so every
subscribed client's chip/header updates without re-reading the thread.
Unlike a model switch, a reasoning-effort change does not append a
transcript marker.

## Adding or changing a provider

- **A new implicit vendor with an existing wire protocol** — a new
  `[providers.<id>]` block in `llm/registry/data/providers_overlay.toml`
  with `implicit = true`, a `base_url` template plus `vars`/`vars_env`,
  `default_model`/`cheap_model`, and any `Caps` corrections; models.dev
  supplies the rest.
- **A new custom or gateway instance, for one user** — `evener providers
  add` (see [Commands](#commands-evener-models-and-evener-providers) above)
  or a hand-authored `providers.toml` entry (see
  [`providers.toml`](#providerstoml) above).
- **A new wire protocol** — a new Go package implementing the protocol
  interfaces; out of this doc's depth, see the design spec.
- **Touching identity or routing** — there's only one identity, the instance
  name; no tag split to preserve.

## See also

- [`llm-provider-config-and-launch.md`](internals/llm-provider-config-and-launch.md) —
  credentials store, provider env-var reference, OpenAI OAuth, and the hub →
  `launch-check` → `evener serve` process model.
- [`ollama.md`](ollama.md) — running Evener against a local Ollama server.
- [`superpowers/specs/2026-08-28-provider-registry-design.md`](superpowers/specs/2026-08-28-provider-registry-design.md)
  — the registry design: data model, layers, resolution, and the flag day.
