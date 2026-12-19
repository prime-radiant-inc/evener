package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/cmdutil"
)

const mcpLogoutUsage = "evener mcp logout [flags] <server> | evener mcp logout --all [flags]"

func runMCPLogout(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp logout", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts mcpCommonOptions
	registerMCPCommonFlags(fs, &opts)
	all := fs.Bool("all", false, "remove all stored MCP OAuth credentials, challenges, and cached clients")
	fs.Usage = func() {
		printMCPFlagUsage(stderr, fs, mcpLogoutUsage,
			"Remove stored MCP OAuth credentials for one server or the whole state root.")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := cmdutil.CheckLegacyDataDirs(); err != nil {
		return err
	}
	opts.stateDirSet = flagSetHas(fs, "state-dir")
	var name string
	if *all {
		if fs.NArg() != 0 {
			return unexpectedArguments(fs)
		}
	} else {
		var err error
		name, err = requireSingleArg(fs, "usage: "+mcpLogoutUsage, "server name",
			"evener mcp logout --state-dir <dir> <server>")
		if err != nil {
			return err
		}
		if strings.TrimSpace(name) == "" {
			return errors.New("MCP server name is required")
		}
	}

	ctx := context.Background()
	runtime, err := openMCPCLIRuntime(&opts)
	if err != nil {
		return sanitizeMCPError(err)
	}
	var result mcpauth.LogoutResult
	if *all {
		var lookup func(canonicalEndpoint, issuer, clientID string) mcpauth.Config
		if dir, dirErr := opts.workingDir(); dirErr == nil {
			if resolved, resolveErr := opts.resolveConfigsInMode(ctx, dir, true); resolveErr == nil {
				lookup = buildMCPLogoutConfigLookup(resolved.Configs)
			}
		}
		result, err = runtime.tokens.LogoutAllWithConfigLookup(ctx, lookup)
	} else {
		dir, dirErr := opts.workingDir()
		if dirErr != nil {
			return sanitizeMCPError(dirErr)
		}
		resolved, resolveErr := opts.resolveServerForLogout(ctx, dir, name)
		if resolveErr != nil {
			return sanitizeMCPError(resolveErr)
		}
		result, err = runtime.tokens.LogoutWithConfig(ctx, resolved.Endpoint, resolved.OAuth)
	}
	if err != nil {
		return sanitizeMCPError(err)
	}
	_, _ = fmt.Fprintf(stdout, "deleted=%t\n", result.Removed)
	flushMCPWriter(stdout)
	if result.Warning != "" {
		_, _ = fmt.Fprintf(stderr, "warning=%s\n", result.Warning)
		flushMCPWriter(stderr)
	}
	return nil
}

// buildMCPLogoutConfigLookup indexes OAuth-eligible server configs by canonical
// endpoint and configured client ID so bulk logout can supply configured
// confidential client secrets to revocation endpoints.
func buildMCPLogoutConfigLookup(configs []mcpconfig.ServerConfig) func(canonicalEndpoint, issuer, clientID string) mcpauth.Config {
	type key struct {
		endpoint string
		clientID string
	}
	byKey := make(map[key]mcpauth.Config)
	for _, cfg := range configs {
		if !cfg.OAuthEligible() || cfg.OAuth == nil || cfg.OAuth.ClientID == "" {
			continue
		}
		endpoint, err := mcpauth.CanonicalEndpoint(cfg.URL)
		if err != nil {
			continue
		}
		k := key{endpoint: endpoint, clientID: cfg.OAuth.ClientID}
		if existing, exists := byKey[k]; !exists || (existing.ClientSecret == "" && cfg.OAuth.ClientSecret != "") {
			byKey[k] = *cfg.OAuth
		}
	}
	return func(canonicalEndpoint, _, clientID string) mcpauth.Config {
		return byKey[key{endpoint: canonicalEndpoint, clientID: clientID}]
	}
}
