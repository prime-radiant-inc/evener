package hubcore

import (
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// ProjectMapInputs is the working-directory state project resolution reads:
// the metas' effective working directories and the live entries' carried
// identities. ResolveProjectMap derives it from full metas; a caller that must
// re-run the same resolution later — the navigation wake's unchanged-revision
// drift probe — retains this projection instead of the rows it came from.
type ProjectMapInputs struct {
	// Dirs holds every distinct effective working directory, in first-seen
	// order. Resolution keys its answer by path, so repeated rows would only
	// repeat work and retention.
	Dirs []string
	// Live holds each live entry's carried identity in the order resolution
	// reads it: a path the metas already resolved keeps the metas' answer,
	// and the first live entry naming an unresolved path contributes its
	// carried project instead of a filesystem read.
	Live []ProjectMapLive
}

// ProjectMapLive is one live entry's resolution facts.
type ProjectMapLive struct {
	WorkingDir string
	Project    identifier.Project
}

// ProjectMapInputsFor projects the facts ResolveProjectMap reads from metas
// and live. It reads the metas through the same effective working directory
// the resolution does, so a session rooted in a worktree contributes the
// directory resolution would visit, not its recorded home.
func ProjectMapInputsFor(metas []schema.SessionMeta, live []LiveEntry) ProjectMapInputs {
	inputs := ProjectMapInputs{Live: make([]ProjectMapLive, 0, len(live))}
	seen := make(map[string]struct{}, len(metas))
	for _, meta := range metas {
		path := EffectiveWorkingDir(meta)
		if path == "" {
			continue
		}
		if _, duplicate := seen[path]; duplicate {
			continue
		}
		seen[path] = struct{}{}
		inputs.Dirs = append(inputs.Dirs, path)
	}
	for _, entry := range live {
		homeDir := entry.ProjectHomeDir()
		if homeDir == "" {
			continue
		}
		inputs.Live = append(inputs.Live, ProjectMapLive{WorkingDir: homeDir, Project: entry.Project})
	}
	return inputs
}
