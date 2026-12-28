package agent

import (
	"context"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// retryTracker counts the degenerate (empty / bare-text) model responses seen so
// far in one input turn. consecutiveEmpty and consecutiveBareText reset once the
// model produces tool calls; totalEmpty and totalBareText bound burst-and-recover
// spirals across the whole turn.
type retryTracker struct {
	consecutiveEmpty    int
	totalEmpty          int
	consecutiveBareText int
	totalBareText       int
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

	communicatePreviewCalls map[string]struct{}

	skillSelection *schema.SkillInputRecord
	skillBatch     *skillActivationBatch
	skillRouteErr  error

	queuedIdentity    queuedClientMutationIdentity
	carrierAnswersAsk bool

	rootAttentionIDs      []string
	rootAttentionAccepted bool
	admittedToRounds      bool
	runningTurnID         string

	round           int
	roundCap        int
	goalControlsCap bool
	maxToolRounds   int
	roundStart      time.Time
	askBefore       int
	timings         events.RoundTimings

	contentFilterRetried     bool
	documentRejectRetried    bool
	localAdmissionCompacted  bool
	providerContextRecovered bool
	imageCapRetries          int

	profile, usedProfile *provider.Profile
	sys                  string
	req                  llm.Request
	modelResp            sessionModelResponse
	attempt              ModelAttemptMetadata
	kept                 *refusedReply
	resp                 llm.Response

	lastText            string
	toolSigs            []string
	toolSigFailed       []bool
	tracker             retryTracker
	serverContinuations int
	calls               []llm.ToolCallData
	roundCtx            context.Context
	progressed          bool
}

func newTurnRun(input string, images []ImageAttachment, kind EntryKind, inputProvenance *provenance.Causal) *turnRun {
	return &turnRun{
		kind:                    kind,
		input:                   input,
		images:                  images,
		inputProvenance:         inputProvenance,
		communicatePreviewCalls: map[string]struct{}{},
	}
}

func (r *turnRun) setQueuedIdentity(identity queuedClientMutationIdentity) {
	r.queuedIdentity = identity
}

func (r *turnRun) setCarrierAnswersAsk(answers bool) {
	r.carrierAnswersAsk = answers
}

// wantsDurableSkillRoute reports whether the input's durable skill selection
// owns its route instead of slash expansion.
func (r *turnRun) wantsDurableSkillRoute(durable *durableSkillSelection) bool {
	return durable != nil && r.kind == EntryUserInput
}

// wantsSlashExpansion reports whether a user input authored by actorKind may
// invoke a plugin slash command.
func (r *turnRun) wantsSlashExpansion(actorKind string) bool {
	return r.kind == EntryUserInput && actorKind != "agent"
}

func (r *turnRun) applyDurableSkillRoute(durable *durableSkillSelection) {
	r.skillSelection = durable.Selection
	r.skillBatch = durable.Batch
	r.skillRouteErr = durable.Err
}

func (r *turnRun) applySlashCommand(result slashInputResult) {
	if !result.Handled {
		return
	}
	r.input = result.Text
	r.skillSelection = result.Selection
	r.skillBatch = result.Activations
	r.skillRouteErr = result.Err
}

func (r *turnRun) noteCommunicatePreviews(ids []string) {
	for _, callID := range ids {
		r.communicatePreviewCalls[callID] = struct{}{}
	}
}

// previewResetIDs drains the previews this input still owns, so the session can
// announce their reset when the input ends.
func (r *turnRun) previewResetIDs() []string {
	ids := make([]string, 0, len(r.communicatePreviewCalls))
	for callID := range r.communicatePreviewCalls {
		ids = append(ids, callID)
	}
	clear(r.communicatePreviewCalls)
	return ids
}

func (r *turnRun) markAdmittedToRounds() {
	r.admittedToRounds = true
}

func (r *turnRun) setRunningTurnID(id string) {
	r.runningTurnID = id
}

func (r *turnRun) markRootAttentionAccepted() {
	r.rootAttentionAccepted = true
}

func (r *turnRun) enterRoundContext(ctx context.Context) context.Context {
	roundCtx := context.WithValue(ctx, communicateEntryKindKey{}, r.kind)
	r.roundCtx = roundCtx
	return roundCtx
}

func (r *turnRun) setRoundContext(ctx context.Context) {
	r.roundCtx = ctx
}
