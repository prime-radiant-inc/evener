package supervision

import "strings"

// BackgroundEscalation owns the announcement policy for undisposed
// background jobs during a one-shot drain.
//
// Announcement counts are keyed by the job SET (sorted ids joined), not a
// single flag: a job started during an announcement turn gets its own full
// escalation instead of inheriting a spent count, and a stop-and-relaunch is
// not nagged as if it had already been warned.
//
// The armed set is the set observed by the previous pass that went on to park
// in the drain's wake wait: the first announcement fires only when the
// condition survives one whole park. A park that a wake cuts short does not
// count, whatever raised the wake.
//
// A live watch excuses a background set for an entire escalation episode.
// Once any watch in that set ends, the old escalation is forgotten so the
// next episode starts with the first warning.
type BackgroundEscalation struct {
	announced       map[string]int
	armed           string
	watchSuppressed string
}

// BackgroundAction is the drain's next step for the observed background jobs.
type BackgroundAction int

const (
	// BackgroundWait leaves the set for the next drain pass and park.
	BackgroundWait BackgroundAction = iota
	// BackgroundAnnounce delivers the first announcement for the set.
	BackgroundAnnounce
	// BackgroundFinalWarning delivers the second and last announcement.
	BackgroundFinalWarning
	// BackgroundGiveUp stops waiting after two declined announcements.
	BackgroundGiveUp
)

// Observe applies the watch-end and arming transitions for one drain pass and
// reports what the pass should do. undisposed and background are the job sets
// from backgroundDrainState; each set key joins its ids with commas.
// watchCleared reports whether an unseen watch end appeared on a background
// target since the last observation. For BackgroundAnnounce and
// BackgroundFinalWarning it returns the set key the caller records once the
// turn is admitted, or rolls back after an admission failure.
func (e *BackgroundEscalation) Observe(undisposed, background []string, sole, allWatched, watchCleared bool) (BackgroundAction, string) {
	backgroundSetKey := strings.Join(background, ",")
	if e.watchSuppressed != "" {
		if watchCleared || backgroundSetKey != e.watchSuppressed || !allWatched {
			e.forget(e.watchSuppressed)
			e.watchSuppressed = ""
		}
	} else if watchCleared {
		e.forget(backgroundSetKey)
	}
	if allWatched {
		e.watchSuppressed = backgroundSetKey
	}
	if !sole {
		e.armed = ""
		return BackgroundWait, ""
	}
	setKey := strings.Join(undisposed, ",")
	if e.armed != setKey && e.announced[setKey] == 0 {
		e.armed = setKey
		return BackgroundWait, ""
	}
	switch e.announced[setKey] {
	case 0:
		return BackgroundAnnounce, setKey
	case 1:
		return BackgroundFinalWarning, setKey
	default:
		return BackgroundGiveUp, ""
	}
}

// RecordAnnouncement charges an announcement turn to setKey before delivery.
func (e *BackgroundEscalation) RecordAnnouncement(setKey string) {
	if e.announced == nil {
		e.announced = make(map[string]int)
	}
	e.announced[setKey]++
}

// RollbackAnnouncement restores setKey's count after admission refused the
// announcement before any turn ran.
func (e *BackgroundEscalation) RollbackAnnouncement(setKey string) {
	e.announced[setKey]--
}

// Wake clears the armed set after a wake cut a park short. Counts, watch
// suppression, and sets that already escalated are untouched.
func (e *BackgroundEscalation) Wake() {
	e.armed = ""
}

func (e *BackgroundEscalation) forget(setKey string) {
	delete(e.announced, setKey)
	if e.armed == setKey {
		e.armed = ""
	}
}
