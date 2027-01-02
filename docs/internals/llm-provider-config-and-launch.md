# Provider registry, credentials and launch

How Evener's provider registry resolves models, encodes requests, stores credentials and launches sessions. For what users see, read [Providers and models](../llm-providers.md).

Agent-facing formats and rules live in the `operating-evener` skill:

- [providers and models](../../internal/bundled/skills/operating-evener/references/providers.md)
- [providers.toml and credentials](../../internal/bundled/skills/operating-evener/references/provider-config.md)
- [cloud providers](../../internal/bundled/skills/operating-evener/references/cloud-providers.md)

## Overview

| Store | File | Format | Used for |
|---|---|---|---|
| Credentials store | `<config-root>/credentials.toml` (chmod 600) | TOML | API keys, keyed by **instance name** |
| OpenAI OAuth record | `<state-root>/auth/<instance>.json` (chmod 600) | JSON | OpenAI ChatGPT/Codex OAuth tokens, per instance — the default instance is now `openai-codex`, not `openai` |
| GitHub Copilot OAuth record | `<state-root>/auth/github-copilot/<instance>.json` (chmod 600) | JSON | GitHub Copilot subscription tokens and account identity, per instance |
| Providers config | `<config-root>/providers.toml` | TOML | instance descriptors: `base`, transport, protocol, surface, caps, and optional `headers`/`credential_headers`/model overrides (see [providers.toml](../../internal/bundled/skills/operating-evener/references/provider-config.md#providerstoml)) |
| Process environment | n/a | env vars | fallback / base URLs / tuning |

### Instance availability

Set `disabled = true` in `[providers.<name>]` to leave an instance out of default
selection and ordinary launch discovery without deleting its endpoint,
credentials, model inventory, or per-model settings. Omitting the field leaves it
enabled. Explicit `instance/model` resolution still works, so a saved session can
resume after its instance is switched off at the hub.

Availability filtering reads a secondary ref's provider prefix unless the
primary instance serves the whole ref as a model id: an OpenRouter full ID such
as `anthropic/claude-opus-5` stays on OpenRouter when a separate `anthropic`
instance is disabled or excluded for the draft. A ref whose prefix names an
excluded instance and that the primary instance does not serve is still
filtered. An inherited `fast_cheap_model` that uses this exception is qualified
to the primary instance (`openrouter/anthropic/claude-opus-5`) so auxiliary
calls route through it; genuine cross-instance refs keep their provider.

Settings → Providers & credentials writes that flag through the instance's
availability switch. New Session → Advanced → Instances for this session applies
draft-only overrides in either direction and never rewrites `providers.toml`.
Launch-check retains usable hub-off rows with `instanceDisabled`; ordinary
`model/list` responses filter them, while the spawn draft requests the complete
catalog with `includeDisabled` and applies its own selections. A custom endpoint
appears in instance metadata, but the provider's canonical default URL does not.

The **hub process never runs a model**. To validate or list models it spawns
`evener launch-check` as a short-lived subprocess; to run a session it spawns
the `evener serve` daemon.

## Provider idle timeout

Model HTTP responses have a **10-minute idle timeout**, not a total-duration
limit. Incoming body bytes reset it, including partial SSE lines and heartbeat
comments. This applies to streaming and nonstreaming responses, including vision side
channels and gzip-compressed wire bytes: a response can
continue indefinitely while bytes keep arriving within the idle interval.

Set a positive Go duration (for example `45s`, `10m`, or `1h`). Replace
`provider/model` with an available model from your configured provider:

```sh
evener --model provider/model --provider-idle-timeout 15m "your task"
evener serve --model provider/model --provider-idle-timeout 15m
```

The hub launch setting is **Provider idle timeout**. Launch TOML uses
`provider_idle_timeout = "15m"`; the launch API uses
`"providerIdleTimeout": "15m"`. Session configuration and snapshots use
`"provider_idle_timeout": "15m"`. Empty selects the default for new sessions
and retains the saved setting on resume. Zero, negative, malformed, and
overflowing durations are rejected. The setting is persisted
across resume and inherited by delegates; an explicit resume value overrides
the persisted setting, while a frozen delegate retains its own setting.

Connection establishment and standard TLS handshakes remain bounded to 10
seconds (shorter caller TLS limits are preserved). On standard HTTP
transports, response-header waiting is bounded by the idle interval (or a
shorter caller transport limit). Explicit caller cancellation, context
deadlines, and HTTP client timeouts still apply. SDK callers can opt into a
whole-attempt deadline with `llm.AdapterTimeout.Request`; its default is zero
(disabled). `StreamRead` now controls response-byte idle time for both streaming
and nonstreaming bodies. No default total request cap is imposed.

## Provider response size bounds

Provider response bodies are bounded at the transport, after gzip
decompression, so a response that never ends cannot grow the process without
limit. Each bound sits above the largest real response:

| Body | Bound | Largest real response |
| --- | --- | --- |
| Buffered body (non-streaming reply, model listing, error) | 256 MiB | A reply carrying multiple images, or an error that echoes the request |
| One SSE event | 256 MiB | A closing event that repeats the reply and its images |
| One streamed response | 512 MiB | A reply at the largest output-token limit in one-token deltas, under about 100 MiB |

The bounds count bytes, not memory: decoded JSON takes more memory than its
bytes, so they limit a response's footprint without fixing its exact size. A
streamed Google interaction, whose steps and out-of-order events each cost many
times their bytes, is also bounded at 65,536 steps and 1,048,576 events held
back for an earlier step.

A successful response that outgrows a bound ends with a permanent stream error,
so the retry chain does not repeat the same oversized request. A streamed,
stored Google interaction whose ID has arrived stays a permanent
pending-interaction error carrying that ID. A non-2xx body cut short at its
bound is still classified by its status.

## Request-path recovery guarantees

Streaming retries never republish content the caller already saw. The
no-replay boundary is exact: an attempt is committed — and high-level retries
stop — once a nonempty normalized payload (text, reasoning, tool-call
arguments, object delta) or an explicitly content-bearing provider passthrough
has been forwarded
([`streamEventCommitsAttempt`](../../llm/stream_generate.go)). Adapters mark the
passthrough frames that carry model output by setting
[`ContentBearing`](../../llm/stream.go) on the `StreamEvent`; control and
lifecycle frames leave it false. A raw provider event the adapter cannot
classify — unknown or custom `Raw` frames — therefore commits nothing and
remains retryable: a truncation after such a frame is retried like any other,
and the frame may be delivered again. Treating opaque payloads as committed
content would suppress that recovery, so the guarantee stops at normalized and
explicitly classified content.

Image rejections recover automatically as well. When a provider definitively
rejects a request over its images — an HTTP 400/422 whose message names image
normalization, classified by
[`IsImageNormalizationError`](../../llm/errors.go) — the chat-completions
adapter retries the same endpoint and model: first with a color-managed
conversion of a disposable copy (ICC profile to sRGB, EXIF orientation
applied), then, if that is rejected too, with a fresh profile-free copy of
the original image. Original attachments are never modified, and a recovery
that could only strip the profile makes the reduced color fidelity explicit —
a caveat part travels beside that image in the request and an
`image_color_unmanaged` warning is returned with the response. The full
trigger matrix, repair limits, and per-stage behavior live in
[Image recovery](#image-recovery).

## Credentials store

`credentials.toml` holds one section per instance:

```toml
schema = 1

[providers.anthropic]
api_key = "..."

[providers.openai]
api_key = "..."

[providers.openrouter]
api_key = "..."
```

A section name matches either a curated implicit provider's id (`anthropic`,
`openai`, `openrouter`, …) or a custom instance name defined in
`providers.toml` — the store does not key off a provider *type*.

The store's file entry under the instance name is step 3 of the [credential
resolution order](../../internal/bundled/skills/operating-evener/references/provider-config.md#credential-resolution-order); see that
doc for the authoritative full order. `ollama`, `none`/`optional-bearer`
instances, and `oauth-openai-codex` instances need no credentials-store entry
at all. A `gcp-adc` instance needs none either when application-default
credentials are on the host, but its entry — when present — is read as a
Google credential JSON (a service-account key or `authorized_user` file)
rather than an API key, and outranks the ADC file; the hub writes it through
`evener/auth/credentialJson/set`.

The hub and `evener providers add`/`probe --write` write `providers.toml`
through the registry's config writer, which writes exactly the entries it's
given — a resolved credential is never persisted, only what the user
authored (`api_key = "$VAR"` literals and `credential_headers` references).

The loader keeps a literal credential value as written: an `api_key` or
`credential_headers` entry whose value is the key material itself (not a
`$VAR` reference or `$(...)` command) loads verbatim, with no rejection,
warning, or normalization. The grammar is deliberately lax here
([`TestLiteralCredentialHeaderValueStays`](../../llm/registry/instances_test.go)
pins it): the file is the author's own, and a literal is trusted exactly like
an `api_key` literal — the no-material rule judges reference defaults,
never literals.

There's no separate "credential tag" anymore. The store holds only its file
layer, keyed by instance name; every environment lookup — the provider's
`api_key_env` variables and the `<NAME>_API_KEY` rule for custom names — is
the registry's own job, in the order [the credential rules](../../internal/bundled/skills/operating-evener/references/provider-config.md#credential-resolution-order)
documents. The store never sees a separate lookup table for it.

## Command expressions in credential values

Wherever a credential value accepts an environment-variable reference —
`api_key` and `credential_headers` — it also accepts a command
expression, `$(...)`: the command runs through your shell and its
whitespace-trimmed stdout becomes the value. This is how a gateway whose
credentials live outside Evener gets used: the key stays in your password
manager, or the command obtains a short-lived token. Evener caches the result
within each process rather than running the command for every request. Display `headers`
and transport `vars` do not run commands: a command's output is a
credential, and those fields' values reach URLs and logs as ordinary
text, so a `$(...)` there is refused when the file loads.

```toml
# An API key stored in Apple Passwords (Keychain), not in the file:
[providers.anthropic-keychain]
base = "anthropic"
api_key = '''$(security find-generic-password -s "Anthropic" -w)'''

# Any password-store CLI works the same way:
[providers.pass-store]
base = "openai"
api_key = '''$(pass show llm-gateway/token)'''
```

If your command prints more than the value, pipe it down to what you want
first — the trimmed stdout is the value, verbatim. MCP server config
accepts the same forms in the fields it expands (command, args, env, url,
headers) in the layers you author yourself — the global
`~/.config/evener/mcp.json` and `--mcp-config` files. The project's
`.evener/mcp.json`, files that only its launch settings name in
`mcp_configs`, and plugin configs are content Evener does not author,
so they refuse `$(command)` at load and skip the layer with a warning.

The rules that matter in practice:

- A variable that is unset or empty counts as missing, and `${NAME:-default}`
  fills a missing one (POSIX `:-` semantics); `$$` writes a literal `$`.
  A `${...}` reference name must match `[A-Za-z_][A-Za-z0-9_]*` — anything
  else is a load error, so the shared grammar refuses `${MY-VAR}` and
  `${MY.VAR}` instead of looking such brace texts up verbatim.
- Commands run with the process environment, no TTY, a closed stdin, and a
  30-second timeout. Each process caches successful results by command text
  until one minute before a readable JWT `exp`, or for five minutes if there
  is no readable expiry. The next lookup after that deadline reruns the command.
- A `$(...)` ends at the first `)` that brings the paren depth back to
  zero; quotes are not parsed, so a literal `)` inside a quoted argument
  ends the expression early — restructure the command or wrap it in a
  helper script.
- A failed command behaves like an unset variable: the credential resolves
  to nothing, the warning carries the command's own stderr, and the next
  request retries it. In MCP config the failure is a load error instead:
  the layer or server entry does not load.
- The output is a credential: it is never logged. A failing command's
  error carries its exit status and stderr line, never its output.
- The hub's credential-header field authors command expressions (as in
  `Authorization=Bearer $(...)`); the stored-key form refuses one, because a
  stored key is a literal secret that is never expanded.

## Environment-variable reference

The complete list — API keys and base URLs together — lives in
[Environment variables](../environment-variables.md).
The public reference follows `envvars/envvars.go`; provider resolution rules remain in the provider reference.

## OpenAI OAuth and the Codex transport

OpenAI has two separate **instances**, not one instance with two credential
sources: `openai` (an API key, via `credentials.toml` or `OPENAI_API_KEY`)
and `openai-codex` (OAuth only).

### The OAuth record

One JSON file per instance: `<state-root>/auth/<instance>.json`. The
`evener openai` CLI and the hub's OAuth flow operate on `openai-codex` by
default now, so a fresh sign-in writes `auth/openai-codex.json`. A record's
validity does not special-case "openai-ness" by content — only by which
transport the named instance is on (`Transport.Auth ==
oauth-openai-codex`).

### Precedence

`openai` and `openai-codex` do not share credentials. The latter ranks before the former in the default-instance order, so signing in can change the automatically selected instance. Set an explicit default or use an explicit `instance/model` when that choice matters.

### How a user signs in

The device-code flow is primary: the browser (or CLI) requests a device
code, shows a user code and verification URL, and polls until a second
device authorizes it. Where device-code isn't available, a paste-back
redirect flow is the fallback — an authorize URL is opened in a browser and
the user pastes the resulting redirect URL back in. The CLI equivalent is
`evener openai login`, which auto-selects browser vs. device flow from
`SSH_CONNECTION`/`SSH_TTY`/`DISPLAY`/`WAYLAND_DISPLAY` (overridable with
`EVENER_LOGIN_HEADLESS`); `--instance` on `login`/`status`/`logout` now
defaults to `openai-codex` instead of `openai`. The gate for every OAuth RPC
is now "is this instance's transport `oauth-openai-codex`," not a
name-equals-`openai` check, so a custom instance can carry Codex OAuth too
(`[providers.work] base = "openai-codex"`).

In the browser's guided connector, a completed sign-in and the token exchange
write the same `auth/<instance>.json` record the CLI writes. The connector then
runs its model-list check automatically, with the saved record, and closes on
success; there is no separate completion or model-picker step. Cancelling the
sign-in editor retires its poll, and a later token exchange must not complete
the dismissed flow. The retirement is a client boundary, not a hub-side
cancellation: a poll or exchange already in flight when the dialog closes can
still write its record, so access from a cancelled sign-in can be present
afterwards. A pending sign-in is refused if the instance's destination
moves before it finishes; the flow reports the changed connection and does not
write the record.

### Configured instance defaults in New session

`default_model` on an instance (or the curated provider default it inherits)
authorises adoption only for that instance. After an automatic check returns to
an untouched New session draft, the Spawn owner accepts exactly one model row
whose provider is the connected instance and whose `instanceDefault` marker is
true, and only from a fresh usable live listing. The marker comes from the
launch-check resolver, so a static or cached row cannot claim it. A saved
choice, an explicit pick made while the check was running, another provider's
default, an absent marker, or a failed fresh read leaves the draft's model as
the person left it. Adoption writes no global default and does not start the
session; Start stays the explicit launch action.

A stray record — `auth/<name>.json` where `<name>` isn't an instance on the
Codex transport (including one left over from `evener openai login
--instance work` under the old scheme) — produces a one-line startup notice
naming the file, remedied with `evener openai logout --instance <name>` after confirming that the record is no longer needed. A stray
`auth/github-copilot/<name>.json` for a name that is not a Copilot instance is
treated the same way and removed with `evener github-copilot logout --instance
<name>`.

## GitHub Copilot renewal and hub sweep

The Copilot session token is renewed through `/copilot_internal/v2/token`. The hub's notice sweep compares a signature computed from each record without contacting GitHub: existence, instance, scheme, account, corrupt or login-required, and readiness. A device login started by this hub is not echoed back. [GitHub Copilot subscriptions](#github-copilot-subscriptions) covers records, refresh and locking.

## Hub launch / spawn process model

The hub's private [preview preparation](../../cmd/evener-hub/app_launch_preview.go)
owns directory and layer resolution for `plugin/preview` and the blank or
missing-directory branches of `spawn/slashCatalog`. Blank CWD resolves only
the user layer and launch overrides. A missing directory uses a disposable
probe under the nearest existing ancestor, preserving the eventual target's
project identity and excluding the ancestor's cwd-local launch layers. The
probe stays alive through preview and command/skill discovery, and is removed
on success or resolution failure without creating the target. Slash catalog's
existing-directory branch retains its canonicalization and resolver seams and
error classification. These previews apply no runtime defaults or model
admission; `thread/start` owns scalar precedence and launch admission, while
`launch/resolve` requires an existing directory and includes its display defaults.

This is the part most worth internalizing: **the hub orchestrates, separate
`evener` processes do the work.**

```mermaid
flowchart TD
  Config[Provider file and credential store] --> Hub[Hub registry and connection UI]
  Hub --> Check[Short-lived launch-check]
  Hub --> Serve[Long-lived session daemon]
  Config --> Check
  Config --> Serve
  Serve --> Rendezvous[Private rendezvous record]
  Rendezvous --> Hub
```

Each subprocess loads its own provider registry. The hub forwards configuration paths and process coordination, not a selected provider key injected into the child. The daemon records how the hub can reconnect to it.

**The hub does not create a default `providers.toml` at startup.**
`EVENER_PROVIDERS_CONFIG` is tri-state: unset selects the default path, a path
selects that file, and an empty value selects no user layer. An unset or empty
`HOME` uses the home directory the account database records, so a hub started
without `HOME` still finds the user's config. Only when no absolute config root
resolves (a relative `HOME` and no absolute `XDG_CONFIG_HOME`) is the user layer
skipped, with provider listings read-only; the process working directory is
never used instead. To run with no user layer, set `EVENER_PROVIDERS_CONFIG` to
an empty value. After a failed
provider-file load, children receive a private snapshot of the last good user
layer if the hub retained one; otherwise the snapshot is empty and they resolve
implicit instances only. Project
overrides still apply with their normal precedence. See
[provider-file reload](#provider-file-reload-and-isolation) for snapshot and startup
behavior.

`EVENER_CREDENTIALS_CONFIG` names `credentials.toml` explicitly (new
variable); when unset, the store is the sibling of the providers path, as
before.

**Implicit instances are computed identically and independently by every
process** from the same inputs — the environment and the credentials store.
The hub does not inject the launched instance's key into the child: the subprocess environment carries process-coordination
vars (`EVENER_HUB_SPAWNED=1`, `EVENER_RUN_DIR`, `EVENER_STATE_DIR`), the
config-path variables (`EVENER_PROVIDERS_CONFIG`,
`EVENER_CREDENTIALS_CONFIG`, and tri-state `EVENER_LAUNCH_CONFIG_ROOT`),
the resolved launch env (sorted, last-write-wins across the user layer, the
project's approved `.evener/launch.toml` and `.evener/launch.local.toml`, and the
per-launch overrides), and hub-stamped sandbox/store roots (`EVENER_HUB_STATE_ROOT` and
`EVENER_MCP_OAUTH_STORE_ROOT`, applied last over both launch and parent
environments) — no provider credential and no `EVENER_HUB_TOKEN`, which the
child mints itself. The child
resolves its own from the registry, the `credentials.toml` named by
`EVENER_CREDENTIALS_CONFIG`, and its own environment, exactly as the hub
would for the same instance.

A whole-file `providers.toml` load error (TOML syntax error, unknown top-level
keys, or pre-registry schema) is a hub **diagnostic**, not a fatal crash:
the hub starts with implicit instances only, shows the error in **Settings →
Providers & credentials**, launches sessions against that implicit set, and
refuses every instance write until the file is fixed by hand. When the file
parses cleanly as schema 2 but an individual `[providers.<name>]` stanza fails
validation, only that stanza is isolated so healthy providers remain usable and
editable.

The spawn credential gate keys on the instance's `Transport.Auth`: `none`
and `optional-bearer` need nothing; `oauth-openai-codex` is satisfied by the
instance's OAuth record; `oauth-github-copilot` by its
`auth/github-copilot/<instance>.json` record; `gcp-adc` by a stored credential JSON, the ADC
variable, or the well-known file; everything else needs a resolved key or
credential header, or the launch fails before a process is spawned.

### Spawning `evener launch-check`

Still short-lived, still config-aware — it now resolves via the registry's
`Resolve` rather than the old `ResolveProfileFromConfig`/`BehaviorTagOf`, so
it needs no credentials to validate a profile (§5.2 of the design spec: a
reference resolves with no key set) and enumerates instances straight from
`Registry.Instances()`.

### Spawning `evener serve`

Still `cmdutil.LoadClient`-driven, still config-aware. It loads the same
registry (embedded snapshot, curated overlay, `providers.toml` when
`EVENER_PROVIDERS_CONFIG` names one, live listings as needed), resolves the
requested `instance/model` via `Resolve`, and writes a rendezvous entry
carrying the resolved instance name.

## Resume & persistence

Session metadata still persists the instance name in `ProfileID` — the
field keeps its name; it now holds the registry instance name rather than a
provider type. On hub resume, the stored `ProfileID` is passed through as
the instance to resolve; a saved session, `launch.toml`, or `EVENER_MODEL`
that names an instance that no longer exists
fails with the "unknown instance" error, which lists the instances that are
actually available — this is exactly what happens on resume for a session
saved before the upgrade that named `kimi`, `glm`, `kimi-anthropic`, or
`openrouter-anthropic` (see
["Upgrading from the old schema"](#upgrading-from-the-old-schema) below).

A plugin role can select another configured instance, even with a
bare model ID. Its preference takes priority over the caller's model.
When the preference fails, Evener tries any explicit fallback and
otherwise inherits the parent. An invalid fallback can stop launch.
A delegate records the chosen instance and model for restoration.
See [delegate model selection](subagent-runtime-contracts.md#choosing-a-delegate-model).

Cost display follows the same registry-driven rule everywhere it appears —
the model picker, a live session, and past-session history: it's priced
from the resolved row's `Cost` (models.dev), and a row with no cost shows no
dollar figure rather than a placeholder. A session recorded before this
cut-over, with no instance name in its `ProfileID`, shows no cost in the
hub's past-sessions list.

## Manage existing connections

Settings → Providers & credentials shows launch-ready instances. **Connect provider** uses the broader catalogue so you can configure a provider that does not yet have credentials. Editing an implicit instance writes a shadowing entry containing authored changes, not a copy of every displayed default. Removing an override is different from removing the environment variable or OAuth record that creates an implicit instance.

Use the inspector to check the actual endpoint and credential source before changing access. The hub observes provider-file edits every five seconds. Valid edits update settings and future launches; invalid edits retain the last good configuration and block writes. See [provider-file reload](#provider-file-reload-and-isolation) for snapshot and startup behavior. This does not promise hot reload of a running session daemon.

## Upgrading from the old schema

First run `evener migrate --dry-run --verbose` and review the paths. Stop writers and make a private [backup](../security.md#storage-and-backups) before applying `evener migrate`: it converts an old-schema
`providers.toml` in place, keeps the original beside it as
`providers.toml.pre-registry`, and records every dropped field as a
`# migrate:` comment. The rest of this section is the by-hand story, for
when you'd rather rewrite the file yourself — the release notes and the
load-error message both point here.

**Missing variables do not prevent the whole file from loading.** An unset
variable in `api_key` resolves to an empty credential with a warning; the request
fails when a credential is required. An unset variable in `headers` drops that
header. Both cases were load-time errors in the old schema. Check each instance's
resolved credential and headers after migration; a successful config load does
not prove that a request is authenticated.

**`providers.toml` fails to load.** A whole-file error — TOML syntax errors,
unknown top-level keys, or an old-schema file (`[instances.*]`, `type`,
`api_style`, `quirks`, `compat`) — fails the entire file load. The CLI exits
with a pointer to
[`docs/superpowers/specs/2026-08-28-provider-registry-design.md`](../superpowers/specs/2026-08-28-provider-registry-design.md);
the hub starts with implicit instances only, shows the error as a
diagnostic in **Settings → Providers & credentials**, launches sessions against
the implicit set, and refuses instance writes until the file is fixed. By
contrast, in a valid schema 2 file, an individual broken `[providers.<name>]`
stanza is isolated so healthy providers stay usable and editable while the
broken stanza reports its own load error. Fix an old-schema file with
`evener migrate`, or by hand after preserving an exact private copy of the file. Most users need no
file at all afterward: implicit providers become available when their required credentials and endpoint variables resolve (see the [provider table](../../internal/bundled/skills/operating-evener/references/providers.md#built-in-providers)). `*_BASE_URL` variables cover proxies. Re-create a
gateway or custom-named instance with `evener providers add … --api-key-env
NAME` or `--credential-header K=V`; remember an instance with a different
`base_url` does not inherit vendor key variables the way the old
`[instances.anthropic] base_url = …` shape did.

**Default instance ranking changed.** With more than one instance and no
`default` set, the default now follows `default_order` (the table in
[the built-in provider table](../../internal/bundled/skills/operating-evener/references/providers.md#built-in-providers)), then
custom-named entries by sorted name — not the old alphabetical registration
order. Concretely: `GEMINI_API_KEY` + `OPENAI_API_KEY` set together now
defaults to `openai`, not `google`. Set `default` explicitly to keep the old
pick.

**Instance names that are gone**, with their replacements:

| Old name | Replacement |
|---|---|
| `kimi` | `moonshotai` |
| `glm` | `zai` |
| `kimi-anthropic` | `kimi-for-coding` |
| `openrouter-anthropic` | the `orclaude` recipe below — there's no single renamed instance, it's a `providers.toml` entry now |
| `openai-compatible` as a vendor/type name | still exists, but only as the protocol-only pseudo-provider instance, not a `type = "openai" api_style = "chat-completions"` recipe |

This example names the instance `orclaude`, selects OpenRouter's Anthropic
protocol route, and pins the Anthropic agent surface for `minimax/*` models.
The instance name is arbitrary; the `protocol` and model-glob settings control
the behavior:

```toml
[providers.orclaude]
base     = "openrouter"
protocol = "anthropic"
[providers.orclaude.models."minimax/*"]
surface  = "anthropic"
```

A saved session, `launch.toml`, or `EVENER_MODEL` naming an old instance fails
with the unknown-instance error, which lists available instances. Plugin agent
`model:` declarations instead use the advisory fallback described under
[resume and persistence](#resume--persistence).

**Environment variables that changed meaning or disappeared** (this table
intentionally overlaps
[Environment variables](../environment-variables.md)
— the registry defines current names):

- `KIMI_API_KEY` now means the Kimi coding plan (`kimi-for-coding`), not
  Moonshot's platform key.
- Moonshot's platform key is now `MOONSHOT_API_KEY`.
- `GLM_API_KEY` is now `ZHIPU_API_KEY`.
- Not read at all: `KIMI_CODING_API_KEY`, `KIMI_BASE_URL`,
  `KIMI_CODING_BASE_URL`, `GLM_BASE_URL`, `GEMINI_BASE_URL` (now
  `GOOGLE_BASE_URL`), `OPENAI_CHATGPT_BASE_URL` (now
  `OPENAI_CODEX_BASE_URL`), `OPENAI_COMPATIBLE_PROVIDER_QUIRKS`.
- Every `*_BASE_URL` value now includes the version segment (e.g.
  `https://api.anthropic.com/v1`, not `https://api.anthropic.com`) — except
  DeepSeek's, a documented exception.

**`auth/openai.json` vs `auth/openai-codex.json`.** OAuth records are per
instance: `auth/openai.json` belongs to an instance literally named
`openai`, which by default is the platform API and never reads it.
`evener openai login` now writes `auth/openai-codex.json`, for the
`openai-codex` instance. `openai/…` still means the platform API unless the
user writes `[providers.openai] base = "openai-codex"` — in which case the
*old* record is read as that instance's. A stray record — `auth/<name>.json`
for any instance not on the Codex transport, including `auth/work.json`
from a prior `evener openai login --instance work` — produces a startup
notice until it's removed with `evener openai logout --instance <name>` after confirming that the record is no longer needed.

**`credentials.toml` entries under old names** are ignored and reported by
`evener providers list`; re-enter them under the new names through **Settings →
Providers & credentials**.

**`[1m]` references.** Only the Sonnet 4.5 and Opus 4.5 rows keep the
`[1m]` suffix (`claude-sonnet-4-5[1m]`, `claude-sonnet-4-5-20250929[1m]`,
`claude-opus-4-5[1m]`, `claude-opus-4-5-20251101[1m]`); `claude-opus-4-6[1m]`
and later are unknown ids — the 4.6+ rows are 1M natively, no suffix needed
or accepted.

**Sessions with no `--reasoning-effort`** carry the model's own stated
default effort, else `medium`, clamped to the model's ladder. Adaptive
Claude (Opus 4.6/4.7/4.8, Sonnet 4.6, and the 5 family, Fable 5 included)
states `high`, which is what Anthropic runs when the effort is omitted; the
budget-shaped Claude 4.5 generation, Gemini 2.5, and the zai/qwen thinking
toggles move from their provider's dynamic default to `medium`. Pass
`--reasoning-effort none` to turn thinking off — on the wire for a model
whose ladder lists an off level (gpt-5.1 and later), and as "no reasoning
control at all" on every other model.

**Ollama and local-model context windows.** The bundled per-model catalog
(8192 for `llama3.1`, tag-stripping) is gone; every live-only model on
`ollama` or a pseudo-provider whose listing reports no window now has an
unknown window and budgets against the assumed window. Pin the real window with
`[providers.ollama.models."llama3.1*"] context_window = 8192` or compaction
runs against the assumed window (see [`ollama.md`](../ollama.md#context-length) for the full
explanation — this is the same fact, not restated differently there).

**`EVENER_PROVIDERS_CONFIG` tri-state.** `export EVENER_PROVIDERS_CONFIG=`
(present, empty) now means "no user layer"; older builds treated it as the default
path. `evener providers list` and the hub diagnostics print `user layer:
none (EVENER_PROVIDERS_CONFIG is empty)` so the state is visible.

**`gemini` is not accepted** as an alias of `google` in model
references.

None of this is detected or translated at runtime, and none of the old
files are renamed or deleted.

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
`kimi-for-coding` and `minimax` rows in the [built-in provider table](../../internal/bundled/skills/operating-evener/references/providers.md#built-in-providers)). To route Anthropic-style
tool calls through OpenRouter, define a user entry with
`base = "openrouter", protocol = "anthropic"` and a model glob pinning
`surface = "anthropic"` (the `orclaude` recipe in
["Upgrading from the old schema"](#upgrading-from-the-old-schema)).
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

The [Chat Completions adapter](../../llm/providers/chatcompletions/image_recovery.go)
owns JPEG normalization recovery for browser, native, CLI and tool images using
that protocol. [S15](../product/subsystems.md#capabilities-and-configuration) owns this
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

The [portable repair helper](../../llm/internal/imagerepair/icc.go) supports a bounded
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

On the `openai-chat` protocol, an uncatalogued model whose `input_modalities` are unknown skips the preemptive vision side-channel and tries delivering tool-result images natively once. If the provider rejects native image input, Evener latches that `(instance, model)` route as native-image-unsupported for the session and falls back to the vision side-channel (when enabled) rather than retrying native image delivery. Raster tool-result images that cannot be wire-encoded — including rasters above 100 megapixels, and GIFs whose block structure is incomplete or whose first frame does not decode — are omitted from the outbound request copy with a short text note while the transcript keeps the original bytes intact.

## Document delivery (PDFs)

A `read_file` of a PDF never renders pages into pixels locally: the file's raw
bytes travel to the vision model as a base64 document part
(`agent/internal/model/vision/sidechannel.go`; `input_file`/`file` parts per protocol), and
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

## Strict tool schemas on the native OpenAI route

The curated `openai` row sets `strict_tools = true` (strict JSON-schema tool calls on the native Responses path). A tool is certified for strict mode only when **every** node of its schema can be verified: every object explicitly sets `additionalProperties: false` (an omission is implicitly open, and closing it would forbid every key the object never declared), every object's `required` names only keys it declares, and every node states a constraint at all — an empty schema, an array without `items`, and an open object with no declared properties all admit values the projection cannot bound, so all are refused; so is a typeless node whose only keywords annotate it (`description`, `title`) or bound one type (`minLength: 0`, `pattern: ""`), because such a node still accepts every value of every other type. Root-level `anyOf` falls back to non-strict per OpenAI's root-schema rule, while a property-level `anyOf` qualifies for strict mode when every branch is strict-expressible and the emitted schema satisfies the resolved route's requirements (on Codex Responses Lite, where every node requires an explicit `type`, unions that need a container or multi-type enclosing `type` fall back to `strict: false` with that enclosing type stated). A tool with a documented-optional argument is also sent non-strict, because strict mode would make that argument mandatory. So is a shape the projection cannot verify: a nullable `["object", "null"]` type list that is not already strict-valid, anything behind a `$ref` or `$defs`, a `properties` on a node the rewrite does not treat as an object — only a literal `type: "object"` is closed, and any other node's declared properties reach the provider unchecked — and a schema-valued `additionalProperties` whose nested object leaves one of its own properties optional, which strict enforcement still validates. Every refused tool keeps its advertised schema and is sent with `strict: false` on any route whose catalog states the capability (including `strict_tools = false`, because the native endpoint normalizes an omitted flag into strict enforcement), with one exception that changes no accepted value: a typeless node whose closed value set (`enum` or `const`) or union (`anyOf`/`oneOf`) implies a guaranteed type gets that type stated, because the provider requires an explicit type on every node even when strict enforcement is off, and one typeless node rejects the whole request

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

## Provider file reload and isolation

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
or probe exits. Creating a copy of a loaded file needs a writable config directory; if the hub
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
### Key mapping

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

## Google Interactions storage and grounding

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
  not a synthesized row (the exception in [Unknown models](../../internal/bundled/skills/operating-evener/references/providers.md#model-names)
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

The curated rows list `low`, `medium`, `high`, `xhigh`, and `max` and cannot
disable reasoning; a live roster can carry a provider-only level on top of
those (gpt-6.3-astra's `persistent`), which the ladder rule above accepts
verbatim. Codex discovery also advertises `ultra`, but Evener omits it: it is a [Codex delegation preset](https://github.com/openai/codex/blob/459a79eb85400af759e9220c7bafb4429ae07516/codex-rs/core/src/client.rs#L186), not an API effort. These rows do not change the instance's default or cheap model.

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

An authoritative roster replaces the bundled catalog. Evener neither offers
nor starts a session on a model the account omits. An empty roster or one
with no supported rows leaves the model list empty.

Settings keeps supported account models visible after a refresh even when
the user turns them all off. Their switches stay off until the user enables
them. Disabled models stay out of the picker and default selection. With all
models off, the credential check returns `no_usable_models`.

A successful model list proves that listing request only. It does not prove
generation access, quota, billing state, or that every request to a listed
model succeeds.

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

An empty or all-filtered roster cannot complete guided Copilot setup.
`no_usable_models` means the credentials work but no supported model remains
after local filtering. Check the instance's enabled models and the account's
model access, then test again. This result offers no bypass for any provider.
`unsupported` means the provider has no live check. Copilot has a live check
and never offers "continue without verification".

## Error classification

| Signal | Kind | What the user sees |
|---|---|---|
| 413 in any form; codes `context_length_exceeded`/`request_too_large`; a matching 400 message; Anthropic's "prompt is too long" | `KindContextLength` | non-retryable, provider message verbatim |
| HTTP 402 Payment Required; `usage_limit_reached`, `insufficient_quota`, Kimi's quota 403, the 429 "usage limit" phrase; hard zero-quota rejections (`QuotaFailure` with `quotaValue: 0`, `"limit: 0"` alongside `"quota"`, or `"exceeded your current quota"`); `400`/`422` quota or billing messages | `KindQuotaExceeded` | non-retryable; carries the reset time only when the provider supplies one (hard zero-quota and spent-billing errors carry no reset time and fail immediately) |
| `rate_limit_exceeded` on 429, or any other 429 | `KindRateLimit` | retryable, honors `retry-after`/`x-ratelimit-reset-*` |
| an error frame delivered on an HTTP 200 stream (flat `error` event, `response.failed`, or a gateway's `{"error": {...}}` wrap of an upstream rejection) | typed by the frame's own status | decoded and classified as if the gateway had returned that status as its response code: retryable when the wrapped status is retryable (a 5xx or statusless wrap), non-retryable when it names a permanent cause; the empty-stream sentinel stays armed for a 200 stream that closes without a single recognized event, which is permanent |
| an unrecognized/unsupported request parameter | `KindInvalidRequest` | the hint names the fix: if the bad parameter is the max-tokens field's spelling, `Hint: set max_tokens_field = "<the other spelling>"`; if it's a field the row prunes, `Hint: run evener models inspect <ref> and set fields.<name> = false`; otherwise a generic hint to run `inspect` and compare the pruned-field list against the provider's documentation |

The provider's own message is always included verbatim alongside the hint.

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
- [`Session.resolveProfileForRef`](../../agent/session.go) returns a
  candidate profile. `base.CrossProviderRef(ref)` recognizes a different
  instance prefix unless the current instance serves the entire reference
  as a model ID. For example, an OpenRouter session can keep
  `anthropic/claude-opus-5` on OpenRouter. A cross-instance reference
  uses the injected resolver when available. Otherwise `base.WithModel`
  handles the reference on the current instance.
- `model_fallbacks` and delegate model arguments use that path.
  [Plugin role preferences](subagent-runtime-contracts.md#choosing-a-delegate-model)
  can first locate a different instance through `Registry.FindModel`.
  Selecting the child's profile leaves the parent on its original model.
- `resolveModelSwitchProfile` also handles session picks that name the
  instance separately. Such a pick targets that instance even if the
  current instance serves the combined ID. At commit, the session carries
  communication overrides across providers, replaces `s.profile`,
  and rebuilds tool definitions. Once the launch prompt is frozen,
  [`refreshSystemPromptCache`](../../agent/session_prompts.go) keeps
  it intact and schedules an environment update for the next request.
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

The regression test `TestCommunicate_ToolChoiceNotForced_OnEveryRequest` and its
[experiment notes](../../agent/session_communicate_test.go) cover the request
setting; `TestBareText_RedirectsToCommunicate` covers the reporting nudge.
The general-purpose `llm/` library still supports `required` for other callers.

## Reasoning effort

One per-session knob ordered `minimal < low < medium < high < xhigh < max` —
distinct ascending tiers, not aliases, which the per-model clamp resolves to
the nearest level the model advertises. A level outside that ordering can
still be real: when the resolved row's ladder advertises a provider-only
level (gpt-6.3-astra's `persistent`), it carries no rank and passes through
unclamped, and every entry point that knows the model — the `run` and
`serve` launch checks, which refuse an unvouched level before any session
exists; session construction; restore; the runtime setter; delegate
inheritance, which decides before the descriptor freezes; and the code-mode
`llm.query` path — accepts exactly what that ladder vouches for. The ladder is
the one the startup model resolution settles, because a provider-only level
usually arrives through the live layer (the Codex roster's
`supported_reasoning_levels`) rather than the catalog: `run` and `serve`
consult the instance's live listing once when the catalog row does not vouch
the explicit level, session construction and restore judge after the live
listing has applied, and a restored level the ladder does not vouch for falls
back to unset. Restore clears a saved level only when a ladder the provider
could state rules it out: a failed listing lookup leaves the catalog row
standing in, and the saved choice survives for the next healthy start. A
provider-only level the request's model does not list never reaches the wire;
the request runs at that model's default. The vocabulary and its helpers
(`ClampReasoningEffort`, `NormalizeReasoningEffort`, `ReasoningEffortRank`)
live in `llm/types.go`; `none` and its aliases (`off`, `null`, `false`, `0`)
are the explicit off, which is distinct from leaving the knob unset.

**What a request carries.**
[`model.ResolveRequestEffort`](../../agent/internal/model/effort.go) sets
the rule for the primary request and every fallback:

| configured | model | on the request |
|---|---|---|
| anything | `reasoning = false` | nothing |
| an explicit off | any reasoning model | `none`, never replaced by a default and never clamped into a tier; the builder sends it on a model whose ladder lists an off level and omits the control otherwise |
| a level | any reasoning model | that level, clamped to the model's ladder; a provider-only level the model's ladder does not list runs at the model's default instead, whether the row states a ladder or not |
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

**Default shown in the composer.** `model/list` and the running session use
`agent.DefaultReasoningEffort` for `defaultReasoningEffort`. It reports the
tier the model declares or the adapter uses when no effort is configured.
The field is absent when Evener cannot name a tier. The order of the supported
levels says nothing about the default.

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
  add` (see [Commands](../../internal/bundled/skills/operating-evener/references/providers.md#commands) above)
  or a hand-authored `providers.toml` entry (see
  [`providers.toml`](../../internal/bundled/skills/operating-evener/references/provider-config.md#providerstoml) above).
- **A new wire protocol** — a new Go package implementing the protocol
  interfaces; out of this doc's depth, see the design spec.
- **Touching identity or routing** — there's only one identity, the instance
  name; no tag split to preserve.

## See also

- [`llm-providers.md`](../llm-providers.md) — what users see: switching, limits, costs.
- [`ollama.md`](../ollama.md) — running Evener against a local Ollama server.
- [`superpowers/specs/2026-08-28-provider-registry-design.md`](../superpowers/specs/2026-08-28-provider-registry-design.md)
  — the registry design: data model, layers, and resolution.
