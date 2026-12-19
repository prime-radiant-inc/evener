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
	dir := o.dir
	if dir == "" {
		return cwd, nil
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	return filepath.Clean(dir), nil
}

// validateExplicitDir rejects a non-blank --dir that does not name an existing
// directory. Without it a stale path silently resolves the user-only launch
// config, letting a named logout act on a server from another scope.
func (o *mcpCommonOptions) validateExplicitDir() error {
	if o.dir == "" {
		return nil
	}
	dir, err := o.workingDir()
	if err != nil {
		return &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP working directory could not be resolved",
			Err:     &safeDiagnosticError{detail: "directory is unavailable", err: err},
		}
	}
	info, err := os.Stat(dir)
	if err != nil {
		detail := "directory is unavailable"
		switch {
		case errors.Is(err, os.ErrNotExist):
			detail = "directory does not exist"
		case errors.Is(err, os.ErrPermission):
			detail = "permission denied"
		}
		return &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP working directory could not be opened",
			Err:     &safeDiagnosticError{detail: detail, err: err},
		}
	}
	if !info.IsDir() {
		return &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP working directory is not a directory",
			Err:     &safeDiagnosticError{detail: "not a directory", err: os.ErrInvalid},
		}
	}
	return nil
}

// resolveConfigs resolves the shared CLI server set: trusted host and
// directory launch layers, then CLI flags as the highest-precedence layer.
func (o *mcpCommonOptions) resolveConfigs(ctx context.Context, dir string) (mcpresolve.Result, error) {
	return o.resolveConfigsInMode(ctx, dir, false)
}

func (o *mcpCommonOptions) resolveConfigsInMode(ctx context.Context, dir string, tolerantOAuth bool) (mcpresolve.Result, error) {
	return o.resolveConfigsInModeForServer(ctx, dir, tolerantOAuth, "")
}

func (o *mcpCommonOptions) resolveConfigsInModeForServer(ctx context.Context, dir string, tolerantOAuth bool, targetServer string) (mcpresolve.Result, error) {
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
		TolerantOAuth:       tolerantOAuth,
		TargetServer:        targetServer,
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
	if err := o.validateExplicitDir(); err != nil {
		return mcpauth.ResolvedServer{}, err
	}
	result, err := o.resolveConfigs(ctx, dir)
	if err != nil {
		return mcpauth.ResolvedServer{}, resolveConfigAuthError(err)
	}
	return resolvedServerFromConfigs(result.Configs, name, true)
}

// resolveServerForLogout resolves a server for local credential deletion.
// Logout discovery resolves each layer once: unavailable sign-in fields are
// omitted, unrelated fields and unrelated servers' command expressions are
// left unevaluated, and only the trusted winning declaration's URL command
// runs. An unresolved endpoint keeps its declaration's precedence so logout
// refuses it instead of falling back to a lower-priority server's credentials.
func (o *mcpCommonOptions) resolveServerForLogout(ctx context.Context, dir, name string) (mcpauth.ResolvedServer, error) {
	if err := o.validateExplicitDir(); err != nil {
		return mcpauth.ResolvedServer{}, err
	}
	// An inconclusive project root means the project layer's declaration could
	// shadow a lower-precedence server, so refuse to resolve or delete its
	// credentials. A confirmed non-repository leaves the project layer absent.
	env := execenv.NewLocalExecutionEnvironment(dir)
	if path, definitive := mcpconfig.ProjectConfigPathFreshDefinitive(env); path == "" && !definitive {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP project configuration could not be resolved",
		}
	}
	result, err := o.resolveConfigsInModeForServer(ctx, dir, true, name)
	if err != nil {
		return mcpauth.ResolvedServer{}, resolveConfigAuthError(err)
	}
	return resolvedServerFromConfigs(result.Configs, name, false)
}

func resolvedServerFromConfigs(configs []mcpconfig.ServerConfig, name string, requireOAuthEligible bool) (mcpauth.ResolvedServer, error) {
	server, ok := mcpresolve.Find(configs, name)
	if !ok {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server is not configured",
		}
	}
	if server.EndpointUnresolved {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP endpoint is invalid for OAuth",
		}
	}
	if requireOAuthEligible && !server.OAuthEligible() {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server is not eligible for OAuth",
		}
	}
	if !requireOAuthEligible && server.Type != "http" && server.Type != "sse" {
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
