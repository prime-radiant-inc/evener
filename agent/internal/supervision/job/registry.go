package job

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/supervision"
)

// Run is one job run registered with a Registry. Its exported fields are
// guarded by the owning job manager's mu; the registry mutex guards only
// membership in the registry and its finishing list.
type Run struct {
	Rec             *jobstore.JobRecord
	Output          *jobstore.OutputStore
	DurableStarted  bool
	StopStatus      jobstore.Status
	StopReason      string
	Terminal        *TerminalJob
	Finalize        *FinalizeAttempt
	ForwardDisabled bool
	// LastFedOffset is the highest stream end offset fed to this job's output
	// matcher, the monotone guard a regressed feed trips: the per-job output
	// pump is single-goroutine, so this is monotone; a regression signals a
	// caller bug and the offending chunk is dropped rather than corrupting the
	// matcher's scan-offset accounting. It lives on the run so the guard dies
	// with the job and a late feed from a draining pump cannot resurrect it
	// for an exited job. Guarded by the owning job manager's mu.
	LastFedOffset int64
	// Completion distinguishes a durable terminal close of done from teardown
	// abandonment. Stop receipts must not treat both channel closes as the same
	// lifecycle proof.
	Completion atomic.Uint32
	// DelegateShell is the exact process receipt for a shell owned by a stable
	// delegate generation. It remains nil for root-owned shells.
	DelegateShell *ShellReceipt
	// Reminders is guarded by the owning job manager's mu along with
	// Rec.LastActivity.
	Reminders Reminders

	signal   func()
	done     chan struct{}
	doneOnce sync.Once
}

// NewRun returns a run with a fresh completion channel and the given record,
// output store and signal callback.
func NewRun(rec *jobstore.JobRecord, output *jobstore.OutputStore, signal func()) *Run {
	return &Run{
		Rec:    rec,
		Output: output,
		signal: signal,
		done:   make(chan struct{}),
	}
}

// Done returns the run's completion channel. The channel is closed exactly
// once by one of the CloseDone methods.
func (run *Run) Done() <-chan struct{} {
	if run == nil {
		return nil
	}
	return run.done
}

// Signal returns the run's signal callback. The owning manager's mu guards
// SetSignal.
func (run *Run) Signal() func() {
	if run == nil {
		return nil
	}
	return run.signal
}

// SetSignal installs the run's signal callback. The owning manager's mu
// guards it.
func (run *Run) SetSignal(signal func()) {
	if run == nil {
		return
	}
	run.signal = signal
}

// IsTransitioningLocked reports whether run has entered terminal/finalize/stop
// handling and therefore owes a state-change wake. Caller must hold the owning
// job manager's mu.
func (run *Run) IsTransitioningLocked() bool {
	return run != nil && (run.Terminal != nil || run.Finalize != nil || run.StopStatus != "")
}

// TerminalJob is the terminal outcome of a run.
type TerminalJob struct {
	Status                       jobstore.Status
	Reason                       string
	ExhaustionBudget             string
	ExhaustionLimit              int
	ExitCode                     *int
	EndedAt                      time.Time
	OutputBytes                  int64
	Generation                   string
	Finished                     jobstore.Event
	FinishedForwarded            bool
	FinishedEmitted              bool
	NotificationPending          jobstore.Event
	NotificationPendingAppended  bool
	NotificationPendingForwarded bool
}

// FinalizeAttempt is the single in-flight finalization of a run.
type FinalizeAttempt struct {
	Done chan struct{}
	Err  error
}

// RunCompletion identifies how a Run's completion channel closed.
type RunCompletion uint32

const (
	RunCompletionUnknown RunCompletion = iota
	RunCompletionDurable
	RunCompletionAbandoned
)

// CloseDone closes a run's completion channel with an unknown completion kind.
func (run *Run) CloseDone() {
	run.CloseDoneWith(RunCompletionUnknown)
}

// CloseDoneDurable closes a run's completion channel as a durable terminal.
func (run *Run) CloseDoneDurable() {
	run.CloseDoneWith(RunCompletionDurable)
}

// CloseDoneAbandoned closes a run's completion channel as teardown abandonment.
func (run *Run) CloseDoneAbandoned() {
	run.CloseDoneWith(RunCompletionAbandoned)
}

// CloseDoneWith closes a run's completion channel exactly once, recording
// completion.
func (run *Run) CloseDoneWith(completion RunCompletion) {
	if run == nil {
		return
	}
	run.doneOnce.Do(func() {
		run.Completion.Store(uint32(completion))
		close(run.done)
	})
}

// Registry owns the runs currently registered by one job manager and the
// completion channels of runs that left the live set but may still be closing.
// Its zero value is not usable; construct one with NewRegistry.
//
// LOCK RULE: the registry's mutex is a leaf. Registry methods never call
// manager, session or callback code and never take the job manager's mu.
// Production writers hold the manager's mu while calling Put, Remove and the
// finishing methods, so a reader that holds the manager's mu still observes
// runs and watches atomically. Readers that need only run state call the
// registry without the manager's mu.
type Registry struct {
	mu        locktrace.Mutex
	runs      map[string]*Run
	finishing []<-chan struct{}
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{runs: make(map[string]*Run)}
}

// Name installs rule and tracer on the registry mutex. Call it once before the
// registry is shared.
func (r *Registry) Name(rule string, tracer *locktrace.Tracer) {
	if r == nil {
		return
	}
	r.mu.Name(rule, tracer)
}

// Put registers run under its record's job id, replacing any existing entry.
// Replacing an entry leaves the finishing list unchanged. Production callers
// hold the owning manager's mu.
func (r *Registry) Put(run *Run) {
	id := run.Rec.JobID
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs[id] = run
}

// Get returns the registered run for id.
func (r *Registry) Get(id string) (*Run, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runs[id]
	return run, ok
}

// Remove deletes id from the registry and returns the removed run.
func (r *Registry) Remove(id string) (*Run, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runs[id]
	if ok {
		delete(r.runs, id)
	}
	return run, ok
}

// Len returns the number of registered runs.
func (r *Registry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runs)
}

// IDs returns a snapshot of the registered run ids.
func (r *Registry) IDs() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.runs))
	for id := range r.runs {
		ids = append(ids, id)
	}
	return ids
}

// List returns a snapshot of the registered runs.
func (r *Registry) List() []*Run {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	runs := make([]*Run, 0, len(r.runs))
	for _, run := range r.runs {
		runs = append(runs, run)
	}
	return runs
}

// DurableIDs returns a snapshot of the ids of the durably-started runs.
func (r *Registry) DurableIDs() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.runs))
	for id, run := range r.runs {
		if run != nil && run.DurableStarted {
			ids = append(ids, id)
		}
	}
	return ids
}

// HasDurable reports whether id names a durably-started run.
func (r *Registry) HasDurable(id string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	run := r.runs[id]
	return run != nil && run.DurableStarted
}

// LenDurable returns the number of durably-started runs.
func (r *Registry) LenDurable() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, run := range r.runs {
		if run != nil && run.DurableStarted {
			count++
		}
	}
	return count
}

// GetDurable returns the durably-started run for id.
func (r *Registry) GetDurable(id string) (*Run, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	run := r.runs[id]
	if run == nil || !run.DurableStarted {
		return nil, false
	}
	return run, true
}

// AddFinishing records a run's completion channel as finishing, pruning
// channels that have already closed. Production callers hold the owning
// manager's mu.
func (r *Registry) AddFinishing(done <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finishing = slices.DeleteFunc(r.finishing, supervision.ChannelClosed)
	r.finishing = append(r.finishing, done)
}

// Finishing returns a snapshot of the finishing completion channels.
func (r *Registry) Finishing() []<-chan struct{} {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.finishing)
}
