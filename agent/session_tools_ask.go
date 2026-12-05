package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

const (
	// askUserUnavailableErr is the exec-time guard's error (spec §7 point 4):
	// config drift and future registration refactors both land here instead of
	// a panic or a silent no-op.
	askUserUnavailableErr = "ask_user unavailable: no interactive user in this session; decide with your best judgment"

	// askUserAckText is returned on a successful ask_user call (spec §5.1).
	askUserAckText = "questions posted; answers arrive in the user's reply after your turn ends"

	// askUserToolName is the question tool's name. Ask behavior is keyed on this
	// name string rather than on the registration — tool.Registry.executeCall
	// normalizes arguments by the call's name, and restore derives pending
	// questions from "ask_user" results — so the result tool must not take it
	// even where no question tool is registered (registerCommunicateTool).
	askUserToolName = "ask_user"
)

// askQuestion is one question posted by an ask_user call, recorded in the
// session's per-turn pending set (spec §5.1) so a round-boundary check can
// tell whether the round just posted question(s), and so the session's row can
// name its first pending question (PendingQuestion, S1b). The transcript
// remains the durable, renderable record of the questions and their options
// (spec §5.1, §6); this struct carries the question and its option labels,
// never the options' details.
type askQuestion struct {
	TurnID   string
	CallID   string
	Header   string
	Question string
	// Options are the question's option labels, in the order the call
	// listed them.
	Options   []string
	Complete  *bool
	Truncated *bool
}

// isSubagentSession reports whether this session is a subagent, for the
// ask_user root-only gate (spec §7.1): a live spawn (cfg.spawn.parentSessionID,
// covering delegate spawns and job restores) OR a session restored from a
// persisted meta whose IsSubagent flag was set. The flag alone catches a bare
// `serve --resume <delegate-id>`: spawn is never persisted (json:"-"), so that
// restore path leaves cfg.spawn.parentSessionID empty. A forked root is NOT a
// subagent — fork lineage lives in meta.ParentSessionID with IsSubagent==false
// (Session.Meta already keeps the two concepts apart when writing the flag),
// a distinct concept from cfg.spawn.parentSessionID.
func (s *Session) isSubagentSession() bool {
	return s.cfg.spawn.parentSessionID != "" || s.restoredMetaIsSubagent
}

// isInteractiveRoot reports whether this session is an interactive
// human-partner root session. Unlike hasHumanPartnerToAsk, an attached
// --ask-responder does not make a one-shot headless run interactive.
func (s *Session) isInteractiveRoot() bool {
	return !s.cfg.NonInteractive && !s.isSubagentSession()
}

// hasHumanPartnerToAsk reports whether someone can answer this session: an
// interactive root. It gates ask_user.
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

// askPendingCount returns the number of questions currently pending this turn
// (spec §5.1's per-turn pending set) — a later round-boundary check uses this
// to decide whether the round just posted question(s).
func (s *Session) askPendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.askPending)
}

// HasPendingAsk reports whether the session has an unresolved ask_user
// question. Exported so a cross-module gate can mirror the entry gate's
// refusal predicate (session_lifecycle.go's processInputKindWithProvenance,
// spec §5.3) exactly: cmd/evener/serve.go must skip marking processing for
// precisely the wakes the entry gate will refuse. The raw state is not the
// predicate: legacy ask acknowledgements can restore without parsed questions.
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
	state := &appwire.PendingAskState{Version: 1, InstanceID: s.id, Revision: s.askPendingRevision, BootGeneration: s.bootGeneration, Calls: []appwire.PendingAskCall{}}
	seen := make(map[appwire.PendingAskCall]bool)
	for _, question := range s.askPending {
		ref := appwire.PendingAskCall{TurnID: question.TurnID, CallID: question.CallID}
		if ref.TurnID == "" || ref.CallID == "" {
			state.CalllessCount++
		} else if !seen[ref] {
			seen[ref] = true
			state.Calls = append(state.Calls, ref)
		}
	}
	state.CompositeTotal = len(state.Calls)
	if len(s.askPending) == 0 {
		return nil, state
	}
	first := s.askPending[0]
	question := appwire.BoundedPendingQuestion(first.Question, first.Options, len(s.askPending))
	if first.TurnID != "" && first.CallID != "" {
		question.TurnID, question.CallID = first.TurnID, first.CallID
	}
	question.Complete = appwire.ClonePointer(first.Complete)
	question.Truncated = appwire.ClonePointer(first.Truncated)
	return &question, state
}

// setAskPendingLocked REPLACES the pending-ask set — a clear (pending ==
// nil) or a restore's re-derivation — keeping askPendingCallArgs in step so
// the two can never independently drift. Every replacement also clears
// askPendingCallArgs: pending's raw call arguments are never
// reconstructible from it (parsed questions, not the calls' original
// JSON — deriveRestoredAskPending recovers only the former), so a live-only
// cache that no longer matches what is pending is worse than an absent
// one. Two call sites used to assign s.askPending directly instead of
// going through a clearer — the steering-carrier entry clear
// (session_lifecycle.go's acceptSteeringCarrierInput) and the
// restored-failure boundary (session_state.go's
// finishProcessingAtRestoredFailureBoundary) — leaving askPendingCallArgs
// stale after either ran; every replacement site now calls this instead.
// Callers hold s.mu already.
func (s *Session) setAskPendingLocked(pending []askQuestion) {
	if pending != nil || len(s.askPending) != 0 {
		s.askPendingRevision++
	}
	s.askPending = pending
	s.askPendingCallArgs = nil
	s.askPendingCallIDs = nil
}

// appendAskPendingLocked is the live ask_user Exec's own mutation: it
// appends this call's parsed questions to askPending and this call's own
// (already normalized) arguments to askPendingCallArgs — one entry per
// call, not per question, so the two slices generally differ in length.
// Callers hold s.mu already.
func (s *Session) appendAskPendingLocked(parsed []askQuestion, argsJSON []byte, callID string) {
	full, err := ParseAskUserCallArguments(argsJSON)
	for i := range parsed {
		parsed[i].TurnID = s.execution.turnID
		parsed[i].CallID = callID
		if err == nil && i < len(full) {
			q := full[i]
			bounded := appwire.BoundedPendingQuestion(q.Question, parsed[i].Options, len(parsed))
			truncated := bounded.Question != appwire.Excerpt(q.Question, utf8.RuneCountInString(q.Question)+1) || len(bounded.Options) != len(q.Options)
			complete := len(full) == 1 && !q.MultiSelect && q.Why == "" && q.IfUnanswered == ""
			for j, option := range q.Options {
				if j < len(bounded.Options) && bounded.Options[j] != appwire.Excerpt(option.Label, utf8.RuneCountInString(option.Label)+1) {
					truncated = true
				}
				complete = complete && option.Description == "" && !option.Recommended
			}
			complete = complete && !truncated
			parsed[i].Complete, parsed[i].Truncated = &complete, &truncated
		}
	}
	s.askPending = append(s.askPending, parsed...)
	s.askPendingCallArgs = append(s.askPendingCallArgs, argsJSON)
	s.askPendingCallIDs = append(s.askPendingCallIDs, appwire.PendingAskCall{TurnID: s.execution.turnID, CallID: callID})
	s.askPendingRevision++
}

// pendingAskTurnIDs reads the same pending set durable admission will clear.
// A restored question without recorded execution identity supplies no link.
func (s *Session) pendingAskTurnIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingAskTurnIDsLocked()
}

// pendingAskTurnIDsLocked is pendingAskTurnIDs under the caller's mu.
func (s *Session) pendingAskTurnIDsLocked() []string {
	var ids []string
	for _, question := range s.askPending {
		ids = appendAnswerTurnIDs(ids, question.TurnID)
	}
	return ids
}

// pendingAnswerTurnIDs lists every turn a user reply answers (and every turn
// replay or compaction must preserve an answering link for): the pending ask
// questions plus the turn whose communicate(next="send_and_await_answer")
// reply paused the session.
func (s *Session) pendingAnswerTurnIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := s.pendingAskTurnIDsLocked()
	return appendAnswerTurnIDs(ids, s.awaitingAnswerTurnID)
}

// awaitingAnswerTurnIDValue samples the paused turn identity under mu, for
// link builders that cannot hold the lock across their own work.
func (s *Session) awaitingAnswerTurnIDValue() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.awaitingAnswerTurnID
}

// awaitingAnswerOnlyTurnID returns the paused send_and_await_answer turn
// identity when no ask_user question is pending. Notification wakes can resolve
// a free-form awaited-answer pause, never a pending ask_user round.
func (s *Session) awaitingAnswerOnlyTurnID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.awaitingAnswer || len(s.askPending) > 0 {
		return ""
	}
	return s.awaitingAnswerTurnID
}

func appendAnswerTurnIDs(ids []string, more ...string) []string {
	for _, id := range more {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// clearAskPending empties the pending set. Callers: durable user-input
// admission, the interrupt branch (session_lifecycle.go, directly), and
// clearAskPendingForResolvingSteer below (a drained user-sourced steer,
// mid-round). askPendingCallArgs is cleared in lockstep — the two never
// disagree about what is still pending.
func (s *Session) clearAskPending() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setAskPendingLocked(nil)
	// The same user act that answers an ask answers a send_and_await_answer
	// pause; both markers must clear together.
	s.clearAwaitingAnswerLocked()
}

func (s *Session) clearAskPendingResolution(resolution *schema.AskResolution) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearAskPendingResolutionLocked(resolution)
}

// A nil resolution is deliberately unfenced. A nonnil empty resolution never
// falls back to whole-set clearing, even if an invalid record supplied it.
func (s *Session) clearAskPendingResolutionLocked(resolution *schema.AskResolution) {
	// Any reply that resolves a pause clears the answer pause too: a fenced
	// reply resolving newly appended asks must not leave awaitingAnswer set.
	s.clearAwaitingAnswerLocked()
	if resolution == nil {
		s.setAskPendingLocked(nil)
		return
	}
	legacy := resolution.LegacyCount
	named := make(map[appwire.PendingAskCall]bool, len(resolution.Calls))
	for _, call := range resolution.Calls {
		named[call] = true
	}
	remaining := make([]askQuestion, 0, len(s.askPending))
	for _, question := range s.askPending {
		call := appwire.PendingAskCall{TurnID: question.TurnID, CallID: question.CallID}
		if call.TurnID == "" || call.CallID == "" {
			if legacy > 0 {
				legacy--
				continue
			}
		} else if named[call] {
			continue
		}
		remaining = append(remaining, question)
	}
	if len(remaining) == len(s.askPending) {
		return
	}
	s.askPending = remaining
	s.askPendingRevision++
	stillPending := make(map[appwire.PendingAskCall]bool, len(remaining))
	for _, question := range remaining {
		stillPending[appwire.PendingAskCall{TurnID: question.TurnID, CallID: question.CallID}] = true
	}
	var args [][]byte
	var ids []appwire.PendingAskCall
	for i, call := range s.askPendingCallIDs {
		if stillPending[call] {
			ids = append(ids, call)
			args = append(args, s.askPendingCallArgs[i])
		}
	}
	s.askPendingCallIDs, s.askPendingCallArgs = ids, args
}

// PendingAskArguments returns each pending ask_user call's own arguments —
// already normalized, one entry per call, in call order — for an external
// ask-responder that needs the full question detail (options and their
// description text) a live call carried. Session.Events() drops on a full buffer
// (session_events.go); this reads durable session state instead, so a
// caller for whom missing a call would leave state permanently wrong (a
// real pending question it never answers) cannot miss one. Each entry
// parses with ParseAskUserCallArguments. Empty while nothing is pending.
func (s *Session) PendingAskArguments() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]byte, len(s.askPendingCallArgs))
	for i, args := range s.askPendingCallArgs {
		out[i] = append([]byte(nil), args...)
	}
	return out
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
// wire-authoritative"); leaving s.askPending stale here would desync the
// flag this session next reports, not merely a restore-time bug. An
// interrupted steer (SteeringKindInterrupted) never reaches here — the
// interrupt branch calls clearAskPending directly before this turn is ever
// appended — so this checks steeringAnswersAsk alone.
func (s *Session) clearAskPendingForResolvingSteer(t schema.Turn) {
	if steeringAnswersAsk(t.SteeringSource, steeringOrigin{kind: t.SteeringKind}, "") {
		s.clearAskPendingResolution(t.AskResolution)
	}
}

// steeringCarrierClaimAnswersAsk reports whether the steer a steering-carrier
// identity is about to carry (queuedClientMutationIdentity.SteeringCarrier)
// answers a pending ask per steeringAnswersAsk. processOneInput's entry
// clear runs before acceptSteeringCarrierInput ever drains the steer — before
// its turn even knows the steer's kind — so this reads the provenance from
// the durable client-mutation journal (steeringOriginFromJournal) instead of
// a live steeringMessage. Every steer a carrier exists for is user-sourced
// (acceptSteeringCarrierInput's own doc: "already-accepted user steering"),
// so only the provenance can vary. A non-carrier identity, or one with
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
	journal := s.clientMutations.snapshot().Journal
	if _, ok := journal[identity.ClientMutationID]; !ok {
		return false
	}
	origin := steeringOriginFromJournal(journal, identity.ClientMutationID)
	return steeringAnswersAsk(events.SteeringSourceUser, origin, "")
}

// steeringAnswersAsk reports whether steering carrying this source and
// provenance answers a pending ask_user question the way a plain user reply
// would. SteeringSourceUser marks steering as user-sourced in general, but a
// human-note update is also user-sourced without addressing the question —
// saving a note while a question is pending must not clear it (RoboRev
// #1806 member-0 Medium) — so origin.isHumanNoteSteer excludes it.
// textEvidence is the turn's text where the caller has it (turnResolvesAskBoundary's
// restore scan) and "" where it does not (a journal-only lookup): exactly
// where isHumanNoteSteer's last-resort write-path-shape check has nothing to
// read anyway, since a journal record that reached this far already decided
// by kind or method. One predicate for the live mid-round clear
// (clearAskPendingForResolvingSteer), the carrier-claim check
// (steeringCarrierClaimAnswersAsk), and the restore boundary scan
// (turnResolvesAskBoundary) so the three cannot independently drift on which
// kinds count as an answer.
func steeringAnswersAsk(source string, origin steeringOrigin, textEvidence string) bool {
	return source == events.SteeringSourceUser && !origin.isHumanNoteSteer(textEvidence)
}

// steeringOriginBoundary clamps divergenceTurn (expressed exactly as
// escapeHistoryWithSessionProvenance defines it, session_init.go) to a valid
// inherited-turn count for a history of historyLen turns: turns before the
// bound came from a parent session whose journal this session does not
// hold, and a child mutation may reuse a parent's client mutation id, so
// provenance lookups for them must use nil origins; turns from the bound
// onward are this session's own and may consult its journal. Shared by
// escapeHistoryWithSessionProvenance and turnResolvesAskBoundary's callers
// (deriveRestoredState/deriveRestoredAskPending) so a second copy of the
// clamp can't drift from it (RoboRev #1806 round-5 Medium: the ask-boundary
// scan used to apply the whole journal to the whole history, letting a
// reused id misclassify an inherited turn).
func steeringOriginBoundary(divergenceTurn, historyLen int) int {
	inherited := divergenceTurn - 1
	if inherited <= 0 {
		return 0
	}
	if inherited >= historyLen {
		return historyLen
	}
	return inherited
}

// minimalExampleQuestionsArray returns a minimal valid example for error messages.
// It delegates to tool.MinimalExampleQuestionsArray so definitions never diverge.
func minimalExampleQuestionsArray() string {
	return tool.MinimalExampleQuestionsArray()
}

// parseAskQuestions extracts the askQuestions from an ask_user call's parsed
// arguments. Schema-level shape (question/option counts, required fields) is
// already enforced by the registry's JSON-Schema
// validation before the live Exec below ever runs (spec §5.1) — this checks
// only the two semantic rules the schema cannot express: option labels
// unique within a question, and at most one recommended option per
// question. Both are all-or-nothing per call: on either violation nothing
// from that call is returned.
//
// Shared verbatim by the live Exec path below and by restore's pending-set
// rebuild (deriveRestoredAskPending / questionsFromAskCalls, ask-attention-
// tiering spec §2) so the two paths can never drift apart. The two callers
// treat a returned error differently — Exec aborts the whole tool call, so
// nothing is posted; restore treats it as "unparseable arguments" and skips
// just that one call, never failing the restore.
func parseAskQuestions(args map[string]any) ([]askQuestion, error) {
	raw, _ := args["questions"].([]any)
	parsed := make([]askQuestion, 0, len(raw))
	for _, r := range raw {
		qm, _ := r.(map[string]any)
		labelsSeen := map[string]bool{}
		recommendedCount := 0
		opts, _ := qm["options"].([]any)
		labels := make([]string, 0, len(opts))
		for _, o := range opts {
			om, _ := o.(map[string]any)
			label := fmt.Sprint(om["label"])
			if labelsSeen[label] {
				errorMsg := "ask_user: option labels must be unique within a question. Minimal example:\n" + minimalExampleQuestionsArray()
				return nil, errors.New(errorMsg)
			}
			labelsSeen[label] = true
			labels = append(labels, label)
			if rec, _ := om["recommended"].(bool); rec {
				recommendedCount++
			}
		}
		if recommendedCount > 1 {
			errorMsg := "ask_user: at most one option may be recommended. Minimal example:\n" + minimalExampleQuestionsArray()
			return nil, errors.New(errorMsg)
		}
		header, _ := qm["header"].(string)
		parsed = append(parsed, askQuestion{
			Header:   header,
			Question: fmt.Sprint(qm["question"]),
			Options:  labels,
		})
	}
	return parsed, nil
}

// ParseAskUserCallArguments parses one ask_user call's arguments, as the
// session records them for PendingAskArguments (already normalized; parsing
// them again is a no-op), into its full questions, including each
// option's description text. It accepts both the batch ("questions") and
// shorthand ("question"+"options") forms via tool.NormalizeAskUserArgs, the same
// normalization the live tool call goes through, and applies
// parseAskQuestions' same semantic checks (unique labels, at most one
// recommended option). It exists for an external ask-responder: neither
// PendingQuestion (bounded to the wire's shape, one question, labels only)
// nor the session's own askPending (labels only, spec §5.1) carries enough
// for a responder to answer well.
func ParseAskUserCallArguments(argsJSON []byte) ([]schema.AskUserQuestion, error) {
	var args map[string]any
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return nil, fmt.Errorf("ask_user arguments: %w", err)
	}
	normalized, err := tool.NormalizeAskUserArgs(args)
	if err != nil {
		return nil, err
	}
	parsed, err := parseAskQuestions(normalized)
	if err != nil {
		return nil, err
	}
	return projectAskUserQuestions(normalized, parsed), nil
}

func projectAskUserQuestions(normalized map[string]any, parsed []askQuestion) []schema.AskUserQuestion {
	// parseAskQuestions checked semantics and carries header, question, and
	// labels; the optional fields (description, recommended, multi_select, why,
	// if_unanswered) are read from the same normalized call.
	raw, _ := normalized["questions"].([]any)
	out := make([]schema.AskUserQuestion, 0, len(parsed))
	for i, q := range parsed {
		var qm map[string]any
		if i < len(raw) {
			qm, _ = raw[i].(map[string]any)
		}
		rawOpts, _ := qm["options"].([]any)
		options := make([]schema.AskUserOption, 0, len(q.Options))
		for j, label := range q.Options {
			var om map[string]any
			if j < len(rawOpts) {
				om, _ = rawOpts[j].(map[string]any)
			}
			// Options recorded before the 2026-12-04 rename carry the old `detail`
			// key; the canonical `description` wins whenever it is a string.
			description, hasDescription := om["description"].(string)
			if !hasDescription {
				description, _ = om["detail"].(string)
			}
			recommended, _ := om["recommended"].(bool)
			options = append(options, schema.AskUserOption{Label: label, Description: description, Recommended: recommended})
		}
		multiSelect, _ := qm["multi_select"].(bool)
		why, _ := qm["why"].(string)
		ifUnanswered, _ := qm["if_unanswered"].(string)
		out = append(out, schema.AskUserQuestion{
			Header:       q.Header,
			Question:     q.Question,
			MultiSelect:  multiSelect,
			Why:          why,
			IfUnanswered: ifUnanswered,
			Options:      options,
		})
	}
	return out
}

// registerAskTool registers ask_user. registerCoreTools calls this only when
// the session is interactive and root (spec §7 point 1); the exec-time guard
// below is defense in depth for config drift (spec §7 point 4).
func registerAskTool(reg *tool.Registry, s *Session, deps *toolDeps) {
	_ = reg.Register(tool.RegisteredTool{
		Definition: tool.DefAskUserNamed(s.resultToolName()),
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
			parsed, err := parseAskQuestions(args)
			if err != nil {
				return nil, err
			}
			// Recorded here, in the tool itself, rather than read back off the
			// event stream: this is the one place this call's own arguments are
			// in hand, and it is durable session state an external
			// ask-responder can poll (PendingAskArguments) with no risk of the
			// best-effort event channel dropping the call it needs.
			argsJSON, err := json.Marshal(args)
			if err != nil {
				return nil, fmt.Errorf("ask_user: marshal arguments: %w", err)
			}
			questions := projectAskUserQuestions(args, parsed)

			s.mu.Lock()
			s.appendAskPendingLocked(parsed, argsJSON, callIDFromContext(ctx))
			s.mu.Unlock()

			return tool.StateResult{Output: askUserAckText, State: schema.AskUserState{Version: 1, Questions: questions}}, nil
		},
	})
}

// turnResolvesAskBoundary reports whether turn is one of the three shapes
// that end a pending-ask round the same way a plain reply does (spec §6).
// The restored-ask scan walks backward over
// the SAME history and must agree on exactly this boundary — factored here
// once so the two can never independently narrow it and drift apart.
//
// origins is the client-mutation journal's steering provenance by mutation
// id (clientMutationStore.steeringOrigins(), nil when there is nothing to
// look up): a steering turn persisted before SteeringKind was stamped keeps
// none of its own, and only the record of the mutation that wrote it can
// still say whether it was a notes update or an ordinary steer
// (steeringOriginForTurn). Without this, a kindless legacy human-note turn
// reads as an ordinary answering steer and wrongly resolves the boundary.
//
//   - TurnUserInput: the user spoke — resolves.
//   - TurnSteering carrying the admitted interrupt marker
//     (SteeringKindInterrupted), or a steer whose
//     provenance (steeringOriginForTurn(turn, origins)) steeringAnswersAsk
//     reports as answering the user: the runtime already cleared askPending
//     on this turn's behalf before it ever ran (session_lifecycle.go: the
//     interrupt branch calls clearAskPending directly; a resolving user
//     steer clears askPending via clearAskPendingForResolvingSteer) —
//     resolves. A human-note update (events.SteeringKindHumanNote, by its
//     own kind or by its journal record's provenance, or — for a kindless,
//     provenance-less inherited fork prefix — by the write-path text shape
//     isHumanNoteSteer falls back to) is user-sourced but does not answer
//     the question, so steeringAnswersAsk excludes it: does not resolve.
//     The interrupted salvage explanation (SteeringKindInterruptedSalvage) is
//     a daemon-authored explanation rather than an admitted boundary, like
//     any other non-resolving TurnSteering. Any other TurnSteering (a
//     reminder) carries neither marker: does not resolve, the scan continues
//     past it — a trailing steering turn must not resolve a pending ask by
//     looking like the user moved last (spec §6).
//   - TurnFailure tagged SteeringCarrier (schema.TurnFailureInfo.
//     SteeringCarrier's own doc comment): the turn's mere acceptance cleared
//     askPending before it recorded nothing else — either its steer failed
//     to append, or a carrier-claim's own steer failed its selection prepare
//     — resolves. Every OTHER TurnFailure (a retry-budget exhaustion, a
//     non-carrier (inline) failed steering-selection prepare, a provider
//     error) does not resolve: the round it happened to may have posted real
//     content — an ask_user call among it — before failing, and that
//     content's own turn is still ahead in the scan to decide the outcome.
//
// Every other turn kind does not resolve here either; the caller's own
// switch handles TurnAssistant/TurnToolResults, where the two functions
// genuinely differ on what a resolved boundary settles TO (SessionAwaiting
// vs a typed ask_user pending set) — that part is not shared.
func turnResolvesAskBoundary(turn schema.Turn, origins map[string]steeringOrigin) bool {
	switch turn.Kind {
	case schema.TurnUserInput:
		// Only the person answering resolves the boundary. An agent-authored
		// TurnUserInput is a delegate's first assignment or a fork's carried
		// input, and an input from an agent session is not a reply the ask was
		// waiting for (isAgentAuthoredInput, the same predicate replay escapes
		// by, so an inherited unknown-authorship reply keeps settling the ask
		// exactly as replay keeps it verbatim).
		return !isAgentAuthoredInput(turn)
	case schema.TurnSteering:
		if turn.SteeringKind == events.SteeringKindInterrupted {
			return true
		}
		origin := steeringOriginForTurn(turn, origins)
		return steeringAnswersAsk(turn.SteeringSource, origin, turn.Message.Text())
	case schema.TurnFailure:
		return turn.Error != nil && turn.Error.SteeringCarrier
	default:
		return false
	}
}

// roundEntryResolvesAskBoundary reports whether the turn that OPENED the
// round containing history[idx] itself resolves the ask boundary
// (turnResolvesAskBoundary). A round is exactly one entry turn — TurnUserInput,
// or a drained TurnSteering (session_tool_round.go) — followed by a chain of
// TurnAssistant/TurnToolResults pairs; this walks backward from idx past that
// chain to find it. deriveRestoredAskPending's own "generic completion is
// decisive" branches (a TurnAssistant final with no tool calls, or a
// TurnToolResults with no ask_user result) assume the round's entry already
// cleared askPending live — true for a genuine user reply, but NOT for a
// non-resolving carrier (a human-note update): its entry clear is skipped
// (steeringCarrierClaimAnswersAsk, session_lifecycle.go), so a generic
// completion inside that round must not resolve the boundary either, or
// restore would lose an ask the live session never resolved (RoboRev #1806's
// round-6 Medium). boundaryStart/origins are deriveRestoredAskPending's own
// steeringOriginBoundary scoping, applied identically here so the entry
// turn's provenance lookup can't diverge from the rest of the scan. Finding
// no entry turn (history begins mid-round, e.g. a compaction boundary) keeps
// the previous behavior: decisive.
//
// Only TurnUserInput, TurnSteering and a resolving SteeringCarrier TurnFailure
// are entry-capable kinds (turnResolvesAskBoundary's own switch is the only
// thing that can call any of them decisive; every other kind is transparent).
// In particular, a non-carrier TurnFailure is bookkeeping just like
// TurnCheckpoint, TurnSummary, TurnModelSwitch, TurnHookCompleted,
// TurnEnvironment, TurnNotesContext, TurnMemoryContext,
// TurnAttentionResolution, or TurnSystem:
// the outer scan also passes through it while looking for the round's real
// entry.
// Stopping at the first non-Assistant/ToolResults turn, as this used to,
// misreads a bookkeeping turn interleaved before the real entry as the entry
// itself.
func roundEntryResolvesAskBoundary(history []schema.Turn, idx, boundaryStart int, origins map[string]steeringOrigin) bool {
	for j := idx - 1; j >= 0; j-- {
		switch history[j].Kind {
		case schema.TurnUserInput, schema.TurnSteering:
			turnOrigins := origins
			if j < boundaryStart {
				turnOrigins = nil
			}
			return history[j].AskResolution == nil && turnResolvesAskBoundary(history[j], turnOrigins)
		case schema.TurnFailure:
			if history[j].Error == nil || !history[j].Error.SteeringCarrier {
				continue
			}
			return history[j].AskResolution == nil
		default:
			continue
		}
	}
	return true
}

// deriveRestoredState rebuilds the pending questions and their resting state.
// An acknowledged historical ask whose arguments fail to parse still owns the
// awaiting projection; callers warn and leave the pending-ask holds inactive.
func deriveRestoredState(history []schema.Turn, divergenceTurn int, origins map[string]steeringOrigin) (SessionState, []askQuestion, bool) {
	pending, isAskRound := deriveRestoredAskPending(history, divergenceTurn, origins)
	if isAskRound {
		return SessionAwaiting, pending, true
	}
	return SessionIdle, nil, false
}

type acceptedCommunicateKey struct {
	turnID, callID string
}

// acceptedCommunicateCallSet indexes every Stop-gated communicate call whose
// execution's TurnCompletion confirmed it as the accepted final reply.
type acceptedCommunicateCallSet map[acceptedCommunicateKey]bool

func collectAcceptedCommunicateCalls(entries []transcript.Entry) acceptedCommunicateCallSet {
	var accepted acceptedCommunicateCallSet
	for _, entry := range entries {
		if entry.Turn.Kind != schema.TurnCompletion || entry.Turn.Completion == nil {
			continue
		}
		c := entry.Turn.Completion
		if c.Status != schema.TurnCompleted || c.AcceptedCommunicateCallID == "" {
			continue
		}
		if accepted == nil {
			accepted = make(acceptedCommunicateCallSet)
		}
		accepted[acceptedCommunicateKey{turnID: entry.Turn.TurnID, callID: c.AcceptedCommunicateCallID}] = true
	}
	return accepted
}

func (s acceptedCommunicateCallSet) confirmed(turnID, callID string) bool {
	if len(s) == 0 || callID == "" {
		return false
	}
	return s[acceptedCommunicateKey{turnID: turnID, callID: callID}]
}

// deriveRestoredAwaitingAnswer rebuilds the awaiting-answer pause — and the
// turn whose reply it answers — from the durable transcript entries (or from
// history when no transcript entries exist), so a restored session publishes
// the same Needs-you state the live one did even after compaction folds older
// quiet wakes and the original paused turn out of model context.
//
// It walks backward to the newest decisive original entry (skipping compaction
// replay copies where OriginalOrdinal != nil):
//
//   - A user reply, a resolving steer, or a resolving steering-carrier failure
//     clears the pause (turnResolvesAskBoundary).
//   - A recorded goal continuation steering turn supersedes an older pause.
//   - An accepted final reply (TurnAssistant with AcceptedReply) clears it.
//   - A completed communicate tool result decides it: the persisted
//     CommunicateToolState says whether the call ended the turn and awaited a
//     free-form answer. A Stop-gated draft (BoundaryPending) clears the pause
//     only when its execution's TurnCompletion confirmed that call ID, matching
//     the live boundary (a blocked draft followed by a quiet yield preserves
//     the wait). Its turn identity is the paused turn a later reply links back
//     to.
//   - Everything else — including compaction markers (TurnSummary /
//     TurnCheckpoint), quiet yields, and recorded turn failures — is
//     bookkeeping, so the scan keeps going to the pause it rested on.
func deriveRestoredAwaitingAnswer(entries []transcript.Entry, history []schema.Turn, resultToolName string, fullDivergence, historyDivergence int, origins map[string]steeringOrigin) (bool, string) {
	if len(entries) > 0 {
		acceptedCalls := collectAcceptedCommunicateCalls(entries)
		boundaryStart := steeringOriginBoundary(fullDivergence, len(entries))
		for i := range slices.Backward(entries) {
			turn := entries[i].Turn
			if turn.OriginalOrdinal != nil {
				continue
			}
			turnOrigins := origins
			if i < boundaryStart {
				turnOrigins = nil
			}
			decided, awaiting := classifyRestoredAwaitingTurn(turn, resultToolName, turnOrigins, acceptedCalls, false)
			if decided {
				if awaiting {
					return true, restoredAwaitingTurnIDFromEntries(entries, i, turn.TurnID)
				}
				return false, ""
			}
		}
		return false, ""
	}
	boundaryStart := steeringOriginBoundary(historyDivergence, len(history))
	for i := range slices.Backward(history) {
		turn := history[i]
		turnOrigins := origins
		if i < boundaryStart {
			turnOrigins = nil
		}
		decided, awaiting := classifyRestoredAwaitingTurn(turn, resultToolName, turnOrigins, nil, true)
		if decided {
			if awaiting {
				return true, restoredAwaitingTurnID(history, i, turn.TurnID)
			}
			return false, ""
		}
	}
	return false, ""
}

func classifyRestoredAwaitingTurn(turn schema.Turn, resultToolName string, turnOrigins map[string]steeringOrigin, acceptedCalls acceptedCommunicateCallSet, allowRawCommunicate bool) (decided, awaiting bool) {
	if turnResolvesAskBoundary(turn, turnOrigins) {
		return true, false
	}
	switch turn.Kind {
	case schema.TurnSteering:
		if turn.GoalContinuation != nil {
			return true, false
		}
	case schema.TurnAssistant:
		if turn.AcceptedReply {
			return true, false
		}
	case schema.TurnCommunicate:
		if !allowRawCommunicate || turn.Communicate == nil || !turn.Communicate.EndTurn {
			return false, false
		}
		return true, turn.Communicate.AwaitAnswer
	case schema.TurnToolResults:
		for _, part := range turn.Message.Content {
			if part.Kind != llm.ContentToolResult || part.ToolResult == nil || part.ToolResult.IsError {
				continue
			}
			if !apptranscript.IsCommunicateTool(part.ToolResult.Name, resultToolName) {
				continue
			}
			state, ok := schema.DecodeCommunicateToolState(part.ToolResult.ToolState)
			if !ok || state.Accepted == nil || !*state.Accepted || state.EndTurn == nil || !*state.EndTurn || state.IsQuiet() {
				continue
			}
			if state.IsAwaitAnswer() {
				return true, true
			}
			if state.BoundaryPending && !acceptedCalls.confirmed(turn.TurnID, part.ToolResult.ToolCallID) {
				continue
			}
			return true, false
		}
	}
	return false, false
}

// restoredAwaitingTurnIDFromEntries returns the pause's turn identity from the
// full transcript entries, falling back to the nearest preceding original
// assistant turn when a legacy entry recorded none.
func restoredAwaitingTurnIDFromEntries(entries []transcript.Entry, i int, turnID string) string {
	if turnID != "" {
		return turnID
	}
	for j := i - 1; j >= 0; j-- {
		t := entries[j].Turn
		if t.OriginalOrdinal == nil && t.Kind == schema.TurnAssistant && t.TurnID != "" {
			return t.TurnID
		}
	}
	return ""
}

// restoredAwaitingTurnID returns the pause's turn identity, falling back to the
// nearest preceding assistant turn when a legacy entry recorded none.
func restoredAwaitingTurnID(history []schema.Turn, i int, turnID string) string {
	if turnID != "" {
		return turnID
	}
	for j := i - 1; j >= 0; j-- {
		if history[j].Kind == schema.TurnAssistant && history[j].TurnID != "" {
			return history[j].TurnID
		}
	}
	return ""
}

// deriveRestoredAskPending rebuilds the pending-ask SET from a restored
// history's tail (ask-attention-tiering spec §2). Every hold keyed on
// askPending itself — the entry gate (session_lifecycle.go:453), the goal
// engine's arm-don't-kick paths (session_goal.go:61,:246), and Compact's
// guard (session_compaction.go:30) — reads len(s.askPending), which stays
// empty unless this also runs.
//
// This shares turnResolvesAskBoundary's decisive boundary with
// deriveRestoredState above — the two functions cannot disagree about which
// turn is decisive because they call the same code to decide it — and does
// more once it reaches one:
//
//   - A resolving boundary (turnResolvesAskBoundary's TurnUserInput/
//     TurnSteering/TurnFailure cases): idle, not an ask round — returns
//     (nil, false); the pending set must stay empty (spec §2's first edge
//     case).
//   - A TurnAssistant final with no tool calls, or a TurnToolResults
//     carrying a completed (non-error) result but none of them named
//     "ask_user" (e.g. a communicate ack): a GENERIC completion. Decisive —
//     returns (nil, false) — ONLY when the round it ends was itself opened by
//     a turn that resolves the boundary (roundEntryResolvesAskBoundary): a
//     genuine user reply always clears askPending on entry, so anything the
//     round then completes with is safe to treat as the end of the story.
//     A round opened by a non-resolving carrier (a human-note update) never
//     cleared askPending on entry, so its own generic completion must not
//     either — not decisive, keep scanning past it for the real boundary
//     further back (RoboRev #1806's round-6 Medium).
//   - TurnToolResults carrying only error-placeholder results: not decisive,
//     keep scanning past orphan-repair placeholders.
//   - TurnToolResults carrying at least one completed, non-error "ask_user"
//     result: an ask round. Delegates to questionsFromAskCalls for exactly
//     those calls, in call order (spec §2's "multiple ask_user calls in the
//     round: union, in call order"), and accumulates them onto whatever a
//     LATER (already-scanned) non-resolving round found. The scan keeps
//     going to the actual resolving entry, including earlier ask rounds
//     in the same execution, because ask_user's live Exec APPENDS to
//     askPending (registerAskTool) rather than replacing it: a human-note
//     carrier's own round can post a brand-new question without ever
//     answering one already pending, so live askPending can hold questions
//     from more than one round at once (RoboRev #1906/#1907 round-2
//     Medium). Every accumulated round's questions land in call order,
//     oldest round first, matching that append order.
//
// isAskRound tells the caller whether an empty pending slice means "nothing
// was pending" (false) or "an ask round was found but none of its calls'
// arguments parsed" (true) — spec §2's unparseable-arguments edge case: the
// caller logs a warning only for the latter, and the restore must never fail
// over either. origins is turnResolvesAskBoundary's same steering-provenance
// lookup (nil when there is nothing to look up). divergenceTurn scopes it
// as determined by steeringOriginBoundary.
func deriveRestoredAskPending(history []schema.Turn, divergenceTurn int, origins map[string]steeringOrigin) (pending []askQuestion, isAskRound bool) {
	inherited := steeringOriginBoundary(divergenceTurn, len(history))
	resolvedCalls := make(map[appwire.PendingAskCall]bool)
	legacyRemaining := 0
	// roundsNewestFirst collects each non-resolving round's own ask_user
	// questions as one element, newest round first (the scan walks
	// backward); finish flattens them oldest-round-first to match the live
	// path's own append order (registerAskTool's Exec: "s.askPending =
	// append(...)", never a replace) — each round's own call-order slice
	// from questionsFromAskCalls stays intact, only the ROUNDS reverse, not
	// the calls within one. A human-note carrier's round can post its own
	// ask_user question without ever answering an earlier one still pending
	// (its entry clear is skipped), so live askPending can hold questions
	// from more than one round at once — the scan must keep going past a
	// round that found questions but did not itself resolve the boundary,
	// rather than stopping at the first (newest) one (RoboRev #1906/#1907
	// round-2 Medium).
	var roundsNewestFirst [][]askQuestion
	finish := func() (pending []askQuestion, isAskRound bool) {
		if len(roundsNewestFirst) == 0 {
			return nil, false
		}
		for _, round := range slices.Backward(roundsNewestFirst) {
			pending = append(pending, round...)
		}
		return pending, true
	}
	for i := range slices.Backward(history) {
		turn := history[i]
		turnOrigins := origins
		if i < inherited {
			turnOrigins = nil
		}
		if turnResolvesAskBoundary(turn, turnOrigins) {
			if turn.AskResolution == nil {
				return finish()
			}
			for _, call := range turn.AskResolution.Calls {
				resolvedCalls[call] = true
			}
			legacyRemaining = max(legacyRemaining, turn.AskResolution.LegacyCount)
			continue
		}
		switch turn.Kind {
		case schema.TurnAssistant:
			if len(assistantToolCalls(turn.Message)) == 0 {
				if len(resolvedCalls) != 0 || legacyRemaining != 0 || !roundEntryResolvesAskBoundary(history, i, inherited, origins) {
					continue // this round's entry never cleared askPending live either; not decisive
				}
				return finish()
			}
			// Not decisive; scan past an
			// all-error placeholder round.
		case schema.TurnToolResults:
			askCallIDs := map[string]bool{}
			anyNonError := false
			for _, part := range turn.Message.Content {
				if part.Kind != llm.ContentToolResult || part.ToolResult == nil || part.ToolResult.IsError {
					continue
				}
				anyNonError = true
				if part.ToolResult.Name == "ask_user" {
					askCallIDs[part.ToolResult.ToolCallID] = true
				}
			}
			if !anyNonError {
				continue // Error-only placeholder, not decisive.
			}
			if len(askCallIDs) == 0 {
				if len(resolvedCalls) != 0 || legacyRemaining != 0 || !roundEntryResolvesAskBoundary(history, i, inherited, origins) {
					continue // this round's entry never cleared askPending live either; not decisive
				}
				return finish() // decisive, but a generic completion (e.g. a communicate ack)
			}
			questions := questionsFromAskCalls(history, i, askCallIDs)
			remaining := make([]askQuestion, 0, len(questions))
			matchedCalls := make(map[appwire.PendingAskCall]bool)
			for _, question := range questions {
				call := appwire.PendingAskCall{TurnID: question.TurnID, CallID: question.CallID}
				if call.TurnID == "" || call.CallID == "" {
					if legacyRemaining > 0 {
						legacyRemaining--
						continue
					}
				} else if resolvedCalls[call] {
					matchedCalls[call] = true
					continue
				}
				remaining = append(remaining, question)
			}
			for call := range matchedCalls {
				delete(resolvedCalls, call)
			}
			if len(remaining) > 0 || len(questions) == 0 {
				roundsNewestFirst = append(roundsNewestFirst, remaining)
			}
			// An earlier ask round may share this execution's entry. Only
			// reaching that entry proves every still-pending round was read.
		}
	}
	return finish()
}

// questionsFromAskCalls parses the questions for a decisive ask round found
// at history[toolResultsIdx] (a TurnToolResults turn). It walks backward for
// the round's assistant turn: every round appends exactly one TurnAssistant
// turn immediately followed by one aggregated TurnToolResults turn
// (session_tool_round.go's appendAssistantTurn -> execToolBatch ->
// persistToolResults, with nothing interposed), so the nearest preceding
// TurnAssistant turn is always the right one. It then parses, in call order,
// every ask_user call whose ID is in wantCallIDs (the decisive turn's
// non-error ask_user results) via the shared parseAskQuestions — a call
// whose arguments fail to unmarshal or fail parseAskQuestions's validation
// is skipped, not fatal (spec §2: "rebuild what parses").
func questionsFromAskCalls(history []schema.Turn, toolResultsIdx int, wantCallIDs map[string]bool) []askQuestion {
	if toolResultsIdx < 0 || toolResultsIdx >= len(history) {
		return nil
	}
	canonical := map[string]schema.AskUserState{}
	for _, part := range history[toolResultsIdx].Message.Content {
		if result := part.ToolResult; result != nil && result.Name == askUserToolName && !result.IsError {
			var state schema.AskUserState
			if json.Unmarshal(result.ToolState, &state) == nil && state.Version == 1 && len(state.Questions) > 0 {
				canonical[result.ToolCallID] = state
			}
		}
	}
	for j := toolResultsIdx - 1; j >= 0; j-- {
		if history[j].Kind != schema.TurnAssistant {
			continue
		}
		var out []askQuestion
		for _, call := range assistantToolCalls(history[j].Message) {
			if call.Name != "ask_user" || !wantCallIDs[call.ID] {
				continue
			}
			if state, ok := canonical[call.ID]; ok {
				for _, q := range state.Questions {
					pending := askQuestion{TurnID: history[j].TurnID, CallID: call.ID, Header: q.Header, Question: q.Question}
					for _, option := range q.Options {
						pending.Options = append(pending.Options, option.Label)
					}
					out = append(out, pending)
				}
				continue
			}
			var args map[string]any
			if err := json.Unmarshal(call.Arguments, &args); err != nil {
				continue // unparseable JSON; skip this call, never fail the restore
			}
			// Normalize shorthand form into batch form
			normalized, err := tool.NormalizeAskUserArgs(args)
			if err != nil {
				continue // invalid shape; skip this call, never fail the restore
			}
			parsed, err := parseAskQuestions(normalized)
			if err != nil {
				continue // semantic violation on a hand-edited/drifted transcript; skip
			}
			for i := range parsed {
				parsed[i].TurnID = history[j].TurnID
			}
			out = append(out, parsed...)
		}
		return out
	}
	return nil
}
