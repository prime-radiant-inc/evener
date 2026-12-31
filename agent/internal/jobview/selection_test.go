package jobview

import (
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestListingOverlaysLiveBeforeFilteringAndPaging(t *testing.T) {
	t.Parallel()
	started := time.Unix(100, 0)
	stored := map[string]*jobstore.JobRecord{
		"a": {JobID: "a", Status: jobstore.StatusRunning, StartedAt: started},
		"b": {JobID: "b", Status: jobstore.StatusRunning, StartedAt: started},
		"c": {JobID: "c", Status: jobstore.StatusRunning, StartedAt: started},
		"d": {JobID: "d", Status: jobstore.StatusRunning, StartedAt: started.Add(time.Second)},
	}
	live := map[string]*jobstore.JobRecord{
		"a": {JobID: "a", Status: jobstore.StatusRunning, StartedAt: started, Phase: "busy"},
		"c": {JobID: "c", Status: jobstore.StatusRunning, StartedAt: started, ParentDelegateID: "parent", OwnerSessionID: "child"},
	}
	filter := Filter{Status: jobstore.StatusRunning, Offset: 1, Limit: 1}
	rows := filter.Records(stored, live, "root")
	if !slices.Equal(rows, []*jobstore.JobRecord{stored["d"], live["a"], stored["b"]}) {
		t.Fatalf("listed records = %+v, want newest, live, then stored in ID order", rows)
	}
	page, total := filter.Page(rows)
	if total != 3 || len(page) != 1 || page[0] != live["a"] {
		t.Fatalf("page = %+v of %d, want only the live row of 3", page, total)
	}
}

// TestCovKeepListedJobRow exercises all filter branches of keepListedJobRow.
func TestCovKeepListedJobRow(t *testing.T) {
	t.Parallel()
	sessionID := "sess1"
	owningSession := "sess1"

	// No filter — everything passes.
	rec := &jobstore.JobRecord{JobID: "job1", OwnerSessionID: owningSession}
	if !keepListedJobRow(rec, Filter{}, sessionID) {
		t.Fatal("empty filter should keep record")
	}

	// Nested job from different session, IncludeNested false.
	nested := &jobstore.JobRecord{JobID: "job2", ParentJobID: "parent", OwnerSessionID: "other"}
	if keepListedJobRow(nested, Filter{IncludeNested: false}, sessionID) {
		t.Fatal("nested job from different session should be excluded")
	}
	// Nested job with IncludeNested true.
	if !keepListedJobRow(nested, Filter{IncludeNested: true}, sessionID) {
		t.Fatal("nested job with IncludeNested should be kept")
	}
	// Nested job owned by same session — still kept even without IncludeNested.
	ownNested := &jobstore.JobRecord{JobID: "job3", ParentJobID: "parent", OwnerSessionID: sessionID}
	if !keepListedJobRow(ownNested, Filter{IncludeNested: false}, sessionID) {
		t.Fatal("nested job owned by same session should be kept")
	}

	// Status filter mismatch.
	if keepListedJobRow(rec, Filter{Status: jobstore.StatusRunning}, sessionID) {
		t.Fatal("status mismatch should exclude")
	}
	// Status filter match.
	rec.Status = jobstore.StatusRunning
	if !keepListedJobRow(rec, Filter{Status: jobstore.StatusRunning}, sessionID) {
		t.Fatal("status match should keep")
	}

	// Statuses filter.
	if keepListedJobRow(rec, Filter{Statuses: []jobstore.Status{jobstore.StatusCompleted}}, sessionID) {
		t.Fatal("statuses mismatch should exclude")
	}
	if !keepListedJobRow(rec, Filter{Statuses: []jobstore.Status{jobstore.StatusRunning, jobstore.StatusCompleted}}, sessionID) {
		t.Fatal("statuses match should keep")
	}

	// Type filter mismatch.
	delegateType := jobstore.JobType(jobstore.DelegateResourceType)
	if keepListedJobRow(rec, Filter{Type: delegateType}, sessionID) {
		t.Fatal("type mismatch should exclude")
	}
	// Type filter match.
	rec.Type = jobstore.JobShell
	if !keepListedJobRow(rec, Filter{Type: jobstore.JobShell}, sessionID) {
		t.Fatal("type match should keep")
	}

	// Types filter.
	if keepListedJobRow(rec, Filter{Types: []jobstore.JobType{delegateType}}, sessionID) {
		t.Fatal("types mismatch should exclude")
	}
	if !keepListedJobRow(rec, Filter{Types: []jobstore.JobType{jobstore.JobShell, delegateType}}, sessionID) {
		t.Fatal("types match should keep")
	}
}

func TestCovStatusAllowed(t *testing.T) {
	t.Parallel()
	filter := Filter{Statuses: []jobstore.Status{jobstore.StatusRunning, jobstore.StatusCompleted}}
	if !filter.Matches(jobstore.StatusRunning, jobstore.JobShell) {
		t.Fatal("running should be allowed")
	}
	if filter.Matches(jobstore.StatusFailed, jobstore.JobShell) {
		t.Fatal("failed should not be allowed")
	}
}

func TestCovTypeAllowed(t *testing.T) {
	t.Parallel()
	filter := Filter{Types: []jobstore.JobType{jobstore.JobShell}}
	if !filter.Matches(jobstore.StatusRunning, jobstore.JobShell) {
		t.Fatal("shell should be allowed")
	}
	delegateType := jobstore.JobType(jobstore.DelegateResourceType)
	if filter.Matches(jobstore.StatusRunning, delegateType) {
		t.Fatal("delegate should not be allowed")
	}
}

// Projected shell and delegate entries use just status and type.
func TestCovStableJobListItemMatches(t *testing.T) {
	t.Parallel()
	status, kind := jobstore.Status("running"), jobstore.JobType("shell")

	// No filter — passes.
	if !(Filter{}).Matches(status, kind) {
		t.Fatal("empty filter should match")
	}

	// Status match.
	if !(Filter{Status: jobstore.StatusRunning}).Matches(status, kind) {
		t.Fatal("status match should pass")
	}

	// Status mismatch.
	if (Filter{Status: jobstore.StatusCompleted}).Matches(status, kind) {
		t.Fatal("status mismatch should fail")
	}

	// Statuses match.
	if !(Filter{Statuses: []jobstore.Status{jobstore.StatusRunning}}).Matches(status, kind) {
		t.Fatal("statuses match should pass")
	}

	// Statuses mismatch.
	if (Filter{Statuses: []jobstore.Status{jobstore.StatusCompleted}}).Matches(status, kind) {
		t.Fatal("statuses mismatch should fail")
	}

	// Type match.
	if !(Filter{Type: jobstore.JobShell}).Matches(status, kind) {
		t.Fatal("type match should pass")
	}

	// Type mismatch.
	delegateType := jobstore.JobType(jobstore.DelegateResourceType)
	if (Filter{Type: delegateType}).Matches(status, kind) {
		t.Fatal("type mismatch should fail")
	}

	// Types match.
	if !(Filter{Types: []jobstore.JobType{jobstore.JobShell}}).Matches(status, kind) {
		t.Fatal("types match should pass")
	}

	// Types mismatch.
	if (Filter{Types: []jobstore.JobType{delegateType}}).Matches(status, kind) {
		t.Fatal("types mismatch should fail")
	}
}

func TestDetailedStatusJobRecords_OmitsLegacyDelegateActivations(t *testing.T) {
	t.Parallel()
	records := DetailedStatus([]*jobstore.JobRecord{{
		JobID:  "job_exhausted",
		Type:   jobstore.JobType(jobstore.DelegateResourceType),
		Status: jobstore.StatusExhausted,
		Reason: "tool_round_budget_exhausted",
	}})
	if len(records) != 0 {
		t.Fatalf("legacy delegate activation records = %+v, want none", records)
	}
}
