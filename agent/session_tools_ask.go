package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

const (
	// The execution guard catches eligibility changes after registration.
	askUserUnavailableErr = "ask_user unavailable: no interactive user in this session; decide with your best judgment"

	// askUserAckText confirms posting. The answer arrives as separate input.
	askUserAckText = "questions posted; answers arrive in the user's reply after your turn ends"

	// askUserToolName is the question tool's name. Ask behavior is keyed on this
	// name string rather than on the registration — tool.Registry.executeCall
	// normalizes arguments by the call's name, and restore derives pending
	// questions from "ask_user" results — so the result tool must not take it
	// even where no question tool is registered (registerCommunicateTool).
	askUserToolName = "ask_user"
)

// A live parent, a restored delegate flag, or a tools-only child
// identifies a subagent. A bare resume loses the live spawn record.
// A forked root has ancestry but can still ask its own user.
func (s *Session) isSubagentSession() bool {
	return s.cfg.spawn.parentSessionID != "" || s.restoredMetaIsSubagent || s.cfg.ToolsOnlyChild
}

// interactiveRootSession takes the config by pointer so that a turn, with or
// without the session lock, reads only fields that are fixed at construction.
func interactiveRootSession(cfg *SessionConfig, subagent bool) bool {
	return !cfg.NonInteractive && cfg.spawn.parentSessionID == "" && !subagent
}

// isInteractiveRoot reports whether this session is an interactive
// human-partner root session. Unlike hasHumanPartnerToAsk, an attached
// --ask-responder does not make a one-shot headless run interactive.
func (s *Session) isInteractiveRoot() bool {
	return interactiveRootSession(&s.cfg, s.isSubagentSession())
}

// hasHumanPartnerToAsk enables ask_user for an interactive root or a
// root with an attached responder.
func (s *Session) hasHumanPartnerToAsk() bool {
	return !s.cfg.noOneToAsk() && !s.isSubagentSession()
}

// canAwaitAnswer reports whether a communicate reply may pause the session for
// a free-form human answer. Besides a human partner, the process must outlive
// the turn: a one-shot turn ends the process, so nothing would ever resume on
// the answer. Fixed for a session's lifetime, keeping the advertised tool list
// KV-cache invariant.
func (s *Session) canAwaitAnswer() bool {
	return s.hasHumanPartnerToAsk() && !s.cfg.TurnEndsProcess
}

// reportsToParent reports whether this session's communicate messages go to
// a parent agent rather than a human partner; communicate's wording follows
// it. It is isSubagentSession, the predicate behind the system prompt's
// IsSubagent branches, so the tool and the prompt cannot disagree.
func (s *Session) reportsToParent() bool {
	return s.isSubagentSession()
}

// askPendingCount counts questions across all pending calls.
func (s *Session) askPendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.questions.Questions())
}

// HasPendingAsk lets the daemon avoid marking the session as processing
// for a wake the session will refuse. An old acknowledgment can restore
// the awaiting state without any questions the session can parse.
func (s *Session) HasPendingAsk() bool {
	return s.askPendingCount() > 0
}

// SetBootGeneration installs the durably minted generation before serving input.
func (s *Session) SetBootGeneration(generation string) {
	s.mu.Lock()
	s.bootGeneration = generation
	publish := s.transcriptFrontier.publish
	s.mu.Unlock()
	if publish != nil {
		publish(generation)
	}
}

// mintBootGeneration installs the session's durable boot generation. A session
// without a state dir has no persisted history for clients to hold a
// generation against, so it serves at generation 1 without a counter file.
func (s *Session) mintBootGeneration() error {
	generation := uint64(1)
	if s.stateDir != "" {
		var err error
		generation, err = schema.NextBootGeneration(s.stateDir, s.ID(), 0)
		if err != nil {
			return err
		}
	}
	s.SetBootGeneration(appwire.BootGeneration(generation))
	return nil
}

// BootGeneration returns the installed durable serving generation.
func (s *Session) BootGeneration() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bootGeneration
}

// PendingAskSnapshot samples the excerpt and the complete pending-call set in
// one lock hold. Wire projections, not this owner, clamp the returned call list.
func (s *Session) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.Snapshot(s.id, s.bootGeneration)
}

// pendingAskTurnIDs reads the same pending set durable admission will clear.
// A restored question without recorded execution identity supplies no link.
func (s *Session) pendingAskTurnIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.AskTurnIDs()
}

// pendingAnswerTurnIDs lists every turn a user reply answers (and every turn
// replay or compaction must preserve an answering link for): the pending ask
// questions plus the turn whose communicate(next="send_and_await_answer")
// reply paused the session.
func (s *Session) pendingAnswerTurnIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.AnswerTurnIDs()
}

// clearAskPending empties the pending set. Callers: durable user-input
// admission, the interrupt branch (session_lifecycle.go, directly), and
// clearAskPendingForResolvingSteer below (a drained user-sourced steer,
// mid-round). The live call arguments clear in lockstep — the two never
// disagree about what is still pending.
func (s *Session) clearAskPending() {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The same user act that answers an ask answers a send_and_await_answer
	// pause; both markers must clear together.
	s.questions.Clear()
	s.syncIdleBlockedLocked()
}

func (s *Session) clearAskPendingResolution(resolution *schema.AskResolution) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.questions.ClearResolution(resolution)
	s.syncIdleBlockedLocked()
}

// PendingAskArguments copies the normalized arguments of live pending
// ask_user calls in call order. Parse each with ParseAskUserCallArguments.
// The responder can poll here even if the event stream drops a call.
// Rebuilding the pending set from history clears these arguments, so
// an empty slice alone doesn't mean the session has no questions.
func (s *Session) PendingAskArguments() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.Arguments()
}

// clearAskPendingForResolvingSteer clears the pending set the moment a
// drained user-sourced steer that resolves it actually lands in the
// transcript — not just at the next accepted-turn entry.
// injectDrainedSteering/injectPostToolSteering run MID-ROUND, well before
// any such entry, and the server owns the ask boundary: the wire's
// EvenerThread.AskPending (hydrate) and ThreadStatusChangedParams.AskPending
// (stamped on every status change, server/appwire_status_stamps.go's
// stampAskPendingOnStatusChange) are wire-authoritative, and the client
// trusts that flag rather than re-deriving the boundary itself
// (appwire-client/typescript/reducer.test.ts's "askPending is
// wire-authoritative"); leaving the pending set stale here would desync the
// flag this session next reports, not merely a restore-time bug. An
// interrupted steer (SteeringKindInterrupted) never reaches here — the
// interrupt branch calls clearAskPending directly before this turn is ever
// appended — so this checks steeringAnswersAsk alone.
func (s *Session) clearAskPendingForResolvingSteer(t schema.Turn) {
	if admission.SteeringAnswersAsk(t.SteeringSource, conversation.SteeringOrigin{Kind: t.SteeringKind}, "") {
		s.clearAskPendingResolution(t.AskResolution)
	}
}

// steeringCarrierClaimAnswersAsk reports whether the steer a steering-carrier
// identity is about to carry (queuedClientMutationIdentity.SteeringCarrier)
// answers a pending ask per steeringAnswersAsk. processOneInput's entry
// clear runs before acceptSteeringCarrierInput ever drains the steer — before
// its turn even knows the steer's kind — so this reads the provenance from
// the durable client-mutation journal (conversation.SteeringOriginFromJournal) instead of
// a live steeringMessage. That provenance also tells the user's steer from
// another session's message. A non-carrier identity, or one with
// nothing to look up, answers by definition, preserving the entry clear's
// ordinary unconditional behavior for a genuine user reply. A carrier
// identity whose journal record is MISSING entirely (as opposed to present
// but kindless) fails CLOSED — does not answer — rather than defaulting to
// "answers": an unknown id is exactly the case where a lost or
// not-yet-visible record (rather than an ordinary steer that simply never
// recorded a kind) could silently resolve a still-unanswered human note.
func (s *Session) steeringCarrierClaimAnswersAsk(identity queuedClientMutationIdentity) bool {
	if !identity.SteeringCarrier || identity.ClientMutationID == "" || s.clientMutations == nil {
		return true
	}
	journal := s.clientMutations.Committed().Journal
	if _, ok := journal[identity.ClientMutationID]; !ok {
		return false
	}
	origin := conversation.SteeringOriginFromJournal(journal, identity.ClientMutationID)
	return admission.SteeringAnswersAsk(origin.Source(), origin, "")
}

// ParseAskUserCallArguments parses one ask_user call's arguments, as the
// session records them for PendingAskArguments (already normalized; parsing
// them again is a no-op), into its full questions, including each
// option's description text. It accepts both the batch ("questions") and
// shorthand ("question"+"options") forms via askargs.NormalizeAskUserArgs, the same
// normalization the live tool call goes through, and applies
// the same semantic checks (unique labels, at most one
// recommended option). It exists for an external ask-responder: neither
// PendingQuestion (bounded to the wire's shape, one question, labels only)
// nor the session's own askPending (labels only, spec §5.1) carries enough
// for a responder to answer well.
func ParseAskUserCallArguments(argsJSON []byte) ([]schema.AskUserQuestion, error) {
	return admission.ParseAskUserCallArguments(argsJSON)
}

// registerAskTool runs only when the root can receive answers.
// Check again at execution in case the configuration has changed.
func registerAskTool(reg *tool.Registry, s *Session, deps *toolDeps) error {
	def := tool.DefAskUserNamed(s.resultToolName())
	if s.cfg.ToolsOnly {
		// ToolsOnly sessions omit the result tool (communicate), so strip that
		// parenthetical while keeping native LLM sessions byte-identical.
		def.Description = strings.Replace(def.Description, " (`"+s.resultToolName()+"` in the same round still delivers)", "", 1)
	}
	if err := deps.register(reg, tool.RegisteredTool{
		Definition: def,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			release, err := s.beginRetirementMutation("question")
			if err != nil {
				return nil, err
			}
			defer release()
			_ = env
			if err := deps.abort(ctx); err != nil {
				return nil, err
			}
			if !s.hasHumanPartnerToAsk() {
				return nil, errors.New(askUserUnavailableErr)
			}

			// Args have already been normalized by the registry's ExecuteCall
			// before schema validation, so we can parse directly.
			parsed, err := admission.ParseAskQuestions(args)
			if err != nil {
				return nil, err
			}
			// Cache the arguments the call actually used. A responder can
			// miss an event, and history preserves only the public questions
			// as canonical state.
			argsJSON, err := json.Marshal(args)
			if err != nil {
				return nil, fmt.Errorf("ask_user: marshal arguments: %w", err)
			}
			questions := admission.ProjectAskUserQuestions(args, parsed)

			s.mu.Lock()
			turnID := externalTurnIDFromContext(ctx)
			if turnID == "" {
				turnID = s.execution.turnID
			}
			s.questions.AppendCall(parsed, argsJSON, turnID, callIDFromContext(ctx))
			s.syncIdleBlockedLocked()
			s.mu.Unlock()

			return tool.StateResult{Output: askUserAckText, State: schema.AskUserState{Version: 1, Questions: questions}}, nil
		},
	}); err != nil {
		return err
	}
	return nil
}
