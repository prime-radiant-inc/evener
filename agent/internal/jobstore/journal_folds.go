package jobstore

import (
	"crypto/sha256"
	"encoding/binary"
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
	switch e.Kind {
	case EventJobStarted, EventJobFinished, EventJobNotificationPending:
		f.repeated.share(f.jobs[e.JobID])
	}
	f.sends.apply(e)
	f.noteSeen(e)
}

// maxInternedLineages bounds the FIFO cache of interned causal lineages so
// superseded and high-cardinality lineages remain eligible for collection while
// repeated active lineages still share pointers. maxInternedStrings caps the
// string intern map so one-shot watch IDs and generations cannot grow it
// without bound after their lineages are evicted.
const (
	maxInternedLineages = 512
	maxInternedStrings  = 512
)

// repeatedJobValues lets the retained records of jobs that ran in one place,
// for one session, under one lineage hold those values once. A journal keeps
// tens of thousands of jobs and only a few hundred of these values. The records
// stay inside the store, which clones each one it returns, so nothing edits a
// shared value.
type repeatedJobValues struct {
	strings      map[string]string
	lineages     map[[32]byte]*provenance.Causal
	lineageOrder [][32]byte
	lineageHead  int
	lineageCount int
}

func (v *repeatedJobValues) internString(s *string) {
	if *s == "" {
		return
	}
	if known, ok := v.strings[*s]; ok {
		*s = known
		return
	}
	if len(v.strings) < maxInternedStrings {
		v.strings[*s] = *s
	}
}

// internCausal interns only low-cardinality fields so high-cardinality
// DeliveryID, JobID, and SessionMessageIDs are not pinned in v.strings.
func (v *repeatedJobValues) internCausal(p *provenance.Causal) {
	for i := range p.WatchKeys {
		v.internString(&p.WatchKeys[i].WatchID)
		v.internString(&p.WatchKeys[i].WatchGeneration)
	}
	for i := range p.Chain {
		v.internString(&p.Chain[i].Kind)
		v.internString(&p.Chain[i].WatchID)
		v.internString(&p.Chain[i].WatchGeneration)
		v.internString(&p.Chain[i].SessionID)
	}
	for i := range p.FireKeys {
		v.internString(&p.FireKeys[i].WatchID)
		v.internString(&p.FireKeys[i].WatchGeneration)
	}
}

func (v *repeatedJobValues) recordLineage(sum [32]byte, p *provenance.Causal) {
	if v.lineageOrder == nil {
		v.lineageOrder = make([][32]byte, maxInternedLineages)
	}
	if v.lineageCount == maxInternedLineages {
		delete(v.lineages, v.lineageOrder[v.lineageHead])
		v.lineageHead = (v.lineageHead + 1) % maxInternedLineages
		v.lineageCount--
	}
	slot := (v.lineageHead + v.lineageCount) % maxInternedLineages
	v.lineageOrder[slot] = sum
	v.lineageCount++
	v.lineages[sum] = p
}

func hashCausal(p *provenance.Causal) [32]byte {
	var stack [512]byte
	buf := stack[:0]
	appendString := func(s string) {
		buf = binary.LittleEndian.AppendUint64(buf, uint64(len(s)))
		buf = append(buf, s...)
	}
	buf = binary.LittleEndian.AppendUint64(buf, uint64(len(p.WatchKeys)))
	for i := range p.WatchKeys {
		appendString(p.WatchKeys[i].WatchID)
		appendString(p.WatchKeys[i].WatchGeneration)
	}
	buf = binary.LittleEndian.AppendUint64(buf, uint64(len(p.Chain)))
	for i := range p.Chain {
		appendString(p.Chain[i].Kind)
		appendString(p.Chain[i].WatchID)
		appendString(p.Chain[i].WatchGeneration)
		appendString(p.Chain[i].DeliveryID)
		appendString(p.Chain[i].SessionID)
		appendString(p.Chain[i].JobID)
	}
	buf = binary.LittleEndian.AppendUint64(buf, uint64(len(p.FireKeys)))
	for i := range p.FireKeys {
		appendString(p.FireKeys[i].WatchID)
		appendString(p.FireKeys[i].WatchGeneration)
		appendString(p.FireKeys[i].DeliveryID)
	}
	buf = binary.LittleEndian.AppendUint64(buf, uint64(len(p.SessionMessageIDs)))
	for i := range p.SessionMessageIDs {
		appendString(p.SessionMessageIDs[i])
	}
	if p.ChainTruncated {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	return sha256.Sum256(buf)
}

func causalEqual(a, b *provenance.Causal) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.ChainTruncated == b.ChainTruncated &&
		slices.Equal(a.WatchKeys, b.WatchKeys) &&
		slices.Equal(a.Chain, b.Chain) &&
		slices.Equal(a.FireKeys, b.FireKeys) &&
		slices.Equal(a.SessionMessageIDs, b.SessionMessageIDs)
}

func (v *repeatedJobValues) share(r *JobRecord) {
	if v.strings == nil {
		v.strings = make(map[string]string)
	}
	if v.lineages == nil {
		v.lineages = make(map[[32]byte]*provenance.Causal)
	}
	for _, s := range []*string{&r.OwnerSessionID, &r.VisibleToSession, &r.ParentSessionID, &r.ParentDelegateID, &r.WorkingDir} {
		v.internString(s)
	}
	for _, lineage := range []**provenance.Causal{&r.Provenance, &r.NotificationProvenance} {
		if *lineage == nil {
			continue
		}
		sum := hashCausal(*lineage)
		if existing, ok := v.lineages[sum]; ok {
			if causalEqual(*lineage, existing) {
				*lineage = existing
			}
			// On a digest collision, leave the incoming lineage unshared rather
			// than replacing the cached entry or allocating a bucket slice.
			continue
		}
		v.internCausal(*lineage)
		v.recordLineage(sum, *lineage)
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
