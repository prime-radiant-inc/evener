package filetool

import (
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// ResolvePathIn resolves path, as the model named it, to the absolute path the
// environment serves: a relative path joins the environment's working
// directory, and the result is cleaned and canonicalized at its parent so a
// symlinked worktree root compares equal with its real path.
func ResolvePathIn(env execenv.ExecutionEnvironment, path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) && env != nil {
		p = filepath.Join(env.WorkingDirectory(), p)
	}
	p = filepath.Clean(p)
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(worktree.CanonicalOrClean(parent), filepath.Base(p))
}
