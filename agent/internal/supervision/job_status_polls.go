package supervision

import (
	"fmt"
	"strings"
	"sync"
)

// JobStatusPolls remembers, per target, the state a job_status call last
// reported. A repeat call on a running target that reports the same state
// carries no news, so it is a wait in disguise.
type JobStatusPolls struct {
	mu   sync.Mutex
	last map[string]string
}

// JobStatusPollState is the state a running shell job's job_status result
// reports apart from its ever-advancing clocks, or "" when the target is not
// running (a finished target is always worth reading).
func JobStatusPollState(status, phase string, runningForMS *int64) string {
	if runningForMS == nil {
		return ""
	}
	return status + "/" + phase
}

// DelegateStatusPollState is the state a running delegate's job_status result
// reports apart from its ever-advancing clocks, or "" when the target is not
// running (a finished target is always worth reading).
func DelegateStatusPollState(lifecycle, phase string, needsAttention bool, activityReports uint64, runningForMS *int64) string {
	if runningForMS == nil {
		return ""
	}
	return fmt.Sprintf("%s/%s/%t/%d", lifecycle, phase, needsAttention, activityReports)
}

// RepeatsWithoutNews records state as target's latest reported state and
// reports whether it equals the previous one. An empty state drops target's
// remembered state instead: a target that is not running is always worth
// reading, so a later running read is not a repeat.
func (p *JobStatusPolls) RepeatsWithoutNews(target, state string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if state == "" {
		delete(p.last, target)
		return false
	}
	if p.last == nil {
		p.last = map[string]string{}
	}
	prev, seen := p.last[target]
	p.last[target] = state
	return seen && prev == state
}

// ForgetDelegates drops every delegate's remembered state, for an attention
// report about a delegate.
func (p *JobStatusPolls) ForgetDelegates() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for target := range p.last {
		if strings.HasPrefix(target, "dlg_") {
			delete(p.last, target)
		}
	}
}

// ForgetAll drops every remembered state.
func (p *JobStatusPolls) ForgetAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.last)
}

// Forget drops target's remembered state; the next job_status call on it is
// treated as a first call. A notification about the target is news, so it
// resets the memory.
func (p *JobStatusPolls) Forget(target string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.last, target)
}
