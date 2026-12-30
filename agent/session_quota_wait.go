package agent

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// quotaWait is a model call waiting out its provider's usage limit. When a
// call meets a usage limit that names its reset time, every request before
// the reset would fail the same way, so the call waits inside itself instead
// of failing the turn (waitOutUsageLimit). Every kind of turn — a user's, a
// notification's, a goal continuation, a delegate's generation, nudge,
// stop-hook, finalization or notification-drive turn — makes its model calls
// through the same round loop, so every one of them waits the same way and
// none of them sees the error. The session stays busy in its turn while it
// waits: it does not retire, a drain running the turn does not end, and
// notifications queue behind the turn as they queue behind any running turn.
//
// The wait ends at the reset, when a model switch is picked (the call
// retries on the new model at once), when the user steers or queues a
// message (the call tries the provider once more, carrying the steer: the
// user may know the quota came back), or when the turn's context ends (a
// Stop or Close, which ends the turn as an ordinary cancellation).
type quotaWait struct {
	// failure is what the session's row says while the call waits: the
	// usage limit, and when the call resumes by itself.
	failure appwire.ThreadFailure
	// stamp is the wait's identity (the value nextQuotaWaitStampLocked
	// mints):
	// the same value on its start announcement, its zero-delay wake, and
	// the failure summary a read serves. Strictly increasing per session,
	// never a wall-clock instant, so a later wait of the same turn always
	// compares greater.
	stamp uint64
	// wake asks the wait to retry now.
	wake chan struct{}
}

// quotaWakeCount is how many times something has asked a waiting call to
// retry now. A model call reads it before it starts; a wake asked for while
// the request was in flight then reaches the wait the request's failure
// begins.
func (s *Session) quotaWakeCount() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quotaWakes
}

// wakeQuotaWaitLocked asks a waiting model call to retry now: the user sent
// a message, or picked another model. The caller holds s.mu.
func (s *Session) wakeQuotaWaitLocked() {
	s.quotaWakes++
	if wait := s.quotaWait; wait != nil {
		select {
		case wait.wake <- struct{}{}:
		default:
		}
	}
}

// wakeQuotaWait is wakeQuotaWaitLocked for a caller that does not hold s.mu.
func (s *Session) wakeQuotaWait() {
	s.mu.Lock()
	s.wakeQuotaWaitLocked()
	s.mu.Unlock()
}

// wakeQuotaWaitForSteer is wakeQuotaWait for user steering just accepted:
// it also counts the steer, so a wait that begins before the steer reaches
// a request still retries for it.
func (s *Session) wakeQuotaWaitForSteer() {
	s.mu.Lock()
	s.inbox.NoteSteerArrival()
	s.wakeQuotaWaitLocked()
	s.mu.Unlock()
}

// waitingForQuota reports whether a model call is waiting out a usage limit.
func (s *Session) waitingForQuota() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quotaWait != nil
}

// waitOutUsageLimit waits out callErr when it is a usage limit with a future
// reset time and the session is long-lived, and reports whether the call
// should be made again. wakesBefore is quotaWakeCount as the call began, and
// callElapsed is the time that call already spent before the limit hit — the
// sample the wait's start announcement carries, so the chip renders how long
// the call ran instead of restarting at zero. A wait that ends because ctx
// ended returns ctx's error, which the round handles as it handles a
// cancellation during any model call.
//
// A one-shot run (TurnEndsProcess: `evener run` and every delegate under it)
// never waits: it has no human to switch models and would hold its process
// until the reset, so its turn fails fast as on any provider failure. Nor
// does a usage limit that names no reset time, or one already past: the
// turn fails as before, and the permanent-failure handling stands.
//
// Before the retry it applies a model switch picked meanwhile and delivers
// steering that arrived, as a round boundary does, so the retry runs on the
// model the user picked and carries what they said.
func (s *Session) waitOutUsageLimit(ctx context.Context, callErr error, model string, wakesBefore uint64, callElapsed time.Duration) (retry bool, err error) {
	resetAt, ok := llm.UsageLimitResetAt(callErr)
	if !ok || llm.Kind(callErr) != llm.KindQuotaExceeded || s.cfg.TurnEndsProcess {
		return false, nil
	}
	now := s.sclock().Now()
	if !resetAt.After(now) {
		return false, nil
	}
	// The timer is armed before the wait is published, so anything that sees
	// the session waiting sees a wait whose reset will end it.
	timer := s.sclock().NewTimer(resetAt.Sub(now))
	defer timer.Stop()
	wait := &quotaWait{failure: quotaWaitFailure(callErr, model, resetAt), wake: make(chan struct{}, 1)}
	drive := driveTurnFor(ctx, s)
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return false, closingWaitError(ctx)
	}
	// A drive's slot is given back and its hung-turn bound paused before the
	// wait is published, so whoever sees the session waiting sees a drive
	// whose bound no longer runs.
	drive.waitBegins()
	// The stamp is minted in this hold from the durable boot generation and
	// this runtime's sequence, so it is safe to expose without a metadata
	// write: a restore can only mint from a later generation's range, and no
	// write can sit between the limit and a cancellation. Every wait this
	// runtime issues still compares greater than the one before it.
	wait.stamp = s.nextQuotaWaitStampLocked()
	wait.failure.WaitStartedAt = wait.stamp
	s.quotaWait = wait
	// A wake that came while the request was in flight, a switch already
	// picked, or a steer that arrived after the last steering drain began
	// (and so may not be in this request) retries at once.
	if s.quotaWakes != wakesBefore || s.modelSelection.hasAnyQueued() || s.inbox.SteerArrivedSinceDrain() {
		wait.wake <- struct{}{}
	}
	s.mu.Unlock()
	defer drive.waitEnded()
	end := sync.OnceFunc(func() {
		s.mu.Lock()
		if s.quotaWait == wait {
			s.quotaWait = nil
		}
		s.mu.Unlock()
	})
	defer end()

	s.noteParentJobActivity(jobPhaseModelRetrying)
	s.emitQuotaRetry(callErr, model, resetAt.Sub(now), wait.stamp, resetAt.UnixMilli(), callElapsed, &wait.failure)
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C():
	case <-wait.wake:
	}
	// Still inside the wait, so a drive's hung-turn bound does not count the
	// time the turn queues for a slot behind other drives.
	if err := drive.retakeSlot(ctx); err != nil {
		return false, err
	}
	end()
	s.applyModelSwitchPickedDuringWait()
	// A Stop can land while the switch applies. The retry will not run, so
	// nothing it would carry may be consumed: steering stays queued (or
	// parked) for whatever runs after the Stop, and the turn ends as an
	// ordinary cancellation.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// The wait is over: announce the retry it starts, with no delay. That
	// event re-samples the session's failure summary (now clear), so a list
	// row stops saying the session waits as soon as the retry goes out,
	// not when its response ends.
	s.emitQuotaRetry(callErr, model, 0, wait.stamp, 0, callElapsed, nil)
	if s.envContextDue() {
		if err := s.maybeAppendEnvironmentContextBeforeTrailingSteering(); err != nil {
			return false, err
		}
	}
	s.injectDrainedSteering()
	return true, nil
}

// closingWaitError is the error a wait returns when the session closes under
// it: the turn's own cancellation when it has one, so the round ends as an
// ordinary stop rather than retaining the provider's quota error. A goal whose
// turn ends on a cancellation can resume; one that ends on the quota error
// cannot.
func closingWaitError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Canceled
}

// A wait's stamp comes from a numeric range reserved to one runtime, keyed by
// the session's durable boot generation: generation*quotaWaitRangeWidth plus a
// sequence that rises with each wait the runtime issues. Restores mint a later
// generation before serving input, so a restored session's first wait compares
// greater than every wait the previous runtime issued, without any stamp being
// written to session metadata.
const (
	// quotaWaitRangeWidth is the stamps one generation's range can issue. A
	// runtime waits out at most one usage limit per model call, so the width
	// is far beyond what one runtime can spend.
	quotaWaitRangeWidth = 1_000_000_000
	// maxExactStamp is the largest consecutive integer a JavaScript client
	// represents exactly. A stamp stays within it so every client compares
	// two stamps as numbers.
	maxExactStamp = 1<<53 - 1
)

// nextQuotaWaitStampLocked mints the current wait's stamp and counts it. The
// caller holds s.mu.
//
// Because the stamp is exposed to clients as soon as it is minted, no
// metadata write may stand between the limit and the stamp: the boot
// generation was minted durably once, before the runtime served input, and a
// restore can only mint from a later generation's range. A session with no
// installed generation (a test, or one that never mints) serves generation 1,
// as does a token that does not parse. A generation above the exact range's
// capacity saturates at the last generation that fits, so the stamp never
// leaves the range a client compares; a session that many boots deep
// (millions) would reuse that range and stop increasing across restores.
func (s *Session) nextQuotaWaitStampLocked() uint64 {
	generation := uint64(1)
	if s.bootGeneration != "" {
		if parsed, err := strconv.ParseUint(s.bootGeneration, 10, 64); err == nil && parsed > 0 {
			generation = parsed
		}
	}
	if limit := uint64((maxExactStamp - quotaWaitRangeWidth + 1) / quotaWaitRangeWidth); generation > limit {
		generation = limit
	}
	s.quotaWaitStamps++
	return generation*uint64(quotaWaitRangeWidth) + s.quotaWaitStamps
}

// applyModelSwitchPickedDuringWait applies a switch picked while the call
// waited, so the retry runs on the model the user chose. The rounds this turn
// already made on the old model then become prior history: the turn's
// in-flight boundary moves to the present, so the new target's replay
// provenance rules filter them (no signed thinking or encrypted reasoning
// another model produced is sent to it), as they would at a turn boundary.
// The image-ownership baseline stays at the opening user turn: those rounds'
// user attachments still belong to this turn and must reach the new target
// for its actionable refusal (#7719).
func (s *Session) applyModelSwitchPickedDuringWait() {
	s.mu.Lock()
	before := s.profile
	s.mu.Unlock()
	s.applyQueuedModelSwitches(true)
	s.mu.Lock()
	if s.profile != before {
		// Explicit in-flight-only divergence from the paired boundaries:
		// replay provenance moves to the present, while image ownership stays
		// at the opening user turn (#7719).
		s.turnBoundaries.InFlight = len(s.history)
	}
	s.mu.Unlock()
}

// quotaWaitFailure is the row summary of a call waiting out callErr: the
// failure's headline and cause, as a failed turn's summary carries them, and
// when the call resumes by itself.
func quotaWaitFailure(callErr error, model string, resetAt time.Time) appwire.ThreadFailure {
	failure := appwire.ThreadFailure{
		Title:     appwire.Excerpt(errorDataFromError(callErr).Title, appwire.MaxFailureTitleRunes),
		ResumesAt: resetAt.UnixMilli(),
	}
	if cause := providerCauseFromError(callErr, model); cause != nil {
		failure.Cause = &appwire.DiagnosticCause{Kind: cause.Kind, Provider: cause.Provider, Model: cause.Model, Status: cause.Status}
	}
	return failure
}

// emitQuotaRetry announces a wait and the retry that ends it the way the
// retry loop announces each of its backoffs: a model retry whose delay runs
// to the reset when the wait begins, and one with no delay when the retry
// goes out. Like a wall-budgeted rate limit, it counts no attempts against a
// budget, so every announcement says attempt 1 and clients read only its
// delay. waitStartedAt is the wait's identity on both announcements;
// resumesAt is the absolute instant the call resumes, named by the start
// alone so the wake installs no deadline. A start whose reset is less than a
// millisecond away still encodes at least 1ms: zero is the wake's meaning
// alone, and a client reading a zero-delay start would clear a countdown
// for a call still waiting out its sub-millisecond remainder (a delegate
// retaking a drive slot can wait real time past the reset). The start's
// exact instant rides resumesAt regardless. callElapsed is the time the
// limited call already spent — GroupElapsedMS on both announcements, since
// the call the retry resumes is the same one that waited. waitFailure is
// the wait's own failure summary on the start alone: the stamped facts a
// read-side projection materializes the wait from.
func (s *Session) emitQuotaRetry(callErr error, model string, delay time.Duration, waitStartedAt uint64, resumesAt int64, callElapsed time.Duration, waitFailure *appwire.ThreadFailure) {
	if delay > 0 && delay < time.Millisecond {
		delay = time.Millisecond
	}
	data := events.ModelRetryData{
		Attempt:        1,
		DelayMS:        delay.Milliseconds(),
		ErrorClass:     llm.Kind(callErr).String(),
		Message:        callErr.Error(),
		Model:          model,
		GroupElapsedMS: callElapsed.Milliseconds(),
		WaitStartedAt:  waitStartedAt,
		ResumesAt:      resumesAt,
		WaitFailure:    waitFailure,
	}
	if le, ok := errors.AsType[llm.Error](callErr); ok {
		data.StatusCode = le.StatusCode()
	}
	s.emit(data)
}

// A session without a counter is unbounded. Its nil reservation releases to a no-op.
func (s *Session) reserveTreeSlot() (*supervision.TreeReservation, bool) {
	if s == nil || s.treeCounter == nil {
		return nil, true
	}
	return s.treeCounter.Reserve(supervision.JobSlot)
}

func (s *Session) reserveDriveSlot() (*supervision.TreeReservation, bool) {
	if s == nil || s.driveCounter == nil {
		return nil, true
	}
	return s.driveCounter.Reserve(supervision.DriveSlot)
}

// driveTurn is a parent's notification drive of one child's turn
// (driveSubagentNotificationTurn): the drive-budget slot it holds and the
// bound that cuts a hung turn loose. A model call of that turn waiting out a
// usage limit gives the slot back for the wait, so children on healthy
// models are not queued behind waits that can last days, and pauses the
// bound, since waiting is not hanging. Before it retries it takes a slot
// again, and when the wait ends, however it ends, the bound starts over with
// its whole timeout.
type driveTurn struct {
	// owner is the session whose drive budget the slot belongs to.
	owner *Session
	// turn is the session whose turn the drive runs: only that session's
	// model calls act on the drive, never a descendant's that inherits the
	// turn's context.
	turn *Session

	mu      sync.Mutex
	slot    *supervision.TreeReservation
	timer   clock.Timer
	timeout time.Duration
	ended   bool
}

type driveTurnKey struct{}

// startDriveTurn takes over slot for turn's drive and arms its hung-turn
// bound, which calls cancel once the turn has worked past timeout.
func startDriveTurn(owner, turn *Session, slot *supervision.TreeReservation, timeout time.Duration, cancel context.CancelFunc) *driveTurn {
	d := &driveTurn{owner: owner, turn: turn, slot: slot, timeout: timeout}
	d.timer = turn.sclock().AfterFunc(timeout, cancel)
	return d
}

func withDriveTurn(ctx context.Context, d *driveTurn) context.Context {
	return context.WithValue(ctx, driveTurnKey{}, d)
}

// driveTurnFor is the drive s's current turn runs under, nil when the turn
// is not a drive's.
func driveTurnFor(ctx context.Context, s *Session) *driveTurn {
	d, _ := ctx.Value(driveTurnKey{}).(*driveTurn)
	if d == nil || d.turn != s {
		return nil
	}
	return d
}

// waitBegins gives the slot back and pauses the bound.
func (d *driveTurn) waitBegins() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.slot.Release()
	d.slot = nil
	d.timer.Stop()
}

// waitEnded starts the bound over, unless the drive has ended.
func (d *driveTurn) waitEnded() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.ended {
		d.timer.Reset(d.timeout)
	}
}

// retakeSlot takes a drive slot again for a waiting drive, waiting for a
// release while the budget is full. It fails only when ctx ends.
func (d *driveTurn) retakeSlot(ctx context.Context) error {
	if d == nil {
		return nil
	}
	for {
		var released <-chan struct{}
		if d.owner.driveCounter != nil {
			released = d.owner.driveCounter.NextRelease()
		}
		if slot, ok := d.owner.reserveDriveSlot(); ok {
			d.mu.Lock()
			d.slot = slot
			d.mu.Unlock()
			return nil
		}
		select {
		case <-released:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// end releases the slot and disarms the bound once the drive is over.
func (d *driveTurn) end() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ended = true
	d.slot.Release()
	d.slot = nil
	d.timer.Stop()
}

// DescendantQuotaWaits answers, for the descendant sessions among
// sessionIDs, the usage-limit summary of each one whose model call is
// waiting out a usage limit (RestingFailure while it waits). A descendant's
// thread projection is built from its events and samples no envelope, so
// the thread list attaches this to the descendant rows, the way the root's
// envelope carries its own. Sessions not waiting are absent.
func (s *Session) DescendantQuotaWaits(sessionIDs []string) map[string]*appwire.ThreadFailure {
	if s == nil || len(sessionIDs) == 0 {
		return nil
	}
	wanted := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		wanted[id] = true
	}
	var out map[string]*appwire.ThreadFailure
	for _, descendant := range s.liveDescendantSessions() {
		if descendant == nil || !wanted[descendant.ID()] {
			continue
		}
		descendant.mu.Lock()
		var failure *appwire.ThreadFailure
		if descendant.quotaWait != nil {
			failure = appwire.CloneThreadFailure(&descendant.quotaWait.failure)
		}
		descendant.mu.Unlock()
		if failure == nil {
			continue
		}
		if out == nil {
			out = make(map[string]*appwire.ThreadFailure)
		}
		out[descendant.ID()] = failure
	}
	return out
}

// admitIdleRuntimeInput counts an input about to run on this session as in
// flight, unless a runtime reclamation already holds it. For a delegate
// runtime the decision is the controller's, under the lock its reclamation
// claims take, so no reclamation and no input can both proceed on one
// runtime. It reports whether the input may run; one that may is counted and
// its runner uncounts it when done.
func (s *Session) admitIdleRuntimeInput() bool {
	if s.delegateController == nil || s.owningDelegateID == "" {
		s.inputsInFlight.Add(1)
		return true
	}
	return s.delegateController.admitRuntimeInput(s)
}
