package hub

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/launchconfig"
)

// childProviderConfig keeps a retained user layer available for exactly the
// process that uses it. The hub owns cleanup until a daemon starts; afterward
// its sole process waiter owns cleanup, even if rendezvous fails.
type childProviderConfig struct {
	path        string
	noUserLayer bool
	sourcePath  string
	dir         string
	childOwned  bool
}

func prepareChildProviderConfig(path string, noUserLayer bool, reg *hubcore.ProviderRegistry, projectEnv map[string]string) (*childProviderConfig, error) {
	config := &childProviderConfig{path: path, noUserLayer: noUserLayer, sourcePath: path}
	_, overridden := projectEnv[envvars.EVENERProvidersConfig.Name]
	if noUserLayer || overridden || reg == nil {
		return config, nil
	}
	source, raw, retained := reg.RetainedUserConfig()
	if !retained {
		return config, nil
	}
	if raw == nil {
		return neverLoadedProviderConfig(path), nil
	}
	return retainedProviderCopy(source, raw)
}

// neverLoadedProviderConfig gives a child no user layer while the path it holds
// still leads ProviderCredentialPaths to the file that would not load: an empty
// copy, or, where none can be written, the name of one that does not exist.
func neverLoadedProviderConfig(path string) *childProviderConfig {
	if config, err := retainedProviderCopy(path, nil); err == nil {
		return config
	}
	source, err := filepath.Abs(path)
	if err == nil {
		absent := filepath.Join(filepath.Dir(source), userdirs.RetainedProvidersDirPrefix+"none", filepath.Base(source))
		if _, err := os.Stat(absent); errors.Is(err, os.ErrNotExist) {
			return &childProviderConfig{path: absent, sourcePath: source}
		}
	}
	return &childProviderConfig{path: path, noUserLayer: true, sourcePath: path}
}

// retainedProviderCopy writes raw as a child's private copy of source.
func retainedProviderCopy(source string, raw []byte) (*childProviderConfig, error) {
	// A detached child can have a different working directory from the hub.
	source, err := filepath.Abs(source)
	if err != nil {
		return nil, fmt.Errorf("locate retained provider configuration: %w", err)
	}
	// The copy can hold credentials. userdirs.ProviderCredentialPaths, which
	// the child's sandbox masks, finds it and its original by this directory's
	// prefix and place beside the original, and by the shared file name.
	dir, err := spawnMkdirTemp(filepath.Dir(source), userdirs.RetainedProvidersDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("create retained provider configuration: %w", err)
	}
	config := &childProviderConfig{path: filepath.Join(dir, filepath.Base(source)), sourcePath: source, dir: dir}
	if err := spawnWriteFile(config.path, raw, 0o600); err != nil {
		config.cleanup()
		return nil, fmt.Errorf("write retained provider configuration: %w", err)
	}
	return config, nil
}

func (c *childProviderConfig) cleanup() {
	if c != nil && c.dir != "" {
		_ = spawnRemoveAll(c.dir)
	}
}

func (c *childProviderConfig) cleanupUnowned() {
	if c != nil && !c.childOwned {
		c.cleanup()
	}
}

// environment applies project precedence before preserving the original sibling
// credential fallback. Empty overrides still select that fallback when the
// provider file moves into its private directory.
func (c *childProviderConfig) environment(in launchconfig.EnvInputs) []string {
	env := launchconfig.ToEnv(in)
	if c.path == c.sourcePath {
		return env
	}
	prefix := envvars.EVENERCredentialsConfig.Name + "="
	fallback := prefix + filepath.Join(filepath.Dir(c.sourcePath), "credentials.toml")
	for i, entry := range env {
		if value, ok := strings.CutPrefix(entry, prefix); ok {
			if strings.TrimSpace(value) == "" {
				env[i] = fallback
			}
			return env
		}
	}
	return append(env, fallback)
}

// transferToChild is called only after Start succeeds. The returned cleanup
// belongs to the sole waiter and must run after that exact child is reaped.
func (c *childProviderConfig) transferToChild() func() {
	if c == nil {
		return func() {}
	}
	c.childOwned = true
	return c.cleanup
}
