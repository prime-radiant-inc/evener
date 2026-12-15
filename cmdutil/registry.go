package cmdutil

import (
	"fmt"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all" // register every protocol and authenticator
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"
)

// NoConfigLocationDiagnostic is the actionable message surfaces show when no
// providers.toml location resolves: it names the environment that selects one.
const NoConfigLocationDiagnostic = "no user config location resolves; set HOME or XDG_CONFIG_HOME, or set EVENER_PROVIDERS_CONFIG to a providers.toml path"

// ProvidersConfigPath is the user layer's location under the tri-state
// rule (spec §10): unset → <config-root>/providers.toml; present and empty
// → no user layer at all; set → that path.
func ProvidersConfigPath() (path string, noUserLayer bool) {
	v, ok := envvars.EVENERProvidersConfig.LookupEnv()
	switch {
	case ok && strings.TrimSpace(v) == "":
		return "", true
	case ok:
		return v, false
	}
	if root := userdirs.DefaultConfigRoot(); root != "" {
		return filepath.Join(root, "providers.toml"), false
	}
	return "", true
}

// CredentialsPath is credentials.toml's location: EVENER_CREDENTIALS_CONFIG
// when set, else the sibling of the providers path, else
// <config-root>/credentials.toml (spec §10).
func CredentialsPath() string {
	if v, ok := envvars.EVENERCredentialsConfig.LookupEnv(); ok && strings.TrimSpace(v) != "" {
		return v
	}
	if path, none := ProvidersConfigPath(); !none && path != "" {
		return filepath.Join(filepath.Dir(path), "credentials.toml")
	}
	return filepath.Join(DefaultConfigRoot(), "credentials.toml")
}

// StoreCredentialSource exposes credentials.toml's file layer to the
// registry: entries are looked up by instance name only (spec §10).
type StoreCredentialSource struct{ Store *credentials.Store }

// Lookup implements registry.CredentialSource: the store is credentials.toml
// and nothing else, so a hit is a file entry keyed by instance name.
// Environment lookups are the registry's own job (see
// registry.CredentialSource) and never reach here.
func (s StoreCredentialSource) Lookup(name string) (string, bool) {
	if s.Store == nil {
		return "", false
	}
	return s.Store.Get(name)
}

// LoadRegistry loads the registry the way every binary does: the
// credentials store from CredentialsPath, the state root from
// userdirs.DefaultStateRoot (empty when no state home resolves), the user layer per the tri-state, then the caller's
// options. An old-schema providers.toml comes back as registry.ErrOldSchema
// (wrapped); the CLI exits with it and the hub degrades (spec §10, §14.1).
func LoadRegistry(opts ...registry.Option) (*registry.Registry, *credentials.Store, error) {
	store, err := credentials.LoadStore(CredentialsPath())
	if err != nil {
		return nil, nil, fmt.Errorf("credentials: %w", err)
	}
	// The default root comes first so a caller's WithStateRoot overrides it.
	// With no state home the registry loads without one (embedded catalog, no
	// OAuth records) so read-only commands keep working; the operations that
	// persist state resolve the root themselves and report the error.
	stateRoot, _ := userdirs.DefaultStateRoot()
	all := append([]registry.Option{registry.WithCredentials(StoreCredentialSource{Store: store}), registry.WithStateRoot(stateRoot)}, opts...)
	r, err := registry.Load(all...)
	if err != nil {
		return nil, store, err
	}
	return r, store, nil
}

// NewRegistryClient builds the client every binary uses and wires the
// process-wide seams from one state root and one build version (spec §9.5):
// the record-backed OAuth authenticators read records under the registry's
// state root, and the build is announced in their User-Agents.
func NewRegistryClient(r *registry.Registry, stateDir string) *llm.Client {
	tokenauth.DefaultCodex.StateDir = r.StateRoot()
	tokenauth.DefaultCopilot.StateDir = r.StateRoot()
	tokenauth.ClientVersion = buildinfo.Version()
	return llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(stateDir))
}
