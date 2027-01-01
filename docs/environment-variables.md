# Environment variables

The variables Evener reads, for setting up a shell, service or CI job. Set them in the process that starts Evener, on the machine where sessions run, and restart it after a change. Browser settings can't change them.

## Keep secrets safe

Don't put keys in command arguments, shell history, logs, prompts or launch `[env]` tables, and don't dump your environment or a credential file to diagnose access. Use the [provider connection form](connecting-a-provider.md) or a secret manager.

Setting a variable doesn't always create a provider: cloud providers also need their resource or region variables. See the [implicit provider list](llm-providers.md#the-implicit-provider-list).

## Public settings

Some non-secret values, such as paths, account IDs, custom URLs and error messages, can still be private.

### Evener behavior

None of these are secrets.

| Variable | Purpose |
| --- | --- |
| `EVENER_ALLOWED_DECISIONS` | Requires a routing choice in `output.decision` for an [object result](automation.md#get-structured-output) with a `properties` map. Use a JSON array of strings or a comma-separated list. An empty list adds no requirement. Tool approvals are separate. |
| `EVENER_HOST_TEMP_BASES` | OS path list of absolute directories that replaces the system temp directory, `/tmp` and `/var/tmp` as the places for session temp directories, for the scratch of a sandboxed session that can write the system temp directory, and for the startup cleanup of both. Each must be a world-writable sticky directory. Empty or malformed is refused. |
| `EVENER_HUB_LISTEN_ADDR` | Hub listen address, `host:port`. Overrides `addr` in `hub.toml`. |
| `EVENER_HUB_URL` | Hub origin, HTTP(S), for development tooling that connects as a client. |
| `EVENER_LAUNCH_CONFIG_ROOT` | Folder holding `launch.toml` and per-project launch settings. |
| `EVENER_LOGIN_HEADLESS` | OpenAI login flow: `1` device code, `0` browser. |
| `EVENER_MODEL` | Default model as `provider/model` when `--model` is omitted. |
| `EVENER_OFFLINE` | `1` stops the models.dev catalog refresh. A newer valid local cache is still used. |
| `EVENER_OPENAI_RESPONSES_CONTINUATION` | Default OpenAI Responses continuation mode: `off` or `auto`. |
| `EVENER_PROVIDER` | Fallback provider for `llmcall` when `--provider` and `LLM_PROVIDER` are unset. |
| `EVENER_PROVIDERS_CONFIG` | Path to `providers.toml`. |
| `EVENER_CREDENTIALS_CONFIG` | Path to `credentials.toml`. |
| `EVENER_REASONING_EFFORT` | Default reasoning effort: `minimal`, `low`, `medium`, `high`, `xhigh`, `max` or `none`; a level the chosen model advertises is valid too. |
| `EVENER_STATE_DIR` | Project and session folder for one invocation (`evener --state-dir`, hub-spawned sessions, `evener doctor`). |
| `LLM_MODEL` | Model for `llmcall` when `--model` is unset. Checked before `EVENER_MODEL`. |
| `LLM_PROVIDER` | Provider for `llmcall` when `--provider` is unset. Checked before `EVENER_PROVIDER`. |

`llmcall` is a separate program that makes one model call with no agent loop or tools. The release installer doesn't include it; `make build-llmcall` in a source checkout builds `./llmcall`.

### Provider keys and endpoints

Keys are secrets.

| Provider | Key | Base URL override |
| --- | --- | --- |
| OpenAI | `OPENAI_API_KEY` | `OPENAI_BASE_URL` |
| OpenAI Codex (OAuth) | | `OPENAI_CODEX_BASE_URL` |
| Anthropic | `ANTHROPIC_API_KEY` | `ANTHROPIC_BASE_URL` |
| GitHub Copilot | | `GITHUB_COPILOT_BASE_URL` |
| Google Gemini | `GEMINI_API_KEY`, then `GOOGLE_API_KEY` | `GOOGLE_BASE_URL` |
| Groq | `GROQ_API_KEY` | `GROQ_BASE_URL` |
| xAI | `XAI_API_KEY` | `XAI_BASE_URL` |
| Cerebras | `CEREBRAS_API_KEY` | `CEREBRAS_BASE_URL` |
| Mistral | `MISTRAL_API_KEY` | `MISTRAL_BASE_URL` |
| Together AI | `TOGETHER_API_KEY` | `TOGETHERAI_BASE_URL` |
| DeepSeek | `DEEPSEEK_API_KEY` | `DEEPSEEK_BASE_URL` |
| Z.ai (`zai`, `zai-coding-plan`) | `ZHIPU_API_KEY` | `ZAI_BASE_URL`, `ZAI_CODING_PLAN_BASE_URL` |
| Moonshot AI platform | `MOONSHOT_API_KEY` | `MOONSHOTAI_BASE_URL` |
| Kimi coding plan | `KIMI_API_KEY` | `KIMI_FOR_CODING_BASE_URL` |
| MiniMax | `MINIMAX_API_KEY` | `MINIMAX_BASE_URL` |
| OpenRouter | `OPENROUTER_API_KEY` | `OPENROUTER_BASE_URL` |
| Ollama | `OLLAMA_API_KEY` (optional, for proxies or Ollama Cloud) | `OLLAMA_BASE_URL`, else `OLLAMA_HOST` |

`OPENAI_ORG_ID` and `OPENAI_PROJECT_ID` set the organization and project headers on API-key requests.

### Cloud providers

| Variable | Secret | Purpose |
| --- | --- | --- |
| `AWS_BEARER_TOKEN_BEDROCK` | yes | Amazon Bedrock bearer token. |
| `AWS_REGION` | no | Region for the Bedrock endpoint. |
| `AZURE_API_KEY` | yes | Azure OpenAI API key. |
| `AZURE_RESOURCE_NAME` | no | Azure OpenAI resource name. |
| `AZURE_COGNITIVE_SERVICES_RESOURCE_NAME` | no | Azure AI Services resource name. |
| `GOOGLE_VERTEX_PROJECT` | no | Vertex project. |
| `GOOGLE_VERTEX_LOCATION` | no | Vertex location. |
| `GOOGLE_APPLICATION_CREDENTIALS` | no | Application-default credentials file. Unset uses the standard gcloud path. |
| `CLOUDFLARE_ACCOUNT_ID` | no | Cloudflare account for Workers AI. |
| `DATABRICKS_HOST` | no | Databricks workspace host. |
| `INFOMANIAK_PRODUCT_ID` | no | Infomaniak product ID. |
| `NEON_AI_GATEWAY_BASE_URL` | no | Neon AI gateway base URL. |
| `SNOWFLAKE_ACCOUNT` | no | Snowflake account for Cortex. |

### Protocol-compatible endpoints

| Instance | Key (secret) | Base URL (required) |
| --- | --- | --- |
| `anthropic-compatible` | `ANTHROPIC_COMPATIBLE_API_KEY` | `ANTHROPIC_COMPATIBLE_BASE_URL` |
| `google-compatible` | `GOOGLE_COMPATIBLE_API_KEY` | `GOOGLE_COMPATIBLE_BASE_URL` |
| `openai-compatible` | `OPENAI_COMPATIBLE_API_KEY` | `OPENAI_COMPATIBLE_BASE_URL` |

## Path and fallback rules

- `EVENER_PROVIDERS_CONFIG`: unset uses the default file, a path uses that file, an empty value turns the user provider layer off.
- `EVENER_CREDENTIALS_CONFIG`: unset or empty puts the store beside the providers file, or in the default config folder.
- `EVENER_LAUNCH_CONFIG_ROOT`: unset uses the default config folder, an empty value turns the user launch layer off, an absolute path replaces the folder, and a relative path is refused. The hub passes it to the sessions it starts.
- `EVENER_STATE_DIR` doesn't move the state folder. Use `XDG_STATE_HOME` for that.
- `EVENER_MODEL`, `EVENER_REASONING_EFFORT` and `EVENER_OPENAI_RESPONSES_CONTINUATION` are fallbacks. CLI flags and hub launch settings win ([Configuration](configuration.md)).
- `EVENER_OFFLINE=1` doesn't block model requests, endpoint checks, tools or MCP networking.
- Base URLs generally include the version path (DeepSeek's doesn't). `OLLAMA_BASE_URL` wins over `OLLAMA_HOST` ([Ollama](ollama.md#environment-variables)).

## Inherited host settings

| Variable | Use |
| --- | --- |
| `HOME` | Fallback for user directories. When `HOME` is unset or empty, Evener uses the home directory your account database records. A relative `HOME` names no home directory, so Evener has no default config or state base. |
| `XDG_CONFIG_HOME` | Config base, default `$HOME/.config`. Evener appends `/evener`. A relative value is ignored. With no config base at all, Evener reads and writes no user config, and never uses the working directory instead. |
| `XDG_STATE_HOME` | State base, default `$HOME/.local/state`. Evener appends `/evener`. A relative value is ignored. With no state base at all, Evener reports an error. |
| `XDG_CACHE_HOME` | Cache base. |
| `PATH`, `SHELL` | Program lookup and shell. Session commands can use the login shell's `PATH`. |
| `LANG`, `TERM`, `USER` | Inherited by core-only command environments. |
| `GOCACHE`, `GOMODCACHE`, `GOPATH`, `GOENV` | Go tooling and sandbox caches. |
| `GOGC` | Go collector target for Evener's own processes. Unset or empty means 200 (100 while a session is being restored); `off` disables collection, `100` is Go's default. |
| `CARGO_HOME`, `RUSTUP_HOME`, `NVM_DIR`, `PYENV_ROOT` | Toolchain paths inherited by core command environments. |
| `SSH_CONNECTION`, `SSH_TTY`, `DISPLAY`, `WAYLAND_DISPLAY` | Detecting a headless or graphical login. |
| `TMPDIR` | Temporary directory. Evener keeps its files under it, and gives agent commands their own (below). |

Every session gives agent commands two directories, sandboxed or not. `EVENER_SCRATCH_DIR` is private and nothing in it survives the end of session life: a permanently disposed delegate removes its own scratch immediately, and a root's scratch is deleted when archived or deleted. `TMPDIR` is removed when the session ends, and other users on the machine can read it, so secrets belong in scratch. Both are in `evener-<uid>` under the system temp directory; where that directory is private, as on macOS, `TMPDIR` is under `/tmp`. A sandboxed session that can write that directory gets both under `/tmp` or `/var/tmp` instead. If an agent's command starts `evener` inside a sandbox, that session's scratch can be inside the first session's `TMPDIR`; `evener` then warns that it is deleted with it. Detached jobs don't get the scratch directory. See [Sandboxing](sandboxing.md). If the temp directory is inside a git checkout, `evener-<uid>` holds a `.gitignore` that hides it from git.

## Credential references aren't shell exports

In provider settings, `api_key` and `credential_headers` accept `$NAME`, `${NAME:-default}` and approved `$(command)` expressions. Stored literal keys aren't expanded, and ordinary headers must not run commands. See [Model providers](llm-providers.md#credential-resolution-order).

Old variable names don't work as aliases. `KIMI_API_KEY` means the coding plan, `MOONSHOT_API_KEY` the platform, and `ZHIPU_API_KEY` replaces the old GLM names.

<a id="tooling-switch-exception"></a>

## Evaluation switch

`EVENER_NO_USER_SKILLS=1` skips home and user-config skills, global
MCP configuration, and user-global commands. Native sessions also skip
skills from every plugin, even one you name with `--plugin-dir`.
Other plugin components, including hooks, can still run. Bundled
skills, project skills, and directories added with `--skills-dir`
remain available. The variable does not restrict networking.
See [MCP](mcp.md) and [Sandboxing](sandboxing.md).
