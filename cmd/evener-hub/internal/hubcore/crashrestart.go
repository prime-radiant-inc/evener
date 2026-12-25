package hubcore

import "slices"

// crashRestart is what the hub knows about starting one session again after its
// daemon crashed with accepted input still to run.
type crashRestart struct {
	// running is whether a caller is at work on the session, and again whether
	// its daemon crashed once more in the meantime.
	running, again bool
	// held is whether a person stopped the session when no daemon was there to
	// record it.
	held bool
	// tries counts the restarts since input, the messages the session had yet
	// to finish at the last one, changed.
	tries int
	input []string
}

// maxCrashRestarts is how often a session that finishes none of its input is
// started again: at once, and after each length PauseResume's pause can have.
const maxCrashRestarts = 7

// crashRestartLocked is sessionID's entry, made when there is none. r.mu is
// held.
func (r *ResumeLocks) crashRestartLocked(sessionID string) *crashRestart {
	restart := r.crashRestarts[sessionID]
	if restart == nil {
		if r.crashRestarts == nil {
			r.crashRestarts = map[string]*crashRestart{}
		}
		restart = &crashRestart{}
		r.crashRestarts[sessionID] = restart
	}
	return restart
}

// BeginCrashRestart reports whether the caller is the one to restart sessionID,
// until EndCrashRestart. A crash reported while another caller is at work is
// left to that caller.
func (r *ResumeLocks) BeginCrashRestart(sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	restart := r.crashRestartLocked(sessionID)
	if restart.running {
		restart.again = true
		return false
	}
	restart.running = true
	return true
}

// EndCrashRestart ends the caller's work on sessionID. It reports true, and the
// work goes on, when the daemon crashed again since it began.
func (r *ResumeLocks) EndCrashRestart(sessionID string) (again bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	restart := r.crashRestartLocked(sessionID)
	again, restart.again = restart.again, false
	restart.running = again
	return again
}

// NextCrashRestart counts a restart of sessionID, which still has input to
// finish. again reports that the last restart left the same input. ok is false
// once the session was restarted often enough without finishing any of it.
// Other input than last time means that a message was finished or accepted, and
// starts the count afresh.
func (r *ResumeLocks) NextCrashRestart(sessionID string, input []string) (again, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	restart := r.crashRestartLocked(sessionID)
	if !slices.Equal(restart.input, input) {
		restart.tries, restart.input = 0, slices.Clone(input)
	}
	if restart.tries == maxCrashRestarts {
		return true, false
	}
	restart.tries++
	return restart.tries > 1, true
}

// HoldCrashRestart keeps sessionID stopped after a crash, or no longer.
func (r *ResumeLocks) HoldCrashRestart(sessionID string, held bool) {
	if r == nil || sessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if held || r.crashRestarts[sessionID] != nil {
		r.crashRestartLocked(sessionID).held = held
	}
}

// CrashRestartHeld reports whether a person's stop keeps sessionID stopped.
func (r *ResumeLocks) CrashRestartHeld(sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	restart := r.crashRestarts[sessionID]
	return restart != nil && restart.held
}

// NoteSessionResumed records that sessionID runs again, which ends a person's
// stop. A resume a person asked for also starts the count of restarts
// afresh.
func (r *ResumeLocks) NoteSessionResumed(sessionID string, byPerson bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	restart := r.crashRestarts[sessionID]
	if restart == nil {
		return
	}
	restart.held = false
	if byPerson {
		restart.tries = 0
	}
}
