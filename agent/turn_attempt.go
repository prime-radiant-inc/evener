package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// beginRoundRecorder installs a fresh recorder for the round about to run. Per
// round, not per turn: a round that fails before its own model call must never
// settle on the previous round's salvage.
func (s *Session) beginRoundRecorder() {
	rec := &model.Round{}
	s.mu.Lock()
	s.currentRoundRecorder = rec
	s.mu.Unlock()
}

// roundSalvageRecorder returns the round's recorder — what the model call
// records into and what settlement reads. Never nil: the round loop installs
// one per round, and a caller outside the loop (a direct model call) gets an
// empty one installed on first use, which reads as "nothing salvaged".
func (s *Session) roundSalvageRecorder() *model.Round {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.currentRoundRecorder == nil {
		s.currentRoundRecorder = &model.Round{}
	}
	return s.currentRoundRecorder
}

func (s *Session) beginInputRound(ctx context.Context, run *turnRun) error {
	run.accepted = attemptResult{}
	// The same admission rule the drain loop applies before a turn, applied
	// before every round after the first: an input does not stop being
	// admitted once it has started. A record this input already made can
	// stop the writer mid-input -- a tool-result line that landed partially
	// is the ordinary way -- and every round behind it would make another
	// model request and another batch of tool executions whose results the
	// transcript already refuses, leaving work that exists in memory and
	// nowhere else. Round 0 is not re-checked: the drain loop's gate and
	// this input's own user-input record already stand in front of it.
	if run.rounds.Index() > 0 {
		if err := s.refuseTurnOnUnhealthyTranscript(ctx); err != nil {
			return err
		}
	}
	// A server whose first connect failed has no registered tool, so nothing
	// else in the turn would ever redial it. Retrying before the round is
	// prepared keeps a recovered server's tools out of the round that already
	// started without them and in effect from this one; the manager's own
	// backoff window makes a still-failed attempt free.
	s.retryFailedMCP(ctx)
	now := s.sclock().Now()
	askBefore := s.askPendingCount()
	// Install this round's salvage recorder before anything can fail, so a
	// round that never reaches its model call cannot settle on the previous
	// round's partial output.
	s.beginRoundRecorder()
	run.rounds.Start(now, askBefore)

	s.mu.Lock()
	s.totalRounds++
	s.mu.Unlock()

	select {
	case <-ctx.Done():
		s.emit(delivery.ErrorDataFromError(ctx.Err()))
		// Leave the processing boundary for the outer cancellation handler.
		// A cancellation between rounds has the same marker-admission and
		// pending-ask boundary as cancellation before the first round.
		return ctx.Err()
	default:
	}
	return nil
}

func (s *Session) callRoundModelWithRecovery(ctx context.Context, run *turnRun) (retryRound bool, retErr error) {
	var (
		profile, usedProfile *provider.Profile
		sys                  string
		req                  llm.Request
		prepared             preparedModelCall
		modelResp            sessionModelResponse
		attempt              ModelAttemptMetadata
		imageRetries         model.ImageCapRetries
		tPhaseStart          time.Time
		err, prepareErr      error
	)
	// A turn the disk cut short goes on from the reply it could not record.
	kept := s.takeReply()
	if kept != nil {
		profile, usedProfile, sys, req = kept.profile, kept.usedProfile, kept.systemPrompt, kept.request
		modelResp, attempt, tPhaseStart = kept.response, kept.attempt, s.sclock().Now()
	}
	// A call that waited out a usage limit (waitOutUsageLimit) makes the
	// round's request again: prepared afresh, so it runs on a model
	// switched to meanwhile and carries steering and notifications that
	// arrived meanwhile, and within the same round, so waiting spends no
	// round.
	for kept == nil {
		// Notifications that arrived since the opener's drain or the
		// previous request join this request, including a pause_turn
		// continuation, which does not advance the round. They count as
		// delivered only once a request is dispatched (below), so any exit
		// before that leaves them owed.
		if run.kind == EntryNotification {
			s.injectLaterJobNotifications(ctx)
		}
		prepared, prepareErr = s.prepareModelRequestWithError(ctx, run.rounds.Index(), &run.rounds.Timings)
		profile, sys, req = prepared.profile, prepared.systemPrompt, prepared.request
		if prepareErr != nil {
			break
		}
		// --- Phase: LLMCall ---
		tPhaseStart = s.sclock().Now()
		quotaWakes := s.quotaWakeCount()
		s.noteParentJobActivity(jobPhaseAwaitingModel)
		// Completions awaiting a request settle only once one built from
		// the transcript holding their reminders has actually been handed
		// to the provider; the client reports that moment. A provider
		// error after it still settles them (the turn fails visibly, or
		// waits and retries from the same transcript), while a Stop, an
		// admission refusal or any other failure before it leaves them
		// owed.
		var requestSent atomic.Bool
		sentCtx := llm.WithRequestSentObserver(ctx, func() { requestSent.Store(true) })
		modelResp, req, attempt, usedProfile, err = s.callModelWithFallback(sentCtx, prepared)
		if requestSent.Load() {
			s.settleJobNotificationsCarriedByRequest(ctx)
		}
		run.rounds.TrackPreviews(modelResp.CommunicatePreviewCallIDs)
		// Recover from an unsupported-image 4xx within the same tool round
		// so stripping the image and retrying does not spend MaxToolRoundsPerInput.
		if err != nil {
			// The exact request already exhausted image-only recovery. A
			// preview, document strip or compaction cannot fix that budget.
			if _, _, rejected := model.ImageByteRejection(err); rejected {
				run.rounds.Timings.LLMCall = s.since(tPhaseStart)
				return s.handleModelError(ctx, err, req, &run.recovery, true)
			}
			if imgRetry, imgCancelErr := s.recoverUnsupportedNativeImages(ctx, err, req); imgCancelErr != nil {
				s.settleInterruptedRound()
				return false, imgCancelErr
			} else if imgRetry {
				s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
				continue
			}
			// Evict the oldest tool-result image bytes (the transcript
			// keeps them) and retry within the same tool round, so the
			// provider's per-request image cap neither ends the session nor
			// spends MaxToolRoundsPerInput (#8569).
			if ids := imageRetries.Claim(err, req); len(ids) > 0 {
				s.evictToolResultImages(err, ids)
				s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
				continue
			}
			// When a request carrying an overlaid one-turn tool preview hits
			// a provider context-length or payload-size error, retry the
			// compact digest already in history within the same tool round
			// before stripping documents or spending compaction recovery.
			// Clearing pending previews guarantees req.UncachedTailMessages == 0
			// on the retry.
			if model.NeedsPreviewContextRetry(err, req) {
				s.mu.Lock()
				s.clearPendingToolPreviewsLocked()
				s.mu.Unlock()
				s.emit(delivery.BareWarningDataFromError(
					"Context length exceeded with one-turn tool preview — retrying with compact digest", err))
				s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
				continue
			}
		}
		// The wait reports the retry group that met the limit — the last
		// group the round ran, the one whose error this is — not the
		// phase's: a fallback that hits quota after the primary failed is
		// neither billed the primary's runtime nor reported under the
		// primary's name, and the post-call settlement below is not the
		// call. The wait's start announcement samples both, so a client's
		// chip renders the call's real runtime, not a wait that starts at
		// zero, under the model that actually met the limit.
		sample := s.roundSalvageRecorder().QuotaSample()
		retry, waitErr := s.waitOutUsageLimit(ctx, err, sample.Model, quotaWakes, sample.Elapsed)
		if waitErr != nil {
			err = waitErr
		}
		if !retry {
			break
		}
		s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
	}
	if prepareErr != nil {
		// A speculative document strip this attempt never dispatched cannot
		// have resolved anything; restore the payload before another
		// recovery branch runs (#4465).
		s.mu.Lock()
		s.mediaReplay.RollbackSpeculatedDocuments()
		s.mu.Unlock()
		if run.recovery.ClaimLocalAdmissionCompaction(prepareErr, s.contextMgr != nil) {
			s.emit(delivery.WarningDataFromError(
				"Local context admission failed; compacting context and retrying", prepareErr))
			s.forceCompactForModelRecovery(ctx)
			return true, nil
		}
		return false, prepareErr
	}
	run.rounds.Timings.LLMCall = s.since(tPhaseStart)

	if err == nil {
		// A speculative document strip whose retry succeeded was the fix:
		// keep those payloads out of later requests (#4465).
		s.mu.Lock()
		s.mediaReplay.CommitSpeculatedDocuments()
		s.mu.Unlock()
		if abortErr := errors.Join(s.abortResponseProcessing(ctx), sessionLifecycleFault(ctx, "abort_after_model")); abortErr != nil {
			return false, abortErr
		}
	}

	if err != nil {
		// The attempt carrying a speculative strip failed, so the strip did
		// not resolve the error: restore the payload before any recovery
		// branch below, including compaction (#4465).
		s.mu.Lock()
		s.mediaReplay.RollbackSpeculatedDocuments()
		s.mu.Unlock()
		if run.recovery.ClaimLocalAdmissionCompaction(err, s.contextMgr != nil) {
			s.emit(delivery.WarningDataFromError(
				"Local context admission failed; compacting context and retrying", err))
			s.forceCompactForModelRecovery(ctx)
			return true, nil
		}
		if model.IsLocalContextBudgetError(err) {
			return false, err
		}
		// A request-size rejection (413) on a request carrying tool-result
		// documents is bounded document recovery, not context pressure:
		// compaction preserves the newest tool results, so the oversized
		// payload would survive it and fail again (#4465).
		if ids, retry := run.recovery.ClaimDocumentRetry(model.IsDocumentPayloadSizeRejection(err), req); retry {
			s.mu.Lock()
			s.clearPendingToolPreviewsLocked()
			s.mu.Unlock()
			s.mu.Lock()
			s.mediaReplay.SpeculateDocuments(ids)
			s.mu.Unlock()
			s.emit(delivery.BareWarningDataFromError(
				"Provider rejected the request size for a tool-result document — retrying without the document payload", err))
			s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
			return true, nil
		}
		if run.recovery.ClaimProviderContextRecovery(err, s.contextMgr != nil) {
			failedProvider, failedModel := strings.TrimSpace(req.Provider), strings.TrimSpace(req.Model)
			if failedProvider == "" {
				failedProvider = profile.ID()
			}
			if failedModel == "" {
				failedModel = profile.Model()
			}
			s.emit(delivery.BareWarningDataFromError(
				"Context length exceeded: Provider context disagreement for "+failedProvider+"/"+failedModel+"; compacting context and retrying", err))
			// Drop any pending previews, including previews locally declined
			// against a measured baseline, before compaction clears
			// LastInputTokens so the compacted retry cannot re-overlay them.
			s.mu.Lock()
			s.clearPendingToolPreviewsLocked()
			s.mu.Unlock()
			s.forceCompactForModelRecovery(ctx)
			return true, nil
		}
		// Compaction preserves the newest tool results, so a context-length
		// rejection caused by a document batch survives it. After the one
		// bounded compaction, retry once with the documents stripped and
		// annotated (#4465).
		if ids, retry := run.recovery.ClaimDocumentRetry(model.IsProviderContextLengthError(err), req); retry {
			s.mu.Lock()
			s.clearPendingToolPreviewsLocked()
			s.mu.Unlock()
			s.mu.Lock()
			s.mediaReplay.SpeculateDocuments(ids)
			s.mu.Unlock()
			s.emit(delivery.BareWarningDataFromError(
				"Context length exceeded with tool-result documents — retrying without the document payload", err))
			s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
			return true, nil
		}
		retry, ferr := s.handleModelError(ctx, err, req, &run.recovery, false)
		if retry {
			s.resetCommunicatePreviews(run.rounds.CommunicatePreviews)
			return true, nil
		}
		return false, ferr
	}
	run.accepted = attemptResult{
		profile:       profile,
		usedProfile:   usedProfile,
		system:        sys,
		request:       req,
		modelResponse: modelResp,
		metadata:      attempt,
		reply:         modelResp.Response,
		kept:          kept,
	}
	return false, nil
}

// turnRun carries the state and decisions of one native input turn. Session
// admits the input, orders the drain and applies effects under its existing
// locks; turnRun methods receive explicit values and return decisions instead
// of reaching back into the session.
type turnRun struct {
	kind            EntryKind
	input           string
	images          []ImageAttachment
	inputProvenance *provenance.Causal

	skillSelection *schema.SkillInputRecord
	skillBatch     *skillstate.Batch
	skillRouteErr  error

	queuedIdentity    queuedClientMutationIdentity
	carrierAnswersAsk bool

	rootAttentionIDs      []string
	rootAttentionAccepted bool
	admittedToRounds      bool
	runningTurnID         string

	rounds turn.Rounds

	recovery model.Recovery

	accepted attemptResult
}

// attemptResult is the accepted model attempt a round owns: the profile and
// request that answered, the response and its metadata, the reply copy the
// round acts on, and any disk-refused reply it resumes from.
type attemptResult struct {
	profile, usedProfile *provider.Profile
	system               string
	request              llm.Request
	modelResponse        sessionModelResponse
	metadata             ModelAttemptMetadata
	reply                llm.Response
	kept                 *refusedReply
}

func newTurnRun(input string, images []ImageAttachment, kind EntryKind, inputProvenance *provenance.Causal) *turnRun {
	return &turnRun{
		kind:            kind,
		input:           input,
		images:          images,
		inputProvenance: inputProvenance,
	}
}
