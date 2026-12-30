package agent

import (
	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/conversation/branch"
)

// ForkOption configures optional overrides when branching a session via
// ForkSession, ForkSessionAtUserTurn, AsideSession, or AsideSessionWithConfig.
type ForkOption func(*forkOptions)

type forkOptions struct {
	modelOverride *branch.ModelOverride
	childID       string
}

// WithForkChildID creates the child under an ID the caller chose, so that a
// caller interrupted here can tell afterwards whether this child was finished:
// it is once its session meta exists. Files an unfinished earlier attempt left
// under the ID are replaced; a finished child is never overwritten.
func WithForkChildID(id string) ForkOption {
	return func(o *forkOptions) {
		o.childID = id
	}
}

// WithForkModel overrides the child session's persisted provider profile and
// model instead of inheriting the parent's.
func WithForkModel(profileID, model string) ForkOption {
	return func(o *forkOptions) {
		o.modelOverride = &branch.ModelOverride{ProfileID: profileID, Model: model}
	}
}

// forkOptionsFrom applies the options to the override shape the branch owner
// takes, which validates them.
func forkOptionsFrom(opts []ForkOption) branch.Options {
	var resolved forkOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&resolved)
		}
	}
	return branch.Options{ModelOverride: resolved.modelOverride, ChildID: resolved.childID}
}

// ErrDivergencePositionOutOfRange indicates a divergenceTurn that names no
// entry in the parent transcript: less than 1, or beyond the entry count.
// The hub maps it to appwire.InvalidParams rather than an internal error, so
// a client can tell "you named a bad item" apart from a hub failure.
var ErrDivergencePositionOutOfRange = branch.ErrDivergencePositionOutOfRange

// ErrDivergencePositionNotUserInput indicates the entry at divergenceTurn is
// not a USER_INPUT entry, so no fork can diverge there. Mapped to
// appwire.InvalidParams for the same reason as ErrDivergencePositionOutOfRange.
var ErrDivergencePositionNotUserInput = branch.ErrDivergencePositionNotUserInput

// ForkSession creates a new session branched from a parent session at a given divergence turn.
//
// divergenceTurn is a 1-based index into the parent's full entry list (all turns, not
// just USER_INPUT). It copies the first (divergenceTurn-1) entries into a new child
// transcript, then appends the edited message as a new USER_INPUT turn at position
// divergenceTurn; the entry it replaces must itself be a USER_INPUT turn. The child gets
// its own fresh session ID and metadata pointing back to the parent.
//
// If parentForkLabel is non-empty, the parent's meta is updated with that label so the
// parent branch can be identified in session listings.
func ForkSession(stateDir, parentID string, divergenceTurn int, editedMessage, parentForkLabel string, opts ...ForkOption) (string, error) {
	return branch.Fork(afero.NewOsFs(), stateDir, parentID, divergenceTurn, editedMessage, parentForkLabel, forkOptionsFrom(opts))
}

// ForkSessionAtUserTurn creates a new session branched from a parent session at a
// given divergence turn WITHOUT appending a replacement message (issue #42).
//
// divergenceTurn is a 1-based index into the parent's full entry list (all turns,
// not just USER_INPUT) and must point at a USER_INPUT turn. The child transcript
// contains only the entries BEFORE that turn, so opening the fork never auto-runs
// anything: the original text of the diverging user message is returned to the
// caller, which hands it back to the user for editing and explicit submission.
//
// If parentForkLabel is non-empty, the parent's meta is updated with that label so
// the parent branch can be identified in session listings.
func ForkSessionAtUserTurn(stateDir, parentID string, divergenceTurn int, parentForkLabel string, opts ...ForkOption) (childID, originalInput string, err error) {
	return branch.ForkAtUserTurn(afero.NewOsFs(), stateDir, parentID, divergenceTurn, parentForkLabel, forkOptionsFrom(opts))
}

// ForkOriginalInput returns the user text at a parent session's divergence
// turn, as ForkSessionAtUserTurn returned it when it made the fork.
func ForkOriginalInput(stateDir, parentID string, divergenceTurn int) (string, error) {
	return branch.OriginalInput(stateDir, parentID, divergenceTurn)
}
