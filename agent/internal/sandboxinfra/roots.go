// Package sandboxinfra derives read and execution roots for session infrastructure.
package sandboxinfra

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/envvars/userdirs"
)

// Roots collects plugin directories and local programs from trusted MCP servers.
// Resolve config files after checking plugins: project discovery samples the
// working directory independently of the guard's launch-time anchor.
func Roots(env execenv.ExecutionEnvironment, pluginDirs []string, configFiles func(execenv.ExecutionEnvironment) []mcpconfig.ConfigFile, inline []string, approved mcpconfig.ProjectApproval) []string {
	guard := newInfraGuard(env)
	var roots []string
	add := func(root string) {
		if root != "" && !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}

	for _, dir := range pluginDirs {
		add(guard.directoryRoot(dir))
	}

	// Errors are deliberately dropped: initMCP re-runs discovery and reports them.
	servers, _, _ := mcpconfig.DiscoverTrusted(configFiles(env), inline, approved)
	for _, srv := range servers {
		if srv.Type != "" && srv.Type != "stdio" {
			continue // remote servers spawn no local program
		}
		add(guard.programRoot(srv.Command))
		for _, arg := range srv.Args {
			if filepath.IsAbs(arg) {
				add(guard.programRoot(arg))
			}
		}
	}
	return roots
}

// infraGuard decides whether a configured path may become a read/exec root. The
// safety rule itself lives in sandbox.RootGuard — the single implementation the
// developer-toolchain grant shares — and this type only resolves a configured
// plugin dir or MCP program to the candidate root to hand it.
type infraGuard struct {
	sandbox.RootGuard
}

// newInfraGuard anchors the guard on the session's shared, multi-tenant
// locations: the user's home, the session's own worktree, and the temp roots.
func newInfraGuard(env execenv.ExecutionEnvironment) infraGuard {
	anchors := []string{os.TempDir(), "/tmp"}
	if home, err := userdirs.HomeDir(); err == nil {
		anchors = append(anchors, home)
	}
	if env != nil {
		// Unlike the home and temp anchors, this one is NOT pinned at session start:
		// it is whatever the environment reports at derivation time, and the delegate
		// path re-derives the roots per delegate. That is deliberate — a delegate
		// re-rooted into its own lane must be guarded against ITS lane's parent, not
		// the parent session's — and it is safe today because the value comes from
		// the execution environment, which no tool call can set. If a model-settable
		// working directory is ever introduced, this anchor stops being trustworthy
		// and must be pinned at session start instead.
		anchors = append(anchors, env.WorkingDirectory())
	}
	return infraGuard{RootGuard: sandbox.NewRootGuard(anchors...)}
}

// directoryRoot resolves a configured plugin directory to the root to grant. The
// path must exist and be a DIRECTORY; a plugin dir that is a file is malformed and
// contributes nothing.
func (g infraGuard) directoryRoot(path string) string {
	resolved, fi := statCanonical(path)
	if resolved == "" || !fi.IsDir() {
		return ""
	}
	return g.Permit(resolved)
}

// programRoot resolves a configured MCP command or argument to the root to grant:
// the directory CONTAINING it, because an executable generally needs its
// neighbours — dynamic libraries, a node_modules tree — to run.
//
// The path must be a REGULAR FILE. Requiring that is load-bearing, not tidiness:
// when any existing path qualified, a directory-valued argument (`args: ["/Users"]`)
// was granted verbatim, which is a grant of that whole tree rather than of some
// program's parent. The stated rationale — an interpreter resolving a script's
// neighbours — only ever justified the directory of a script FILE.
func (g infraGuard) programRoot(path string) string {
	resolved, fi := statCanonical(path)
	if resolved == "" || !fi.Mode().IsRegular() {
		return ""
	}
	return g.Permit(filepath.Dir(resolved))
}

// statCanonical resolves path to its absolute, SYMLINK-RESOLVED form and stats it,
// returning ("", nil) when it does not exist or cannot be resolved.
//
// Resolving symlinks before the safety checks is load-bearing: filepath.Abs does
// not follow links and os.Stat follows the link while leaving the textual path
// alone, so a link named in config (`plugin -> /Users/jesse`) would sail past a
// check on its own spelling while granting the target's contents. It also puts
// macOS paths in the canonical form the anchors use (/tmp -> /private/tmp,
// /var -> /private/var), so an ancestor check cannot miss on spelling alone.
func statCanonical(path string) (string, os.FileInfo) {
	p := strings.TrimSpace(path)
	if p == "" {
		return "", nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", nil
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", nil // missing, or a broken link: nothing to grant
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", nil
	}
	return sandbox.StripDataVolumeAlias(resolved), fi
}
