package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/mcpprobe"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/mcpresolve"
	"primeradiant.com/evener/internal/mcpstatus"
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
	probeConfigs := mcpprobe.AnchorRelativeCommands(result.Configs, dir)
	probeOptions := mcpprobe.ProbeOptions{}
	if launchPath, ok := result.LaunchEnv["PATH"]; ok {
		probeOptions.LookupPath = mcpprobe.LaunchLookupPath(launchPath, dir)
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
	oauthCfg := mcpresolve.OAuthConfig(cfg)
	fingerprint := mcpauth.EndpointFingerprint(endpoint, &oauthCfg)
	challenge, challengeErr := runtime.store.LoadLiveChallenge(endpoint, fingerprint, time.Now())
	selection := mcpstatus.Select(ctx, runtime.tokens, endpoint, oauthCfg, mcpstatus.ProbeResult{
		Status:        probe.Status,
		AuthErrorKind: probe.AuthErrorKind,
		AuthIssuer:    probe.AuthIssuer,
	}, challenge)
	if statusErr := selection.Err(); statusErr != nil {
		row.OAuth = "error"
		row.ErrorCode = "status_unreadable"
		row.ErrorDetail = sanitizeMCPError(statusErr).Error()
		if challengeErr == nil {
			row.PendingScopes = mcpstatus.RequiredScopes(mcpauth.Status{}, mcpauth.AuthStateNeedsAuth, challenge)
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
	row.OAuth = string(selection.State)
	row.DeniedScopeSets = selection.Status.DeniedScopeSets
	row.PendingScopes = mcpstatus.RequiredScopes(selection.Status, selection.State, challenge)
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
