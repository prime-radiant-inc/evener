package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/mcpresolve"
	"primeradiant.com/evener/internal/plugins"
)

const (
	// mcpOAuthRecordTTL matches the hub flow and challenge expiration.
	mcpOAuthRecordTTL = mcpauth.ChallengeRecordTTL
	// mcpOAuthHTTPTimeout bounds metadata, registration, token, and revocation
	// requests made by the CLI commands.
	mcpOAuthHTTPTimeout = 30 * time.Second
	// unsetMCPEnvPlaceholder stands in for an unresolved variable during
	// logout resolution. It is a valid HTTPS URL and scope token so unrelated
	// sign-in OAuth fields still parse; logout clears placeholder-bearing
	// sign-in fields and rejects an endpoint containing the placeholder rather
	// than deleting credentials for a fake endpoint.
	unsetMCPEnvPlaceholder = "https://unset-mcp-env.invalid/__evener_unset_mcp_env__"
)

// mcpCommonOptions holds the flags shared by status, login, and logout.
type mcpCommonOptions struct {
	dir            string
	stateDir       string
	stateDirSet    bool
	mcpConfigs     cmdutil.StringSliceFlag
	mcpSpecs       cmdutil.StringSliceFlag
	pluginDirs     cmdutil.StringSliceFlag
	pluginRoot     string
	enabledPlugins pluginSelectionFlag
}

func registerMCPCommonFlags(fs *flag.FlagSet, opts *mcpCommonOptions) {
	fs.StringVar(&opts.dir, "dir", "", "working directory (default: current directory)")
	fs.StringVar(&opts.stateDir, "state-dir", "", "override MCP OAuth state directory (default: XDG state root)")
	fs.Var(&opts.mcpConfigs, "mcp-config", "path to .mcp.json file (repeatable)")
	fs.Var(&opts.mcpSpecs, "mcp", "MCP server spec (repeatable, format: name:command args...)")
	fs.Var(&opts.pluginDirs, "plugin-dir", "plugin directory (repeatable)")
	fs.StringVar(&opts.pluginRoot, "plugin-root", "", "internal plugin registry root override")
	fs.Var(&opts.enabledPlugins, "enabled-plugins", "comma-separated plugin names to enable (empty selects none)")
}

func flagSetHas(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

// workingDir resolves --dir relative to the process working directory.
func (o *mcpCommonOptions) workingDir() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(o.dir)
	if dir == "" {
		return cwd, nil
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	return filepath.Clean(dir), nil
}

// resolveConfigs resolves the shared CLI server set: trusted host and
// directory launch layers, then CLI flags as the highest-precedence layer.
func (o *mcpCommonOptions) resolveConfigs(ctx context.Context, dir string) (mcpresolve.Result, error) {
	return o.resolveConfigsWithExtraEnv(ctx, dir, nil)
}

func (o *mcpCommonOptions) resolveConfigsWithExtraEnv(ctx context.Context, dir string, extraEnv map[string]string) (mcpresolve.Result, error) {
	if dir == "" {
		workingDir, err := o.workingDir()
		if err != nil {
			return mcpresolve.Result{}, err
		}
		dir = workingDir
	}
	var (
		configFiles    []string
		inlineSpecs    []string
		launchEnv      map[string]string
		pluginDirs     []string
		enabledPlugins *[]string
	)
	if err := validateLaunchConfigRoot(); err != nil {
		return mcpresolve.Result{}, &safeDiagnosticError{detail: "EVENER_LAUNCH_CONFIG_ROOT must be an absolute path", err: err}
	}
	launchRoot := delegateLaunchConfigRoot()
	if launchRoot != "" && filepath.IsAbs(launchRoot) {
		var (
			resolved launchconfig.Resolved
			err      error
		)
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			resolved, err = launchconfig.ResolveTrustedOnly(launchRoot, dir, launchconfig.Layer{})
		} else {
			resolved, err = launchconfig.ResolveUserOnly(launchRoot, launchconfig.Layer{})
		}
		if err != nil {
			return mcpresolve.Result{}, fmt.Errorf("launch config: %w", err)
		}
		configFiles = append(configFiles, resolved.Effective.MCPConfigs...)
		for _, server := range resolved.Effective.MCPs {
			inlineSpecs = append(inlineSpecs, launchconfig.MCPSpecArg(server))
		}
		launchEnv = resolved.Effective.Env
		pluginDirs = append(pluginDirs, resolved.Effective.PluginDirs...)
		enabledPlugins = resolved.Effective.EnabledPlugins
	}
	// CLI flags form a final override layer after the inherited launch files
	// and inline specs: CLI files precede CLI inline specs within that layer,
	// explicit plugin directories appear first so they win candidate
	// selection, and --enabled-plugins replaces the launch selection.
	pluginDirs = append([]string(o.pluginDirs), pluginDirs...)
	if selected := o.enabledPlugins.Value(); selected != nil {
		enabledPlugins = selected
	}
	if len(extraEnv) > 0 {
		merged := maps.Clone(launchEnv)
		if merged == nil {
			merged = make(map[string]string, len(extraEnv))
		}
		maps.Copy(merged, extraEnv)
		launchEnv = merged
	}
	return mcpresolve.Resolve(ctx, mcpresolve.Inputs{
		CWD:                 dir,
		Env:                 execenv.NewLocalExecutionEnvironment(dir),
		LaunchEnv:           launchEnv,
		MCPConfigFiles:      configFiles,
		MCPInline:           inlineSpecs,
		OverrideConfigFiles: []string(o.mcpConfigs),
		OverrideInline:      []string(o.mcpSpecs),
		PluginManager:       plugins.NewManager(o.pluginRoot),
		PluginDirs:          pluginDirs,
		EnabledPlugins:      enabledPlugins,
	})
}

func mcpOAuthConfig(cfg mcpconfig.ServerConfig) mcpauth.Config {
	if cfg.OAuth == nil {
		return mcpauth.Config{}
	}
	return *cfg.OAuth
}

// resolveServer resolves one named server to its canonical endpoint and OAuth
// configuration.
func (o *mcpCommonOptions) resolveServer(ctx context.Context, dir, name string) (mcpauth.ResolvedServer, error) {
	result, err := o.resolveConfigs(ctx, dir)
	if err != nil {
		return mcpauth.ResolvedServer{}, resolveConfigAuthError(err)
	}
	return resolvedServerFromConfigs(result.Configs, name)
}

// resolveServerForLogout resolves a server for local deletion even when
// sign-in-only OAuth fields reference absent variables: unresolved expansion
// variables are substituted with a placeholder so unrelated config entries can
// parse and local records can still be removed. Placeholder-bearing sign-in
// OAuth fields are cleared before best-effort revocation, while a placeholder
// in the endpoint itself is rejected so a fake endpoint never deletes another
// server's credentials.
func (o *mcpCommonOptions) resolveServerForLogout(ctx context.Context, dir, name string) (mcpauth.ResolvedServer, error) {
	extra := make(map[string]string)
	for {
		result, err := o.resolveConfigsWithExtraEnv(ctx, dir, extra)
		if err != nil {
			if addMissingMCPEnv(extra, err.Error()) {
				continue
			}
			return mcpauth.ResolvedServer{}, resolveConfigAuthError(err)
		}
		if raw, ok := mcpresolve.Find(result.Configs, strings.TrimSpace(name)); ok &&
			strings.Contains(raw.URL, unsetMCPEnvPlaceholder) {
			return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
				Kind:    mcpauth.ErrKindConfiguration,
				Message: "MCP endpoint is invalid for OAuth",
			}
		}
		server, findErr := resolvedServerFromConfigs(result.Configs, name)
		if findErr == nil {
			sanitizeLogoutOAuthConfig(&server.OAuth)
			return server, nil
		}
		if addMissingMCPEnv(extra, result.Warnings...) {
			continue
		}
		return mcpauth.ResolvedServer{}, findErr
	}
}

func sanitizeLogoutOAuthConfig(cfg *mcpauth.Config) {
	if cfg == nil {
		return
	}
	if strings.Contains(cfg.ClientID, unsetMCPEnvPlaceholder) {
		cfg.ClientID = ""
		cfg.ClientSecret = ""
	} else if strings.Contains(cfg.ClientSecret, unsetMCPEnvPlaceholder) {
		cfg.ClientSecret = ""
	}
	if strings.Contains(cfg.ClientMetadataURL, unsetMCPEnvPlaceholder) {
		cfg.ClientMetadataURL = ""
	}
	if strings.Contains(cfg.RedirectURI, unsetMCPEnvPlaceholder) {
		cfg.RedirectURI = ""
	}
	if len(cfg.Scopes) > 0 {
		scopes := cfg.Scopes[:0]
		for _, scope := range cfg.Scopes {
			if !strings.Contains(scope, unsetMCPEnvPlaceholder) {
				scopes = append(scopes, scope)
			}
		}
		cfg.Scopes = scopes
	}
}

func addMissingMCPEnv(missing map[string]string, texts ...string) bool {
	added := false
	for _, text := range texts {
		for _, match := range missingEnvInWarningPattern.FindAllStringSubmatch(text, -1) {
			if len(match) == 2 && match[1] != "" {
				if _, exists := missing[match[1]]; !exists {
					missing[match[1]] = unsetMCPEnvPlaceholder
					added = true
				}
			}
		}
	}
	return added
}

var missingEnvInWarningPattern = regexp.MustCompile(`environment variable "([^"]+)" is not set`)

func resolvedServerFromConfigs(configs []mcpconfig.ServerConfig, name string) (mcpauth.ResolvedServer, error) {
	server, ok := mcpresolve.Find(configs, strings.TrimSpace(name))
	if !ok {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server is not configured",
		}
	}
	if !server.OAuthEligible() {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server is not eligible for OAuth",
		}
	}
	endpoint, err := mcpauth.CanonicalEndpoint(server.URL)
	if err != nil {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP endpoint is invalid for OAuth",
			Err:     err,
		}
	}
	oauthCfg := mcpOAuthConfig(server)
	return mcpauth.ResolvedServer{
		Name:        server.Name,
		Endpoint:    endpoint,
		Transport:   server.Type,
		Headers:     maps.Clone(server.Headers),
		Fingerprint: mcpauth.EndpointFingerprint(endpoint, &oauthCfg),
		OAuth:       oauthCfg,
	}, nil
}

// mcpCLIRuntime holds the host-local store, token manager, and authenticator
// shared by the MCP CLI commands.
type mcpCLIRuntime struct {
	store      *mcpauth.Store
	tokens     *mcpauth.TokenManager
	auth       *mcpauth.Authenticator
	httpClient *http.Client
}

func openMCPCLIRuntime(opts *mcpCommonOptions) (*mcpCLIRuntime, error) {
	root, err := resolveMCPCLIStoreRoot(opts.stateDir, opts.stateDirSet)
	if err != nil {
		return nil, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP credential store root could not be resolved",
			Err:     err,
		}
	}
	store, err := mcpauth.OpenStore(root)
	if err != nil {
		cause := err
		if mcpauth.SafeDiagnostic(err) == "" && errors.Is(err, os.ErrPermission) {
			cause = &safeDiagnosticError{detail: "permission denied", err: err}
		}
		return nil, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP credential store could not be opened",
			Err:     cause,
		}
	}
	httpClient := &http.Client{Timeout: mcpOAuthHTTPTimeout}
	tokens := mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{HTTPClient: httpClient})
	auth := mcpauth.NewAuthenticator(store, httpClient)
	auth.Manager = tokens
	return &mcpCLIRuntime{store: store, tokens: tokens, auth: auth, httpClient: httpClient}, nil
}

// safeDiagnosticError carries a pre-sanitized, secret-free diagnostic for
// local CLI store and configuration errors.
type safeDiagnosticError struct {
	detail string
	err    error
}

func (e *safeDiagnosticError) Error() string { return e.detail }

func (e *safeDiagnosticError) Unwrap() error { return e.err }

func resolveConfigAuthError(err error) *mcpauth.AuthError {
	cause := err
	if safeMCPDiagnostic(err) == "" {
		switch {
		case errors.Is(err, os.ErrNotExist):
			cause = &safeDiagnosticError{detail: "configuration file not found", err: err}
		case errors.Is(err, os.ErrPermission):
			cause = &safeDiagnosticError{detail: "permission denied", err: err}
		default:
			if syntaxErr, ok := errors.AsType[*json.SyntaxError](err); ok {
				cause = &safeDiagnosticError{detail: fmt.Sprintf("invalid JSON syntax at byte offset %d", syntaxErr.Offset), err: err}
			} else if typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
				cause = &safeDiagnosticError{detail: fmt.Sprintf("invalid JSON type at byte offset %d", typeErr.Offset), err: err}
			}
		}
	}
	return &mcpauth.AuthError{
		Kind:    mcpauth.ErrKindConfiguration,
		Message: "MCP server configuration could not be resolved",
		Err:     cause,
	}
}

func safeMCPDiagnostic(err error) string {
	if err == nil {
		return ""
	}
	if detail := mcpauth.SafeDiagnostic(err); detail != "" {
		return detail
	}
	if safeErr, ok := errors.AsType[*safeDiagnosticError](err); ok && safeErr.detail != "" {
		return safeErr.detail
	}
	return ""
}

// sanitizeMCPError reduces operational failures to their structured AuthError
// description plus any explicitly allowlisted safe store/config diagnostic,
// so raw authorization-server bodies, tokens, secrets, and record paths never
// reach command output.
func sanitizeMCPError(err error) error {
	if err == nil {
		return nil
	}
	if authErr, ok := errors.AsType[*mcpauth.AuthError](err); ok {
		message := authErr.Message
		if message == "" {
			message = "MCP OAuth request failed"
		}
		if detail := safeMCPDiagnostic(authErr.Err); detail != "" && !strings.Contains(message, detail) {
			message = message + ": " + detail
		}
		return &mcpauth.AuthError{Kind: authErr.Kind, Message: message}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return errors.New("MCP command interrupted")
	}
	return errors.New("MCP command failed")
}

// mcpWriterFlusher flushes writers that buffer, so printed authorize fields
// reach a supervising subprocess before stdin is read.
type mcpWriterFlusher interface {
	Flush() error
}

func flushMCPWriter(w io.Writer) {
	if flusher, ok := w.(mcpWriterFlusher); ok {
		_ = flusher.Flush()
	}
}

func printMCPFlagUsage(stderr io.Writer, fs *flag.FlagSet, usage, summary string) {
	_, _ = fmt.Fprintf(stderr, "Usage: %s\n\n%s\n\nFlags:\n", usage, summary)
	fs.PrintDefaults()
}
