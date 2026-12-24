package jobstore

import (
	"reflect"
	"slices"

	"primeradiant.com/evener/agent/provenance"
)

// journalFolds is every fold the store serves, extended one event at a time. It
// is exact while events arrive in sequence order, which is how the store appends
// them; outOfOrder records that one did not, and the folds must then be rebuilt
// from the sorted journal. The zero value is the fold of an empty journal.
type journalFolds struct {
	jobs       map[string]*JobRecord
	watches    map[string]*WatchRecord
	sends      watchSendFold
	seen       map[string]jobEventsSeen
	repeated   repeatedJobValues
	lastSeq    int64
	outOfOrder bool
}

// apply extends the folds by e, which the journal holds at line. The zero line
// says the place is unknown, and keeps the record whole.
func (f *journalFolds) apply(e Event, line journalRange) {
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
	if IsJobRecordEvent(e.Kind) {
		record := f.jobs[e.JobID]
		if e.Kind == EventJobStarted {
			record.startLine = line
		}
		f.repeated.share(record)
		record.releaseStartText()
	}
	f.sends.apply(e)
	f.noteSeen(e)
}

// repeatedJobValues lets the retained records of jobs that ran in one place,
// for one session, under one lineage hold those values once. A journal keeps
// tens of thousands of jobs and only a few hundred of these values. The records
// stay inside the store, which clones each one it returns, so nothing edits a
// shared value.
type repeatedJobValues struct {
	strings map[string]string
	lineage *provenance.Causal
}

func (v *repeatedJobValues) share(r *JobRecord) {
	if v.strings == nil {
		v.strings = make(map[string]string)
	}
	for _, s := range []*string{&r.OwnerSessionID, &r.VisibleToSession, &r.ParentSessionID, &r.ParentDelegateID, &r.WorkingDir} {
		if known, ok := v.strings[*s]; ok {
			*s = known
		} else {
			v.strings[*s] = *s
		}
	}
	for _, lineage := range []**provenance.Causal{&r.Provenance, &r.NotificationProvenance} {
		switch {
		case *lineage == nil || *lineage == v.lineage:
		case reflect.DeepEqual(*lineage, v.lineage):
			*lineage = v.lineage
		default:
			v.lineage = *lineage
		}
	}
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
