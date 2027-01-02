package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// deliverableJobNotification binds the delivery owner's deliverable to the
// live watch settlement bundle.
type deliverableJobNotification = delivery.Deliverable[watchSendSettlement]

// acceptNotificationInput records a job-completion notification turn at the
// start of an input turn. It mirrors acceptContinuationInput's framing — the
// drained queue is delivered to the model as a schema.TurnSteering reminder (a
// user-role message that replay.Expand passes through without rendering a user
// bubble), so prepareModelRequestWithError rebuilds the request from s.history and the
// reminder reaches the model THIS turn. Unlike acceptUserInput it skips the
// namer, the UserPromptSubmit hooks, the MaxTurns check, and the s.turns++
// accounting (a notification is not a user turn).
//
// It returns proceed=false on an empty queue, having set s.sessionEndEmitted so
// the drain loop's idle tail suppresses the phantom SESSION_END{input_complete} —
// an empty notification turn is a true no-op that makes no model request.
// acceptNotificationInput decides whether this wake has anything to deliver and
// prepares it. turnID is the name processOneInput already took for the turn --
// empty only for a session no daemon serves, which needs no name. The caller
// stands down before reaching here when a served session could not be named, so
// every wake that gets this far can address its own turn.
func (s *Session) acceptNotificationInput(ctx context.Context, turnID string) (proceed bool) {
	s.drivePendingDelegateAttention()
	// Drive signal (b) (spec §3): a child driven on its pending caller-targeted
	// watch sends may have no token queued yet (the drive was launched on the
	// hasPendingWatchSends signal, not a token enqueue). Enqueue the OWN session's
	// pending caller tokens onto its rail before draining so the frame renders in
	// this same drive turn. Caller-only — sidecar delivery stays at the boundary.
	s.jobManager.enqueueOwnCallerWatchSendTokens()
	jobNotifs, retryJobNotifs, injectedJobNotifs := s.filterDeliverableJobNotifications(s.jobNotifs.drain())
	jobNotifs, injectedJobNotifs = s.withoutAwaitingRequest(jobNotifs), s.withoutAwaitingRequest(injectedJobNotifs)
	// THE RULE (LIFE-01, #2340) at the OPENING write. A watch notice this turn
	// has no lease to carry is deferred to durable attention; the ordinary
	// completions in the same batch stay and ride this turn. Deferring only the
	// watch notices matters: a batch that holds a recovered shell completion
	// beside one would otherwise requeue whole and retry forever, because every
	// retry sees the same pair.
	jobNotifs = s.deferUnleasedWatchNotices(ctx, jobNotifs)
	hasSteering := s.hasPendingSteering()
	hasRootAttention := s.hasPendingRootDelegateAttention()
	// A delegate parked in its finalization drain is woken for its own
	// delegates' updates (hasPendingDelegateUpdateAttention); the update is
	// already in its transcript, so the turn's model request carries it. Only
	// a turn that consumes what it presents is admitted for it: a parent's
	// unleased drive of an idle delegate would present the update and leave it
	// pending.
	hasDelegateUpdate := s.coversPresentedAttention(ctx) && s.hasPendingDelegateUpdateAttention()
	s.jobNotifs.requeue(retryJobNotifs, s.sclock(), s.beginRetirementMutation, s.notify)
	injectedFailures := s.markJobNotificationsDelivered(injectedJobNotifs)
	s.jobNotifs.requeue(injectedFailures, s.sclock(), s.beginRetirementMutation, s.notify)
	// A parked rail stands down here too, even with attention pending: the
	// outer gate's carve-out reads the RAW queue depth, so a stale watch tick
	// (a token whose watch died, a cleared timer) phantom-opens it. The park
	// defers the attention, and a turn carrying nothing deliverable runs
	// nothing. The begin-consumed wake stays consumed — the IDs stay cached
	// and unpark re-arms them.
	// Notifications an earlier turn wrote into the transcript but never carried
	// in a dispatched request are still owed: this turn's request carries them.
	carried := s.jobNotificationsAwaitingRequest()
	if len(jobNotifs) == 0 && len(carried) == 0 && !hasSteering && !hasDelegateUpdate && (!hasRootAttention || s.rootAttentionRailParked()) {
		if len(retryJobNotifs) == 0 && len(injectedFailures) == 0 {
			s.jobNotifs.resetRetry()
		}
		s.finishNotificationNoop()
		return false
	}

	s.repairOrphanedToolResults(context.Background(), "before accepting notification")

	// A notification turn adopts the union of the provenance carried by the
	// notifications it delivers, so events the turn emits (and any watch it
	// retriggers) stamp the origin watch's lineage. The echo still delivers and is
	// classified self-influenced by the breaker (bounded by the runaway fuse), not
	// suppressed.
	var notificationProvenance *provenance.Causal
	for _, n := range append(carried, jobNotifs...) {
		notificationProvenance = provenance.Union(notificationProvenance, n.Notification.Provenance)
	}
	s.replaceActiveProvenanceKeepingSessionMessages(notificationProvenance)

	// Capture the paused send_and_await_answer origin for this admitted
	// notification wake (job notification, delegate attention, or carried
	// retry) so its reply links back to the paused execution.
	s.captureExecutionAwaitingAnswerOrigin()

	// Persist before announcing. appendSteeringTurnDurablyForOwner is this turn's last
	// refusal, and a turn announced before it can still be refused -- which
	// would leave the projection holding an open, active turn that
	// finishNotificationNoop's sessionEndEmitted then suppresses the close for.
	var reminder string
	if len(jobNotifs) > 0 {
		s.mu.Lock()
		hasSent := s.envTracker != nil && s.envTracker.State().HasSent
		s.mu.Unlock()
		if hasSent && s.envContextDue() {
			_ = s.maybeAppendEnvironmentContext()
		}
		reminder = s.formatJobNotificationReminder(jobNotifs)
		if err := errors.Join(s.appendSteeringTurnDurablyForOwner(reminder, events.SteeringKindNotification, turnID), sessionLifecycleFault(ctx, "append_notification")); err != nil {
			s.jobNotifs.requeue(delivery.Notifications[watchSendSettlement](jobNotifs), s.sclock(), s.beginRetirementMutation, s.notify)
			s.finishNotificationNoop()
			return false
		}
	}

	// Every refusal is behind us, so open the turn. This is the ONLY thing that
	// gives a notification turn a turn of its own: its reminder rides
	// EventSteeringInjected, which opens nothing, and the steering-only and
	// attention-only wakes emit no reminder at all. Announcing outside the
	// jobNotifs block is what covers all three shapes.
	//
	// The announce precedes every content event of the turn. A boundary that
	// came after would leave that content attributed to the turn before it.
	s.emit(events.TurnStartedData{TurnID: turnID})
	if reminder != "" {
		s.emit(events.SteeringInjectedData{Text: reminder, Kind: events.SteeringKindNotification})
	}

	s.awaitRequestForJobNotifications(ctx, jobNotifs)

	s.captureTurnBaseline()
	s.injectDrainedSteering()
	return true
}

// settleDeliveredJobNotifications records jobNotifs delivered once a dispatched
// model request has carried their durable reminder, requeueing any whose
// delivery record failed, and settles the caller-targeted watch sends among
// them.
func (s *Session) settleDeliveredJobNotifications(ctx context.Context, jobNotifs []deliverableJobNotification) {
	for _, d := range jobNotifs {
		d.Watch.noteTranscribed()
	}
	deliveredFailures := s.markJobNotificationsDelivered(jobNotifs)
	s.jobNotifs.requeue(deliveredFailures, s.sclock(), s.beginRetirementMutation, s.notify)
	if len(deliveredFailures) == 0 {
		s.jobNotifs.resetRetry()
	}
	s.jobNotifs.countDelivered(len(jobNotifs) - len(deliveredFailures))
	// Settle caller-targeted watch sends only after the durable reminder turn
	// persisted (above): the durable pending survives an appendSteeringTurnDurablyForOwner
	// failure for re-token (at-least-once contract, spec §4.3).
	for _, d := range jobNotifs {
		s.settleDeliveredWatchNotification(ctx, d)
	}
}

// injectLaterJobNotifications writes the reminder for notifications that
// arrived while a notification turn was running, at the round boundary, so the
// turn's next model request carries them instead of waiting for the turn to
// end. Completions among them settle when that request is dispatched (see
// awaitRequestForJobNotifications); a failed transcript write puts them all
// back in the queue for the next wake.
func (s *Session) injectLaterJobNotifications(ctx context.Context) {
	jobNotifs, retryJobNotifs, injectedJobNotifs := s.filterDeliverableJobNotifications(s.jobNotifs.drain())
	jobNotifs, injectedJobNotifs = s.withoutAwaitingRequest(jobNotifs), s.withoutAwaitingRequest(injectedJobNotifs)
	s.jobNotifs.requeue(retryJobNotifs, s.sclock(), s.beginRetirementMutation, s.notify)
	s.jobNotifs.requeue(s.markJobNotificationsDelivered(injectedJobNotifs), s.sclock(), s.beginRetirementMutation, s.notify)
	// A watch notice can arrive after the opening drain and before this round's
	// request is prepared. Writing it here would put it into history outside a
	// leased generation, so defer it to durable attention while letting ordinary
	// completions in the same batch ride this round.
	jobNotifs = s.deferUnleasedWatchNotices(ctx, jobNotifs)
	if len(jobNotifs) == 0 {
		return
	}
	reminder := s.formatJobNotificationReminder(jobNotifs)
	if err := s.appendSteeringTurnDurablyForOwner(reminder, events.SteeringKindNotification, s.activeTurnOwner()); err != nil {
		s.jobNotifs.requeue(delivery.Notifications[watchSendSettlement](jobNotifs), s.sclock(), s.beginRetirementMutation, s.notify)
		return
	}
	for _, n := range jobNotifs {
		s.unionActiveProvenance(n.Notification.Provenance)
	}
	s.emit(events.SteeringInjectedData{Text: reminder, Kind: events.SteeringKindNotification})
	s.awaitRequestForJobNotifications(ctx, jobNotifs)
}

// awaitRequestForJobNotifications takes jobNotifs once their reminder is
// durable in the transcript. Durable completions stay owed until a dispatched
// model request carries them: settling one earlier would mark delivered a
// completion the model never receives when the turn ends before its next
// request (a stop, a round limit, a request refused by local context
// admission), and replay detection keeps a restart from writing it twice.
// Watch frames have no replay detection, so they settle here, before the model
// call, as they always have: a restart during the call must find nothing
// pending to render again.
func (s *Session) awaitRequestForJobNotifications(ctx context.Context, jobNotifs []deliverableJobNotification) {
	s.jobNotifs.mu.Lock()
	settleNow := s.jobNotifs.inbox.Carry(jobNotifs)
	s.jobNotifs.mu.Unlock()
	if len(settleNow) > 0 {
		s.settleDeliveredJobNotifications(ctx, settleNow)
	}
}

// withoutAwaitingRequest drops the completions whose reminder is already in
// the transcript awaiting a request, so a wake that re-queues one cannot write
// its reminder again or settle it before that request.
func (s *Session) withoutAwaitingRequest(notifs []deliverableJobNotification) []deliverableJobNotification {
	s.jobNotifs.mu.Lock()
	awaited := s.jobNotifs.inbox.AwaitedKeys()
	s.jobNotifs.mu.Unlock()
	return delivery.WithoutAwaiting(notifs, awaited)
}

// jobNotificationsAwaitingRequest returns the completions whose reminder no
// dispatched request has carried yet.
func (s *Session) jobNotificationsAwaitingRequest() []deliverableJobNotification {
	s.jobNotifs.mu.Lock()
	defer s.jobNotifs.mu.Unlock()
	return s.jobNotifs.inbox.CarriedCompletions()
}

// settleJobNotificationsCarriedByRequest settles every completion awaiting a
// request once the round loop has dispatched one: the request was built from
// the transcript that holds their reminders.
func (s *Session) settleJobNotificationsCarriedByRequest(ctx context.Context) {
	s.jobNotifs.mu.Lock()
	carried := s.jobNotifs.inbox.TakeCarried()
	s.jobNotifs.mu.Unlock()
	if len(carried) > 0 {
		s.settleDeliveredJobNotifications(ctx, carried)
	}
}

// endTurnForJobNotificationsAwaitingRequest runs when an input ends.
// Completions it left without a dispatched request are still owed; the drain
// loop does not run a notification turn straight after one, so the paced
// notification retry wakes the session for them. When the input was admitted
// to its round loop, the turn counts against each completion's allowance, and
// one that has now ended delivery.MaxUndispatchedNotificationTurns admitted turns
// undispatched settles instead. A wake that stood down before admission
// spends nothing, so a stand-down that lasts (a failing mutation store) keeps
// the completion owed under the paced retry, which backs off to
// backoff.MaxDelay.
func (s *Session) endTurnForJobNotificationsAwaitingRequest(admitted bool) {
	s.jobNotifs.mu.Lock()
	exhausted, owed := s.jobNotifs.inbox.EndTurn(admitted)
	if owed {
		s.jobNotifs.scheduleRetryLocked(s.sclock(), s.beginRetirementMutation, s.notify)
	}
	s.jobNotifs.mu.Unlock()
	if len(exhausted) > 0 {
		s.settleDeliveredJobNotifications(context.Background(), exhausted)
	}
}

func (s *Session) settleDeliveredWatchNotification(ctx context.Context, d deliverableJobNotification) {
	if err := d.Watch.settle(); err != nil {
		s.emit(events.WarningData{Message: "watch send settle failed: " + err.Error()})
	}
}

func (s *Session) finishNotificationNoop() {
	// No turn ran, so a filtered notification does not replace the rest.
	rest := SessionIdle
	s.mu.Lock()
	if s.restBeforeInput == SessionAwaiting {
		rest = SessionAwaiting
	}
	s.mu.Unlock()
	s.finishProcessingAtBoundary(context.Background(), rest)
	s.suppressSessionEnd()
}

func (s *Session) filterDeliverableJobNotifications(raw []delivery.JobNotification) ([]deliverableJobNotification, []delivery.JobNotification, []deliverableJobNotification) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	survivors := make([]deliverableJobNotification, 0, len(raw))
	durableRaw := make([]delivery.JobNotification, 0, len(raw))
	var retryRaw []delivery.JobNotification
	seenTok := make(map[jobstore.WatchSendKey]bool)
	for _, n := range raw {
		if n.WatchSend != nil {
			send, ok := s.jobManagerForToken(n.WatchSend).resolveWatchSendToken(n.WatchSend)
			if !ok {
				continue // stale token: replaced, cleared, dropped, or settled
			}
			if seenTok[n.WatchSend.Key] {
				continue
			}
			seenTok[n.WatchSend.Key] = true
			render, err := send.prepare(&n)
			if render && s.cfg.ProjectManager {
				var retry bool
				n.WatchSendFrame, retry = send.filterProjectWatchFrame(s.sessionCtx, sessionHubHost{s: s}, n.WatchSendFrame)
				if retry {
					render = false
					retryRaw = append(retryRaw, n)
				} else if n.WatchSendFrame == "" {
					render = false
					err = send.jm.dropWatchSend(send.state, send.cfg, "")
				}
			}
			if err != nil {
				s.emit(events.WarningData{Message: "watch send settle failed: " + err.Error()})
			}
			if render {
				survivors = append(survivors, deliverableJobNotification{Notification: n, Watch: send})
			}
			continue
		}
		if n.IsWatch() {
			if n.WatchID != "" && !n.Terminal && !s.jobManager.timerWatchIsLive(n.WatchID) {
				continue // the timer was cleared after this tick was built
			}
			if n.IsLongRunningJobsReminder() {
				var keep bool
				n, keep = s.jobManager.refreshLongRunningReminder(n)
				if !keep {
					continue
				}
			}
			survivors = append(survivors, deliverableJobNotification{Notification: n})
			continue
		}
		durableRaw = append(durableRaw, n)
	}
	if len(durableRaw) == 0 {
		return survivors, retryRaw, nil
	}
	if s.jobManager == nil {
		return survivors, append(retryRaw, durableRaw...), nil
	}
	recs, err := s.jobManager.loadNotificationJobRecords(durableRaw)
	if err != nil {
		return survivors, append(retryRaw, durableRaw...), nil
	}
	alreadyInjected := make(map[string]bool, len(durableRaw))
	for _, n := range durableRaw {
		rec := recs[n.JobID]
		if rec == nil || !jobstore.ShouldDeliver(rec) {
			continue
		}
		if _, ok := alreadyInjected[rec.JobID]; !ok {
			alreadyInjected[rec.JobID] = s.jobNotificationAlreadyInjected(rec.JobID)
		}
	}
	durableSurvivors, injected := delivery.ClassifyDurable[watchSendSettlement](durableRaw, recs, alreadyInjected)
	survivors = append(survivors, durableSurvivors...)
	return survivors, retryRaw, injected
}

// loadNotificationJobRecords reads the durable job records named by the
// drained completion notifications. Delivery policy remains with the caller.
func (jm *jobManager) loadNotificationJobRecords(notifs []delivery.JobNotification) (map[string]*jobstore.JobRecord, error) {
	named := make(map[string]bool, len(notifs))
	for _, n := range notifs {
		named[n.JobID] = true
	}
	return jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool { return named[rec.JobID] })
}

// timerWatchIsLive reports whether the timer with this id is still installed.
// A timer's key is reconstructible from its id because its slot is the id, so
// this is one map lookup under jm.mu, taken with pendingJobNotifsMu released.
// With a nil manager it fails OPEN: this answer only ever decides a drop, and
// delivering a tick whose timer cannot be checked beats losing it.
func (jm *jobManager) timerWatchIsLive(watchID string) bool {
	if jm == nil {
		return true
	}
	keySelf := watchKey{VisibleSessionID: jm.sessionID, Target: "self", Slot: watchID}
	keyCaller := watchKey{VisibleSessionID: jm.sessionID, Target: watch.Caller, Slot: watchID}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watches.Get(keySelf) != nil || jm.watches.Get(keyCaller) != nil
}

func (s *Session) jobNotificationAlreadyInjected(jobID string) bool {
	if jobID == "" {
		return false
	}
	needle := fmt.Sprintf("job_id=%q", jobID)
	// Only runtime notification steering can acknowledge delivery. Untyped
	// runtime steering remains eligible for replay recovery. The turn's shape
	// answers the filter, its text answers the acknowledgement, so the matches
	// are hydrated after the lock.
	for _, turn := range s.hydrateResidentTurns(func(t schema.Turn) bool {
		return t.Kind == schema.TurnSteering && t.SteeringSource == "" &&
			(t.SteeringKind == "" || t.SteeringKind == events.SteeringKindNotification)
	}) {
		if durableJobNotificationAlreadyInjected(turn.Message.Text(), needle) {
			return true
		}
	}
	return false
}

func durableJobNotificationAlreadyInjected(text, needle string) bool {
	for {
		start := strings.Index(text, "<job-notification")
		if start < 0 {
			return false
		}
		text = text[start:]
		headerEnd := strings.IndexByte(text, '>')
		if headerEnd < 0 {
			return false
		}
		// The formatter escapes attribute delimiters. Only the header carries
		// delivery identity; output excerpts can contain arbitrary job IDs.
		header := text[:headerEnd]
		if strings.Contains(header, needle) &&
			!strings.Contains(header, `event="watch"`) &&
			!strings.Contains(header, `event="watch_send"`) &&
			!strings.Contains(header, `status="watch"`) {
			return true
		}
		end := strings.Index(text, "</job-notification>")
		if end < 0 {
			return false
		}
		text = text[end+len("</job-notification>"):]
	}
}

func (s *Session) markJobNotificationsDelivered(notifs []deliverableJobNotification) []delivery.JobNotification {
	if len(notifs) == 0 || s.jobManager == nil {
		return nil
	}
	var failed []delivery.JobNotification
	for _, n := range notifs {
		if n.TerminalGen == "" {
			continue
		}
		markErr, forwardErr := s.jobManager.markJobNotificationDelivered(n.Notification.JobID, n.TerminalGen)
		if markErr != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("job notification delivery mark failed: %v", markErr)})
			failed = append(failed, n.Notification)
			continue
		}
		if forwardErr != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("job notification delivery forward failed: %v", forwardErr)})
		}
	}
	return failed
}

// markJobNotificationDelivered journals a terminal notification's delivery and
// forwards the settle up so the parent's forwarded copy of a child-owned job
// settles too: the child forwards only the Pending up, so without this the
// parent's copy stays NotifyPending after the child self-delivers and
// is later falsely escalated as "child unreachable:". The forward is best-effort
// and no-op for root sessions and non-forwarded terminals (forwardSnapshot
// guards on the configured parent resource); the parent intake (forwardEvent)
// settles the copy without enqueueing, so no spurious render. The local mark and
// forward take independent timestamps; a failed mark returns before forwarding,
// and a failed forward does not undo the mark.
func (jm *jobManager) markJobNotificationDelivered(jobID, terminalGen string) (markErr, forwardErr error) {
	if err := jm.appendJobNotificationDelivered(jobID, terminalGen); err != nil {
		return err, nil
	}
	return nil, jm.forwardSnapshot(jobstore.Event{
		Kind:        jobstore.EventJobNotificationDelivered,
		TS:          jm.now(),
		JobID:       jobID,
		TerminalGen: terminalGen,
	})
}

// appendJobNotificationDelivered journals one delivered record for a terminal
// notification without forwarding it.
func (jm *jobManager) appendJobNotificationDelivered(jobID, terminalGen string) error {
	return jm.appendEvent(jobstore.Event{
		Kind:        jobstore.EventJobNotificationDelivered,
		TS:          jm.now(),
		JobID:       jobID,
		TerminalGen: terminalGen,
	})
}

// formatJobNotificationReminder renders notification blocks for a notification
// turn, joined by newlines. Terminal job_finished blocks carry a bounded result
// excerpt (shell tail / delegate head) re-read from the job record at render
// time, so the durable-replay path stays consistent with the live path.
func (s *Session) formatJobNotificationReminder(jobNotifs []deliverableJobNotification) string {
	blocks := make([]string, 0, len(jobNotifs))
	for _, d := range jobNotifs {
		n := d.Notification
		blocks = append(blocks, delivery.FormatJobReminder(n, s.terminalNotificationExcerpt(n), s.transcriptReader(), s.canInstructTool))
	}
	return strings.Join(blocks, "\n")
}

// canInstructTool reports whether canned instruction text this session injects
// — steering, reminders, job notifications, compaction checkpoints — may tell
// the agent to call the named tool. The answer is no unless this session's own
// registry serves it: an instruction naming a tool the session cannot call is
// one the model can only fail, and it has no way to tell that case apart from a
// tool it merely has not noticed yet (ruled 2026-08-06). Every builder of
// canned instruction text asks this first and words a tool-free fallback — or
// stays silent, when the text is nothing but a call recipe — for a false.
func (s *Session) canInstructTool(name string) bool {
	if s == nil || s.reg == nil {
		return false
	}
	return s.reg.Get(name) != nil
}

// canInstructDirectTool reports whether canned instruction text may tell the
// agent to call the named tool as a plain tool call. canInstructTool stays
// true on the code_mode_only surface, where the registry serves tools nested
// under run_code's tools.* bridge that the direct interface rejects, so a
// recipe worded as a direct call must gate on this and route through
// run_code when it returns false.
func (s *Session) canInstructDirectTool(name string) bool {
	if !s.canInstructTool(name) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isCodeModeOnlySurfaceLocked() {
		return true
	}
	return s.isCodeModeOnlyDirectToolLocked(name)
}

// transcriptReader reports how this session can read a retained transcript:
// directly when the direct interface admits read_transcript, nested through
// run_code's tools.* bridge when only the registry serves it, absent when
// the session does not serve the reader at all.
func (s *Session) transcriptReader() delivery.TranscriptReaderMode {
	if !s.canInstructTool("read_transcript") {
		return delivery.TranscriptReaderAbsent
	}
	if s.canInstructDirectTool("read_transcript") {
		return delivery.TranscriptReaderDirect
	}
	return delivery.TranscriptReaderNested
}

// sandboxGranter is the execution environment's ability to produce a short-lived
// clone that permits EXACTLY one extra path for a single re-dispatch (the M7 grant),
// landing at the target the human approved. Only the real LocalExecutionEnvironment
// implements it; a test/other env that does not simply re-runs unchanged (and
// re-denies — safe).
type sandboxGranter interface {
	WithSandboxInvocationGrant(path, target string) execenv.ExecutionEnvironment
}

// M7 — in-UI sandbox-exemption escalation.
//
// This is a NEW human-gated approval primitive, the inverse of ask_user on every
// axis. ask_user is model-initiated, ends the turn, is visible in the transcript,
// and is answered by the user's next input. An escalation is HARNESS-initiated (a
// reaction to a typed sandbox denial, no tool call), BLOCKS mid-tool, is INVISIBLE
// to the model (never a schema.Turn), and is answered by a NEW resolve request that
// unblocks the specific waiting tool-exec goroutine.
//
// The four walls, each defended here:
//   - Not triggerable: only escalateOnSandboxDenial raises one, off a typed denial.
//     No tool exposes it to the model.
//   - Not approvable by the model: the only resolver is ResolveSandboxEscalation,
//     driven by the UI's out-of-band request; it is never advertised as a tool.
//   - Not observable: escalateOnSandboxDenial never appends to s.history — only the
//     final tool result (approved re-run OR typed denial) enters the model context.
//   - Not replayable: the pending map is never persisted, so a crashed/resumed
//     session has no pending escalation; the interrupted call reads as an IsError
//     orphan-repair placeholder, exactly like an interrupted ask_user.

// escalationWaiter is one blocked, unresolved escalation: the buffered channel its
// tool-exec goroutine parks on, plus the redacted card payload the daemon
// snapshots onto thread/read. The payload is the same
// human-facing event data emitted on the stream — never anything the model sees.
type escalationWaiter struct {
	ch   chan sandbox.EscalationDecision
	data events.SandboxEscalationRequestedData
	// seq is the monotonic raise order (from escalationSeq), so the snapshot can be
	// returned in a STABLE, raise-order FIFO — matching what a client that saw the
	// escalations live already tracks — instead of Go's random map order.
	seq uint64
}

// ctxEscalationGrantKey carries a single approved grant on the context of one
// approved re-dispatch. It is a per-invocation grant: it lives only on that one
// call's context, never on the session and never on the resolved policy, so it
// cannot leak to any later call.
type ctxEscalationGrantKey struct{}

// escalationGrant is one approved grant: the path the denied call named, and
// the target the approval card showed, where the re-dispatch lands.
type escalationGrant struct {
	path, target string
}

// withInvocationGrant returns ctx carrying a single grant for one tool
// re-dispatch. The execenv layer consults it for exactly that call.
func withInvocationGrant(ctx context.Context, grant escalationGrant) context.Context {
	return context.WithValue(ctx, ctxEscalationGrantKey{}, grant)
}

// invocationGrant returns the grant on ctx for the current re-dispatch, if any.
// A grant is present only inside an approved re-run.
func invocationGrant(ctx context.Context) (escalationGrant, bool) {
	g, ok := ctx.Value(ctxEscalationGrantKey{}).(escalationGrant)
	return g, ok && g.path != ""
}

// SetSubscriberCountFunc injects the "is a human actually watching this thread"
// probe. The daemon wires it to appserver.SubscriberCount(threadID); a session with
// no server attached leaves it nil, which reads as zero (never blocks a card no one
// can answer).
func (s *Session) SetSubscriberCountFunc(f func() int) {
	s.mu.Lock()
	s.subscriberCountFn = f
	s.mu.Unlock()
}

// subscriberCount reports the live AppWire subscriber count, or 0 when no probe is
// wired.
func (s *Session) subscriberCount() int {
	s.mu.Lock()
	f := s.subscriberCountFn
	s.mu.Unlock()
	if f == nil {
		return 0
	}
	return f()
}

// escalatableTools is the ALLOWLIST of tools whose denial may be escalated: the
// single-FILE tools, each of which touches exactly one leaf per call, so a
// single-leaf per-invocation grant is well-defined. Everything else stays final:
//   - apply_patch touches MANY files in one call, so one grant could not cover the
//     rest (re-running would just re-hit the next denial);
//   - the browse tools (glob/grep/list_dir) resolve a base DIRECTORY and walk its
//     subtree, so granting the base would widen a whole subtree, not one leaf;
//   - shell/kernel denials produce no re-runnable grant (see the M7 spec on why
//     bwrap masking makes shell escalation unbuildable).
//
// An allowlist (rather than a denylist) fails closed: a new tool is non-escalatable
// until it is explicitly, deliberately added here.
var escalatableTools = map[string]bool{
	"read_file":  true,
	"write_file": true,
	"edit_file":  true,
}

// escalationAllowed reports whether a denial is eligible for human escalation. It
// uses ask_user's root-only interactive gate (NonInteractive || subagent), except
// that an attached ask responder never enables it: a scripted answerer must not
// approve a sandbox bypass. It adds
// the reconciliation zero-subscriber rule, restricts escalation to the single-file
// tools (escalatableTools), and — critically — only raises a card for a denial a
// per-invocation single-leaf grant could actually CURE: a CONTAINMENT denial
// (outside the roots). A masked/git-protected/symlinked/escape denial re-denies
// deterministically on re-run, so escalating it would show the human "Allowed once"
// while the model still gets a denial; those stay final. The reason is a TYPED kind
// (denied.ReasonKind.Curable()), never a match on display text, and it fails closed
// for an unclassified kind. Curable() excludes DenialMasked, so it subsumes the old
// Sensitive check. A containment denial also needs a GrantTarget: the file-tool
// layer leaves it empty when the grant would refuse at the resolved location (a
// missing parent, a symlinked final component, a masked or git-protected
// spelling), and that denial stays final too.
//
// callName is the tool the MODEL invoked (apply_patch's underlying writes carry
// Tool=="write_file" on the denial, so the allowlist keys on the call, not the
// denial's Tool). Everything excluded stays final, exactly as a non-interactive
// session.
func (s *Session) escalationAllowed(callName string, denied *sandbox.DeniedError) bool {
	if !s.isInteractiveRoot() {
		return false
	}
	if !escalatableTools[callName] {
		return false
	}
	if !denied.ReasonKind.Curable() || denied.GrantTarget == "" {
		return false
	}
	if s.subscriberCount() == 0 {
		return false
	}
	return true
}

// escalateOnSandboxDenial is the primitive's chokepoint. Given a tool result that
// MAY carry a typed sandbox denial and a rerun closure that re-dispatches the same
// invocation, it decides:
//
//   - not a sandbox denial, or not escalatable → return res unchanged (final);
//   - escalatable → register a pending escalation, emit the human-facing approval
//     card, and BLOCK the tool-exec goroutine until a human resolves it or the turn
//     is interrupted / the session closes.
//
// On approve it calls rerun with the granted path threaded on the context (the
// grant is per-invocation and consumed by the execenv layer). On deny / interrupt /
// close it returns the original typed denial, exactly as a non-interactive session
// already does. It NEVER touches s.history.
func (s *Session) escalateOnSandboxDenial(ctx context.Context, callName string, res tool.ExecResult, rerun func(context.Context) tool.ExecResult) tool.ExecResult {
	return s.escalateOnSandboxDenialWithIDs(ctx, callName, "", "", res, rerun)
}

func (s *Session) escalateOnSandboxDenialWithIDs(ctx context.Context, callName, outerCallID, innerCallID string, res tool.ExecResult, rerun func(context.Context) tool.ExecResult) tool.ExecResult {
	denied, ok := sandbox.AsDenied(res.Err)
	if !ok || !s.escalationAllowed(callName, denied) {
		return res
	}
	work, admitted := s.beginEnvWork("sandbox-escalation")
	if !admitted {
		return res
	}
	defer s.endEnvWork(work)

	id, seq := newEscalationID()
	ch := make(chan sandbox.EscalationDecision, 1)
	req := sandbox.NewEscalationRequest(id, denied)
	data := escalationRequestedData(req)
	data.OuterCallID = outerCallID
	data.InnerCallID = innerCallID

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return res // a session already tearing down denies rather than blocks
	}
	if s.pendingEscalations == nil {
		s.pendingEscalations = map[string]*escalationWaiter{}
	}
	s.pendingEscalations[id] = &escalationWaiter{ch: ch, data: data, seq: seq}
	s.syncIdleBlockedLocked()
	s.mu.Unlock()

	// Remove the waiter on every exit path (resolve, interrupt, close). Idempotent
	// with ResolveSandboxEscalation's delete and cancelAllEscalations's clear.
	//
	// The resolved broadcast (wire-honesty spec Part B) fires from this SAME
	// defer — the convergence point every exit path funnels through — rather
	// than from each clearing site individually. That is deliberate: a close
	// begins by cancelling the turn ctx (session_lifecycle.go) before it calls
	// cancelAllEscalations, so the goroutine's own ctx.Done() arm below often
	// wins the race and clears the waiter first, leaving a close-site emit an
	// empty-map no-op. Emitting here instead fires exactly once per escalation
	// no matter which arm of the select unblocked it.
	defer func() {
		s.mu.Lock()
		delete(s.pendingEscalations, id)
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		s.emit(events.SandboxEscalationResolvedData{EscalationID: id})
	}()

	// Emit the card BEFORE blocking so RecordAppEvent → Broadcast pushes it to the
	// human, then the goroutine waits. The payload carries the FULL denied path for
	// informed consent (only non-sensitive, grant-curable denials reach here; a
	// sensitive path would degrade to "<denied>") — never file contents.
	s.emit(data)

	select {
	case d, decided := <-ch:
		if !decided {
			// cancelAllEscalations closed the channel: the session is closing,
			// and no human answered.
			return res
		}
		if d.Approve {
			return rerun(withInvocationGrant(ctx, escalationGrant{path: denied.Path, target: denied.GrantTarget}))
		}
		return res
	case <-ctx.Done():
		return res
	}
}

// ResolveSandboxEscalation delivers a human decision to the blocked tool-exec
// goroutine for id. It is the ONLY resolver — the daemon's UI resolve handler calls
// it, never the model. Resolving an unknown or already-resolved id is a clean error
// (no panic, no block), so a double-click or a stale card cannot double-approve.
func (s *Session) ResolveSandboxEscalation(id string, approve bool) error {
	return s.ResolveSandboxEscalationAs(id, approve, schema.SessionActor{Kind: "human"})
}

// ResolveSandboxEscalationAs delivers a sandbox decision attributed to actor.
func (s *Session) ResolveSandboxEscalationAs(id string, approve bool, actor schema.SessionActor) error {
	if err := validateSessionActor(actor, appwire.MethodEvenerSandboxEscalationResolve); err != nil {
		return err
	}
	s.mu.Lock()
	w, ok := s.pendingEscalations[id]
	if ok {
		delete(s.pendingEscalations, id)
		s.syncIdleBlockedLocked()
	}
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("sandbox escalation %q is not pending (unknown or already resolved)", id)
	}
	// The human's answer is history. It is recorded here, where the session
	// accepts it, rather than by the waiting call: a turn stopped at the same
	// moment can win that call's select and never read the answer. Recording
	// before the send also puts it before the re-run's result.
	s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeApprovalDecision, Actor: actor, ApprovalDecision: &schema.ApprovalDecisionNotice{
		EscalationID: id,
		Approved:     approve,
		Tool:         w.data.Tool,
		Kind:         w.data.Kind,
		DeniedPath:   w.data.DeniedPath,
	}})
	w.ch <- sandbox.EscalationDecision{Approve: approve} // buffered(1); exactly one send
	return nil
}

// hasPendingEscalations reports whether any sandbox-exemption escalation is
// currently blocked awaiting a human. The daemon surfaces it on AppWire as an
// attention flag so the owning session lights up cross-session (the hub's
// needs-you badge) — it is a HUMAN-CLIENT signal, never shown to the model.
func (s *Session) hasPendingEscalations() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pendingEscalations) > 0
}

// PendingEscalations returns the redacted card payloads of the currently-blocked
// escalations, for the thread/read snapshot so a fresh / other client surfaces the
// card on entry. HUMAN-CLIENT data only — it is never appended to history or any
// model-visible projection.
func (s *Session) PendingEscalations() []events.SandboxEscalationRequestedData {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingEscalations) == 0 {
		return nil
	}
	waiters := make([]*escalationWaiter, 0, len(s.pendingEscalations))
	for _, w := range s.pendingEscalations {
		waiters = append(waiters, w)
	}
	// Stable raise-order (not Go's random map order), so a fresh-entry client queues
	// and answers escalations in the same FIFO a client that saw them live does.
	slices.SortFunc(waiters, func(a, b *escalationWaiter) int { return cmp.Compare(a.seq, b.seq) })
	out := make([]events.SandboxEscalationRequestedData, 0, len(waiters))
	for _, w := range waiters {
		out = append(out, w.data)
	}
	return out
}

// cancelAllEscalations withdraws every pending escalation. Called from Close so a
// blocked tool-exec goroutine unblocks (returning the typed denial) rather than
// leaking. Turn-interrupt cancellation is handled by the ctx.Done() arm of the
// select; this covers teardown, where the ctx may outlive the decision to stop.
func (s *Session) cancelAllEscalations() {
	s.mu.Lock()
	pending := s.pendingEscalations
	s.pendingEscalations = nil
	s.syncIdleBlockedLocked()
	s.mu.Unlock()
	// Closing, not sending a deny: the waiter tells a human's decision from
	// the session going away by whether the channel delivered one, and only a
	// human's decision is recorded. Each waiter left the map under s.mu before
	// this, so ResolveSandboxEscalation can never send on a closed channel.
	for _, w := range pending {
		close(w.ch)
	}
}

// escalationRequestedData maps the wire-agnostic request to the event payload the
// projector reads.
func escalationRequestedData(req sandbox.EscalationRequest) events.SandboxEscalationRequestedData {
	return events.SandboxEscalationRequestedData{
		EscalationID:  req.ID,
		Mode:          req.Mode.String(),
		Tool:          req.Tool,
		Kind:          string(req.Kind),
		DeniedPath:    req.DeniedPath,
		RequestedPath: req.RequestedPath,
		Command:       req.Command,
		OutputSoFar:   req.OutputSoFar,
		PartiallyRan:  req.PartiallyRan,
	}
}

// escalationSeq guarantees id uniqueness by construction: a process-monotonic
// counter, so two ids can never collide even in the (Linux-impossible) event that
// crypto/rand degenerates. The random suffix keeps the id unguessable.
var escalationSeq atomic.Uint64

// newEscalationID mints a unique, unguessable opaque handle for one escalation and
// returns its monotonic raise sequence (used to order the snapshot stably).
func newEscalationID() (id string, seq uint64) {
	seq = escalationSeq.Add(1)
	var b [12]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("esc_%d_%s", seq, hex.EncodeToString(b[:])), seq
}
