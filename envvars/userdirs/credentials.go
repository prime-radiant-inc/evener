package userdirs

import (
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/envvars"
)

// The names of Evener's own secrets under a state root. The package that
// writes each one builds its path from the constant here, so
// StateCredentialPaths, which the sandbox masks, names what is really written.
const (
	HubTokenFileName           = "auth-token"
	BrowserSessionsFileName    = "browser-sessions.json"
	EndpointFingerprintKeyName = "endpoint-fingerprint.key"
	HubSocketFileName          = "hub.sock"
	OAuthRecordsDirName        = "auth"
	RendezvousDirName          = "run"
	MCPOAuthDirName            = "mcp-oauth"
)

// RetainedProvidersDirPrefix starts the name of each private directory the hub
// makes beside a providers.toml that stopped loading, holding a child's copy
// of the last good one under the original's name.
const RetainedProvidersDirPrefix = "retained-providers-"

// CredentialPath is one path that holds Evener's own secrets.
type CredentialPath struct {
	Path string
	// Precreate marks a directory a login or a daemon start can create while a
	// sandboxed command runs. bubblewrap masks only what exists, so it has to
	// be there first.
	Precreate bool
}

// StateCredentialPaths lists the secrets under a state root; the rest of the
// root, managed worktrees included, is not secret. A root that is not absolute
// has none.
func StateCredentialPaths(root string) []CredentialPath {
	if !filepath.IsAbs(root) {
		return nil
	}
	return []CredentialPath{
		{Path: filepath.Join(root, HubTokenFileName)},
		{Path: filepath.Join(root, BrowserSessionsFileName)},
		{Path: filepath.Join(root, EndpointFingerprintKeyName)},
		{Path: filepath.Join(root, HubSocketFileName)},
		{Path: filepath.Join(root, OAuthRecordsDirName), Precreate: true},
		{Path: filepath.Join(root, RendezvousDirName), Precreate: true},
		{Path: filepath.Join(root, MCPOAuthDirName), Precreate: true},
	}
}

// ProvidersConfigPath is the user layer's location under the tri-state rule:
// EVENER_PROVIDERS_CONFIG unset → <configRoot>/providers.toml;
// present and empty → no user layer at all; set → that path.
func ProvidersConfigPath(lookup func(string) (string, bool), configRoot string) (path string, noUserLayer bool) {
	v, ok := lookup(envvars.EVENERProvidersConfig.Name)
	switch {
	case ok && strings.TrimSpace(v) == "":
		return "", true
	case ok:
		return v, false
	}
	path = Subdir(configRoot, "providers.toml")
	return path, path == ""
}

// CredentialsPath is credentials.toml's location: EVENER_CREDENTIALS_CONFIG
// when set, else the sibling of the providers path, else
// <configRoot>/credentials.toml. It is empty when none of those
// resolves: there is no credentials file then.
func CredentialsPath(lookup func(string) (string, bool), configRoot string) string {
	if v, ok := lookup(envvars.EVENERCredentialsConfig.Name); ok && strings.TrimSpace(v) != "" {
		return v
	}
	if path, none := ProvidersConfigPath(lookup, configRoot); !none {
		return filepath.Join(filepath.Dir(path), "credentials.toml")
	}
	return Subdir(configRoot, "credentials.toml")
}

// ProviderCredentialPaths lists the secret files the given environment and
// config root resolve provider configuration to: providers.toml,
// credentials.toml, the retained copies beside providers.toml and, when
// providers.toml is itself such a copy, its original. A path naming something
// other than a file (/dev/null) holds no secret and is left out.
func ProviderCredentialPaths(lookup func(string) (string, bool), configRoot string) []CredentialPath {
	var out []CredentialPath
	add := func(path string) {
		if path == "" {
			return
		}
		if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
			return
		}
		if abs, err := filepath.Abs(path); err == nil {
			out = append(out, CredentialPath{Path: abs})
		}
	}
	add(CredentialsPath(lookup, configRoot))
	providers, _ := ProvidersConfigPath(lookup, configRoot)
	add(providers)
	if providers == "" {
		return out
	}
	dir, err := filepath.Abs(filepath.Dir(providers))
	if err != nil {
		return out
	}
	if strings.HasPrefix(filepath.Base(dir), RetainedProvidersDirPrefix) {
		dir = filepath.Dir(dir)
		add(filepath.Join(dir, filepath.Base(providers)))
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), RetainedProvidersDirPrefix) {
			out = append(out, CredentialPath{Path: filepath.Join(dir, entry.Name())})
		}
	}
	return out
}
