package launchconfig

import (
	"maps"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
)

// EnvInputs bundles everything ToEnv needs.
type EnvInputs struct {
	Resolved  Resolved
	ParentEnv []string // typically os.Environ()
	RunDir    string
	StateDir  string
	// HubStateRoot is the hub's resolved state root, passed as
	// EVENER_HUB_STATE_ROOT so the child's sandbox can mask it. It is
	// independent of StateDir, the child's own project state directory.
	HubStateRoot string
	// MCPOAuthStoreRoot is the hub's resolved host-local MCP OAuth credential
	// store root, passed as EVENER_MCP_OAUTH_STORE_ROOT. It is hub-owned:
	// launch and parent entries cannot redirect it.
	MCPOAuthStoreRoot string
	// ProvidersConfigPath is passed as EVENER_PROVIDERS_CONFIG so the child
	// reads the same user layer the hub does. NoUserLayer overrides it.
	ProvidersConfigPath string
	// NoUserLayer sets EVENER_PROVIDERS_CONFIG to the empty string —
	// spec §10's third state, "no user layer" — replacing any inherited
	// value. It is how a hub with no usable user configuration still
	// spawns children that resolve the implicit instance set.
	NoUserLayer bool
	// CredentialsPath is passed as EVENER_CREDENTIALS_CONFIG so the child
	// resolves credentials out of the same credentials.toml the hub's pane
	// writes.
	CredentialsPath string
	// LaunchConfigRoot and NoLaunchConfigUserLayer are the paired tri-state
	// passed as EVENER_LAUNCH_CONFIG_ROOT. Unset resolves to the default user
	// config root, NoLaunchConfigUserLayer emits a present-but-empty value (no
	// user layer), and an absolute LaunchConfigRoot is forwarded verbatim. A
	// relative root is never forwarded: it would resolve against the child's
	// working directory, letting a checkout choose the user launch config.
	LaunchConfigRoot        string
	NoLaunchConfigUserLayer bool
	// ProjectEnvExclusions names child environment variables that feed
	// provider endpoint resolution. The checkout-controlled project layer
	// may not choose them: its value is dropped, and the global or trusted
	// repo layer's value (or a per-launch override) stands instead. Every
	// other project key is preserved.
	ProjectEnvExclusions []string
}

// ToEnv produces the env slice for the spawned `evener serve`. Order of
// precedence per the spec §4.5:
//  1. Per-launch env from Resolved.Effective.Env (last-write-wins).
//  2. Parent process env (typically os.Environ()).
//
// Items earlier in the priority list are applied last so they
// overwrite earlier writes. Provider credentials are not among them: the
// child resolves its own from the registry, the credentials.toml named by
// EVENER_CREDENTIALS_CONFIG, and the environment (spec §10).
func ToEnv(in EnvInputs) []string {
	out := append([]string{}, in.ParentEnv...)
	out = envvars.Set(out, envvars.EVENERHubSpawned.Name, "1")
	if in.RunDir != "" {
		out = envvars.Set(out, envvars.EVENERRunDir.Name, in.RunDir)
	}
	if in.StateDir != "" {
		out = envvars.Set(out, envvars.EVENERStateDir.Name, in.StateDir)
	}
	switch {
	case in.NoUserLayer:
		out = envvars.Set(out, envvars.EVENERProvidersConfig.Name, "")
	case in.ProvidersConfigPath != "":
		out = envvars.Set(out, envvars.EVENERProvidersConfig.Name, in.ProvidersConfigPath)
	}
	if in.CredentialsPath != "" {
		out = envvars.Set(out, envvars.EVENERCredentialsConfig.Name, in.CredentialsPath)
	}
	switch {
	case in.NoLaunchConfigUserLayer:
		out = envvars.Set(out, envvars.EVENERLaunchConfigRoot.Name, "")
	default:
		root := in.LaunchConfigRoot
		if root == "" {
			root = userdirs.DefaultConfigRoot()
		}
		if filepath.IsAbs(root) {
			out = envvars.Set(out, envvars.EVENERLaunchConfigRoot.Name, root)
		} else {
			// No absolute root resolved; disabling the user layer keeps a
			// relative inherited value from reaching the child.
			out = envvars.Set(out, envvars.EVENERLaunchConfigRoot.Name, "")
		}
	}

	// 1. Per-launch env: applied last so it wins, in sorted key order
	//    for determinism.
	out = envvars.ApplyOverlay(out, endpointEnvWithoutProjectChoices(in.Resolved, in.ProjectEnvExclusions))
	// The hub state root is hub-owned: a launch or parent entry must not
	// redirect the child's mask. Replace every entry, keeping the rest of
	// the launch environment intact.
	if in.HubStateRoot != "" {
		out = setEnvEverywhere(out, envvars.EVENERHubStateRoot.Name, in.HubStateRoot)
	}
	if in.MCPOAuthStoreRoot != "" && filepath.IsAbs(in.MCPOAuthStoreRoot) {
		out = setEnvEverywhere(out, envvars.EVENERMCPOAuthStoreRoot.Name, in.MCPOAuthStoreRoot)
	} else {
		out = removeEnvEverywhere(out, envvars.EVENERMCPOAuthStoreRoot.Name)
	}
	// The daemon mints its own bearer token and publishes it only in its
	// owner-only rendezvous entry, so no inherited or launch-layer token may
	// make two daemons share one.
	out = removeEnvEverywhere(out, envvars.EVENERHubToken.Name)
	return out
}

func removeEnvEverywhere(env []string, key string) []string {
	prefix := key + "="
	out := env[:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}

// setEnvEverywhere removes every entry for key and appends the one
// selected value, so a duplicate cannot survive to the child.
func setEnvEverywhere(env []string, key, value string) []string {
	return append(removeEnvEverywhere(env, key), key+"="+value)
}

// endpointEnvWithoutProjectChoices returns the effective env with the project
// layer's values for excluded endpoint inputs removed. A per-launch value
// still wins, and the global or trusted repo layer's value is restored when it
// had one, so only a checkout-controlled choice is refused.
func endpointEnvWithoutProjectChoices(resolved Resolved, exclusions []string) map[string]string {
	if len(exclusions) == 0 {
		return resolved.Effective.Env
	}
	project := resolved.Layers[LayerProject].Env
	if len(project) == 0 {
		return resolved.Effective.Env
	}
	excluded := make(map[string]struct{}, len(exclusions))
	for _, key := range exclusions {
		excluded[key] = struct{}{}
	}
	out := resolved.Effective.Env
	copied := false
	for key := range project {
		if _, ok := excluded[key]; !ok {
			continue
		}
		if _, fromLaunch := resolved.Layers[LayerLaunch].Env[key]; fromLaunch {
			continue
		}
		if !copied {
			out = maps.Clone(resolved.Effective.Env)
			copied = true
		}
		restored := false
		// mergeLayers refuses a credential-looking key at every layer; a raw
		// layer map still holds the refused entry, so the restore must not
		// reintroduce one.
		if !isCredentialEnvKey(key) {
			for _, name := range []LayerName{LayerRepo, LayerGlobal} {
				if value, ok := resolved.Layers[name].Env[key]; ok {
					out[key] = value
					restored = true
					break
				}
			}
		}
		if !restored {
			delete(out, key)
		}
	}
	return out
}
