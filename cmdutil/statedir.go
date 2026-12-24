package cmdutil

import (
	"path/filepath"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// StateRootFromLookup resolves evener's machine-generated state root
// (userdirs.StateRoot) out of a caller-supplied environment lookup instead of
// the process environment. A caller holding a launch environment that is not
// the process environment — the hub auth controller is handed one — resolves
// the one canonical chain with it, so the hub and the rest of evener cannot
// drift apart (#1012). It returns userdirs.ErrNoStateHome when the lookup
// yields neither XDG_STATE_HOME nor a home directory.
//
// goos selects the home-directory spelling the way os.UserHomeDir does, so
// callers and tests can pin another OS's behavior from any host. A relative
// XDG_STATE_HOME is ignored (userdirs.StateHome).
func StateRootFromLookup(goos string, lookup func(string) (string, bool)) (string, error) {
	stateHome, _ := lookup(envvars.XDGStateHome.Name)
	return userdirs.StateRoot(stateHome, func() (string, error) {
		return userdirs.HomeFromLookup(goos, lookup), nil
	})
}

// LocalStateRootFromLookup is StateRootFromLookup for an environment a
// process on this host runs under: with no home in lookup it uses the account
// database's home, as that process would (userdirs.LocalHomeFromLookup).
func LocalStateRootFromLookup(lookup func(string) (string, bool)) (string, error) {
	stateHome, _ := lookup(envvars.XDGStateHome.Name)
	return userdirs.StateRoot(stateHome, func() (string, error) {
		return userdirs.LocalHomeFromLookup(lookup), nil
	})
}

// ResolveStateKeyDir is retained for source compatibility with callers that
// need a resolved project path. It uses the shared identifier policy and
// returns the canonical path on success; on resolution failure it returns the
// input unchanged because this no-error API cannot report the error.
func ResolveStateKeyDir(workDir string) string {
	if project, err := identifier.ResolveProject(workDir); err == nil {
		return project.CanonicalPath
	}
	return workDir
}

// DefaultProjectStateDir computes the default per-project runtime state
// directory for workDir, for use when no explicit --state-dir flag or
// EVENER_STATE_DIR override is set: $XDG_STATE_HOME/evener/projects/<Project.ID>/.
func DefaultProjectStateDir(workDir string) (identifier.Project, string, error) {
	return agent.RuntimeDir(workDir, "")
}

// ProjectForExplicitStateDir preserves project ownership when a launcher passes
// the same bucket that implicit discovery would select. Custom state remains unbound.
func ProjectForExplicitStateDir(workDir, stateDir string) identifier.Project {
	project, bucket, err := DefaultProjectStateDir(workDir)
	if err == nil && filepath.IsAbs(stateDir) && filepath.Clean(stateDir) == bucket {
		return project
	}
	return identifier.Project{}
}
