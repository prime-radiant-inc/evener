package activityquery

import (
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/appwire"
)

// SummarizeJobs counts scoped shell jobs from complete sources at version and
// records bounded recovery demand for established sources that are not
// current or are unavailable.
func (index *Index) SummarizeJobs(result *appwire.SessionActivitySummary, version uint64, scope appwire.SessionActivityScope, sourceOwners, owners map[string]bool) {
	unavailable := make(map[string]bool, len(result.Issues))
	for _, issue := range result.Issues {
		unavailable[issue.Ref] = true
	}
	for owner := range sourceOwners {
		source := index.Jobs[owner]
		if source != nil && source.Established && (!source.Complete || source.Version != version) && !unavailable[bucketref.RefFor("", owner)] {
			result.RefreshPending = true
		}
	}
	// A source that is neither established nor new has no authority to count from.
	result.Jobs.Known = true
	for owner := range owners {
		source := index.Jobs[owner]
		if source == nil || !source.Complete || source.Version != version {
			result.Jobs = appwire.SessionActivityCounts{}
			return
		}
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
