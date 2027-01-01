# Environment Variables

Evener's supported environment variables are defined in `envvars`. Runtime code,
help text, and tests should refer to those rows instead of hard-coding names.
Where a row here and `envvars/envvars.go` disagree, `envvars/envvars.go` is right.

For user setup, scope, and precedence, see the public
[environment variable reference](../environment-variables.md). This contributor
reference also includes internal processes and test controls.
[Configuration knobs](config-knobs.md) is the generated cross-check of every
variable and `hub.toml` key against its doc row and consumer.

## Evener Commands

| Variable | Description |
|---|---|
| `EVENER_ALLOWED_DECISIONS` | Requires a routing choice in `output.decision` for an [object result](../automation.md#get-structured-output) with a `properties` map. Use a JSON array of strings or a comma-separated list. An empty list adds no requirement. Tool approvals are separate. |
| `EVENER_CREDENTIALS_CONFIG` | Path to `credentials.toml`. Unset means the sibling of the resolved providers-config path. |
| `EVENER_HOST_TEMP_BASES` | Session temp directories (see `TMPDIR`) are created in the first of these that serves: the system temp directory (only when other users can reach it and it is not itself a session directory), `/tmp`, then `/var/tmp`. This variable replaces that list with an OS path list (`:`-separated on POSIX) of absolute directories, and the startup crashed-scratch sweep reclaims abandoned temp directories only in those. A sandboxed session's scratch falls back to the same list (see `EVENER_SCRATCH_DIR`), so removing and sweeping scratch covers these directories too. Each entry must be an existing world-writable, world-traversable sticky directory, the same test `/tmp` has to pass; an entry that fails it is skipped. Unset means the defaults. A value that is set but empty, or that has an empty or relative entry, is refused rather than replaced by the defaults: every `evener` and `evener serve` start prints a warning naming the variable, the sweep and scratch removal skip the host temp bases, and no session temp directory is created, so an enforced sandbox cannot start and other sessions' commands keep the inherited `TMPDIR`, as they do when no base serves. POSIX platforms only. The test rig (`agent/sandbox/sandboxtest`) sets it so the `evener` processes a test starts stay inside the test's own temp root. |
| `EVENER_HUB_LISTEN_ADDR` | Server listener as `host:port`; overrides top-level `addr` in `hub.toml`, but an explicit `evener hub --addr` wins. |
| `EVENER_HUB_URL` | Client HTTP(S) origin; never a server bind setting. |
| `EVENER_LAUNCH_CONFIG_ROOT` | Root of the user launch configuration (`launch.toml` and per-project launch settings). Unset means the default config root (`$XDG_CONFIG_HOME/evener`, else `~/.config/evener`); set and empty (`EVENER_LAUNCH_CONFIG_ROOT=`) means no user layer; a relative value is refused at startup. `evener-hub` forwards the resolved root to every spawned session. |
| `EVENER_LOGIN_HEADLESS` | Overrides OpenAI login flow detection: `1` for device-code, `0` for browser. |
| `EVENER_MODEL` | Default model as `provider/model` when `--model` is omitted. |
| `EVENER_OFFLINE` | Set to `1` to keep the provider registry offline: no models.dev refresh; the provider registry can still use a newer valid local catalog cache. |
| `EVENER_OPENAI_RESPONSES_CONTINUATION` | Default OpenAI Responses continuation mode: `off` or `auto`. The default is `off`; `--openai-responses-continuation` and hub launch settings override it. On resume, an explicit launch value layers over the persisted session snapshot. `auto` is reserved for future continuation enablement and may allow provider-side storage/retention and affect provider-token/cost behavior. |
| `EVENER_PROVIDER` | Fallback provider for `llmcall` when `--provider` and `LLM_PROVIDER` are unset. |
| `EVENER_PROVIDERS_CONFIG` | Path to `providers.toml`. Unset means the default path; set and empty (`EVENER_PROVIDERS_CONFIG=`) means no user layer at all. |
| `EVENER_REASONING_EFFORT` | Default reasoning effort: `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, or `none`; a level the chosen model advertises is valid too. |
| `EVENER_STATE_DIR` | Overrides the per-invocation project/session state directory (one-shot `evener --state-dir`, hub-spawned daemons, `evener doctor`); does not override the Evener state root (see `XDG_STATE_HOME`). |
| `LLM_MODEL` | Model for `llmcall` when `--model` is unset; checked before `EVENER_MODEL`. |
| `LLM_PROVIDER` | Provider for `llmcall` when `--provider` is unset; checked before `EVENER_PROVIDER`. |

Endpoint variables are not interchangeable. `EVENER_HUB_LISTEN_ADDR` is a
`host:port` listener and may use port zero. `EVENER_HUB_URL` is a concrete HTTP(S)
origin with no credentials, query, fragment, or non-root path. TOML `public_url`
advertises an origin without changing either setting. Explicit empty listener or
client values are invalid, and retired `EVENER_HUB_ADDR` is rejected even when a replacement is set.
Disposable browser fixtures must remove inherited endpoint settings before
installing their owned `EVENER_HUB_URL`. See [hub endpoints](../internals/evener-hub-endpoints.md).

## Evener Internals

These are set or consumed by Evener-managed processes. Users normally should not
set them by hand.

| Variable | Description |
|---|---|
| `EVENER_ACP_DIAGNOSTIC_FILE` | Set by `evener hub` on a fresh ACP harness start: the file where the worker saves the diagnostic of a failed launch for the hub to record. It is not an `evener serve` flag, so an older worker ignores it, and it never reaches the harness. |
| `EVENER_HUB_SPAWNED` | Set by `evener hub` for spawned `evener serve` daemons. |
| `EVENER_HUB_TOKEN` | Bearer token a manually started `evener serve` requires; without it, serve mints one and publishes it in its rendezvous entry. |
| `EVENER_MCP_OAUTH_STORE_ROOT` | Hub-resolved host-local MCP OAuth credential store root, passed to spawned and resumed sessions and pinned outside the launch environment overlay so a launch layer's `XDG_STATE_HOME` cannot redirect it. `evener mcp --state-dir` resolves its own store and wins over a carried root. Sandboxes mask this root and `<state root>/mcp-oauth` in every sandbox mode. |
| `EVENER_RUN_DIR` | Rendezvous directory passed by `evener hub` to spawned daemons. |
| `EVENER_APPS_DIR` | Project-bound sessions export their private, persistent HTML authoring directory. It follows the conversation across workspace changes and restore. Relative tool paths still refer to the workspace. |
| `EVENER_SCRATCH_DIR` | Evener-provided private (`0700`) scratch directory for one session's working files and uploads, at `<tmp>/evener-<uid>/scratch/<root session id>/<session id>`, where `<tmp>` is the system temp directory (Evener's own `TMPDIR`, else `/tmp` on Linux). Sandboxed and unsandboxed sessions get it alike. A sandboxed session's scratch and temp directories are never strictly inside a root it can write: a base that would put one there is skipped, and so is one whose `evener-<uid>` is not a directory, is a symlink or belongs to another user. Scratch then goes in the first of the `EVENER_HOST_TEMP_BASES` directories that serves. If none does, a sandboxed session does not start and an unsandboxed one runs without scratch; see [sandbox internals](../internals/sandbox-internals.md#modes). When Evener is started by another session's command, its inherited temp directory goes with that session, so new scratch goes in another of those directories if one serves; otherwise, as inside a Linux sandbox, it goes in the inherited one and `evener` prints a warning. It is kept across the session's ends and reopened on resume: of the same directories, in the same order, the first that already holds this session's scratch is tried before the others, and one that no longer passes the checks above is skipped, whatever it holds. The base the session's last run recorded is looked in too. A session whose scratch is only in an older tree (`<base>/evener-scratch-<root session id>/<session id>`, in one of those bases or the user cache directory) reopens it there under the same checks; if it has both, it gets the one in the current layout, so files an older Evener wrote for the session after that one was made stay on disk but aren't shown, by the hub either while that older daemon runs. It is deleted when the hub archives or deletes the root session (by an explicit archive, by age, or by archiving its project) and its daemon is not running; a permanently disposed delegate lane removes its own named scratch immediately (leaving any shared parent scratch intact), and startup sweep reclaims aged unlocked empty named scratch directories. Move durable artifacts into the workspace or another durable location. An environment with no session name, or whose session scratch another process holds, gets `<tmp>/evener-<uid>/disposable/<random>` instead, removed when that environment ends. A detached shell command (`mode="detached"`) does not get the variable, because the disowned process may outlive the scratch. |

## Provider Configuration

| Variable | Description |
|---|---|
| `OPENAI_API_KEY` | OpenAI API key (`openai` instance). |
| `OPENAI_BASE_URL` | OpenAI API-key backend base URL (default `https://api.openai.com/v1`). |
| `OPENAI_CODEX_BASE_URL` | OpenAI ChatGPT/Codex backend base URL for the `openai-codex` instance (default `https://chatgpt.com/backend-api/codex`). Replaces `OPENAI_CHATGPT_BASE_URL`. |
| `OPENAI_COMPATIBLE_API_KEY` | API key for the `openai-compatible` pseudo-provider instance. |
| `OPENAI_COMPATIBLE_BASE_URL` | Base URL for the `openai-compatible` pseudo-provider instance; its presence is what makes that instance exist. |
| `OPENAI_ORG_ID` | OpenAI org header (`OpenAI-Organization`) on the `openai` instance; dropped when unset. |
| `OPENAI_PROJECT_ID` | OpenAI project header (`OpenAI-Project`) on the `openai` instance; dropped when unset. |
| `ANTHROPIC_API_KEY` | Anthropic API key (`anthropic` instance). |
| `ANTHROPIC_BASE_URL` | Anthropic API base URL override (default `https://api.anthropic.com/v1`). |
| `ANTHROPIC_COMPATIBLE_API_KEY` | API key for the `anthropic-compatible` pseudo-provider instance. |
| `ANTHROPIC_COMPATIBLE_BASE_URL` | Base URL for the `anthropic-compatible` pseudo-provider instance; its presence is what makes that instance exist. |
| `GEMINI_API_KEY` | Google Gemini API key; checked before `GOOGLE_API_KEY` (`google` instance). |
| `GOOGLE_API_KEY` | Google Gemini API key fallback. |
| `GOOGLE_BASE_URL` | Google Gemini API base URL override (default `https://generativelanguage.googleapis.com/v1beta`). Replaces `GEMINI_BASE_URL`. |
| `GOOGLE_COMPATIBLE_API_KEY` | API key for the `google-compatible` pseudo-provider instance. |
| `GOOGLE_COMPATIBLE_BASE_URL` | Base URL for the `google-compatible` pseudo-provider instance; its presence is what makes that instance exist. |
| `GOOGLE_VERTEX_PROJECT` | GCP project for the `google-vertex`/`google-vertex-anthropic` instances; required for either to exist. |
| `GOOGLE_VERTEX_LOCATION` | GCP location for the `google-vertex`/`google-vertex-anthropic` instances; required for either to exist. |
| `GOOGLE_APPLICATION_CREDENTIALS` | Path to a GCP service-account file for Application Default Credentials; the well-known ADC file also works without it. |
| `ZHIPU_API_KEY` | z.ai/Zhipu API key, used by both the `zai` and `zai-coding-plan` instances. Replaces `GLM_API_KEY`. |
| `ZAI_BASE_URL` | z.ai base URL override (default `https://api.z.ai/api/paas/v4`). Replaces `GLM_BASE_URL`. |
| `ZAI_CODING_PLAN_BASE_URL` | z.ai coding-plan base URL override (default `https://api.z.ai/api/coding/paas/v4`), for the `zai-coding-plan` instance. |
| `MOONSHOT_API_KEY` | Moonshot's platform API key (`moonshotai` instance). New name for what `KIMI_API_KEY` used to mean. |
| `MOONSHOTAI_BASE_URL` | Moonshot platform base URL override (default `https://api.moonshot.ai/v1`). |
| `KIMI_API_KEY` | Kimi coding-plan API key (`kimi-for-coding` instance, anthropic protocol). Previously held Moonshot's platform key; that is now `MOONSHOT_API_KEY`. |
| `KIMI_FOR_CODING_BASE_URL` | Kimi coding-plan base URL override (default `https://api.kimi.com/coding/v1`). Replaces `KIMI_CODING_BASE_URL`. |
| `MINIMAX_API_KEY` | MiniMax API key (`minimax` instance). |
| `MINIMAX_BASE_URL` | MiniMax API base URL override (default `https://api.minimax.io/anthropic/v1`). |
| `GROQ_API_KEY` | Groq API key (`groq` instance). |
| `GROQ_BASE_URL` | Groq base URL override (default `https://api.groq.com/openai/v1`). |
| `XAI_API_KEY` | xAI API key (`xai` instance). |
| `XAI_BASE_URL` | xAI base URL override (default `https://api.x.ai/v1`). |
| `CEREBRAS_API_KEY` | Cerebras API key (`cerebras` instance). |
| `CEREBRAS_BASE_URL` | Cerebras base URL override (default `https://api.cerebras.ai/v1`). |
| `MISTRAL_API_KEY` | Mistral API key (`mistral` instance). |
| `MISTRAL_BASE_URL` | Mistral base URL override (default `https://api.mistral.ai/v1`). |
| `TOGETHER_API_KEY` | Together AI API key (`togetherai` instance). Note the name mismatch: the key variable is `TOGETHER_API_KEY`, not `TOGETHERAI_API_KEY` — the latter does not work. |
| `TOGETHERAI_BASE_URL` | Together AI base URL override (default `https://api.together.ai/v1`; the registry id is `togetherai`). |
| `DEEPSEEK_API_KEY` | DeepSeek API key (`deepseek` instance). |
| `DEEPSEEK_BASE_URL` | DeepSeek base URL override (default `https://api.deepseek.com`, no version segment — a documented models.dev exception). |
| `OPENROUTER_API_KEY` | OpenRouter API key (`openrouter` instance). |
| `OPENROUTER_BASE_URL` | OpenRouter API base URL override (default `https://openrouter.ai/api/v1`). |
| `AWS_BEARER_TOKEN_BEDROCK` | Bedrock bearer token (`amazon-bedrock` instance). |
| `AWS_REGION` | AWS region for the `amazon-bedrock` instance; required for it to exist. |
| `AZURE_RESOURCE_NAME` | Azure OpenAI/Foundry resource name; required for the `azure` instance to exist. |
| `AZURE_API_KEY` | Azure OpenAI API key (`azure` instance). Azure has no curated default model, so a working `azure` instance for a real deployment normally still needs an explicit `providers.toml` entry (see `docs/llm-providers.md`). |
| `OLLAMA_API_KEY` | Optional API key for authenticated Ollama proxies or Ollama Cloud. Unchanged. |
| `OLLAMA_BASE_URL` | Ollama OpenAI-compatible base URL; must include `/v1`. Unchanged. |
| `OLLAMA_HOST` | Ollama canonical host; used when `OLLAMA_BASE_URL` is unset. Unchanged. |

## Inherited Environment

Evener reads or preserves these standard environment variables for path
resolution, graphical/headless detection, clipboard detection, and child
process environments.

| Variable | Description |
|---|---|
| `XDG_CACHE_HOME` | Base for Evener cache data; inherited by core-only command environments, and the sandbox overlays it alongside `~/.cache` (see [docs/sandboxing.md](../sandboxing.md#cache-isolation-and-writable-root-exceptions)). |
| `XDG_CONFIG_HOME` | Base for Evener config, skills, plugins, and MCP config discovery; inherited by core-only command environments, so a spawned `go` finds the same go env file the sandbox read. |
| `XDG_STATE_HOME` | Base for the Evener state root (`$XDG_STATE_HOME/evener`, else `$HOME/.local/state/evener`); the MCP OAuth credential store lives under that root's `mcp-oauth/`. Also the fallback in the per-invocation state-dir override chain when `EVENER_STATE_DIR` is unset. With neither `XDG_STATE_HOME` nor a home directory there is no state root and state-writing commands fail instead of using a temporary or relative directory. |
| `CARGO_HOME` | Inherited by core-only command environments. |
| `DISPLAY` | Used to auto-detect graphical sessions for OpenAI login. |
| `GOCACHE` | Inherited by core-only command environments; the sandbox overlays a configured value or, under the session-private cache strategy, redirects it into the session cache directory, `$TMPDIR/.evener-cache` (see [docs/sandboxing.md](../sandboxing.md#cache-isolation-and-writable-root-exceptions)). |
| `GOGC` | The Go collector's target for evener's own processes, read at startup before any subcommand runs. Unset or empty means evener's own target of 200, or Go's default of 100 while `evener serve` restores a session; an exported value is honored exactly as it stands and parsed by the Go runtime, including `off`, which disables collection, and `100`, which restores Go's default. |
| `GOENV` | Inherited by core-only command environments; a sandboxed session reads the go env file it names (`off` disables it) at start to find Go settings made with `go env -w` (see [docs/sandboxing.md](../sandboxing.md#cache-isolation-and-writable-root-exceptions)). |
| `GOMODCACHE` | Inherited by core-only command environments; under the session-private cache strategy the sandbox environment floor redirects it under `$TMPDIR/.evener-cache`, and under the overlay strategy it overlays a served value and redirects one the overlay does not serve (or every Go setting, when the go env file was unreadable) (see [docs/sandboxing.md](../sandboxing.md#cache-isolation-and-writable-root-exceptions)). |
| `GOPATH` | Inherited by core-only command environments; under the session-private cache strategy the sandbox environment floor puts a directory under `$TMPDIR/.evener-cache` first, keeping the ambient value after it where the spawned layer can read it (see [docs/sandboxing.md](../sandboxing.md#cache-isolation-and-writable-root-exceptions)). |
| `HOME` | Home directory fallback for state/config paths and path expansion. |
| `LANG` | Inherited by core-only command environments. |
| `NVM_DIR` | Inherited by core-only command environments. |
| `PATH` | Executable search path for local commands and child processes; a session/daemon env overrides it with the resolved login-shell PATH when available, else the inherited process PATH. The execution environment finds a program it runs without a shell, such as `git`, through the absolute entries only and skips empty and relative ones; in a sandbox a program found this way also gets a `PATH` without them. Shell commands keep the shell's own lookup. |
| `PYENV_ROOT` | Inherited by core-only command environments. |
| `RUSTUP_HOME` | Inherited by core-only command environments. |
| `SHELL` | Inherited by core-only command environments. |
| `SSH_CONNECTION` | Used to auto-detect headless OpenAI login sessions. |
| `SSH_TTY` | Used to auto-detect headless OpenAI login sessions. |
| `TERM` | Inherited by core-only command environments. |
| `TMPDIR` | Inherited by core-only command environments; a session/daemon env overrides it, sandboxed or not, with the session's temp directory, `<base>/evener-<uid>/tmp/<session id>` (`EVENER_HOST_TEMP_BASES` says which `<base>`; on macOS the system temp directory is private to the user, so temp is under `/tmp`). The directory is mode `1777` like `/tmp`, so a child that drops privileges can create files there. Other local users can read it, so secrets belong in `EVENER_SCRATCH_DIR`. Redirected language caches live in its private `.evener-cache` subdirectory. It is deleted, caches included, when the session ends, unless a detached command was given it; the startup crashed-scratch sweep removes a temp directory that is more than 24 hours old and that no live session holds, which covers those, counted from the session's end, and a crashed session's. A temp directory is always created new: while one of that name is still there, the next is `<session id>-2`, then `-3`. A detached shell command gets the temp directory when provisioned. If provisioning fails, an enforced sandbox does not start, and any other environment keeps its inherited or caller-supplied `TMPDIR` (or leaves it absent). The temp directory moves with its session across worktree switches, except that an environment a subagent shares keeps exporting the one the subagent's commands created there while the session was away. An `evener` process started from inside a session can therefore inherit a value whose directory is already gone. `evener` itself, including its `serve` and `hub` subcommands, drops a value that no longer names a directory before dispatch, leaving temp lookups on the platform default. A `serve` or `hub` daemon also drops a value that names a live session temp directory or scratch tree, because the daemon outlives the session that reclaims it. Nothing that a restored session needs may fail on that value: the artifact store tries the process temp dir and then the user cache dir, and only when both fail does full-output retention degrade to the `retention_failed` result text. A session starts either way. |
| `USER` | Inherited by core-only command environments. |
| `USERPROFILE` | Windows user profile fallback. |
| `WAYLAND_DISPLAY` | Used to auto-detect graphical sessions and clipboard support. |

## Tooling

| Variable | Description |
|---|---|
| `EVENER_FLUENCY_MODEL` | Default model for the tool-fluency development harness. |
| `EVENER_PPROF_ADDR` | Serves live `net/http/pprof` profiles from `evener serve` and `evener hub` on this loopback `host:port`; port `0` picks a free port, logged at startup. Unset disables it; a non-loopback host is refused, and an address that cannot be bound logs a warning and runs without pprof. Hub-spawned daemons inherit it. See [live profiling](performance-profiling.md#live-profiling-of-evener-serve-and-evener-hub). |
| `EVENER_RECORD_APPWIRE` | Record incoming and outgoing WebSocket frames in `appwire-frames.jsonl` under the default state root. For individual browser connections, see the hub's [`--appwire-trace` option](../evener-hub.md#trace-browser-appwire-traffic). |
| `EVENER_RECORD_HTTP` | Record requests to the hub's main mux in `hub-http.jsonl` under the hub state root. Paths under `/api/voice/` and `/api/speech/` and the exact path `/api/device-pairing` bypass recording. Treat these logs as private even with the [recorder's redactions](../../fuzz/README.md#the-opt-in-recorders). |
| `EVENER_FUZZ_RECORD` | Default for both recorders. All three switches accept `1`, `true`, `yes`, or `on`, ignoring case and surrounding whitespace. A per-recorder setting overrides the default, even when empty. Both default to off. Provider API logging is independent. |
| `EVENER_FUZZ_CAPTURE_ENV` | A nonempty value permits `./evener-dev fuzz-harvest --keep-values` on a dedicated capture host. Keep that output local and never commit it. The harvester ignores the flag only on an exact absolute path match with the default state root. Use [private input and output directories](../../fuzz/README.md#harvesting-real-traffic-into-the-corpus). |
| `EVENER_NO_USER_SKILLS` | Set to `1` to omit the operator's user-global sources: their home skills (`~/.agents/skills`), the user config skills directory, all native session plugin skills (even via `--plugin-dir`), the global MCP config (`~/.config/evener/mcp.json`), and evener-wide commands (`~/.config/evener/commands`). The tool-fluency harness uses this to limit host dependencies. Bundled skills, project skills, and `--skills-dir` remain available. Plugin hooks and other components can still load. |
