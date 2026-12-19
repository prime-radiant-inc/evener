package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/mcpprobe"
	"primeradiant.com/evener/cmdutil"
)

// mcpStatusProbeTimeout overrides mcpprobe's per-server probe bound when
// non-zero; production leaves it zero (using mcpprobe's default 3s bound)
// while tests shrink it to exercise detached slow-refresh draining fast.
var mcpStatusProbeTimeout time.Duration

type mcpStatusRow struct {
	Name            string
	Transport       string
	Status          string
	OAuth           string
	PendingScopes   []string
	DeniedScopeSets [][]string
	ErrorCode       string
	ErrorDetail     string
	ProbeError      string
}

func runMCPStatus(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts mcpCommonOptions
	registerMCPCommonFlags(fs, &opts)
	fs.Usage = func() {
		printMCPFlagUsage(stderr, fs,
			"evener mcp status [flags]",
			"Show configured MCP servers and their auth state.\n"+
				"Each row is space-separated key=value fields; name is URL query-escaped so names\n"+
				"with whitespace or control characters stay one token and decode with query unescaping.")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := cmdutil.CheckLegacyDataDirs(); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return unexpectedArguments(fs)
	}
	opts.stateDirSet = flagSetHas(fs, "state-dir")

	if err := opts.validateExplicitDir(); err != nil {
		return sanitizeMCPError(err)
	}
	dir, err := opts.workingDir()
	if err != nil {
		return sanitizeMCPError(err)
	}
	result, err := opts.resolveConfigs(context.Background(), dir)
	if err != nil {
		return sanitizeMCPError(resolveConfigAuthError(err))
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stopSignals()
	if ctx.Err() != nil {
		return mcpStatusInterrupted()
	}
	hasOAuthServer := false
	for _, cfg := range result.Configs {
		if cfg.OAuthEligible() {
			hasOAuthServer = true
		}
	}
	var (
		runtime  *mcpCLIRuntime
		storeErr error
	)
	if hasOAuthServer {
		runtime, storeErr = openMCPCLIRuntime(&opts)
	}
	if runtime != nil {
		defer func() {
			drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runtime.auth.RefreshDrainTimeout())
			defer cancel()
			_ = runtime.auth.WaitPendingRefreshes(drainCtx)
		}()
	}
	if ctx.Err() != nil {
		return mcpStatusInterrupted()
	}

	var probeResults []mcpprobe.Result
	probeConfigs := resolveStatusProbeConfigs(result.Configs, dir)
	probeOptions := mcpprobe.ProbeOptions{}
	if launchPath, ok := result.LaunchEnv["PATH"]; ok {
		probeOptions.LookupPath = statusProbeLookupPath(launchPath, dir)
	}
	if runtime != nil {
		probeOptions.Auth = runtime.auth
		probeOptions.Timeout = mcpStatusProbeTimeout
	}
	probeResults = mcpprobe.Probe(ctx, probeConfigs, probeOptions)
	if ctx.Err() != nil {
		return mcpStatusInterrupted()
	}
	rows := make([]mcpStatusRow, 0, len(result.Configs))
	for i, cfg := range result.Configs {
		row := mcpStatusRow{
			Name:      cfg.Name,
			Transport: probeResults[i].Transport,
			Status:    probeResults[i].Status,
			// Non-OAuth servers have no OAuth state.
			OAuth:      "none",
			ProbeError: probeResults[i].Error,
		}
		if cfg.OAuthEligible() {
			if runtime == nil {
				row.OAuth = "error"
				row.ErrorCode = "status_unreadable"
				row.ErrorDetail = sanitizeMCPError(storeErr).Error()
			} else {
				fillMCPCLIOAuthRow(ctx, runtime, &row, cfg, probeResults[i])
			}
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b mcpStatusRow) int {
		return cmp.Compare(a.Name, b.Name)
	})
	for _, row := range rows {
		line := fmt.Sprintf("name=%s transport=%s status=%s oauth=%s", encodeMCPStatusName(row.Name), row.Transport, row.Status, row.OAuth)
		if len(row.PendingScopes) > 0 {
			line += " pending_scopes=" + strings.Join(row.PendingScopes, ",")
		}
		if denied := formatMCPDeniedScopeSets(row.DeniedScopeSets); denied != "" {
			line += " denied_scopes=" + denied
		}
		if row.ErrorCode != "" {
			line += " error=" + row.ErrorCode
		}
		_, _ = fmt.Fprintln(stdout, line)
	}
	flushMCPWriter(stdout)
	var emittedWarning bool
	for _, warning := range result.Warnings {
		if strings.TrimSpace(warning) == "" {
			continue
		}
		_, _ = fmt.Fprintf(stderr, "warning=config: %s\n", warning)
		emittedWarning = true
	}
	for _, row := range rows {
		detail := row.ErrorDetail
		if row.ProbeError != "" {
			if detail != "" {
				detail += "; " + row.ProbeError
			} else {
				detail = row.ProbeError
			}
		}
		if detail != "" {
			_, _ = fmt.Fprintf(stderr, "warning=%s: %s\n", encodeMCPStatusName(row.Name), detail)
			emittedWarning = true
		}
	}
	if emittedWarning {
		flushMCPWriter(stderr)
	}
	if ctx.Err() != nil {
		return mcpStatusInterrupted()
	}
	return nil
}

// resolveStatusProbeConfigs anchors relative stdio commands at dir, the
// selected working directory, so `evener mcp status --dir <project>` probes a
// project's ./bin/server in that checkout instead of against the invoking
// shell's cwd. Bare command names keep PATH lookup and absolute paths stay as
// written.
func resolveStatusProbeConfigs(configs []mcpconfig.ServerConfig, dir string) []mcpconfig.ServerConfig {
	probeConfigs := slices.Clone(configs)
	for i := range probeConfigs {
		cfg := &probeConfigs[i]
		if cfg.Type != "" && cfg.Type != "stdio" {
			continue
		}
		if cfg.Command == "" || filepath.IsAbs(cfg.Command) || !strings.ContainsRune(cfg.Command, filepath.Separator) {
			continue
		}
		cfg.Command = filepath.Join(dir, cfg.Command)
	}
	return probeConfigs
}

// statusProbeLookupPath resolves bare stdio command names against the launch
// environment's PATH, anchoring relative and empty PATH entries to dir, the
// selected working directory, so a project-local bin directory is checked in
// the checkout being inspected. Absolute PATH entries stay as written and
// direct executable checks keep the launcher's rules for commands expressed as
// paths.
func statusProbeLookupPath(launchPath, dir string) func(string) (string, error) {
	anchored := anchorStatusProbePath(launchPath, dir)
	return func(name string) (string, error) {
		if name == "" || strings.ContainsRune(name, filepath.Separator) {
			return exec.LookPath(name)
		}
		if resolved, ok := execenv.LookPathInPathValue(name, anchored); ok {
			return resolved, nil
		}
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
}

// anchorStatusProbePath rewrites every relative or empty PATH entry to dir.
// An empty entry names the launch working directory, which is dir; absolute
// entries are unchanged.
func anchorStatusProbePath(launchPath, dir string) string {
	if launchPath == "" {
		return ""
	}
	entries := filepath.SplitList(launchPath)
	anchored := make([]string, len(entries))
	for i, entry := range entries {
		switch {
		case entry == "":
			anchored[i] = dir
		case filepath.IsAbs(entry):
			anchored[i] = entry
		default:
			anchored[i] = filepath.Join(dir, entry)
		}
	}
	return strings.Join(anchored, string(os.PathListSeparator))
}

// mcpStatusInterrupted reports the signal-derived exit status for an
// interrupted status run after its deferred refresh drain settles.
func mcpStatusInterrupted() error {
	return subcommandExitError(exitCodeForSignal(os.Interrupt))
}

// encodeMCPStatusName encodes a configured server name as one status token.
// URL query escaping leaves ordinary names byte-identical and gives parsers a
// reversible decoding via url.QueryUnescape for spaces and control characters.
func encodeMCPStatusName(name string) string {
	return url.QueryEscape(name)
}

// fillMCPCLIOAuthRow combines the stored credential state, live probe outcome,
// and current challenge record into the displayed OAuth row. Per-server read
// failures degrade only that row instead of aborting output for healthy rows.
func fillMCPCLIOAuthRow(ctx context.Context, runtime *mcpCLIRuntime, row *mcpStatusRow, cfg mcpconfig.ServerConfig, probe mcpprobe.Result) {
	endpoint, err := mcpauth.CanonicalEndpoint(cfg.URL)
	if err != nil {
		row.OAuth = "error"
		row.ErrorCode = "invalid_endpoint"
		row.ErrorDetail = "MCP endpoint is invalid for OAuth"
		return
	}
	oauthCfg := mcpOAuthConfig(cfg)
	fingerprint := mcpauth.EndpointFingerprint(endpoint, &oauthCfg)
	status, statusErr := runtime.tokens.StatusForConfig(ctx, endpoint, oauthCfg)
	challenge, challengeErr := runtime.store.LoadLiveChallenge(endpoint, fingerprint, time.Now())
	if statusErr != nil {
		row.OAuth = "error"
		row.ErrorCode = "status_unreadable"
		row.ErrorDetail = sanitizeMCPError(statusErr).Error()
		if challengeErr == nil {
			row.PendingScopes = mcpCLIRequiredScopes(mcpauth.Status{}, mcpauth.AuthStateNeedsAuth, challenge)
		}
		return
	}
	if challengeErr != nil {
		row.ErrorCode = "challenge_unreadable"
		row.ErrorDetail = "MCP OAuth challenge record could not be read"
		if detail := safeMCPDiagnostic(challengeErr); detail != "" {
			row.ErrorDetail += ": " + detail
		}
	}
	state := status.State
	effectiveStatus := status
	probeNeedsAuth := probe.Status == "needs_auth" && probe.AuthErrorKind != mcpauth.ErrKindInsufficientScope
	issuerChanged := probe.Status == "needs_auth" && probe.AuthIssuer != "" && status.Issuer != "" && probe.AuthIssuer != status.Issuer
	insufficientScopeIssuerChanged := issuerChanged && probe.AuthErrorKind == mcpauth.ErrKindInsufficientScope
	staleStatus := probeNeedsAuth && (issuerChanged || (status.State != mcpauth.AuthStateUnsigned && probe.AuthErrorKind == mcpauth.ErrKindNeedsAuth))
	switch {
	case insufficientScopeIssuerChanged:
		issuerStatus, issuerErr := runtime.tokens.StatusForIssuer(ctx, endpoint, probe.AuthIssuer, oauthCfg)
		if issuerErr != nil {
			row.OAuth = "error"
			row.ErrorCode = "status_unreadable"
			row.ErrorDetail = sanitizeMCPError(issuerErr).Error()
			if challengeErr == nil {
				row.PendingScopes = mcpCLIRequiredScopes(mcpauth.Status{}, mcpauth.AuthStateNeedsAuth, challenge)
			}
			return
		}
		if issuerStatus.Issuer == probe.AuthIssuer {
			effectiveStatus = issuerStatus
			state = issuerStatus.State
		} else {
			state = mcpauth.AuthStateNeedsAuth
			effectiveStatus = mcpauth.Status{
				State:  state,
				Issuer: probe.AuthIssuer,
			}
		}
	case staleStatus:
		if issuerChanged && probe.AuthErrorKind == mcpauth.ErrKindReauthRequired {
			state = mcpauth.AuthStateReauthRequired
			issuerStatus, issuerErr := runtime.tokens.StatusForIssuer(ctx, endpoint, probe.AuthIssuer, oauthCfg)
			if issuerErr != nil {
				row.OAuth = "error"
				row.ErrorCode = "status_unreadable"
				row.ErrorDetail = sanitizeMCPError(issuerErr).Error()
				if challengeErr == nil {
					row.PendingScopes = mcpCLIRequiredScopes(mcpauth.Status{}, mcpauth.AuthStateNeedsAuth, challenge)
				}
				return
			}
			if issuerStatus.Issuer == probe.AuthIssuer {
				effectiveStatus = issuerStatus
				effectiveStatus.State = state
			} else {
				effectiveStatus = mcpauth.Status{
					State:  state,
					Issuer: probe.AuthIssuer,
				}
			}
		} else {
			state = mcpauth.AuthStateNeedsAuth
			effectiveStatus = mcpauth.Status{
				State:  state,
				Issuer: probe.AuthIssuer,
			}
		}
	case state == mcpauth.AuthStateSignedIn && probeNeedsAuth && probe.AuthErrorKind == mcpauth.ErrKindReauthRequired:
		state = mcpauth.AuthStateReauthRequired
	case state == mcpauth.AuthStateUnsigned && (probe.Status == "needs_auth" || challenge != nil):
		state = mcpauth.AuthStateNeedsAuth
	}
	row.OAuth = string(state)
	row.DeniedScopeSets = effectiveStatus.DeniedScopeSets
	row.PendingScopes = mcpCLIRequiredScopes(effectiveStatus, state, challenge)
}

func formatMCPDeniedScopeSets(sets [][]string) string {
	parts := make([]string, 0, len(sets))
	for _, set := range sets {
		if len(set) == 0 {
			continue
		}
		parts = append(parts, strings.Join(set, "+"))
	}
	return strings.Join(parts, ",")
}

func mcpCLIRequiredScopes(status mcpauth.Status, state mcpauth.ServerAuthState, challenge *mcpauth.ChallengeRecord) []string {
	granted := make(map[string]bool, len(status.GrantedScopes))
	for _, scope := range status.GrantedScopes {
		granted[scope] = true
	}
	denied := make(map[string]bool)
	for _, set := range status.DeniedScopeSets {
		for _, scope := range set {
			denied[scope] = true
		}
	}
	seen := make(map[string]bool)
	var required []string
	add := func(scope string) {
		if scope == "" || granted[scope] || denied[scope] || seen[scope] {
			return
		}
		seen[scope] = true
		required = append(required, scope)
	}
	for _, scope := range status.PendingRequiredScopes {
		add(scope)
	}
	if challenge != nil {
		if state != mcpauth.AuthStateSignedIn {
			for _, scope := range challenge.Scopes {
				add(scope)
			}
		}
		for _, scope := range challenge.RequiredScopes {
			add(scope)
		}
	}
	return required
}
