# Naming conventions for serialized identifiers

This document is the canonical reference for how evener names identifiers
that cross a serialization boundary (JSON payloads, TOML config files,
CLI flags). A linter (see [Enforcement](#enforcement)) enforces it.

It does **not** cover file names on disk, Go identifier naming,
internal-only struct field names (no JSON/TOML tags), browser-side
`localStorage` keys, or environment variable names (already
SHOUTING_SNAKE per shell convention).

## The rule

> **JSON is snake_case. TOML is snake_case. CLI flags are kebab-case.**

| Surface | Casing | Example |
|---|---|---|
| JSON | `snake_case` | `"reasoning_effort": "medium"` |
| TOML | `snake_case` | `reasoning_effort = "medium"` |
| CLI flag | `kebab-case` | `--reasoning-effort medium` |

## Why these choices

The center of gravity is upstream LLM providers. Four of the five we
talk to use snake_case on the wire: OpenAI (`finish_reason`),
Anthropic (`has_more`, `last_id`), Ollama, and OpenRouter. Only Google
Gemini uses camelCase (`displayName`). Evener transcripts and audit
logs sit right next to those provider responses; matching snake_case
keeps the eye honest when reading raw JSON. The codebase already
leans this way: camelCase JSON is confined to AppWire/device voice contracts,
the Google adapter, and the upstream `mcpServers` key.

TOML matches JSON so the same conceptual field reads identically in a
session save file and a launch config. Only the CLI diverges, because
hyphens are the universal Unix flag style.

An earlier draft proposed camelCase JSON everywhere on the strength of
AppWire interoperability. That underweighted the providers, which
collectively outnumber AppWire fields. This revision backs off.

## Surface map

| Surface | Where | Casing |
|---|---|---|
| AppWire protocol | `appwire/`, `cmd/evener-hub/internal/appsource/`, `internal/appserver/`, `server/appwire_*.go` | camelCase (wire compatibility) |
| Device voice controls, journal and presentation projections | Explicit voice files/fields listed in `.golangci-appwire.yml` | camelCase (wire and persisted-record contract) |
| Provider request/response shapes | `llm/providers/*/` | per provider (snake_case for OpenAI/Anthropic/Ollama/OpenRouter; camelCase for Google) |
| Other hub REST/SSE JSON | `cmd/evener-hub/`, `hubapi/`, `server/` | snake_case |
| Rendezvous files (`~/.local/state/evener/run/*.json`) | `rendezvous/` | snake_case |
| Session save files | `agent/session.go`, `agent/transcript/` | snake_case |
| Hub config (`~/.config/evener/hub.toml`) | `cmd/evener-hub/config.go` | snake_case |
| Launch config (`~/.config/evener/launch.toml`, `.evener/launch.toml`) | `internal/launchconfig/` | snake_case |
| Project meta (`~/.config/evener/projects/<id>/meta.toml`) | `internal/launchconfig/` | snake_case |
| `evener` CLI flags | `cmd/evener/`, `cmd/evener-hub/`, `cmd/llmcall/` | kebab-case |

Go struct tags follow the rule directly: `json:"snake_case"` and
`toml:"snake_case"`. Field names in Go source stay idiomatic Go
(`ReasoningEffort`, not our concern); only the tag value is governed by
this document.

## Same field, three names

The same conceptual setting can appear on all three surfaces. Because
JSON and TOML now agree, only the CLI's hyphens differ.

| Concept | CLI flag | TOML key / JSON field |
|---|---|---|
| Reasoning effort level | `--reasoning-effort` | `reasoning_effort` |
| Extra plugin directory | `--plugin-dir` (repeatable) | `plugin_dirs` (array) |
| Extra skills directory | `--skills-dir` (repeatable) | `skills_dirs` (array) |
| Path to `.mcp.json` | `--mcp-config` (repeatable) | `mcp_configs` (array) |
| Automatic compaction trigger | `--compact-at-percent` | `compact_at_percent` |
| Max tool rounds per input | `--max-rounds` | `max_rounds` |
| Max subagent nesting depth | `--max-subagent-depth` | `max_subagent_depth` |
| Max concurrent delegate turns | `--max-concurrent-delegates` | `max_concurrent_delegate_turns` |
| Max retained terminal delegate records | `--max-retained-terminal` | `max_retained_terminal` |
| AppWire replay buffer size | `--app-replay-size` | `app_replay_size` |

Note the CLI singular form (`--plugin-dir`, repeatable) pairs with a
TOML/JSON plural array (`plugin_dirs = [...]`). That is intentional:
it reads naturally in both surfaces.

## Exceptions

Wire contracts have narrowly scoped exceptions:

- **AppWire protocol code is camelCase.** Any implementation that
  participates in the AppWire protocol uses camelCase,
  matching the protocol definition under `appwire/`. That
  covers:
  - `appwire/` — the protocol definition itself
    (`clientInfo`, `protocolVersion`, `turnId`, `itemId`).
  - `cmd/evener-hub/internal/appsource/` — clients of the AppWire protocol.
  - `internal/appserver/` — the AppWire server implementation, which
    speaks the same wire format back to clients.
  - `server/appwire_*.go` — the hub's AppWire runtime glue, which
    threads AppWire payloads through the hub.
  Casing here is non-negotiable: changing it breaks wire compatibility
  with AppWire clients.
- **Device voice controls, journal records and presentation projections are
  camelCase.** The exact hub files are `voice_bridge.go`, `voice_http.go`,
  `voice_http_test.go`, `e2e_voice_presentation_test.go`,
  `internal/hubcore/voice_journal.go` and
  `internal/hubcore/voice_journal_presentation_test.go`, all under
  `cmd/evener-hub/`. The agent's `internal/model/replay/input.go` and its
  ordinary/live tests project `inputId` with the same contract. The live
  test's tool-result fields remain snake_case, as do upstream provider
  frames in `cmd/evener-hub/voice_realtime.go`. Do not change persisted or
  wire fields just to satisfy the default package-level naming rule.
- **`llm/providers/*/` follows each provider's wire format.** OpenAI,
  Anthropic, Ollama, and OpenRouter use snake_case (`finish_reason`,
  `display_name`, `has_more`). Google Gemini uses camelCase
  (`displayName`). These are wire formats owned by the provider.
- **`mcpServers` mirrors the upstream `.mcp.json` format.** The few
  `json:"mcpServers"` tags (for example in `agent/mcpconfig/` and
  `agent/plugin/`) keep that spelling and opt out with a trailing
  `//nolint:tagliatelle // upstream .mcp.json key spelling` comment.

Plus the usual trivial cases: `inspo/codex/**` is skipped entirely
(vendored reference code), and single-word keys (`model`, `name`,
`addr`, `version`) are case-invariant.

**Session launch uses the AppWire exception**: the hub's typed
`thread/start` method carries protocol fields such as `launchOverrides`,
`reasoningEffort`, and `nonInteractive`, which follow the AppWire
camelCase wire format described above. There is no REST launch payload to
maintain alongside it; the SPA uses this AppWire method.


## Enforcement

Two standard gates enforce the convention:

- **Go struct tags** — golangci-lint's `tagliatelle` linter (configured in
  `.golangci.yml`) requires snake_case `json`/`toml` tags by default,
  camelCase `json` tags in the appwire-adjacent packages (per-package
  overrides), and nothing under `llm/providers/` (excluded; upstream owns
  the casing). A single field can opt out with a trailing
  `//nolint:tagliatelle // <reason>` comment.

  `server/appwire_*.go` and the listed voice shapes are camelCase too, but
  share packages with snake_case code, and tagliatelle's overrides are
  per-package. That half lives in `.golangci-appwire.yml`, a second config
  that checks camelCase only in the delegated files/fields;
  `make lint-golangci` runs it after the main sweep. The live presentation
  test's three snake_case tool-result fields remain under the main pass.
  The build-tagged
  sources (`//go:build evenerfuzz` / `eval`) are linted the same way, by a
  tagliatelle pass under each tag inside `make lint-evenerfuzz` /
  `make lint-eval` — the tag-free run does not compile them, so it cannot
  see their tags.
- **TOML data files** — `cmd/evener-tomlcheck` checks every TOML key and
  table name for snake_case. A single key can opt out with a
  `# evener:naming-ignore` marker on the immediately preceding line.

A `cmd/evener-*` directory other than `cmd/evener`, `cmd/evener-hub` and
`cmd/evener-doctor` is a library package, not a program: it exports a `Run`, and
a `main` elsewhere dispatches it. The dev tools (tomlcheck, internalcheck,
fuzzcov, fuzzregistry, transcript-v2-upgrade, the dev binary itself) are
dispatched by `cmd/evener-dev/bin`, and the gates run the dev binary's own
subcommands through `cmd/evener-dev/gatebin`; `cmd/evener-migrate` is reached as
`evener migrate`, dispatched by `cmd/evener/main.go`. So
`go run ./cmd/evener-tomlcheck` fails with "is not a main package"; run
`go run ./cmd/evener-dev/bin tomlcheck` instead, or the covering `make` target.

Run locally:

```bash
make lint-golangci   # struct tags (and everything else golangci covers)
make lint-naming     # TOML data files
```

The Make lint targets use a worktree-scoped golangci-lint cache, so findings
under `llm/providers/` or `server/appwire_` are evaluated against this tree's
paths rather than a sibling checkout's. If an external invocation still uses
the global cache, `make lint-cache-clean` clears only the Make-managed cache;
use that invocation's own cache-clean command for its global cache.

## Adding a new surface

When you add a new TOML config file, JSON payload, or CLI flag:

1. **Default is snake_case JSON, snake_case TOML, kebab-case CLI.**
   Only deviate if an upstream protocol forces your hand; if so, add a
   row to [Exceptions](#exceptions).
2. **Apply it to every field.** Mixed casing inside one surface is
   worse than the wrong casing applied uniformly.
3. **If the same field crosses CLI and JSON/TOML, add a row** to the
   [Same field, three names](#same-field-three-names) table so future
   contributors don't "normalize" the CLI hyphens away.
4. **Run the linter** before opening the PR.

## See also

- `agent/session.go`, `agent/transcript/` — snake_case JSON examples
  (`session_id`, `working_dir`, `plugin_dirs`).
- `internal/launchconfig/` — snake_case TOML examples
  (`reasoning_effort`, `max_rounds`, `app_replay_size`).
- `appwire/` — camelCase JSON examples for the AppWire
  carve-out (`clientInfo`, `protocolVersion`, `pluginDirs`).
- `cmd/evener/main.go` — kebab-case CLI flag examples
  (`--reasoning-effort`, `--max-rounds`).
