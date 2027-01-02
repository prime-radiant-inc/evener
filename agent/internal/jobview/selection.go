package jobview

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
)

const (
	// DefaultListLimit is the default page size for job_list.
	DefaultListLimit = 50
	// MaxListLimit is the maximum page size for job_list.
	MaxListLimit = 100
	// MinBlockTimeoutMS is the lower clamp for a positive max_wait_ms request.
	MinBlockTimeoutMS = 1000
	// MaxBlockTimeoutMS is the upper clamp for a positive max_wait_ms request.
	MaxBlockTimeoutMS = 60000
)

// ClampBlockTimeout clamps a positive max_wait_ms request into
// [MinBlockTimeoutMS, MaxBlockTimeoutMS].
func ClampBlockTimeout(ms int) time.Duration {
	return time.Duration(min(max(ms, MinBlockTimeoutMS), MaxBlockTimeoutMS)) * time.Millisecond
}

// FilterFromArgs parses job_list arguments into a Filter.
func FilterFromArgs(args map[string]any) (Filter, error) {
	limit := DefaultListLimit
	if n, ok := tool.IntArg(args, "limit"); ok {
		limit = n
	}
	if limit <= 0 {
		return Filter{}, errors.New("limit must be greater than 0")
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	offset := 0
	if n, ok := tool.IntArg(args, "offset"); ok {
		offset = n
	}
	if offset < 0 {
		return Filter{}, errors.New("offset must be non-negative")
	}
	statuses, err := StatusArrayArg(args, "status")
	if err != nil {
		return Filter{}, err
	}
	types, err := TypeArrayArg(args, "type")
	if err != nil {
		return Filter{}, err
	}
	return Filter{
		Statuses:           statuses,
		Types:              types,
		Limit:              limit,
		Offset:             offset,
		IncludeNested:      tool.BoolArg(args, "include_nested"),
		IncludeDescendants: tool.BoolArg(args, "include_descendants"),
	}, nil
}

// StatusArrayArg parses a status filter list from tool arguments.
func StatusArrayArg(args map[string]any, key string) ([]jobstore.Status, error) {
	return tool.StringListArg(args, key, func(s string) (jobstore.Status, error) {
		if appwire.JobListStatusFilterValid(s) {
			return jobstore.Status(s), nil
		}
		return "", fmt.Errorf("invalid job status %q", s)
	})
}

// TypeArrayArg parses a job-type filter list from tool arguments.
func TypeArrayArg(args map[string]any, key string) ([]jobstore.JobType, error) {
	return tool.StringListArg(args, key, func(s string) (jobstore.JobType, error) {
		jobType := jobstore.JobType(s)
		switch jobType {
		case jobstore.JobShell, jobstore.JobType(jobstore.DelegateResourceType):
			return jobType, nil
		}
		return "", fmt.Errorf("invalid job type %q", jobType)
	})
}

// ShortTimestamp renders an RFC3339Nano timestamp as "YYYY-MM-DD HH:MM",
// returning "" if empty or unparseable.
func ShortTimestamp(ts string) string {
	if ts == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02 15:04")
}

// CollapseWhitespace trims text and collapses inner whitespace runs to one space.
func CollapseWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// Filter selects rows for a listing. The caller walks descendants and applies
// pagination once to the merged results.
type Filter struct {
	Status             jobstore.Status
	Statuses           []jobstore.Status
	Type               jobstore.JobType
	Types              []jobstore.JobType
	Limit              int
	Offset             int
	IncludeNested      bool
	IncludeDescendants bool
}

// Records returns borrowed rows, newest first. A live row supersedes its stored
// copy even when the live row itself doesn't match the filter.
func (filter Filter) Records(stored, live map[string]*jobstore.JobRecord, sessionID string) []*jobstore.JobRecord {
	var jobs []*jobstore.JobRecord
	for jobID, rec := range stored {
		if _, running := live[jobID]; !running && keepListedJobRow(rec, filter, sessionID) {
			jobs = append(jobs, rec)
		}
	}
	for _, rec := range live {
		if keepListedJobRow(rec, filter, sessionID) {
			jobs = append(jobs, rec)
		}
	}
	slices.SortFunc(jobs, CompareNewestFirst)
	return jobs
}

func keepListedJobRow(rec *jobstore.JobRecord, filter Filter, sessionID string) bool {
	if !filter.IncludeNested && (rec.ParentJobID != "" || rec.ParentDelegateID != "") && rec.OwnerSessionID != sessionID {
		return false
	}
	return filter.Matches(rec.Status, rec.Type)
}

// Matches applies the same status and type constraints to records and projected
// shell and delegate entries. Every specified constraint must match.
func (filter Filter) Matches(status jobstore.Status, kind jobstore.JobType) bool {
	if filter.Status != "" && status != filter.Status {
		return false
	}
	if len(filter.Statuses) > 0 && !slices.Contains(filter.Statuses, status) {
		return false
	}
	if filter.Type != "" && kind != filter.Type {
		return false
	}
	if len(filter.Types) > 0 && !slices.Contains(filter.Types, kind) {
		return false
	}
	return true
}

// CompareNewestFirst orders jobs by start time, newest first.
func CompareNewestFirst(a, b *jobstore.JobRecord) int {
	return CompareActivity(a.StartedAt, a.JobID, b.StartedAt, b.JobID)
}

// CompareActivity breaks timestamp ties by ascending ID so pages are stable.
func CompareActivity(a time.Time, aID string, b time.Time, bID string) int {
	return cmp.Or(b.Compare(a), cmp.Compare(aID, bID))
}

// Bounds returns the half-open page within total rows. A nonpositive limit
// leaves the page unbounded.
func (filter Filter) Bounds(total int) (start, end int) {
	start = min(max(filter.Offset, 0), total)
	end = total
	if filter.Limit > 0 && filter.Limit < total-start {
		end = start + filter.Limit
	}
	return start, end
}

// Page returns the selected rows and the full count before paging.
func (filter Filter) Page(rows []*jobstore.JobRecord) ([]*jobstore.JobRecord, int) {
	start, end := filter.Bounds(len(rows))
	return rows[start:end], len(rows)
}

// DetailedStatus keeps every active shell and the most recent terminal shells
// in listing order.
func DetailedStatus(records []*jobstore.JobRecord) []*jobstore.JobRecord {
	const terminalLimit = 50
	jobs := make([]*jobstore.JobRecord, 0, len(records))
	terminal := 0
	for _, rec := range records {
		if rec == nil || rec.Type != jobstore.JobShell {
			continue
		}
		if rec.Status.IsTerminal() {
			if terminal >= terminalLimit {
				continue
			}
			terminal++
		}
		jobs = append(jobs, rec)
	}
	return jobs
}
