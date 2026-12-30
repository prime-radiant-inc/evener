package worktree

import "fmt"

// LockState distinguishes an absent lock from a bare lock, which has an
// empty reason but belongs to someone else.
func (e PorcelainEntry) LockState(sessionID, delegateID string) LockState {
	if !e.Locked {
		return Unlocked
	}
	return ClassifyReason(e.LockReason, sessionID, delegateID)
}

// Occupancy is one session's view of a checkout lock at the time of a Git
// listing. A delegate marker never counts as the parent's occupancy lock.
type Occupancy struct {
	path      string
	sessionID string
	state     LockState
	reason    string
}

// Occupancy uses the caller's path for Git, even when the listing named
// the checkout through an alias or did not list it at all.
func (e PorcelainEntry) Occupancy(path, sessionID string) Occupancy {
	return Occupancy{path: path, sessionID: sessionID, state: e.LockState(sessionID, ""), reason: e.LockReason}
}

// CheckCurrent permits a switch to the occupied checkout only while the
// session still holds the lock. It must never unlock and re-lock the lane.
func (o Occupancy) CheckCurrent() error {
	if Decide(EvEnterCurrent, o.state) == ActNone {
		return nil
	}
	detail := o.reason
	if detail == "" {
		detail = "unlocked"
	}
	return fmt.Errorf("manage_worktree switch: %s is the worktree already occupied, but it is not locked with this session's own marker (%s); refusing", o.path, detail)
}

// Enter reports whether this switch took a new lock. Only a new lock can
// be rolled back when the environment swap fails.
func (o Occupancy) Enter(run GitRunner) (acquired bool, err error) {
	switch Decide(EvEnter, o.state) {
	case ActLock:
		if _, err := run("worktree", "lock", "--reason", FormatSessionMarker(o.sessionID), o.path); err != nil {
			return false, fmt.Errorf("manage_worktree switch: locking the target: %w", err)
		}
		return true, nil
	case ActAdopt:
		return false, nil
	default:
		return false, fmt.Errorf("manage_worktree switch: %s is locked (%s)", o.path, o.reason)
	}
}

// Leave releases only this session's marker. The caller names the lane
// in any diagnostic, whether leaving the current checkout or closing.
func (o Occupancy) Leave(run GitRunner) error {
	if Decide(EvLeave, o.state) != ActUnlock {
		return nil
	}
	_, err := run("worktree", "unlock", o.path)
	return err
}

// Restore must land somewhere, even when a foreign owner holds the lock.
func (o Occupancy) Restore(run GitRunner) (warning string, err error) {
	switch Decide(EvRestoreLand, o.state) {
	case ActLock:
		if _, err := run("worktree", "lock", "--reason", FormatSessionMarker(o.sessionID), o.path); err != nil {
			return "", fmt.Errorf("manage_worktree exit: locking the restore target: %w", err)
		}
		return "", nil
	case ActAdopt:
		return "", nil
	default:
		return fmt.Sprintf("restore target %s is locked by another owner (%s); continuing and co-occupying it", o.path, o.reason), nil
	}
}

// BeforeRemoval releases this session's stale markers immediately. Its
// current checkout stays locked until the session restores its environment.
// Force never overrides another owner's lock.
func (o Occupancy) BeforeRemoval(run GitRunner, current bool) (unlockAtRestore bool, err error) {
	event := EvRemoveTarget
	if current {
		event = EvRemoveCurrent
	}
	switch Decide(event, o.state) {
	case ActNone:
		return false, nil
	case ActUnlock:
		return true, nil
	case ActUnlockProceed:
		if _, err := run("worktree", "unlock", o.path); err != nil {
			return false, fmt.Errorf("manage_worktree remove: unlocking crash-residue lock: %w", err)
		}
		return false, nil
	default:
		detail := o.reason
		if detail == "" {
			detail = "no reason"
		}
		if current {
			return false, fmt.Errorf("manage_worktree remove: %s is locked (%s); refusing", o.path, detail)
		}
		return false, fmt.Errorf("manage_worktree remove: %s is locked (%s); refusing (force does not override a lock)", o.path, detail)
	}
}
