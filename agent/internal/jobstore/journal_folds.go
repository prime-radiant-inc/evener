package jobstore

import "slices"

// journalFolds is every fold the store serves, extended one event at a time. It
// is exact while events arrive in sequence order, which is how the store appends
// them; outOfOrder records that one did not, and the folds must then be rebuilt
// from the sorted journal. The zero value is the fold of an empty journal.
type journalFolds struct {
	jobs       map[string]*JobRecord
	watches    map[string]*WatchRecord
	sends      watchSendFold
	seen       map[string]jobEventsSeen
	lastSeq    int64
	outOfOrder bool
}

func (f *journalFolds) apply(e Event) {
	if f.jobs == nil {
		f.jobs = make(map[string]*JobRecord)
		f.watches = make(map[string]*WatchRecord)
		f.sends = newWatchSendFold()
		f.seen = make(map[string]jobEventsSeen)
	}
	if e.Seq < f.lastSeq {
		f.outOfOrder = true
	}
	f.lastSeq = max(f.lastSeq, e.Seq)
	Apply(f.jobs, f.watches, e)
	f.sends.apply(e)
	f.noteSeen(e)
}

// jobEventsSeen records which events the journal holds for a job, including the
// ones its record ignored: the first finish fixes a record's terminal generation,
// and a notification for any other generation leaves no trace on it.
type jobEventsSeen struct {
	started  bool
	finished []string
	pending  []string
}

func (f *journalFolds) noteSeen(e Event) {
	seen := f.seen[e.JobID]
	switch e.Kind {
	case EventJobStarted:
		seen.started = true
	case EventJobFinished:
		seen.finished = appendMissing(seen.finished, e.TerminalGen)
	case EventJobNotificationPending:
		seen.pending = appendMissing(seen.pending, e.TerminalGen)
	default:
		return
	}
	f.seen[e.JobID] = seen
}

func (s jobEventsSeen) has(kind EventKind, terminalGen string) bool {
	switch kind {
	case EventJobStarted:
		return s.started
	case EventJobFinished:
		return slices.Contains(s.finished, terminalGen)
	case EventJobNotificationPending:
		return slices.Contains(s.pending, terminalGen)
	default:
		return false
	}
}

func appendMissing(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}
