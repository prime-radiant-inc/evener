package supervision

import (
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

// RepeatsWithoutNews records state as target's latest reported state and
// reports whether it equals the previous one.
func (p *JobStatusPolls) RepeatsWithoutNews(target, state string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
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
