package agent

import (
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
