package worktree

import (
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/identifier"
)

// ResolveLaneMainRoot resolves the main repository root of the worktree at
// lanePath through a probe clone rooted there, and disposes the probe: a
// resolution that falls back to the git binary mints a scratch on it. Empty
// when the lane is not part of a repository.
func ResolveLaneMainRoot(local *execenv.LocalExecutionEnvironment, lanePath string) string {
	probe := local.WithWorkingDirectory(lanePath)
	defer func() { _ = probe.DisposeSessionScratch() }()
	return execenv.ResolveMainRepoRoot(probe, lanePath)
}

// LaneControlEnv roots a delegate's control clone at the recorded main checkout,
// probing the lane only if the record or checkout is missing. Without a repository
// it returns ok=false. Otherwise the caller must run done to release the clone's
// scratch lease. If the host cannot enforce control policy, clone commands fail.
func LaneControlEnv(local *execenv.LocalExecutionEnvironment, stateDir, lanePath string) (controlEnv *execenv.LocalExecutionEnvironment, mainRoot string, done func(), ok bool) {
	if _, sc, err := LaneRecord(stateDir, filepath.Base(lanePath), lanePath); err == nil && DirectoryExists(sc.OriginalRoot) {
		mainRoot = sc.OriginalRoot
	}
	if mainRoot == "" {
		mainRoot = ResolveLaneMainRoot(local, lanePath)
	}
	if mainRoot == "" {
		return nil, "", nil, false
	}
	controlEnv = local.WithControlPolicy(mainRoot)
	return controlEnv, mainRoot, func() { _ = controlEnv.DisposeSessionScratch() }, true
}

// DirectoryExists reports whether path names an existing directory (following
// symlinks). It is the dead-anchor test shared by the snapshot and the explicit
// create/spawn checks.
func DirectoryExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// ResolveProject is the single project-identity boundary for a
// managed-worktree operation. The shared identifier resolver follows linked
// worktree metadata and returns the canonical main checkout for both the main
// checkout and every linked checkout.
func ResolveProject(env execenv.ExecutionEnvironment, path string) (identifier.Project, error) {
	return identifier.ResolveProjectWith(path, execenv.NewProjectResolver(env))
}

// ProjectIsGitCheckout reports whether the project's main checkout exists.
// An empty path must not accidentally probe the process working directory.
func ProjectIsGitCheckout(project identifier.Project) bool {
	return project.CanonicalPath != "" && CheckoutPresent(project.CanonicalPath)
}

// DirectoryInLane returns the directory a session of the lane at lanePath goes back
// to: dir, while that exists and really is in the lane, or else the lane.
func DirectoryInLane(dir, lanePath string) string {
	canonical := CanonicalOrClean(dir)
	if DirectoryExists(canonical) && identifier.PathUnder(canonical, CanonicalOrClean(lanePath)) {
		return canonical
	}
	return lanePath
}
