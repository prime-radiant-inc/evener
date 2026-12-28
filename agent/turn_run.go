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

	accepted attemptResult

	lastText            string
	toolSigs            []string
	toolSigFailed       []bool
	tracker             retryTracker
	serverContinuations int
	calls               []llm.ToolCallData
	roundCtx            context.Context
	progressed          bool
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
		kind:                    kind,
		input:                   input,
		images:                  images,
		inputProvenance:         inputProvenance,
		communicatePreviewCalls: map[string]struct{}{},
	}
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
