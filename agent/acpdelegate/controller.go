package acpdelegate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// ErrClosed is returned by controller operations after Close.
var ErrClosed = errors.New("acpdelegate: controller is closed")

// Options configures a Controller.
type Options struct {
	// StateDir holds the parent's session directory and its delegate journal.
	StateDir string
	// OwnerSessionID is the ACP root session that owns the delegated children.
	OwnerSessionID string
	// WorkingDir is the workspace children are launched in.
	WorkingDir string
	// Allowlist is the effective child-harness allowlist: the intersection of
	// the session's admitted children and the current profile's children.
	Allowlist []string
	Driver    ChildDriver
	// Now overrides the clock; nil means time.Now.
	Now func() time.Time
	// OnTransition publishes one child's read-model snapshot after every
	// committed lifecycle transition. A host wires it to the root's AppWire
	// projection; a controller without one runs without live frames.
	OnTransition func(events.DelegateUpdatedData)
	// OnError reports a background settlement failure the controller cannot repair.
	OnError func(error)
}

// StartRequest is one delegate_start admission.
type StartRequest struct {
	Harness string
	Name    string
	Brief   string
	// RequestID keys the admission; a replay returns the original receipt.
	RequestID string
	// ParentTurnID is the parent turn that admitted this run.
	ParentTurnID string
}

// Receipt is the identity delegate_start answers.
type Receipt struct {
	ChildID   string `json:"child_id"`
	Run       string `json:"run"`
	ThreadRef string `json:"thread_ref"`
}

// SendRequest is one delegate_send admission: one more generation under an
// existing child, keyed by its own request id.
type SendRequest struct {
	ChildID   string
	AfterRun  string
	Brief     string
	RequestID string
	// ParentTurnID is the parent turn that admitted this follow-up.
	ParentTurnID string
}

// OutcomeCancelled is a run the owner ended on the child's behalf because the
// child breached a runtime bound. The vendor never reported a stop reason, so
// the ending carries this status and the bound's reason code.
const OutcomeCancelled OutcomeStatus = "cancelled"

// childRunLeaser keeps a hosted run open to tool calls after its parent
// turn settles. Drivers without a retirement controller need no lease.
type childRunLeaser interface {
	BeginChildRun(sessionID string) (func(), error)
}

// childResumer is the optional driver capability that re-establishes a
// resident vendor session for a child whose worker restarted. A driver that
// cannot resume simply lets Send reach its own failure classification.
type childResumer interface {
	ResumeChild(ctx context.Context, child Child) (bool, error)
}

// closeReasoner is the optional driver capability that names a closure a run
// requires for facts only the driver holds, such as a non-resume harness that
// exited on its own.
type closeReasoner interface {
	CloseReason(childID string) string
}

// childLiveness is the optional driver capability that reports whether it
// still holds a resident vendor session for a child. A driver that cannot
// report liveness lets the controller fall back to the bit it set at
// admission; a driver that can keeps liveness honest when it retires a child
// outside that child's settlement.
type childLiveness interface {
	ChildLive(childID string) bool
}

// RunReport is one run's read projection. A manifest row is the same projection
// with no text; outcome, reason, text and truncation stay empty until settlement.
type RunReport struct {
	ChildID    string `json:"child_id"`
	Run        string `json:"run"`
	Generation uint64 `json:"generation"`
	Harness    string `json:"harness"`
	Name       string `json:"name"`
	ThreadRef  string `json:"thread_ref"`
	Phase      string `json:"phase"`
	Resumable  bool   `json:"resumable"`
	Outcome    string `json:"outcome,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Text       string `json:"text,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// Controller owns the parent's delegate journal, its folded state, and the
// (delegate, generation) report index.
type Controller struct {
	mu sync.Mutex
	// closeMu serializes driver teardown so two stop paths never close the
	// same vendor group at once, and a failed close is retried by the next.
	closeMu        sync.Mutex
	store          *delegatestore.Store
	driver         ChildDriver
	stateDir       string
	ownerSessionID string
	workingDir     string
	allowlist      map[string]struct{}
	now            func() time.Time
	onTransition   func(events.DelegateUpdatedData)
	onError        func(error)
	state          delegatestore.State
	children       map[string]*childRecord
	order          []string
	runs           map[string]*runRecord
	admissions     map[admissionKey]delegatestore.AdmissionRecorded
	// interrupted names the parent turns a peer interrupted. A start or send
	// belonging to one of them is refused; another turn still admits.
	interrupted map[string]struct{}
	// shuttingDown fences new admissions once the parent begins its shutdown.
	shuttingDown bool
	// live reports the children whose vendor session this controller's own
	// driver still holds open.
	live map[string]bool
	// closeFailed names the children whose driver teardown did not confirm the
	// harness exit. A follow-up stays refused until a later stop retries it.
	closeFailed map[string]bool
	// resuming names the children whose follow-up admission is re-establishing
	// a vendor session outside the lock, so two callers never resume at once.
	resuming map[string]bool
	// stopping names the children whose stop this controller is executing, so a
	// second stop of the same child joins the first instead of fencing twice.
	stopping map[string]*stopPlan
	// stopQueue serializes stop execution: one drain goroutine takes the plans
	// in request order, so stops of different children never overlap.
	stopQueue chan *stopPlan
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closed    bool
	closedCh  chan struct{}
}

type childRecord struct {
	descriptor delegatestore.Descriptor
	generation uint64
	latestRun  string
	runs       map[uint64]*runRecord
	phase      delegatestore.Phase
	resumable  bool
	// snapshot is the run whose report the current settlement batch is still
	// finalizing. A closure that rides the run's own batch updates it; any
	// later event for the child clears it, so a settled generation's report
	// never changes after the next generation begins.
	snapshot *runRecord
}

type runRecord struct {
	receipt    string
	childID    string
	generation uint64
	packet     *delegatestore.TerminalPacket
	outcome    delegatestore.Outcome
	settled    bool
	phase      delegatestore.Phase
	resumable  bool
	// parentTurn is the parent turn that admitted the run. An interrupt of that
	// turn ends the run; another turn leaves it alone.
	parentTurn string
	done       chan struct{}
	// stopping marks a run whose cancel is in flight, so it stays unsettled.
	stopping bool
}

// New opens the parent's delegate journal and rebuilds the controller index. It
// does not reconcile interrupted runs: the caller drives that through
// ChildDriver.ReconcileChild.
func New(opts Options) (*Controller, error) {
	switch {
	case opts.StateDir == "":
		return nil, errors.New("acpdelegate: state directory is required")
	case opts.OwnerSessionID == "":
		return nil, errors.New("acpdelegate: owner session id is required")
	case opts.Driver == nil:
		return nil, errors.New("acpdelegate: driver is required")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	store, err := delegatestore.Open(schema.SessionDelegateJournalPath(opts.StateDir, opts.OwnerSessionID))
	if err != nil {
		return nil, err
	}
	events, err := store.Load()
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	allowlist := make(map[string]struct{}, len(opts.Allowlist))
	for _, harness := range opts.Allowlist {
		allowlist[harness] = struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Controller{
		store:          store,
		driver:         opts.Driver,
		stateDir:       opts.StateDir,
		ownerSessionID: opts.OwnerSessionID,
		workingDir:     opts.WorkingDir,
		allowlist:      allowlist,
		now:            now,
		onTransition:   opts.OnTransition,
		onError:        opts.OnError,
		state:          state,
		children:       make(map[string]*childRecord),
		runs:           make(map[string]*runRecord),
		admissions:     make(map[admissionKey]delegatestore.AdmissionRecorded),
		interrupted:    make(map[string]struct{}),
		live:           make(map[string]bool),
		closeFailed:    make(map[string]bool),
		resuming:       make(map[string]bool),
		stopping:       make(map[string]*stopPlan),
		stopQueue:      make(chan *stopPlan, delegateLifetimeLimit),
		ctx:            ctx,
		cancel:         cancel,
		closedCh:       make(chan struct{}),
	}
	for _, event := range events {
		c.indexEvent(event)
	}
	c.wg.Add(1)
	go c.stopLoop()
	return c, nil
}

// Start admits one delegated start, commits its creation, admission marker and
// run start in that order, and returns the receipt. The child process spawns
// after the journal is durable, from a goroutine the caller does not wait on.
func (c *Controller) Start(ctx context.Context, req StartRequest) (Receipt, error) {
	digest := startDigest(req)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return Receipt{}, ErrClosed
	}
	if receipt, replayed, err := replayAdmissionLocked[Receipt](c, operationDelegateStart, req.RequestID, digest); err != nil || replayed {
		return receipt, err
	}
	if c.shuttingDown {
		return Receipt{}, shuttingDownRefusal()
	}
	if _, interrupted := c.interrupted[req.ParentTurnID]; interrupted {
		return Receipt{}, &RefusalError{
			Code:    RefusalParentInterrupted,
			Message: fmt.Sprintf("parent turn %q was interrupted; it cannot admit a delegated child", req.ParentTurnID),
		}
	}
	if err := c.admitStartLocked(ctx, req); err != nil {
		return Receipt{}, err
	}
	if len(c.order) >= delegateLifetimeLimit {
		return Receipt{}, &RefusalError{
			Code:    RefusalLifetimeLimit,
			Message: fmt.Sprintf("this session has already admitted %d delegated children", delegateLifetimeLimit),
		}
	}
	if running := c.runningLocked(); running >= delegateConcurrencyLimit {
		return Receipt{}, &RefusalError{
			Code:    RefusalConcurrencyLimit,
			Message: fmt.Sprintf("%d delegated children are already running", running),
		}
	}
	childID, err := identifier.NewDelegateID()
	if err != nil {
		return Receipt{}, fmt.Errorf("acpdelegate: mint delegate id: %w", err)
	}
	// The delegate identity names the journal entry and the MCP surface; the
	// child's archive is a hosted session of its own, keyed by a session id.
	childSessionID, err := identifier.NewSessionID()
	if err != nil {
		return Receipt{}, fmt.Errorf("acpdelegate: mint child session id: %w", err)
	}
	receipt := Receipt{ChildID: childID, Run: runReceipt(childID, 1), ThreadRef: "local:" + childSessionID}
	receiptRaw, err := json.Marshal(receipt)
	if err != nil {
		return Receipt{}, fmt.Errorf("acpdelegate: encode receipt: %w", err)
	}
	events := []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: childID,
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID: childSessionID,
				TranscriptRef:  receipt.ThreadRef,
				OwnerSessionID: c.ownerSessionID,
				Task:           req.Brief,
				AgentType:      "acp",
				ACPHarness:     req.Harness,
				Name:           req.Name,
				Resumable:      true,
			}},
		},
		{
			Kind:       delegatestore.EventDelegateAdmissionRecorded,
			DelegateID: childID,
			AdmissionRecorded: &delegatestore.AdmissionRecorded{
				Operation: operationDelegateStart,
				Key:       req.RequestID,
				Digest:    digest,
				Receipt:   receiptRaw,
			},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			DelegateID: childID,
			RunStarted: &delegatestore.RunStarted{
				Generation:   1,
				Trigger:      delegatestore.TriggerInitial,
				StartedAt:    c.now(),
				ParentTurnID: req.ParentTurnID,
			},
		},
	}
	child := Child{
		ChildID:              childID,
		ChildSessionID:       childSessionID,
		Harness:              req.Harness,
		Name:                 req.Name,
		Brief:                req.Brief,
		ParentSessionID:      c.ownerSessionID,
		JobTreeRootSessionID: c.ownerSessionID,
		WorkingDir:           c.workingDir,
		Generation:           1,
	}
	if err := c.startRunLocked(child, events); err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

// RetirementBlocked includes the gaps before a resumed run opens and after
// a stopped run settles but before its teardown completes.
func (c *Controller) RetirementBlocked() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range c.order {
		if aggregate := c.state[id]; aggregate != nil && aggregate.CurrentRunOpen {
			return true
		}
		if c.resuming[id] || c.stopPendingLocked(id, c.children[id]) || c.pendingStopSeqLocked(id) != 0 {
			return true
		}
	}
	return false
}

// runningLocked counts the children whose current generation is still inside
// its run. The caller holds the mutex.
func (c *Controller) runningLocked() int {
	running := 0
	for _, childID := range c.order {
		if aggregate := c.state[childID]; aggregate != nil && aggregate.CurrentRunOpen {
			running++
		}
	}
	return running
}

// sendPlan is one follow-up admission reserved under the controller lock. A
// replay answers its original receipt and reserves nothing.
type sendPlan struct {
	replayed   bool
	receipt    Receipt
	generation uint64
	input      Child
}

// Send admits one follow-up generation under an existing child. The replay and
// conflict check runs before every dynamic refusal, so a retried call always
// answers the receipt it first earned; the child then runs the next generation
// in the same resident process. The second generation closes the child for
// good, so a third send refuses followup_limit. Admission is reserved under the
// lock, a retired vendor session is re-established outside it, and the
// committed generation is re-checked under the lock.
func (c *Controller) Send(ctx context.Context, req SendRequest) (Receipt, error) {
	digest := sendDigest(req)
	plan, err := c.beginSend(ctx, req, digest)
	if err != nil {
		return Receipt{}, err
	}
	if plan.replayed {
		return plan.receipt, nil
	}
	resumed, resumeErr := c.driver.(childResumer).ResumeChild(ctx, plan.input)
	if resumeErr != nil || !resumed {
		c.mu.Lock()
		delete(c.resuming, req.ChildID)
		// The driver owns teardown: a later stop asks it, and a driver holding
		// nothing answers nil and clears this failure.
		c.closeFailed[req.ChildID] = true
		_ = c.closeResumabilityLocked(req.ChildID, "resume_failed")
		c.mu.Unlock()
		return Receipt{}, &RefusalError{Code: RefusalNotResumable, Message: fmt.Sprintf("child %q could not resume its vendor session", req.ChildID)}
	}
	receipt, closeResumed, err := c.commitSend(req, digest, plan)
	if closeResumed {
		_ = c.closeLiveChild(req.ChildID)
	}
	return receipt, err
}

// beginSend runs the deterministic follow-up admission checks and reserves the
// next generation. When the child is already live, it commits under the same
// lock so no stop/shutdown/interrupt can interleave; otherwise it marks a
// resume reservation released by commitSend or by Send's failure path.
func (c *Controller) beginSend(ctx context.Context, req SendRequest, digest string) (sendPlan, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return sendPlan{}, ErrClosed
	}
	if receipt, replayed, err := replayAdmissionLocked[Receipt](c, operationDelegateSend, req.RequestID, digest); err != nil {
		return sendPlan{}, err
	} else if replayed {
		return sendPlan{replayed: true, receipt: receipt}, nil
	}
	if c.shuttingDown {
		return sendPlan{}, shuttingDownRefusal()
	}
	if _, interrupted := c.interrupted[req.ParentTurnID]; interrupted {
		return sendPlan{}, &RefusalError{
			Code:    RefusalParentInterrupted,
			Message: fmt.Sprintf("parent turn %q was interrupted; it cannot admit a follow-up", req.ParentTurnID),
		}
	}
	child := c.children[req.ChildID]
	if child == nil {
		return sendPlan{}, unknownChild(req.ChildID)
	}
	if c.stopPendingLocked(req.ChildID, child) {
		return sendPlan{}, stopPendingRefusal(req.ChildID)
	}
	if err := checkAfterRun(req.ChildID, req.AfterRun, child, c.runs); err != nil {
		return sendPlan{}, err
	}
	if child.generation >= delegateFollowupLimit {
		return sendPlan{}, &RefusalError{
			Code:    RefusalFollowupLimit,
			Message: fmt.Sprintf("child %q already spent its one follow-up generation", req.ChildID),
		}
	}
	if aggregate := c.state[req.ChildID]; aggregate != nil && !aggregate.Resumable {
		if reason := aggregate.NotResumableReason; reason == "no_resume" || reason == "resume_failed" {
			return sendPlan{}, &RefusalError{
				Code:    RefusalNotResumable,
				Message: fmt.Sprintf("child %q cannot resume: %s", req.ChildID, reason),
			}
		}
		return sendPlan{}, &RefusalError{Code: RefusalChildClosed, Message: fmt.Sprintf("child %q is closed", req.ChildID)}
	}
	if running := c.runningLocked(); running >= delegateConcurrencyLimit {
		return sendPlan{}, &RefusalError{
			Code:    RefusalConcurrencyLimit,
			Message: fmt.Sprintf("%d delegated children are already running", running),
		}
	}
	generation := child.generation + 1
	plan := sendPlan{generation: generation, input: c.childInputLocked(req.ChildID, generation)}
	if !c.childLiveLocked(req.ChildID) {
		// The child belongs to an earlier controller or was retired outside its
		// settlement: re-verify it against the live allowlist and the current
		// launch configuration, then resign its vendor session before the
		// follow-up binds to it.
		if err := c.admitStartLocked(ctx, StartRequest{Harness: child.descriptor.ACPHarness}); err != nil {
			return sendPlan{}, err
		}
		if _, ok := c.driver.(childResumer); !ok {
			return sendPlan{}, &RefusalError{Code: RefusalNotResumable, Message: fmt.Sprintf("child %q has no resumable vendor session", req.ChildID)}
		}
		if c.resuming[req.ChildID] {
			return sendPlan{}, &RefusalError{Code: RefusalConcurrencyLimit, Message: fmt.Sprintf("child %q is already admitting a follow-up", req.ChildID)}
		}
		c.resuming[req.ChildID] = true
		return plan, nil
	}
	receipt, err := c.commitSendLocked(req, digest, plan, child)
	if err != nil {
		return sendPlan{}, err
	}
	return sendPlan{replayed: true, receipt: receipt}, nil
}

// commitSend re-checks the reserved resumed admission under the lock and
// journals the new generation. When a concurrent shutdown, interrupt, stop,
// or concurrency breach invalidates admission, closeResumed signals Send to
// tear down the newly spawned vendor child outside the lock.
func (c *Controller) commitSend(req SendRequest, digest string, plan sendPlan) (Receipt, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.resuming, req.ChildID)
	if c.closed {
		return Receipt{}, true, ErrClosed
	}
	if receipt, replayed, err := replayAdmissionLocked[Receipt](c, operationDelegateSend, req.RequestID, digest); err != nil {
		return Receipt{}, true, err
	} else if replayed {
		return receipt, !c.live[req.ChildID], nil
	}
	if c.shuttingDown {
		return Receipt{}, true, shuttingDownRefusal()
	}
	if _, interrupted := c.interrupted[req.ParentTurnID]; interrupted {
		return Receipt{}, true, &RefusalError{
			Code:    RefusalParentInterrupted,
			Message: fmt.Sprintf("parent turn %q was interrupted; it cannot admit a follow-up", req.ParentTurnID),
		}
	}
	if _, stopping := c.stopping[req.ChildID]; stopping {
		return Receipt{}, true, stopPendingRefusal(req.ChildID)
	}
	child := c.children[req.ChildID]
	if child == nil || child.generation != plan.generation-1 || !child.resumable {
		return Receipt{}, true, &RefusalError{
			Code:    RefusalChildClosed,
			Message: fmt.Sprintf("child %q changed while its follow-up was admitted", req.ChildID),
		}
	}
	if c.stopPendingLocked(req.ChildID, child) {
		return Receipt{}, true, stopPendingRefusal(req.ChildID)
	}
	if running := c.runningLocked(); running >= delegateConcurrencyLimit {
		return Receipt{}, true, &RefusalError{
			Code:    RefusalConcurrencyLimit,
			Message: fmt.Sprintf("%d delegated children are already running", running),
		}
	}
	c.live[req.ChildID] = true
	receipt, err := c.commitSendLocked(req, digest, plan, child)
	if err != nil {
		delete(c.live, req.ChildID)
		return Receipt{}, true, err
	}
	return receipt, false, nil
}

func (c *Controller) commitSendLocked(req SendRequest, digest string, plan sendPlan, child *childRecord) (Receipt, error) {
	receipt := Receipt{ChildID: req.ChildID, Run: runReceipt(req.ChildID, plan.generation), ThreadRef: child.descriptor.TranscriptRef}
	receiptRaw, err := json.Marshal(receipt)
	if err != nil {
		return Receipt{}, fmt.Errorf("acpdelegate: encode receipt: %w", err)
	}
	events := []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateAdmissionRecorded,
			DelegateID: req.ChildID,
			AdmissionRecorded: &delegatestore.AdmissionRecorded{
				Operation: operationDelegateSend,
				Key:       req.RequestID,
				Digest:    digest,
				Receipt:   receiptRaw,
			},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			DelegateID: req.ChildID,
			RunStarted: &delegatestore.RunStarted{
				Generation:   plan.generation,
				Trigger:      delegatestore.TriggerOwnerInput,
				StartedAt:    c.now(),
				ParentTurnID: req.ParentTurnID,
			},
		},
	}
	input := plan.input
	input.Brief = req.Brief
	if err := c.startRunLocked(input, events); err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

// childLiveLocked reports whether the child's vendor session is still held. A
// driver that can report liveness owns the answer; otherwise the bit this
// controller set at admission stands in. The caller holds the mutex.
func (c *Controller) childLiveLocked(childID string) bool {
	if liveness, ok := c.driver.(childLiveness); ok {
		return liveness.ChildLive(childID)
	}
	return c.live[childID]
}

// stopPendingLocked reports whether a permanent stop of the child is still
// unsettled: queued, executing, failed with an open handle, or folded as
// stopping. Admission must refuse while any of those hold, or a follow-up
// would race the teardown.
func (c *Controller) stopPendingLocked(childID string, child *childRecord) bool {
	if c.stopping[childID] != nil || c.closeFailed[childID] {
		return true
	}
	if child != nil && c.runStoppingLocked(child) {
		return true
	}
	aggregate := c.state[childID]
	return aggregate != nil && aggregate.Phase == delegatestore.PhaseStopping
}

// pendingStopSeqLocked reports the child's folded pending stop sequence.
func (c *Controller) pendingStopSeqLocked(childID string) uint64 {
	if aggregate := c.state[childID]; aggregate != nil {
		return aggregate.PendingStopSeq
	}
	return 0
}

// runStoppingLocked reports whether the child's open generation is stopping.
func (c *Controller) runStoppingLocked(child *childRecord) bool {
	rec := child.runs[child.generation]
	return rec != nil && !rec.settled && rec.stopping
}

// childInputLocked rebuilds the driver's view of one child for a generation.
func (c *Controller) childInputLocked(childID string, generation uint64) Child {
	child := c.children[childID]
	descriptor := child.descriptor
	parentSessionID := descriptor.OwnerSessionID
	if parentSessionID == "" {
		parentSessionID = c.ownerSessionID
	}
	return Child{
		ChildID:              childID,
		ChildSessionID:       descriptor.ChildSessionID,
		Harness:              descriptor.ACPHarness,
		Name:                 descriptor.Name,
		Brief:                descriptor.Task,
		ParentSessionID:      parentSessionID,
		JobTreeRootSessionID: parentSessionID,
		WorkingDir:           c.workingDir,
		Generation:           generation,
	}
}

// closeResumabilityLocked journals one child's closure and records the reason
// the fold carries forward. The caller holds the mutex.
func (c *Controller) closeResumabilityLocked(childID, reason string) error {
	aggregate := c.state[childID]
	if aggregate == nil || !aggregate.Resumable {
		return nil
	}
	return c.appendLocked(delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		DelegateID:         childID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: reason},
	})
}

// InterruptParentTurn records that a peer interrupted one parent turn and ends
// every run that turn admitted.
func (c *Controller) InterruptParentTurn(turnID string) {
	c.LatchParentTurnInterrupt(turnID)()
}

// LatchParentTurnInterrupt records the interrupt and captures the runs the turn
// admitted, returning the drain that ends them. The latch is turn-scoped, and
// the caller drains after releasing its own lock so a peer signals its parent
// before any child's stop budget is spent.
func (c *Controller) LatchParentTurnInterrupt(turnID string) func() {
	if turnID == "" {
		return func() {}
	}
	var targets []*runRecord
	c.mu.Lock()
	c.interrupted[turnID] = struct{}{}
	for _, childID := range c.order {
		child := c.children[childID]
		if child == nil {
			continue
		}
		rec := child.runs[child.generation]
		if rec == nil || rec.settled || rec.stopping || rec.parentTurn != turnID {
			continue
		}
		rec.stopping = true
		targets = append(targets, rec)
	}
	c.mu.Unlock()
	return func() {
		for _, rec := range targets {
			c.stopOpenRun(rec, delegatestore.OutcomeCancelled, interruptedReason)
		}
	}
}

// BeginShutdown fences new admissions. Work already admitted settles normally.
func (c *Controller) BeginShutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.shuttingDown = true
}

// Read returns one run's report, waiting until the run settles or ctx is done.
// The caller bounds the wait through ctx; the bool is false when the receipt
// names no run this journal holds.
func (c *Controller) Read(ctx context.Context, run string) (RunReport, bool) {
	c.mu.Lock()
	rec, ok := c.runs[run]
	if !ok {
		c.mu.Unlock()
		return RunReport{}, false
	}
	if rec.settled {
		report := c.reportLocked(rec, true)
		c.mu.Unlock()
		return report, true
	}
	done, closedCh := rec.done, c.closedCh
	c.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	case <-closedCh:
	}
	c.mu.Lock()
	report := c.reportLocked(rec, true)
	c.mu.Unlock()
	return report, true
}

// Children lists every delegated child's latest run, newest first. Manifest rows
// carry no report text.
func (c *Controller) Children() []RunReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	views := make([]RunReport, 0, len(c.order))
	for _, childID := range slices.Backward(c.order) {
		child := c.children[childID]
		if child == nil {
			continue
		}
		if rec := child.runs[child.generation]; rec != nil {
			views = append(views, c.reportLocked(rec, false))
		}
	}
	return views
}

// Close stops background settlements and closes the journal.
func (c *Controller) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.closedCh)
	c.cancel()
	close(c.stopQueue)
	c.mu.Unlock()
	c.wg.Wait()
	return c.store.Close()
}

// Acquire before publishing the run: retirement can fence child tools as
// soon as the admitting call returns, even before the goroutine gets to run.
func (c *Controller) startRunLocked(child Child, events []delegatestore.Event) error {
	release := func() {}
	if driver, ok := c.driver.(childRunLeaser); ok {
		var err error
		release, err = driver.BeginChildRun(child.ChildSessionID)
		if err != nil {
			return err
		}
	}
	if err := c.appendLocked(events...); err != nil {
		release()
		return err
	}
	c.wg.Add(1)
	if child.Generation == 1 {
		c.live[child.ChildID] = true
	}
	go c.runChild(child, release)
	return nil
}

// runChild drives one admitted generation to its durable settlement.
func (c *Controller) runChild(child Child, release func()) {
	defer c.wg.Done()
	defer release()
	c.mu.Lock()
	rec := c.runs[runReceipt(child.ChildID, child.Generation)]
	stoppedEarly := rec != nil && (rec.settled || rec.stopping)
	if !stoppedEarly {
		_, stoppedEarly = c.stopping[child.ChildID]
	}
	c.mu.Unlock()
	if stoppedEarly {
		if settleErr := c.settle(child, Ending{Status: OutcomeCancelled, Reason: interruptedReason}, ""); settleErr != nil {
			c.reportError(settleErr)
		}
		return
	}
	var ending Ending
	var err error
	if child.Generation > 1 {
		ending, err = c.driver.Send(c.ctx, child)
	} else {
		ending, err = c.driver.Spawn(c.ctx, child)
	}
	closeReason := ""
	if err != nil {
		closeReason = "spawn_failed"
	}
	if reporter, ok := c.driver.(closeReasoner); ok {
		if reason := reporter.CloseReason(child.ChildID); reason != "" && closeReason == "" {
			closeReason = reason
		}
	}
	// The follow-up generation is the child's last: its settlement closes the
	// child, so the batch that settles it must also say why.
	if child.Generation >= delegateFollowupLimit && closeReason == "" {
		closeReason = "followup_limit"
	}
	if settleErr := c.settle(child, ending, closeReason); settleErr != nil {
		c.reportError(settleErr)
		return
	}
	c.retireSpentChild(child.ChildID, child.Generation)
}

// settle commits one run's settlement batch: prepared packet, finish with its
// outcome/disposition/packet pairing and delivery, and the delivery's
// acknowledgement, in one atomic append. A spawn failure also closes
// resumability in the same batch.
func (c *Controller) settle(child Child, ending Ending, closeReason string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec := c.runs[runReceipt(child.ChildID, child.Generation)]
	if rec == nil {
		return fmt.Errorf("acpdelegate: settle unknown run %s generation %d", child.ChildID, child.Generation)
	}
	if rec.settled {
		// A parent-requested stop settles the run from its own path; the driver's
		// ending still arrives and needs no second settlement.
		return nil
	}
	if c.closed {
		return ErrClosed
	}
	if agg := c.state[child.ChildID]; agg != nil && agg.Phase == delegatestore.PhaseStopping {
		// The stopping phase forbids a prepared terminal, so the stop settles here.
		return c.settleStoppedRunLocked(child.ChildID, child.Generation, delegatestore.OutcomeStopped, delegatestore.ReasonStoppedByParent, delegatestore.ReasonStoppedByParent, ending.Text, ending.Truncated)
	}
	if rec.stopping && ending.Status != OutcomeCompleted {
		// A parent-requested stop owns this run's settlement and its resumability.
		return c.settleStoppedRunLocked(child.ChildID, child.Generation, delegatestore.OutcomeCancelled, interruptedReason, "followup_limit", ending.Text, ending.Truncated)
	}
	packet, outcome, disposition := terminalFor(ending, c.now())
	deliveryID := runDeliveryID(child.ChildID, child.Generation)
	events := []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateTerminalPrepared,
			DelegateID: child.ChildID,
			TerminalPrepared: &delegatestore.TerminalPrepared{
				Generation: child.Generation,
				Packet:     packet,
			},
		},
		{
			Kind:       delegatestore.EventDelegateRunFinished,
			DelegateID: child.ChildID,
			RunFinished: &delegatestore.RunFinished{
				Generation:  child.Generation,
				Outcome:     outcome,
				Disposition: disposition,
				DeliveryID:  deliveryID,
			},
		},
	}
	if closeReason != "" {
		if aggregate := c.state[child.ChildID]; aggregate != nil && aggregate.Resumable {
			events = append(events, delegatestore.Event{
				Kind:               delegatestore.EventDelegateResumabilityClosed,
				DelegateID:         child.ChildID,
				ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: closeReason},
			})
		}
	}
	events = append(events, delegatestore.Event{
		Kind:                 delegatestore.EventDelegateDeliveryAcknowledged,
		DelegateID:           child.ChildID,
		DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{DeliveryID: deliveryID},
	})
	return c.appendLocked(events...)
}

// terminalFor maps one child ending to the settlement triple the fold requires:
// a completed prompt reports a packet; every failed ending is a terminal error
// carrying its reason. The outcome never carries resumability or a budget.
func terminalFor(ending Ending, now time.Time) (delegatestore.TerminalPacket, delegatestore.Outcome, delegatestore.RunDisposition) {
	status, disposition, kind := delegatestore.OutcomeFailed, delegatestore.DispositionTerminalError, delegatestore.PacketTerminalError
	reason := ending.Reason
	switch ending.Status {
	case OutcomeCompleted:
		status, disposition, kind, reason = delegatestore.OutcomeCompleted, delegatestore.DispositionReported, delegatestore.PacketReported, ""
	case OutcomeCancelled:
		// The owner cancelled a run the vendor never classified: the outcome is
		// cancelled and carries the bound it breached, not a vendor stop reason.
		status = delegatestore.OutcomeCancelled
	}
	if status != delegatestore.OutcomeCompleted && reason == "" {
		reason = "unavailable"
	}
	text := ending.Text
	if text == "" && status == delegatestore.OutcomeFailed {
		text = ending.Error
	}
	if text == "" && status != delegatestore.OutcomeCompleted {
		text = reason
	}
	message, _ := json.Marshal(text)
	packet := delegatestore.TerminalPacket{Kind: kind, Message: message}
	if ending.Truncated {
		packet.Metadata, _ = json.Marshal(struct {
			Truncated bool `json:"truncated"`
		}{Truncated: true})
	}
	outcome := delegatestore.Outcome{Status: status, Reason: reason, Error: ending.Error, EndedAt: now}
	return packet, outcome, disposition
}

// appendLocked journals events atomically and only then folds them into the
// in-memory index, so a failed append leaves the controller's view unchanged.
func (c *Controller) appendLocked(events ...delegatestore.Event) error {
	_, err := c.appendStampedLocked(events...)
	return err
}

// appendStampedLocked journals events atomically, folds them into the index,
// and answers the store-stamped copies: a caller that needs the assigned
// sequence (a subtree stop's completion) reads it from the answer.
func (c *Controller) appendStampedLocked(events ...delegatestore.Event) ([]delegatestore.Event, error) {
	stamped, state, err := c.store.AppendBatch(c.state, events)
	if err != nil {
		return nil, err
	}
	c.state = state
	for _, event := range stamped {
		c.indexEvent(event)
	}
	c.publishTransitionsLocked(stamped)
	return stamped, nil
}

// publishTransitionsLocked announces each child one committed batch touched.
// Every lifecycle transition reaches subscribers through this one helper, so
// admission, run start, settlement and closure publish alike.
func (c *Controller) publishTransitionsLocked(stamped []delegatestore.Event) {
	if c.onTransition == nil {
		return
	}
	seen := make(map[string]struct{}, len(stamped))
	for _, event := range stamped {
		if _, done := seen[event.DelegateID]; done {
			continue
		}
		child := c.children[event.DelegateID]
		if child == nil || event.Kind == delegatestore.EventDelegateAdmissionRecorded {
			continue
		}
		seen[event.DelegateID] = struct{}{}
		c.onTransition(c.transitionDataLocked(event.DelegateID, child))
	}
}

// transitionDataLocked projects one child's current read-model snapshot.
func (c *Controller) transitionDataLocked(delegateID string, child *childRecord) events.DelegateUpdatedData {
	descriptor := child.descriptor
	rootSessionID := descriptor.OwnerSessionID
	if rootSessionID == "" {
		rootSessionID = c.ownerSessionID
	}
	// Lifecycle and Status stay in {idle, running} exactly as a native
	// delegate row does; the durable phase rides in Phase alone. A child
	// settling or stopping is still work in flight, and a status-mapped
	// client reads any other lifecycle as terminal.
	lifecycle := string(delegatestore.PhaseRunning)
	if child.phase == delegatestore.PhaseIdle || child.phase == delegatestore.PhaseClosed {
		lifecycle = string(delegatestore.PhaseIdle)
	}
	phase := string(child.phase)
	data := events.DelegateUpdatedData{
		RunGeneration:    child.generation,
		DelegateID:       delegateID,
		OwnerSessionID:   rootSessionID,
		RootSessionID:    rootSessionID,
		ChildSessionID:   descriptor.ChildSessionID,
		ChildRef:         descriptor.TranscriptRef,
		TranscriptRef:    descriptor.TranscriptRef,
		ParentDelegateID: descriptor.ParentDelegateID,
		Type:             "delegate",
		Lifecycle:        lifecycle,
		Phase:            phase,
		Status:           lifecycle,
		Resumable:        child.resumable,
		Task:             descriptor.Task,
		Description:      descriptor.Description,
		AgentType:        descriptor.AgentType,
		OriginTurnID:     descriptor.OriginTurnID,
	}
	if aggregate := c.state[delegateID]; aggregate != nil {
		// The pushed frame and delegates/list read the one folded aggregate:
		// the journal's projection revision and run start are the shared source.
		data.ProjectionRevision = aggregate.ProjectionRevision
		if !aggregate.Resumable {
			data.NotResumableReason = aggregate.NotResumableReason
		}
		if !aggregate.RunStartedAt.IsZero() {
			data.RunStartedAt = aggregate.RunStartedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	rec := child.runs[child.generation]
	if rec == nil {
		return data
	}
	if rec.packet != nil {
		data.PacketKind = string(rec.packet.Kind)
		data.Message = append(json.RawMessage(nil), rec.packet.Message...)
	}
	if rec.outcome.Status != "" {
		data.Outcome = string(rec.outcome.Status)
		data.Reason = rec.outcome.Reason
		data.Error = rec.outcome.Error
		data.Terminal = rec.settled
		if !rec.outcome.EndedAt.IsZero() {
			data.RunEndedAt = rec.outcome.EndedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	return data
}

// SummaryCounts reports live delegate counts directly from the controller's
// folded state so activity/read never serves stale retained-journal counts
// after a running child settles.
func (c *Controller) SummaryCounts() appwire.SessionActivityCounts {
	c.mu.Lock()
	defer c.mu.Unlock()
	counts := appwire.SessionActivityCounts{Known: true}
	for _, row := range c.state {
		if row == nil {
			continue
		}
		counts.Total++
		if !appwire.DelegateRunTerminal(row.LatestOutcome != nil, row.CurrentRunOpen) {
			counts.Active++
		} else if appwire.DelegateOutcomeRollup(row.LatestOutcome.Status) == "failure" {
			counts.Failed++
		} else {
			counts.Completed++
		}
	}
	return counts
}

// indexEvent folds one committed event into the index, for load and append alike.
func (c *Controller) indexEvent(event delegatestore.Event) {
	switch event.Kind {
	case delegatestore.EventDelegateCreated:
		descriptor := event.Created.Descriptor
		child := &childRecord{
			descriptor: descriptor,
			runs:       make(map[uint64]*runRecord),
			phase:      delegatestore.PhaseIdle,
			resumable:  descriptor.Resumable,
		}
		if !descriptor.Resumable {
			child.phase = delegatestore.PhaseClosed
		}
		c.children[event.DelegateID] = child
		c.order = append(c.order, event.DelegateID)
		return
	case delegatestore.EventDelegateAdmissionRecorded:
		recorded := event.AdmissionRecorded
		c.admissions[admissionKey{operation: recorded.Operation, key: recorded.Key}] = *recorded
		return
	}
	child := c.children[event.DelegateID]
	if child == nil {
		return
	}
	// A settled generation's report is final once any later lifecycle event
	// begins. Only a closure riding the run's own settlement batch refines it.
	switch event.Kind {
	case delegatestore.EventDelegateRunStarted:
		rec := &runRecord{
			receipt:    runReceipt(event.DelegateID, event.RunStarted.Generation),
			childID:    event.DelegateID,
			generation: event.RunStarted.Generation,
			parentTurn: event.RunStarted.ParentTurnID,
			done:       make(chan struct{}),
		}
		child.snapshot = nil
		child.phase = delegatestore.PhaseRunning
		child.generation = rec.generation
		child.latestRun = rec.receipt
		child.runs[rec.generation] = rec
		c.runs[rec.receipt] = rec
	case delegatestore.EventDelegateTerminalPrepared:
		child.snapshot = nil
		child.phase = delegatestore.PhaseSettling
		rec := c.runs[runReceipt(event.DelegateID, event.TerminalPrepared.Generation)]
		if rec == nil {
			return
		}
		packet := event.TerminalPrepared.Packet
		rec.packet = &packet
	case delegatestore.EventDelegateRunFinished:
		rec := c.runs[runReceipt(event.DelegateID, event.RunFinished.Generation)]
		if rec == nil {
			return
		}
		rec.outcome = event.RunFinished.Outcome
		// A settlement may carry the packet on its preparation alone, so a
		// finish without one keeps the packet already indexed.
		if event.RunFinished.Packet != nil {
			rec.packet = event.RunFinished.Packet
		}
		child.phase = delegatestore.PhaseIdle
		if !child.resumable {
			child.phase = delegatestore.PhaseClosed
		}
		rec.settled = true
		child.snapshot = rec
		close(rec.done)
	case delegatestore.EventDelegateResumabilityClosed:
		child.resumable = false
		if child.phase == delegatestore.PhaseIdle {
			child.phase = delegatestore.PhaseClosed
		}
		// A closure ends the child's latest report too: the run's outcome stays
		// what it settled with, while its phase and resumability follow the
		// child. The closure's own batch may follow the settlement batch.
		if rec := child.runs[child.generation]; rec != nil && rec.settled {
			// A settled run leaves nothing to stop, so a closed child is closed
			// even when the stop had already fenced its phase.
			child.phase = delegatestore.PhaseClosed
			rec.phase = child.phase
			rec.resumable = child.resumable
		}
	case delegatestore.EventDelegateSubtreeStopRequested:
		child.phase = delegatestore.PhaseStopping
	case delegatestore.EventDelegateSubtreeStopCompleted:
		if child.resumable {
			child.phase = delegatestore.PhaseIdle
		} else {
			child.phase = delegatestore.PhaseClosed
		}
	case delegatestore.EventDelegateDeliveryAcknowledged:
		// The acknowledgement rides the settlement batch it belongs to and never
		// starts a later lifecycle boundary.
	default:
		child.snapshot = nil
	}
	if child.snapshot != nil {
		child.snapshot.phase = child.phase
		child.snapshot.resumable = child.resumable
	}
}

// reportLocked projects one run from the index and folded aggregate.
func (c *Controller) reportLocked(rec *runRecord, includeText bool) RunReport {
	report := RunReport{ChildID: rec.childID, Run: rec.receipt, Generation: rec.generation}
	if child := c.children[rec.childID]; child != nil {
		report.Harness = child.descriptor.ACPHarness
		report.Name = child.descriptor.Name
		report.ThreadRef = child.descriptor.TranscriptRef
		// A settled run reports the phase and resumability it settled with, so
		// a later generation or closure never rewrites an earlier report.
		if rec.settled {
			report.Phase = string(rec.phase)
			report.Resumable = rec.resumable
		} else {
			report.Phase = string(child.phase)
			report.Resumable = child.resumable
		}
	}
	if rec.settled {
		report.Outcome = string(rec.outcome.Status)
		report.Reason = rec.outcome.Reason
		if rec.packet != nil {
			report.Truncated = packetTruncated(rec.packet)
			if includeText {
				report.Text = packetText(rec.packet)
			}
		}
	}
	return report
}

func (c *Controller) reportError(err error) {
	if c.onError != nil {
		c.onError(err)
	}
}

// packetText decodes a terminal packet's message. A message this package wrote
// is a JSON string; anything else is surfaced verbatim rather than lost.
func packetText(packet *delegatestore.TerminalPacket) string {
	var text string
	if err := json.Unmarshal(packet.Message, &text); err == nil {
		return text
	}
	return string(packet.Message)
}

func packetTruncated(packet *delegatestore.TerminalPacket) bool {
	var metadata struct {
		Truncated bool `json:"truncated"`
	}
	return json.Unmarshal(packet.Metadata, &metadata) == nil && metadata.Truncated
}

// runReceipt is the opaque receipt embedding a child id and generation, so
// Read resolves a run from the receipt alone.
func runReceipt(childID string, generation uint64) string {
	return childID + ":" + strconv.FormatUint(generation, 10)
}

// runDeliveryID is the pending-delivery identity the fold requires for one
// generation's report.
func runDeliveryID(childID string, generation uint64) string {
	return childID + "/delivery/" + strconv.FormatUint(generation, 10)
}
