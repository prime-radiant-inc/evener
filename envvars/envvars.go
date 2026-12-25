// Package envvars defines Evener's supported environment variables.
package envvars

import (
	"os"
	"strings"
)

type Visibility string

const (
	Public    Visibility = "public"
	Internal  Visibility = "internal"
	Inherited Visibility = "inherited"
	Tooling   Visibility = "tooling"
)

type Var struct {
	Name       string
	Summary    string
	Secret     bool
	Visibility Visibility
}

func (v Var) Getenv() string {
	return os.Getenv(v.Name)
}

func (v Var) LookupEnv() (string, bool) {
	return os.LookupEnv(v.Name)
}

func (v Var) Trimmed() string {
	return strings.TrimSpace(os.Getenv(v.Name))
}

func (v Var) From(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	return getenv(v.Name)
}

func (v Var) FromTrimmed(getenv func(string) string) string {
	return strings.TrimSpace(v.From(getenv))
}

func (v Var) Setenv(value string) error {
	return os.Setenv(v.Name, value)
}

func (v Var) Unsetenv() error {
	return os.Unsetenv(v.Name)
}

func (v Var) Assignment(value string) string {
	return v.Name + "=" + value
}

var (
	EVENERACPDiagnosticFile = Var{Name: "EVENER_ACP_DIAGNOSTIC_FILE", Summary: "Set by evener-hub on a fresh ACP harness start: the file where the worker saves the diagnostic of a failed launch for the hub to record. Never reaches the harness.", Visibility: Internal}
	EVENERAllowedDecisions  = Var{Name: "EVENER_ALLOWED_DECISIONS", Summary: "Sets allowed communicate.output.decision values for workflow routing, as a JSON array or comma-separated list; not tool approval modes.", Visibility: Public}
	EVENERFluencyModel      = Var{Name: "EVENER_FLUENCY_MODEL", Summary: "Default model for the tool-fluency development harness.", Visibility: Tooling}
	EVENERHostTempBases     = Var{Name: "EVENER_HOST_TEMP_BASES", Summary: "OS path list of absolute directories that replaces /tmp and /var/tmp as the world-usable host temp bases session temp containers are created in and the startup crashed-scratch sweep walks; each must be a world-writable sticky directory. Set but empty or malformed is refused, never replaced by the defaults.", Visibility: Public}
	// EVENERHubAddr is retained only to diagnose use of the removed name;
	// it is deliberately absent from All, Find and supported environment help.
	EVENERHubAddr                     = Var{Name: "EVENER_HUB_ADDR"}
	EVENERHubListenAddr               = Var{Name: "EVENER_HUB_LISTEN_ADDR", Summary: "Hub server listener as host:port; overrides hub.toml addr.", Visibility: Public}
	EVENERHubSpawned                  = Var{Name: "EVENER_HUB_SPAWNED", Summary: "Set by evener-hub for spawned evener serve daemons.", Visibility: Internal}
	EVENERHubStateRoot                = Var{Name: "EVENER_HUB_STATE_ROOT", Summary: "Hub's resolved state root, passed to spawned sessions so their sandbox masks it.", Visibility: Internal}
	EVENERHubToken                    = Var{Name: "EVENER_HUB_TOKEN", Summary: "Bearer token a manually started evener serve requires; without it, serve mints one and publishes it in its rendezvous entry.", Secret: true, Visibility: Internal}
	EVENERHubURL                      = Var{Name: "EVENER_HUB_URL", Summary: "Hub client HTTP(S) origin for development tooling.", Visibility: Public}
	EVENERLaunchConfigRoot            = Var{Name: "EVENER_LAUNCH_CONFIG_ROOT", Summary: "Root of the user launch configuration (launch.toml and per-project launch settings). Unset means the default config root; set and empty means no user layer; a relative value is refused. evener-hub forwards the resolved root to the sessions it spawns.", Visibility: Public}
	EVENERLoginHeadless               = Var{Name: "EVENER_LOGIN_HEADLESS", Summary: "Overrides OpenAI login flow detection: 1 for device-code, 0 for browser.", Visibility: Public}
	EVENERMCPOAuthStoreRoot           = Var{Name: "EVENER_MCP_OAUTH_STORE_ROOT", Summary: "Hub-resolved host-local MCP OAuth credential store root, passed to spawned sessions and masked by their sandboxes.", Visibility: Internal}
	EVENERModel                       = Var{Name: "EVENER_MODEL", Summary: "Default model as provider/model when --model is omitted.", Visibility: Public}
	EVENERNoUserSkills                = Var{Name: "EVENER_NO_USER_SKILLS", Summary: "Set to 1 to omit the operator's user-global sources: their home skills (~/.agents/skills), user config skills directory, installed plugins' skills, global MCP servers (~/.config/evener/mcp.json), and evener-wide commands (~/.config/evener/commands). Bundled, project, and explicitly added sources remain. The tool-fluency harness sets it so eval rounds depend only on the revision under test.", Visibility: Tooling}
	EVENEROffline                     = Var{Name: "EVENER_OFFLINE", Summary: "Set to 1 to disable models.dev refresh; the provider registry can still use a newer valid local catalog cache.", Visibility: Public}
	EVENEROpenAIResponsesContinuation = Var{Name: "EVENER_OPENAI_RESPONSES_CONTINUATION", Summary: "Default OpenAI Responses continuation mode: off|auto. CLI and launch config override it.", Visibility: Public}
	EVENERPprofAddr                   = Var{Name: "EVENER_PPROF_ADDR", Summary: "Serves live net/http/pprof profiles from evener serve and evener hub on this loopback host:port (port 0 picks a free one, logged at startup); unset disables it. Hub-spawned daemons inherit it.", Visibility: Tooling}
	EVENERProvider                    = Var{Name: "EVENER_PROVIDER", Summary: "Fallback provider for llmcall when --provider and LLM_PROVIDER are unset.", Visibility: Public}
	EVENERProvidersConfig             = Var{Name: "EVENER_PROVIDERS_CONFIG", Summary: "Path to providers.toml.", Visibility: Public}
	EVENERCredentialsConfig           = Var{Name: "EVENER_CREDENTIALS_CONFIG", Summary: "Path to credentials.toml; unset means the sibling of providers.toml.", Visibility: Public}
	EVENERReasoningEffort             = Var{Name: "EVENER_REASONING_EFFORT", Summary: "Default reasoning effort: minimal|low|medium|high|xhigh|max|none.", Visibility: Public}
	EVENERRecordAppwire               = Var{Name: "EVENER_RECORD_APPWIRE", Summary: "Records raw AppWire WebSocket frames to appwire-frames.jsonl for fuzz-corpus harvesting when set to 1/true/yes/on; overrides EVENER_FUZZ_RECORD for this recorder.", Visibility: Tooling}
	EVENERRecordHTTP                  = Var{Name: "EVENER_RECORD_HTTP", Summary: "Records inbound hub HTTP requests to hub-http.jsonl for fuzz-corpus harvesting when set to 1/true/yes/on; overrides EVENER_FUZZ_RECORD for this recorder.", Visibility: Tooling}
	EVENERFuzzRecord                  = Var{Name: "EVENER_FUZZ_RECORD", Summary: "Master switch: enables the AppWire and HTTP fuzz-corpus recorders by default when set to 1/true/yes/on. A per-recorder var (EVENER_RECORD_APPWIRE/EVENER_RECORD_HTTP) overrides it. Intended for local dev; unset everywhere else.", Visibility: Tooling}
	EVENERFuzzCaptureEnv              = Var{Name: "EVENER_FUZZ_CAPTURE_ENV", Summary: "Marks a dedicated capture box so evener-fuzz-harvest --keep-values is permitted (real, unscrubbed values; local-only).", Visibility: Tooling}
	EVENERResumedForMutation          = Var{Name: "EVENER_RESUMED_FOR_MUTATION", Summary: "Set by evener-hub on a daemon it resumes to deliver a turn/start: the client mutation ID of that message.", Visibility: Internal}
	EVENERRunDir                      = Var{Name: "EVENER_RUN_DIR", Summary: "Rendezvous directory passed by evener-hub to spawned daemons.", Visibility: Internal}
	EVENERAppsDir                     = Var{Name: "EVENER_APPS_DIR", Summary: "Persistent HTML authoring directory for this session.", Visibility: Internal}
	EVENERScratchDir                  = Var{Name: "EVENER_SCRATCH_DIR", Summary: "Session-scoped private scratch directory provided to agent subprocesses.", Visibility: Internal}
	EVENERStateDir                    = Var{Name: "EVENER_STATE_DIR", Summary: "Overrides the per-invocation project/session state directory (one-shot `evener --state-dir`, hub-spawned daemons, `evener doctor`); does not override the Evener state root (see XDG_STATE_HOME).", Visibility: Public}

	LLMModel    = Var{Name: "LLM_MODEL", Summary: "Model for llmcall when --model is unset; checked before EVENER_MODEL.", Visibility: Public}
	LLMProvider = Var{Name: "LLM_PROVIDER", Summary: "Provider for llmcall when --provider is unset; checked before EVENER_PROVIDER.", Visibility: Public}

	OpenAIAPIKey         = Var{Name: "OPENAI_API_KEY", Summary: "OpenAI API key.", Secret: true, Visibility: Public}
	OpenAIBaseURL        = Var{Name: "OPENAI_BASE_URL", Summary: "OpenAI API-key backend base URL.", Visibility: Public}
	OpenAICodexBaseURL   = Var{Name: "OPENAI_CODEX_BASE_URL", Summary: "OpenAI OAuth Codex backend base URL.", Visibility: Public}
	GitHubCopilotBaseURL = Var{Name: "GITHUB_COPILOT_BASE_URL", Summary: "GitHub Copilot API base URL override.", Visibility: Public}
	OpenAIOrgID          = Var{Name: "OPENAI_ORG_ID", Summary: "OpenAI organization header for API-key requests.", Visibility: Public}
	OpenAIProjectID      = Var{Name: "OPENAI_PROJECT_ID", Summary: "OpenAI project header for API-key requests.", Visibility: Public}

	AnthropicAPIKey  = Var{Name: "ANTHROPIC_API_KEY", Summary: "Anthropic API key.", Secret: true, Visibility: Public}
	AnthropicBaseURL = Var{Name: "ANTHROPIC_BASE_URL", Summary: "Anthropic API base URL override.", Visibility: Public}
	GeminiAPIKey     = Var{Name: "GEMINI_API_KEY", Summary: "Google Gemini API key; checked before GOOGLE_API_KEY.", Secret: true, Visibility: Public}
	GoogleAPIKey     = Var{Name: "GOOGLE_API_KEY", Summary: "Google Gemini API key fallback.", Secret: true, Visibility: Public}
	GoogleBaseURL    = Var{Name: "GOOGLE_BASE_URL", Summary: "Google Gemini API base URL override.", Visibility: Public}

	GroqAPIKey           = Var{Name: "GROQ_API_KEY", Summary: "Groq API key.", Secret: true, Visibility: Public}
	GroqBaseURL          = Var{Name: "GROQ_BASE_URL", Summary: "Groq API base URL override.", Visibility: Public}
	XAIAPIKey            = Var{Name: "XAI_API_KEY", Summary: "xAI API key.", Secret: true, Visibility: Public}
	XAIBaseURL           = Var{Name: "XAI_BASE_URL", Summary: "xAI API base URL override.", Visibility: Public}
	CerebrasAPIKey       = Var{Name: "CEREBRAS_API_KEY", Summary: "Cerebras API key.", Secret: true, Visibility: Public}
	CerebrasBaseURL      = Var{Name: "CEREBRAS_BASE_URL", Summary: "Cerebras API base URL override.", Visibility: Public}
	MistralAPIKey        = Var{Name: "MISTRAL_API_KEY", Summary: "Mistral API key.", Secret: true, Visibility: Public}
	MistralBaseURL       = Var{Name: "MISTRAL_BASE_URL", Summary: "Mistral API base URL override.", Visibility: Public}
	TogetherAPIKey       = Var{Name: "TOGETHER_API_KEY", Summary: "Together AI API key.", Secret: true, Visibility: Public}
	TogetherAIBaseURL    = Var{Name: "TOGETHERAI_BASE_URL", Summary: "Together AI API base URL override.", Visibility: Public}
	DeepSeekAPIKey       = Var{Name: "DEEPSEEK_API_KEY", Summary: "DeepSeek API key.", Secret: true, Visibility: Public}
	DeepSeekBaseURL      = Var{Name: "DEEPSEEK_BASE_URL", Summary: "DeepSeek API base URL override.", Visibility: Public}
	ZhipuAPIKey          = Var{Name: "ZHIPU_API_KEY", Summary: "Z.ai (Zhipu) API key, used by both the zai and zai-coding-plan instances.", Secret: true, Visibility: Public}
	ZAIBaseURL           = Var{Name: "ZAI_BASE_URL", Summary: "Z.ai API base URL override.", Visibility: Public}
	ZAICodingPlanBaseURL = Var{Name: "ZAI_CODING_PLAN_BASE_URL", Summary: "Z.ai coding-plan base URL override.", Visibility: Public}
	MoonshotAPIKey       = Var{Name: "MOONSHOT_API_KEY", Summary: "Moonshot AI API key.", Secret: true, Visibility: Public}
	MoonshotAIBaseURL    = Var{Name: "MOONSHOTAI_BASE_URL", Summary: "Moonshot AI API base URL override.", Visibility: Public}
	KimiAPIKey           = Var{Name: "KIMI_API_KEY", Summary: "Kimi coding-plan API key (models.dev's convention).", Secret: true, Visibility: Public}
	KimiForCodingBaseURL = Var{Name: "KIMI_FOR_CODING_BASE_URL", Summary: "Kimi coding-plan base URL override.", Visibility: Public}
	MinimaxAPIKey        = Var{Name: "MINIMAX_API_KEY", Summary: "MiniMax API key.", Secret: true, Visibility: Public}
	MinimaxBaseURL       = Var{Name: "MINIMAX_BASE_URL", Summary: "MiniMax API base URL override.", Visibility: Public}
	OpenRouterAPIKey     = Var{Name: "OPENROUTER_API_KEY", Summary: "OpenRouter API key.", Secret: true, Visibility: Public}
	OpenRouterBaseURL    = Var{Name: "OPENROUTER_BASE_URL", Summary: "OpenRouter API base URL.", Visibility: Public}
	OllamaAPIKey         = Var{Name: "OLLAMA_API_KEY", Summary: "Optional API key for authenticated Ollama proxies or Ollama Cloud.", Secret: true, Visibility: Public}
	OllamaBaseURL        = Var{Name: "OLLAMA_BASE_URL", Summary: "Ollama base URL; wins over OLLAMA_HOST.", Visibility: Public}
	OllamaHost           = Var{Name: "OLLAMA_HOST", Summary: "Ollama canonical host; used when OLLAMA_BASE_URL is unset.", Visibility: Public}

	AWSBearerTokenBedrock              = Var{Name: "AWS_BEARER_TOKEN_BEDROCK", Summary: "Amazon Bedrock bearer token.", Secret: true, Visibility: Public}
	AWSRegion                          = Var{Name: "AWS_REGION", Summary: "AWS region the Bedrock endpoint is built from.", Visibility: Public}
	AzureAPIKey                        = Var{Name: "AZURE_API_KEY", Summary: "Azure OpenAI API key.", Secret: true, Visibility: Public}
	AzureResourceName                  = Var{Name: "AZURE_RESOURCE_NAME", Summary: "Azure OpenAI resource name the endpoint is built from.", Visibility: Public}
	AzureCognitiveServicesResourceName = Var{Name: "AZURE_COGNITIVE_SERVICES_RESOURCE_NAME", Summary: "Azure AI Services resource name the endpoint is built from.", Visibility: Public}
	GoogleVertexProject                = Var{Name: "GOOGLE_VERTEX_PROJECT", Summary: "Google Vertex project the endpoint is built from.", Visibility: Public}
	GoogleVertexLocation               = Var{Name: "GOOGLE_VERTEX_LOCATION", Summary: "Google Vertex location the endpoint host is built from.", Visibility: Public}
	GoogleApplicationCredentials       = Var{Name: "GOOGLE_APPLICATION_CREDENTIALS", Summary: "Path to the Google application-default credentials file; when unset, the well-known gcloud path is used.", Visibility: Public}
	CloudflareAccountID                = Var{Name: "CLOUDFLARE_ACCOUNT_ID", Summary: "Cloudflare account id the Workers AI endpoint is built from.", Visibility: Public}
	DatabricksHost                     = Var{Name: "DATABRICKS_HOST", Summary: "Databricks workspace host the endpoint is built from.", Visibility: Public}
	InfomaniakProductID                = Var{Name: "INFOMANIAK_PRODUCT_ID", Summary: "Infomaniak product id the endpoint is built from.", Visibility: Public}
	NeonAIGatewayBaseURL               = Var{Name: "NEON_AI_GATEWAY_BASE_URL", Summary: "Neon AI gateway base URL.", Visibility: Public}
	SnowflakeAccount                   = Var{Name: "SNOWFLAKE_ACCOUNT", Summary: "Snowflake account the Cortex endpoint is built from.", Visibility: Public}

	AnthropicCompatibleAPIKey  = Var{Name: "ANTHROPIC_COMPATIBLE_API_KEY", Summary: "API key for the anthropic-compatible instance.", Secret: true, Visibility: Public}
	AnthropicCompatibleBaseURL = Var{Name: "ANTHROPIC_COMPATIBLE_BASE_URL", Summary: "Required base URL for the anthropic-compatible instance.", Visibility: Public}
	GoogleCompatibleAPIKey     = Var{Name: "GOOGLE_COMPATIBLE_API_KEY", Summary: "API key for the google-compatible instance.", Secret: true, Visibility: Public}
	GoogleCompatibleBaseURL    = Var{Name: "GOOGLE_COMPATIBLE_BASE_URL", Summary: "Required base URL for the google-compatible instance.", Visibility: Public}
	OpenAICompatibleAPIKey     = Var{Name: "OPENAI_COMPATIBLE_API_KEY", Summary: "API key for the openai-compatible instance.", Secret: true, Visibility: Public}
	OpenAICompatibleBaseURL    = Var{Name: "OPENAI_COMPATIBLE_BASE_URL", Summary: "Required base URL for the openai-compatible instance.", Visibility: Public}

	XDGCacheHome   = Var{Name: "XDG_CACHE_HOME", Summary: "Base for Evener cache data.", Visibility: Inherited}
	XDGConfigHome  = Var{Name: "XDG_CONFIG_HOME", Summary: "Base for Evener config, skills, plugins, and MCP config discovery.", Visibility: Inherited}
	XDGStateHome   = Var{Name: "XDG_STATE_HOME", Summary: "Base for the Evener state root ($XDG_STATE_HOME/evener, else $HOME/.local/state/evener); also the fallback in the per-invocation state-dir override chain when EVENER_STATE_DIR is unset. With neither XDG_STATE_HOME nor a home directory there is no state root and state-writing commands fail instead of using a temporary or relative directory.", Visibility: Inherited}
	CargoHome      = Var{Name: "CARGO_HOME", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	Display        = Var{Name: "DISPLAY", Summary: "Used to auto-detect graphical sessions for OpenAI login.", Visibility: Inherited}
	GoCache        = Var{Name: "GOCACHE", Summary: "Inherited by core-only command environments; the sandbox overlays or redirects it with the other Go caches.", Visibility: Inherited}
	GoEnv          = Var{Name: "GOENV", Summary: "Names the go env file a sandboxed session reads at start to find a GOPATH set with go env -w (off disables it).", Visibility: Inherited}
	GoGC           = Var{Name: "GOGC", Summary: "The Go collector's target for evener's own processes. Unset or empty tunes it to 200; an exported value is honored as it stands and parsed by the Go runtime (off disables collection).", Visibility: Inherited}
	GoMaxProcs     = Var{Name: "GOMAXPROCS", Summary: "Processors the Go code of an evener process runs on. Unset or empty limits a session daemon (evener serve) to 4; an exported value is honored as it stands and applied by the Go runtime.", Visibility: Inherited}
	GoModCache     = Var{Name: "GOMODCACHE", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	GoPath         = Var{Name: "GOPATH", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	Home           = Var{Name: "HOME", Summary: "Home directory fallback for state/config paths and path expansion.", Visibility: Inherited}
	Lang           = Var{Name: "LANG", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	NVMDir         = Var{Name: "NVM_DIR", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	Path           = Var{Name: "PATH", Summary: "Executable search path for local commands and child processes; a session/daemon env overrides it with the resolved login-shell PATH when available, else the inherited process PATH.", Visibility: Inherited}
	PyenvRoot      = Var{Name: "PYENV_ROOT", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	RustupHome     = Var{Name: "RUSTUP_HOME", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	Shell          = Var{Name: "SHELL", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	SSHConnection  = Var{Name: "SSH_CONNECTION", Summary: "Used to auto-detect headless OpenAI login sessions.", Visibility: Inherited}
	SSHTTY         = Var{Name: "SSH_TTY", Summary: "Used to auto-detect headless OpenAI login sessions.", Visibility: Inherited}
	Term           = Var{Name: "TERM", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	TmpDir         = Var{Name: "TMPDIR", Summary: "Inherited by core-only command environments; a session/daemon env overrides it to the session scratch directory (see EVENER_SCRATCH_DIR) for a sandboxed spawn and for an unsandboxed spawn whose file tools are confined, and to a world-usable session temp container instead when an unsandboxed spawn's file tools are unconfined (POSIX platforms; elsewhere the scratch is kept) — a privilege-dropping child cannot write the private 0700 scratch. The container's leaf is world-writable and world-readable like /tmp, so it must not hold secrets; session-private intermediates belong in EVENER_SCRATCH_DIR.", Visibility: Inherited}
	User           = Var{Name: "USER", Summary: "Inherited by core-only command environments.", Visibility: Inherited}
	UserProfile    = Var{Name: "USERPROFILE", Summary: "Windows user profile fallback.", Visibility: Inherited}
	WaylandDisplay = Var{Name: "WAYLAND_DISPLAY", Summary: "Used to auto-detect graphical sessions and clipboard support.", Visibility: Inherited}
)

func All() []Var {
	return append([]Var(nil), allVars...)
}

func ByVisibility(visibility Visibility) []Var {
	var out []Var
	for _, v := range allVars {
		if v.Visibility == visibility {
			out = append(out, v)
		}
	}
	return out
}

func Find(name string) (Var, bool) {
	for _, v := range allVars {
		if v.Name == name {
			return v, true
		}
	}
	return Var{}, false
}

var allVars = []Var{
	EVENERACPDiagnosticFile,
	EVENERAllowedDecisions,
	EVENERFluencyModel,
	EVENERHostTempBases,
	EVENERHubListenAddr,
	EVENERHubSpawned,
	EVENERHubStateRoot,
	EVENERHubToken,
	EVENERHubURL,
	EVENERLaunchConfigRoot,
	EVENERLoginHeadless,
	EVENERMCPOAuthStoreRoot,
	EVENERModel,
	EVENERNoUserSkills,
	EVENEROffline,
	EVENEROpenAIResponsesContinuation,
	EVENERPprofAddr,
	EVENERProvider,
	EVENERProvidersConfig,
	EVENERCredentialsConfig,
	EVENERReasoningEffort,
	EVENERRecordAppwire,
	EVENERRecordHTTP,
	EVENERFuzzRecord,
	EVENERFuzzCaptureEnv,
	EVENERResumedForMutation,
	EVENERRunDir,
	EVENERAppsDir,
	EVENERScratchDir,
	EVENERStateDir,
	LLMModel,
	LLMProvider,
	OpenAIAPIKey,
	OpenAIBaseURL,
	OpenAICodexBaseURL,
	GitHubCopilotBaseURL,
	OpenAIOrgID,
	OpenAIProjectID,
	AnthropicAPIKey,
	AnthropicBaseURL,
	GeminiAPIKey,
	GoogleAPIKey,
	GoogleBaseURL,
	GroqAPIKey,
	GroqBaseURL,
	XAIAPIKey,
	XAIBaseURL,
	CerebrasAPIKey,
	CerebrasBaseURL,
	MistralAPIKey,
	MistralBaseURL,
	TogetherAPIKey,
	TogetherAIBaseURL,
	DeepSeekAPIKey,
	DeepSeekBaseURL,
	ZhipuAPIKey,
	ZAIBaseURL,
	ZAICodingPlanBaseURL,
	MoonshotAPIKey,
	MoonshotAIBaseURL,
	KimiAPIKey,
	KimiForCodingBaseURL,
	MinimaxAPIKey,
	MinimaxBaseURL,
	OpenRouterAPIKey,
	OpenRouterBaseURL,
	OllamaAPIKey,
	OllamaBaseURL,
	OllamaHost,
	AWSBearerTokenBedrock,
	AWSRegion,
	AzureAPIKey,
	AzureResourceName,
	AzureCognitiveServicesResourceName,
	GoogleVertexProject,
	GoogleVertexLocation,
	GoogleApplicationCredentials,
	CloudflareAccountID,
	DatabricksHost,
	InfomaniakProductID,
	NeonAIGatewayBaseURL,
	SnowflakeAccount,
	AnthropicCompatibleAPIKey,
	AnthropicCompatibleBaseURL,
	GoogleCompatibleAPIKey,
	GoogleCompatibleBaseURL,
	OpenAICompatibleAPIKey,
	OpenAICompatibleBaseURL,
	XDGCacheHome,
	XDGConfigHome,
	XDGStateHome,
	CargoHome,
	Display,
	GoCache,
	GoEnv,
	GoGC,
	GoMaxProcs,
	GoModCache,
	GoPath,
	Home,
	Lang,
	NVMDir,
	Path,
	PyenvRoot,
	RustupHome,
	Shell,
	SSHConnection,
	SSHTTY,
	Term,
	TmpDir,
	User,
	UserProfile,
	WaylandDisplay,
}

// recordTruthy reports whether an env value selects recording (1/true/yes/on,
// case-insensitive, trimmed).
func recordTruthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// RecorderEnabled reports whether a fuzz-corpus recorder gated by the per-recorder
// variable `specific` should run. An explicitly-set per-recorder value always wins
// (so it can force one recorder on or off); when that variable is unset, the
// recorder follows the EVENER_FUZZ_RECORD master switch. With nothing set, recording
// is off — the safe default for shipped binaries, CI, and production.
func RecorderEnabled(specific Var) bool {
	if raw, ok := specific.LookupEnv(); ok {
		return recordTruthy(raw)
	}
	return recordTruthy(EVENERFuzzRecord.Getenv())
}
