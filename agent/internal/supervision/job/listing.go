package job

import (
	"slices"
	"sync"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
)

// Listing reads one manager's durable job records with its live runs
// overlaid. The manager binds the store, session, runs and lock it uses for
// one read; Listing caches nothing and owns no lock of its own.
type Listing struct {
	store     *jobstore.Store
	sessionID string
	runs      *Registry
	mu        sync.Locker
}

// NewListing binds store, sessionID and runs to the manager lock mu.
func NewListing(store *jobstore.Store, sessionID string, runs *Registry, mu sync.Locker) *Listing {
	return &Listing{store: store, sessionID: sessionID, runs: runs, mu: mu}
}

// Live snapshots the in-memory record of every durably-started running job,
// keyed by job id. It is the live overlay every listing of this session's jobs
// lays over the durable fold: fields no event carries live only here
// (Background, Phase, LastActivity), so a folded record reads them empty
// however the job was launched. A run enters the snapshot only once its
// job_started event is appended, so every job here is in the durable log too.
func (l *Listing) Live() map[string]*jobstore.JobRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	live := make(map[string]*jobstore.JobRecord)
	for id, run := range l.runs.All() {
		if !run.DurableStarted {
			continue
		}
		rec := run.Rec.Clone()
		// OutputBytes on the live record is only stamped at terminal; a running
		// job's listing reports the live lifetime output count instead of 0.
		if rec.Status == jobstore.StatusRunning && run.Output != nil {
			rec.OutputBytes = run.Output.Len()
		}
		live[id] = rec
	}
	return live
}

// List returns the rows filter selects with its offset and limit applied, or
// nil when the store cannot be read.
func (l *Listing) List(filter jobview.Filter) []*jobstore.JobRecord {
	jobs, _, err := l.ListPage(filter)
	if err != nil {
		return nil
	}
	return jobs
}

// ListPage returns the rows filter selects after applying its offset and
// limit, and the full count of matched rows before paging. Store errors
// propagate.
func (l *Listing) ListPage(filter jobview.Filter) ([]*jobstore.JobRecord, int, error) {
	total := 0
	jobs, err := l.selectListedJobs(filter, func(jobs []*jobstore.JobRecord) []*jobstore.JobRecord {
		jobs, total = filter.Page(jobs)
		return jobs
	})
	if err != nil {
		return nil, 0, err
	}
	return jobs, total, nil
}

// StatusJobs returns the job rows a status snapshot shows, preserving live
// running jobs from memory when the store cannot be read.
func (l *Listing) StatusJobs() []*jobstore.JobRecord {
	jobs, err := l.selectListedJobs(jobview.Filter{}, jobview.DetailedStatus)
	if err == nil {
		return jobs
	}
	liveMap := l.Live()
	if len(liveMap) == 0 {
		return nil
	}
	return jobview.DetailedStatus(jobview.Filter{}.Records(nil, liveMap, l.sessionID))
}

// selectListedJobs returns copies of the rows choose keeps out of every row
// filter accepts, newest first. choose sees the store's own records, so it
// only reads them; copying after the choice keeps a short list cheap in a
// long history.
func (l *Listing) selectListedJobs(filter jobview.Filter, choose func([]*jobstore.JobRecord) []*jobstore.JobRecord) ([]*jobstore.JobRecord, error) {
	live := l.Live()
	selected, err := l.store.SelectJobs(func(stored map[string]*jobstore.JobRecord) []*jobstore.JobRecord {
		return choose(filter.Records(stored, live, l.sessionID))
	})
	if err != nil {
		return nil, err
	}
	// A running row outside the snapshot may be a job that started since it was
	// taken. The snapshot cannot be taken inside the selection: the manager
	// lock may be held around store calls, never the reverse.
	startedSince := func(rec *jobstore.JobRecord) bool {
		return rec.Status == jobstore.StatusRunning && live[rec.JobID] == nil
	}
	if slices.ContainsFunc(selected, startedSince) {
		now := l.Live()
		for i, rec := range selected {
			if started := now[rec.JobID]; started != nil && startedSince(rec) {
				selected[i] = started
			}
		}
	}
	return selected, nil
}
