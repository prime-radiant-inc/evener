package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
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
	jobNotifs, retryJobNotifs, injectedJobNotifs := s.filterDeliverableJobNotifications(s.drainJobNotifications())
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
	s.requeueJobNotifications(retryJobNotifs)
	injectedFailures := s.markJobNotificationsDelivered(injectedJobNotifs)
	s.requeueJobNotifications(injectedFailures)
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
			s.resetJobNotificationRetry()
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
			s.requeueJobNotifications(delivery.Notifications[watchSendSettlement](jobNotifs))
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
	s.requeueJobNotifications(deliveredFailures)
	if len(deliveredFailures) == 0 {
		s.resetJobNotificationRetry()
	}
	s.countJobNotificationsDelivered(len(jobNotifs) - len(deliveredFailures))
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
	jobNotifs, retryJobNotifs, injectedJobNotifs := s.filterDeliverableJobNotifications(s.drainJobNotifications())
	jobNotifs, injectedJobNotifs = s.withoutAwaitingRequest(jobNotifs), s.withoutAwaitingRequest(injectedJobNotifs)
	s.requeueJobNotifications(retryJobNotifs)
	s.requeueJobNotifications(s.markJobNotificationsDelivered(injectedJobNotifs))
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
		s.requeueJobNotifications(delivery.Notifications[watchSendSettlement](jobNotifs))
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
	s.pendingJobNotifsMu.Lock()
	settleNow := s.jobNotifs.Carry(jobNotifs)
	s.pendingJobNotifsMu.Unlock()
	if len(settleNow) > 0 {
		s.settleDeliveredJobNotifications(ctx, settleNow)
	}
}

// withoutAwaitingRequest drops the completions whose reminder is already in
// the transcript awaiting a request, so a wake that re-queues one cannot write
// its reminder again or settle it before that request.
func (s *Session) withoutAwaitingRequest(notifs []deliverableJobNotification) []deliverableJobNotification {
	s.pendingJobNotifsMu.Lock()
	awaited := s.jobNotifs.AwaitedKeys()
	s.pendingJobNotifsMu.Unlock()
	return delivery.WithoutAwaiting(notifs, awaited)
}

// jobNotificationsAwaitingRequest returns the completions whose reminder no
// dispatched request has carried yet.
func (s *Session) jobNotificationsAwaitingRequest() []deliverableJobNotification {
	s.pendingJobNotifsMu.Lock()
	defer s.pendingJobNotifsMu.Unlock()
	return s.jobNotifs.CarriedCompletions()
}

// settleJobNotificationsCarriedByRequest settles every completion awaiting a
// request once the round loop has dispatched one: the request was built from
// the transcript that holds their reminders.
func (s *Session) settleJobNotificationsCarriedByRequest(ctx context.Context) {
	s.pendingJobNotifsMu.Lock()
	carried := s.jobNotifs.TakeCarried()
	s.pendingJobNotifsMu.Unlock()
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
	s.pendingJobNotifsMu.Lock()
	exhausted, owed := s.jobNotifs.EndTurn(admitted)
	if owed {
		s.scheduleJobNotificationRetryLocked()
	}
	s.pendingJobNotifsMu.Unlock()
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
