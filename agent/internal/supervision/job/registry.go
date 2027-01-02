package job

import (
	"iter"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
)

// Run holds one job's live state. The job manager's lock guards its mutable
// fields except for completion, which waiters observe after unlocking.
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

	// Signal cancels the run's process. Guarded by the owning job manager's mu.
	Signal func()

	done     chan struct{}
	doneOnce sync.Once
}

// NewRun returns a run with a fresh completion channel and the given record,
// output store and signal callback.
func NewRun(rec *jobstore.JobRecord, output *jobstore.OutputStore, signal func()) *Run {
	return &Run{
		Rec:    rec,
		Output: output,
		Signal: signal,
		done:   make(chan struct{}),
	}
}

// Done returns the run's completion channel. The channel is closed exactly
// once by one of the CloseDone methods.
func (run *Run) Done() <-chan struct{} {
	return run.done
}

// IsTransitioningLocked reports whether run has entered terminal/finalize/stop
// handling and therefore owes a state-change wake. Caller must hold the owning
// job manager's mu.
func (run *Run) IsTransitioningLocked() bool {
	return run != nil && (run.Terminal != nil || run.Finalize != nil || run.StopStatus != "")
}

// TerminalJob keeps the journaled outcome and progress through its delivery.
type TerminalJob struct {
	Status                       jobstore.Status
	Reason                       string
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

// Registry tracks one manager's live runs and outstanding completions.
// Operations taking the manager's lock acquire it themselves. For all other
// operations callers hold it throughout, including iteration, and release it
// before waiting. The zero value is ready to use.
type Registry struct {
	runs      map[string]*Run
	finishing []<-chan struct{}
}

func (r *Registry) Len() int { return len(r.runs) }

func (r *Registry) Get(id string) *Run { return r.runs[id] }

func (r *Registry) All() iter.Seq2[string, *Run] { return maps.All(r.runs) }

func (r *Registry) Put(run *Run) {
	if r.runs == nil {
		r.runs = make(map[string]*Run)
	}
	r.runs[run.Rec.JobID] = run
}

func (r *Registry) Remove(id string) { delete(r.runs, id) }

// Finalize joins an active attempt or claims the run and its durable outcome
// together. Waiters share the result of the whole attempt, including delivery.
func (r *Registry) Finalize(mu sync.Locker, jobID string, finish func(*Run, *TerminalJob) error) error {
	mu.Lock()
	run := r.Get(jobID)
	if run == nil {
		mu.Unlock()
		return nil
	}
	if attempt := run.Finalize; attempt != nil {
		mu.Unlock()
		<-attempt.Done
		return attempt.Err
	}
	attempt := &FinalizeAttempt{Done: make(chan struct{})}
	run.Finalize = attempt
	terminal := run.Terminal
	mu.Unlock()

	attempt.Err = finish(run, terminal)
	close(attempt.Done)

	mu.Lock()
	if r.Get(jobID) == run && run.Finalize == attempt {
		run.Finalize = nil
	}
	mu.Unlock()
	return attempt.Err
}

// Finish removes the current run from live counts but keeps it visible to
// teardown until the caller closes its output and notifies its owner.
func (r *Registry) Finish(run *Run) {
	r.Remove(run.Rec.JobID)
	r.finishing = slices.DeleteFunc(r.finishing, supervision.ChannelClosed)
	r.finishing = append(r.finishing, run.Done())
}

// Finishing includes channels closed since the last Finish.
func (r *Registry) Finishing() iter.Seq[<-chan struct{}] { return slices.Values(r.finishing) }
