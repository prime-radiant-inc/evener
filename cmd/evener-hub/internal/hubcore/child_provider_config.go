package hubcore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/launchconfig"
)

// ChildProviderFileOps supplies filesystem operations for preparing and
// cleaning up a retained child provider copy. Nil fields default to os.MkdirTemp,
// os.WriteFile, and os.RemoveAll.
type ChildProviderFileOps struct {
	MkdirTemp func(dir, pattern string) (string, error)
	WriteFile func(name string, data []byte, perm os.FileMode) error
	RemoveAll func(path string) error
}

func (ops ChildProviderFileOps) withDefaults() ChildProviderFileOps {
	if ops.MkdirTemp == nil {
		ops.MkdirTemp = os.MkdirTemp
	}
	if ops.WriteFile == nil {
		ops.WriteFile = os.WriteFile
	}
	if ops.RemoveAll == nil {
		ops.RemoveAll = os.RemoveAll
	}
	return ops
}

// ChildProviderConfig keeps a retained user layer available for exactly the
// process that uses it. The hub owns cleanup until a daemon starts; afterward
// its sole process waiter owns cleanup, even if rendezvous fails.
type ChildProviderConfig struct {
	Path        string
	NoUserLayer bool
	sourcePath  string
	dir         string
	childOwned  bool
	removeAll   func(string) error
}

// PrepareChildProviderConfig resolves the provider configuration file a child
// process should read, writing a private copy when the registry is serving a
// retained user layer.
func PrepareChildProviderConfig(path string, noUserLayer bool, reg *ProviderRegistry, projectEnv map[string]string, ops ChildProviderFileOps) (*ChildProviderConfig, error) {
	ops = ops.withDefaults()
	config := &ChildProviderConfig{Path: path, NoUserLayer: noUserLayer, sourcePath: path, removeAll: ops.RemoveAll}
	_, overridden := projectEnv[envvars.EVENERProvidersConfig.Name]
	if noUserLayer || overridden || reg == nil {
		return config, nil
	}
	source, raw, retained := reg.RetainedUserConfig()
	if !retained {
		return config, nil
	}
	if raw == nil {
		return neverLoadedProviderConfig(path, ops), nil
	}
	return retainedProviderCopy(source, raw, ops)
}

// neverLoadedProviderConfig gives a child no user layer while the path it holds
// still leads ProviderCredentialPaths to the file that would not load: an empty
// copy, or, where none can be written, the name of one that does not exist.
func neverLoadedProviderConfig(path string, ops ChildProviderFileOps) *ChildProviderConfig {
	if config, err := retainedProviderCopy(path, nil, ops); err == nil {
		return config
	}
	source, err := filepath.Abs(path)
	if err == nil {
		absent := filepath.Join(filepath.Dir(source), userdirs.RetainedProvidersDirPrefix+"none", filepath.Base(source))
		if _, err := os.Stat(absent); errors.Is(err, os.ErrNotExist) {
			return &ChildProviderConfig{Path: absent, sourcePath: source, removeAll: ops.RemoveAll}
		}
	}
	return &ChildProviderConfig{Path: path, NoUserLayer: true, sourcePath: path, removeAll: ops.RemoveAll}
}

// retainedProviderCopy writes raw as a child's private copy of source.
func retainedProviderCopy(source string, raw []byte, ops ChildProviderFileOps) (*ChildProviderConfig, error) {
	// A detached child can have a different working directory from the hub.
	source, err := filepath.Abs(source)
	if err != nil {
		return nil, fmt.Errorf("locate retained provider configuration: %w", err)
	}
	// The copy can hold credentials. userdirs.ProviderCredentialPaths, which
	// the child's sandbox masks, finds it and its original by this directory's
	// prefix and place beside the original, and by the shared file name.
	dir, err := ops.MkdirTemp(filepath.Dir(source), userdirs.RetainedProvidersDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("create retained provider configuration: %w", err)
	}
	config := &ChildProviderConfig{
		Path:       filepath.Join(dir, filepath.Base(source)),
		sourcePath: source,
		dir:        dir,
		removeAll:  ops.RemoveAll,
	}
	if err := ops.WriteFile(config.Path, raw, 0o600); err != nil {
		config.Cleanup()
		return nil, fmt.Errorf("write retained provider configuration: %w", err)
	}
	return config, nil
}

// Cleanup removes the retained provider copy directory if one was created.
func (c *ChildProviderConfig) Cleanup() {
	if c != nil && c.dir != "" {
		removeAll := c.removeAll
		if removeAll == nil {
			removeAll = os.RemoveAll
		}
		_ = removeAll(c.dir)
	}
}

// CleanupUnowned removes the retained provider copy unless ownership has been
// transferred to a started child process.
func (c *ChildProviderConfig) CleanupUnowned() {
	if c != nil && !c.childOwned {
		c.Cleanup()
	}
}

// Environment applies project precedence before preserving the original sibling
// credential fallback. Empty overrides still select that fallback when the
// provider file moves into its private directory.
func (c *ChildProviderConfig) Environment(in launchconfig.EnvInputs) []string {
	env := launchconfig.ToEnv(in)
	if c.Path == c.sourcePath {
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

// TransferToChild is called only after Start succeeds. The returned cleanup
// belongs to the sole waiter and must run after that exact child is reaped.
func (c *ChildProviderConfig) TransferToChild() func() {
	if c == nil {
		return func() {}
	}
	c.childOwned = true
	return c.Cleanup
}
