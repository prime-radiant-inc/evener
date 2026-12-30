package agent

import (
	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/conversation/branch"
	"primeradiant.com/evener/agent/schema"
)

// AsideSession creates a new session branched from a parent session at its
// tip: the child's transcript is a complete copy of the parent's, with no
// divergent edit. The child inherits the parent's profile, model, and config
// (sandbox mode, tool allowances — everything persisted in the session meta),
// records the parent in its lineage, and gets its own fresh session ID, so it
// runs as a side thread of the main session. The parent's transcript and meta
// are left untouched.
//
// Use case: asking a distracting question about the main session without
// derailing it — the user asks in the aside thread while the parent continues.
func AsideSession(stateDir, parentID string, opts ...ForkOption) (string, error) {
	return branch.Aside(afero.NewOsFs(), stateDir, parentID, nil, forkOptionsFrom(opts))
}

// AsideSessionWithConfig creates a full-tip child with config already selected
// for that child. The final snapshot is supplied to the child writer before its
// transcript and metadata are published, so a restart cannot observe a stale
// source selection. Options configure the child ID and model like other forks.
func AsideSessionWithConfig(stateDir, parentID string, config schema.ConfigSnapshot, opts ...ForkOption) (string, error) {
	// Snapshot inheritance requires an absolute state root, so a relative --state-dir resolves here.
	stateDir = schema.CanonicalStateDir(stateDir)
	return branch.Aside(afero.NewOsFs(), stateDir, parentID, &config, forkOptionsFrom(opts))
}

// PrepareAsideLaunch publishes an aside under the caller's reserved child ID.
// Keep the reservation through launch or rollback. The returned rollback only
// removes this fork's unchanged output.
func PrepareAsideLaunch(stateDir, parentID, childID string, config schema.ConfigSnapshot) (func() error, error) {
	return branch.PrepareAsideLaunch(stateDir, parentID, childID, config)
}

// RemoveSessionArtifacts removes a session's artifacts unless a writer owns
// the transcript. Failed launches use the narrower PrepareAsideLaunch rollback.
func RemoveSessionArtifacts(stateDir, sessionID string) error {
	return branch.RemoveArtifacts(stateDir, sessionID)
}
