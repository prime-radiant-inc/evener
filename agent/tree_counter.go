package agent

import (
	"errors"
	"fmt"

	"primeradiant.com/evener/agent/internal/supervision"
)

// defaultMaxConcurrentDelegateTurns is the default tree-wide cap on
// concurrently running delegate turns (spec §4). Configurable per root session
// via SessionConfig.MaxConcurrentDelegateTurns.
const defaultMaxConcurrentDelegateTurns = 50

// defaultMaxConcurrentDriveTurns caps concurrently running drive-down
// notification turns tree-wide. Drives budget separately from spawns so
// notification maintenance can never starve user fan-out (and vice versa).
const defaultMaxConcurrentDriveTurns = 8

// errTreeAtCapacity is the sentinel matched by errors.Is when a spawn or
// resume cannot claim a tree-counter slot. The model-facing text is formatted
// by treeCapacityError with the live cap; the "tree_at_capacity" prefix token
// is preserved for matchers, including the trailing period, so ST1005's
// no-trailing-punctuation rule is suppressed here.
//
//nolint:staticcheck // ST1005: model-facing text is spec-pinned, period included.
var errTreeAtCapacity = errors.New("tree_at_capacity")

// treeCapacityError is the formatted spawn/resume failure at tree capacity.
// It carries the live cap and the job/drive occupancy split so the error names
// the configured limit and what is holding it, rather than a hardcoded one.
// jobs counts holders of spawn-budget slots; drives counts drive turns in
// flight on the separate drive budget (sourced from driveCounter, since drive
// turns no longer hold spawn-budget slots).
type treeCapacityError struct {
	cap    int64
	jobs   int64
	drives int64
}

func (e *treeCapacityError) Error() string {
	return fmt.Sprintf("tree_at_capacity: %d delegate turn slots in use across this session tree (%d delegate jobs, %d drive turns). "+
		"Wait for completions to free slots, job_stop work you no longer need, or narrow your fan-out and retry.", e.cap, e.jobs, e.drives)
}

// Is lets errors.Is(err, errTreeAtCapacity) match the formatted error.
func (e *treeCapacityError) Is(target error) bool { return target == errTreeAtCapacity }

// reserveDriveSlot claims a drive-budget slot for a drive-down notification
// turn against the session's driveCounter. A session with no drive counter
// (never minted) is unbounded and always succeeds with a nil reservation that
// releases to a no-op.
func (s *Session) reserveDriveSlot() (*supervision.TreeReservation, bool) {
	if s == nil || s.driveCounter == nil {
		return nil, true
	}
	reservation := s.driveCounter.Reserve(supervision.SlotKindDrive)
	return reservation, reservation != nil
}
