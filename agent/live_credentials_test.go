package agent

import (
	"path/filepath"
	"strings"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/credentials"
)

// skillsLiveCredentialSource adapts the credentials store's file layer to
// registry.CredentialSource — exactly what cmdutil.StoreCredentialSource does
// for every production binary.
type skillsLiveCredentialSource struct{ store *credentials.Store }

func (s skillsLiveCredentialSource) Lookup(instance string) (string, bool) {
	if s.store == nil {
		return "", false
	}
	return s.store.Get(instance)
}

// skillsLiveCredentialsPath mirrors cmdutil.CredentialsPath (spec §10):
// EVENER_CREDENTIALS_CONFIG, else the sibling of the providers path, else the
// config root's credentials.toml. Duplicated here for the same reason
// liveeval.Paths duplicates cmdutil.ProvidersConfigPath: this eval harness
// stays free of a dependency on the cmd helper layer. Bare registry.Load()
// reads only the provider layer, so without this a key that lives only in the
// store would never reach the request.
func skillsLiveCredentialsPath(home, providersConfig string) string {
	if v, ok := envvars.EVENERCredentialsConfig.LookupEnv(); ok && strings.TrimSpace(v) != "" {
		return v
	}
	if providersConfig != "" {
		return filepath.Join(filepath.Dir(providersConfig), "credentials.toml")
	}
	configHome := envvars.XDGConfigHome.Trimmed()
	if configHome == "" {
		configHome = filepath.Join(home, ".config")
	}
	return filepath.Join(configHome, "evener", "credentials.toml")
}
