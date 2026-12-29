# Providers and models reference

Exact behavior for inspecting, choosing and troubleshooting model connections. [Providers and models](https://evener.org/docs/llm-providers.html) is the short guide for people, and [Connecting a provider](https://evener.org/docs/connecting-a-provider.html) covers the first connection.

Related references: `use_skill(skill_name="operating-evener", doc="references/provider-config.md")` for `providers.toml` and credential order, and `use_skill(skill_name="operating-evener", doc="references/cloud-providers.md")` for Azure, Bedrock, Vertex and Google.

## Keys and sign-in

The user enters credentials themselves: in **Settings → Providers & credentials**, through `evener openai login` or `evener github-copilot login`, or through their secret manager. Do not ask them to paste a key or token into the chat, and do not write a literal key into a file or a command line.

## Inspect before changing anything

Run these on the machine that runs the session:

```sh
EVENER_OFFLINE=1 evener providers list
EVENER_OFFLINE=1 evener models inspect openai/gpt-5.6
```

The first lists instances and where each credential comes from. The second shows the endpoint, protocol, model facts and their provenance, with secrets masked. Neither proves that a request will succeed. Review custom URLs and error text before sharing output.

These contact remote services: `providers list --check`, `providers probe`, `providers add` (unless `--no-probe`) and `models refresh`. `probe --write` and `add` change `providers.toml`.

`models inspect` resolves credentials, so it runs any `$(command)` in that instance's `api_key` or `credential_headers`. `providers list` without `--check` does not.

## Commands

| Command | What it does |
| --- | --- |
| `evener models list [--provider X] [--all]` | Rows with protocol, surface, context window and where it came from, output cap, cost, effort levels, compaction threshold (`compact=<tokens>` in `NOTES`) and warnings. `--provider` naming an instance applies its live listing; the unscoped list uses the registry only. `--all` includes hidden providers, hidden rows and models without tool calling |
| `evener models inspect <ref>` | One resolved record with provenance per field, the fields the protocol would omit and the request skeleton. Works with no credential. `live_listing` says whether the live model list was applied; `context_window_verified` is true only when that list or `providers.toml` supplied the window |
| `evener models refresh [--force]` | Fetches the models.dev catalog into the local cache and prints the difference |
| `evener providers list [--check]` | Instances with base, protocol, endpoint and credential source; `--check` adds live reachability |
| `evener providers probe <instance> [--write]` | Reads the models endpoint, then sends a minimal request to `/responses` and `/chat/completions` (OpenAI protocols only). `--write` records the working protocol |
| `evener providers add <name> --base X` | Also `--base-url`, `--protocol`, `--surface`, `--var K=V`, `--api-key-env NAME`, `--credential-header K=V`, `--no-probe`. Writes the entry, then probes. With no usable credential it writes the entry, skips the probe and prints what to set |

`--credential-header` accepts only auth-scheme words such as `Bearer` and `$VARIABLE` references, with at least one reference, because command lines are visible to other processes and land in shell history.

## Built-in providers

An **instance** is a named, usable provider: every `[providers.<name>]` entry in `providers.toml`, plus each built-in provider below whose credential and required variables resolve on this machine. No `providers.toml` is needed for the built-ins.

| id | Key variable | Base URL variable (default) | Default model / cheap model |
| --- | --- | --- | --- |
| `anthropic` | `ANTHROPIC_API_KEY` | `ANTHROPIC_BASE_URL` (`https://api.anthropic.com/v1`) | `claude-opus-5` / `claude-haiku-4-5` |
| `openai-codex` | OAuth sign-in only | `OPENAI_CODEX_BASE_URL` (`https://chatgpt.com/backend-api/codex`) | `gpt-5.6` / `gpt-5.6-luna` |
| `github-copilot` | OAuth sign-in only | `GITHUB_COPILOT_BASE_URL` (`https://api.githubcopilot.com`) | `gpt-5.6-sol` / `claude-haiku-5.5` |
| `openai` | `OPENAI_API_KEY` | `OPENAI_BASE_URL` (`https://api.openai.com/v1`) | `gpt-5.6` / `gpt-4.1-nano` |
| `google` | `GEMINI_API_KEY`, then `GOOGLE_API_KEY` | `GOOGLE_BASE_URL` (`https://generativelanguage.googleapis.com/v1beta`) | `gemini-3.8-flash` / `gemini-3.5-flash-lite` |
| `groq` | `GROQ_API_KEY` | `GROQ_BASE_URL` (`https://api.groq.com/openai/v1`) | `openai/gpt-oss-120b` / `llama-3.1-8b-instant` |
| `zai` | `ZHIPU_API_KEY` | `ZAI_BASE_URL` (`https://api.z.ai/api/paas/v4`) | `glm-5.3` / `glm-4.7-flash` |
| `deepseek` | `DEEPSEEK_API_KEY` | `DEEPSEEK_BASE_URL` (`https://api.deepseek.com`, no version segment) | `deepseek-v4-pro` / `deepseek-v4-flash` |
| `openrouter` | `OPENROUTER_API_KEY` | `OPENROUTER_BASE_URL` (`https://openrouter.ai/api/v1`) | `anthropic/claude-opus-5` / `google/gemini-2.5-flash-lite` |
| `xai` | `XAI_API_KEY` | `XAI_BASE_URL` (`https://api.x.ai/v1`) | `grok-4.6` / `grok-4.3` |
| `mistral` | `MISTRAL_API_KEY` | `MISTRAL_BASE_URL` (`https://api.mistral.ai/v1`) | `mistral-medium-latest` / `ministral-3b-latest` |
| `cerebras` | `CEREBRAS_API_KEY` | `CEREBRAS_BASE_URL` (`https://api.cerebras.ai/v1`) | `gpt-oss-120b` / `gpt-oss-120b` |
| `togetherai` | `TOGETHER_API_KEY` (not `TOGETHERAI_API_KEY`) | `TOGETHERAI_BASE_URL` (`https://api.together.ai/v1`) | `moonshotai/Kimi-K3` / `openai/gpt-oss-20b` |
| `moonshotai` | `MOONSHOT_API_KEY` | `MOONSHOTAI_BASE_URL` (`https://api.moonshot.ai/v1`) | `kimi-k3` / `kimi-k2.6` |
| `kimi-for-coding` | `KIMI_API_KEY` | `KIMI_FOR_CODING_BASE_URL` (`https://api.kimi.com/coding/v1`) | `k3` / `kimi-for-coding` |
| `minimax` | `MINIMAX_API_KEY` | `MINIMAX_BASE_URL` (`https://api.minimax.io/anthropic/v1`) | `MiniMax-M3` / `MiniMax-M3.1-Flash` |
| `zai-coding-plan` | `ZHIPU_API_KEY` (same as `zai`) | `ZAI_CODING_PLAN_BASE_URL` (`https://api.z.ai/api/coding/paas/v4`) | `glm-5.3` / `glm-5.3-flash` |
| `google-vertex-anthropic` | Google application-default credentials or stored JSON | from `GOOGLE_VERTEX_LOCATION`; needs `GOOGLE_VERTEX_PROJECT` | `claude-opus-5` / `claude-haiku-4-5@20251001` |
| `google-vertex` | same | same | `gemini-3.8-flash` / `gemini-3.5-flash-lite` |
| `amazon-bedrock` | `AWS_BEARER_TOKEN_BEDROCK` | from `AWS_REGION` | `anthropic.claude-opus-5` / `anthropic.claude-haiku-4-5` |
| `azure` | `AZURE_API_KEY` | needs `AZURE_RESOURCE_NAME` | none: address as `azure/<deployment>` |
| `ollama` | `OLLAMA_API_KEY`, optional | `OLLAMA_HOST` (default `localhost`) or `OLLAMA_BASE_URL`, which wins | none, and it is never the automatic default |
| `trustedrouter` | `TRUSTEDROUTER_API_KEY` | `TRUSTEDROUTER_BASE_URL` (`https://api.trustedrouter.com/v1`) | `anthropic/claude-opus-5` / `google/gemini-2.5-flash-lite` |

`kimi-for-coding` sends a fixed `User-Agent` that its endpoint requires. For local models and their context length, see `use_skill(skill_name="operating-evener", doc="references/ollama.md")`.

Three protocol-only instances appear whenever their base URL variable is set. They have no default model and a `generic` surface; the key is optional:

| id | Protocol | Base URL variable | Key variable |
| --- | --- | --- | --- |
| `openai-compatible` | `openai-chat` | `OPENAI_COMPATIBLE_BASE_URL` | `OPENAI_COMPATIBLE_API_KEY` |
| `anthropic-compatible` | `anthropic` | `ANTHROPIC_COMPATIBLE_BASE_URL` | `ANTHROPIC_COMPATIBLE_API_KEY` |
| `google-compatible` | `google` | `GOOGLE_COMPATIBLE_BASE_URL` | `GOOGLE_COMPATIBLE_API_KEY` |

`azure-cognitive-services`, `moonshotai-cn`, `zhipuai`, `zhipuai-coding-plan`, `minimax-cn`, `minimax-coding-plan` and `minimax-cn-coding-plan` exist only through a `providers.toml` entry with `base = "<id>"`.

Ambient `GITHUB_TOKEN`, `HF_TOKEN` or `DATABRICKS_TOKEN` never create an instance.

### Default instance

`default` in `providers.toml` when set; otherwise the first instance with a default model, in the table's order above (from `anthropic` to `ollama`), then other custom instances by name, then `trustedrouter`. An entry that shadows a built-in id keeps that id's rank, except that a `trustedrouter` entry ranks by name with the custom instances. `openai-codex` ranks before `openai`, so signing in can change which instance is picked.

A `default` naming an unknown id is a load error. A `default` naming a built-in whose credential is missing here is a warning and falls back to the ranking.

## Model names

A reference is `instance/model`, split at the first slash, so the model part can contain slashes (`groq/openai/gpt-oss-120b`). A bare model name resolves against the default instance. Names are case-sensitive and there is no substring matching. Lookup also tries the name without a cloud region prefix (`us.`, `eu.`, `apac.`, `au.`, `jp.`, `global.`) or a dated suffix.

A model that matches nothing still resolves, using the provider's general capabilities, with the warning `model not in catalog`. If nothing gives it a context window, Evener assumes 128K for compaction; set `context_window` in `providers.toml` to fix that. On the `anthropic` protocol its `max_tokens` is 32000. `openai-codex` is the exception: an unknown model there is an error.

`evener models inspect <ref>` works for a built-in provider with no credential and reports `no credential`; the error appears at the first request.

When a live model list from the endpoint has usable models, the visible set is that list plus rows from the built-in overlay and `providers.toml`. If the list fails, the catalog is shown instead. GitHub Copilot's account list replaces the set entirely.

## Switching and fallbacks

- For browser commands, start with an empty native Evener composer and no attachments or chips. External harnesses handle their own messages. Use the model picker or submit `/model provider/model` in the session's composer. Use an ID from that host's list. A mid-turn choice usually queues for the turn boundary. During a quota wait, it can apply before the next retry. Verify the active model. Evener can still reject a change that would lose history.
- A new session takes its model from the form, or `model` in `launch.toml`, or `EVENER_MODEL`. A one-shot run uses `--model` or `EVENER_MODEL`.
- `model_fallbacks` (**Model fallbacks** in launch settings, or `--model-fallback` on `evener serve`) is tried in order after a permanent provider error such as 403, 404 or an exhausted quota. Ordinary rate limits are retried on the same model and do not reach the fallbacks. A fallback on another instance must have the same surface (tool and prompt family).
- Side calls (session naming, summarization) use an explicitly set `fast_cheap_model`, then the instance's `cheap_model`, then the session's model.
- `--vision-model` chooses the model that describes images the session model cannot read; `off` disables that.

## Reasoning effort

The tiers are `minimal`, `low`, `medium`, `high`, `xhigh`, and `max`.
Use `--reasoning-effort`, `EVENER_REASONING_EFFORT`, `reasoning_effort`
in `launch.toml`, or the new-session form. The daemon can adjust a
requested tier upward to the next available tier or down to the
highest if the request exceeds it. With no setting, Evener starts
with the model's default or requests `medium`. That can resolve to
`high` on a model offering only `high` and `max`. With no listed
levels a Chat Completions adapter can omit effort entirely. Check
`thread.evener.defaultReasoningEffort` before naming a default.
An absent value can mean the provider decides.

For an open session, inspect the effort picker beside the model.
Submit `/reasoning-effort high` in the composer only if it offers
`high`. The browser checks the value against the session choices.
With no argument the command selects the default on a reasoning
model. A displayed tier can reflect that default. An explicit `none`
asks to turn reasoning off. The adapter needs an off value and a
model that offers it. Otherwise it omits the control.

## Rate limits, usage limits and errors

| What the provider returns | What Evener does |
| --- | --- |
| Rate limit (429 without a usage or quota message) | Retries, honoring `retry-after`, for up to 30 minutes per model call, or within `--timeout` when set |
| Usage or quota limit with a reset time | A hub or `serve` session waits for the reset inside the turn. Switching models retries at once on the new one; sending a message retries once; **Stop** cancels. One-shot runs and their delegates fail |
| Quota or billing error with no reset time (402, `insufficient_quota`, zero quota) | Fails at once |
| Context length (413 and similar) | Compacts and retries; shown verbatim if it still fails |
| An unsupported request parameter | Fails with a hint: set `max_tokens_field`, or set `fields.<name> = false`. Compare `evener models inspect <ref>` with the provider's documentation |
| Other temporary errors | Retries up to 10 times |

The provider's own message is included with each error. A response can run indefinitely while bytes arrive; after 10 minutes of silence the attempt times out (`--provider-idle-timeout`, `provider_idle_timeout`).

A PDF read with `read_file` is rendered by the provider. If the provider or gateway cannot render PDF documents, rasterize the pages to JPEG first.

## Subscriptions

**ChatGPT/Codex** (`openai-codex`): the user runs `evener openai login`. `status` and `logout` default to the same instance; `--instance` picks another, and a custom instance can use `base = "openai-codex"`. Model discovery sends a client version, `0.888.0` by default; `codex_client_version` in `providers.toml` (**Codex client version** in the provider editor) overrides it. `gpt-6*` models default to a 272,000-token context on a subscription and offer `low` through `max` effort.

**GitHub Copilot** (`github-copilot`): the user runs `evener github-copilot login` on a github.com account. `GITHUB_TOKEN` and personal access tokens do not work, and GitHub Enterprise Server is not supported. `status` reads the local record only; `logout` deletes it but does not revoke access at GitHub. The account's model list is authoritative: if it has no model Evener can use, setup cannot finish. Images work only with `claude-haiku-5.5`. Copilot models show no dollar cost, which does not mean they are free of quota. It is a compatibility integration, not one approved by GitHub.

## Stray sign-in records

A startup notice naming `auth/<name>.json` or `auth/github-copilot/<name>.json` means the record belongs to no matching instance. After confirming with the user that it is not needed, `evener openai logout --instance <name>` or `evener github-copilot logout --instance <name>` removes it.
