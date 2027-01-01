package activityquery

import (
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/appwire"
)

// JobSourceReady reports whether owner's job source is complete at version.
func (index *Index) JobSourceReady(owner string, version uint64) bool {
	return jobSourceReady(index.Jobs[owner], version)
}

func jobSourceReady(source *JobIndex, version uint64) bool {
	return source != nil && source.Complete && source.Version == version
}

// JobSourceNeedsRefresh reports whether owner's job source needs folding at
// version. An established source is due when incomplete or folded elsewhere; a
// cold source only when newSources admits it. A nil newSources admits none.
func (index *Index) JobSourceNeedsRefresh(owner string, version uint64, newSources map[string]uint64) bool {
	source := index.Jobs[owner]
	if source == nil || !source.Established {
		_, isNew := newSources[owner]
		return isNew
	}
	return !jobSourceReady(source, version)
}

// SummarizeJobs counts scoped shell jobs from complete sources at version and
// records bounded recovery demand for established sources that are not
// current or are unavailable.
func (index *Index) SummarizeJobs(result *appwire.SessionActivitySummary, version uint64, scope appwire.SessionActivityScope, sourceOwners, owners map[string]bool) {
	unavailable := make(map[string]bool, len(result.Issues))
	for _, issue := range result.Issues {
		unavailable[issue.Ref] = true
	}
	for owner := range sourceOwners {
		if index.JobSourceNeedsRefresh(owner, version, nil) && !unavailable[bucketref.RefFor("", owner)] {
			result.RefreshPending = true
		}
	}
	// A source that is neither established nor new has no authority to count from.
	result.Jobs.Known = true
	for owner := range owners {
		if !index.JobSourceReady(owner, version) {
			result.Jobs = appwire.SessionActivityCounts{}
			return
		}
		source := index.Jobs[owner]
		for _, job := range source.Jobs {
			if !JobEligible(job) || !index.ShowsJob(scope, owner, job, func(id string) bool { return owners[id] }) {
				continue
			}
			terminal, outcome := jobview.ActivityOutcome(job.Status)
			result.Jobs.Total++
			if !terminal {
				result.Jobs.Active++
			} else if outcome == "failure" {
				result.Jobs.Failed++
			} else {
				result.Jobs.Completed++
			}
		}
	}
}
