package admission

import (
	"encoding/json"
	"iter"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/tool/askargs"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

const recordedAskToolName = "ask_user"

// turnResolvesAskBoundary reports whether turn is one of the three shapes
// that end a pending-ask round the same way a plain reply does (spec §6).
// The restored-ask scan walks backward over
// the SAME history and must agree on exactly this boundary — factored here
// once so the two can never independently narrow it and drift apart.
//
// origins is the client-mutation journal's steering provenance by mutation
// id (mutationstore.Store.steeringOrigins(), nil when there is nothing to
// look up): a steering turn persisted before SteeringKind was stamped keeps
// none of its own, and only the record of the mutation that wrote it can
// still say whether it was a notes update or an ordinary steer
// (conversation.SteeringOriginForTurn). Without this, a kindless legacy human-note turn
// reads as an ordinary answering steer and wrongly resolves the boundary.
//
//   - TurnUserInput: the user spoke — resolves.
//   - TurnSteering carrying the admitted interrupt marker
//     (SteeringKindInterrupted), or a steer whose
//     provenance (conversation.SteeringOriginForTurn(turn, origins)) SteeringAnswersAsk
//     reports as answering the user: the runtime already cleared askPending
//     on this turn's behalf before it ever ran (session_lifecycle.go: the
//     interrupt branch calls clearAskPending directly; a resolving user
//     steer clears askPending via clearAskPendingForResolvingSteer) —
//     resolves. A human-note update (events.SteeringKindHumanNote, by its
//     own kind or by its journal record's provenance, or — for a kindless,
//     provenance-less inherited fork prefix — by the write-path text shape
//     isHumanNoteSteer falls back to) is user-sourced but does not answer
//     the question, so SteeringAnswersAsk excludes it: does not resolve.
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
// genuinely differ on what a resolved boundary settles TO (appwire.SessionStateAwaiting
// vs a typed ask_user pending set) — that part is not shared.
func turnResolvesAskBoundary(turn schema.Turn, origins map[string]conversation.SteeringOrigin) bool {
	switch turn.Kind {
	case schema.TurnUserInput:
		// Only the person answering resolves the boundary. An agent-authored
		// TurnUserInput is a delegate's first assignment or a fork's carried
		// input, and an input from an agent session is not a reply the ask was
		// waiting for (conversation.IsAgentAuthoredInput, the same predicate replay escapes
		// by, so an inherited unknown-authorship reply keeps settling the ask
		// exactly as replay keeps it verbatim).
		return !conversation.IsAgentAuthoredInput(turn)
	case schema.TurnSteering:
		if turn.SteeringKind == events.SteeringKindInterrupted {
			return true
		}
		origin := conversation.SteeringOriginForTurn(turn, origins)
		return SteeringAnswersAsk(turn.SteeringSource, origin, turn.Message.Text())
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
// conversation.InheritedTurns scoping, applied identically here so the entry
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
func roundEntryResolvesAskBoundary(history []schema.Turn, idx, boundaryStart int, origins map[string]conversation.SteeringOrigin) bool {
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

// DeriveRestoredState rebuilds the pending questions and their resting state.
// An acknowledged historical ask whose arguments fail to parse still owns the
// awaiting projection; callers warn and leave the pending-ask holds inactive.
func DeriveRestoredState(history []schema.Turn, divergenceTurn int, origins map[string]conversation.SteeringOrigin) (appwire.SessionState, []AskQuestion, bool) {
	pending, isAskRound := deriveRestoredAskPending(history, divergenceTurn, origins)
	if isAskRound {
		return appwire.SessionStateAwaiting, pending, true
	}
	return appwire.SessionStateIdle, nil, false
}

type acceptedCommunicateKey struct {
	turnID, callID string
}

// acceptedCommunicateCallSet indexes every Stop-gated communicate call whose
// execution's TurnCompletion confirmed it as the accepted final reply.
type acceptedCommunicateCallSet map[acceptedCommunicateKey]bool

func collectAcceptedCommunicateCalls(entries iter.Seq2[int, transcript.Entry]) acceptedCommunicateCallSet {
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

// DeriveRestoredAwaitingAnswer rebuilds the awaiting-answer pause — and the
// turn whose reply it answers — from the durable transcript entries, so a
// restored session publishes the same Needs-you state the live one did even
// after compaction folds older quiet wakes and the original paused turn out of
// model context.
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
func DeriveRestoredAwaitingAnswer(entries *transcript.Entries, isCommunicate func(string) bool, divergenceTurn int, origins map[string]conversation.SteeringOrigin) (bool, string) {
	if entries.Len() == 0 {
		return false, ""
	}
	var acceptedCalls acceptedCommunicateCallSet
	var acceptedLoaded bool
	isConfirmed := func(turnID, callID string) bool {
		if !acceptedLoaded {
			acceptedCalls = collectAcceptedCommunicateCalls(entries.All())
			acceptedLoaded = true
		}
		return acceptedCalls.confirmed(turnID, callID)
	}
	boundaryStart := conversation.InheritedTurns(divergenceTurn, entries.Len())
	for i, entry := range entries.Backward() {
		turn := entry.Turn
		if turn.OriginalOrdinal != nil {
			continue
		}
		turnOrigins := origins
		if i < boundaryStart {
			turnOrigins = nil
		}
		decided, awaiting := classifyRestoredAwaitingTurn(turn, isCommunicate, turnOrigins, isConfirmed)
		if decided {
			if awaiting {
				return true, restoredAwaitingTurnIDFromEntries(entries, i, turn.TurnID)
			}
			return false, ""
		}
	}
	return false, ""
}

func classifyRestoredAwaitingTurn(turn schema.Turn, isCommunicate func(string) bool, turnOrigins map[string]conversation.SteeringOrigin, isConfirmed func(turnID, callID string) bool) (decided, awaiting bool) {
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
	case schema.TurnToolResults:
		for _, part := range turn.Message.Content {
			if part.Kind != llm.ContentToolResult || part.ToolResult == nil || part.ToolResult.IsError {
				continue
			}
			if !isCommunicate(part.ToolResult.Name) {
				continue
			}
			state, ok := schema.DecodeCommunicateToolState(part.ToolResult.ToolState)
			if !ok || state.Accepted == nil || !*state.Accepted || state.EndTurn == nil || !*state.EndTurn || state.IsQuiet() {
				continue
			}
			if state.IsAwaitAnswer() {
				return true, true
			}
			if state.BoundaryPending && !isConfirmed(turn.TurnID, part.ToolResult.ToolCallID) {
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
func restoredAwaitingTurnIDFromEntries(entries *transcript.Entries, i int, turnID string) string {
	if turnID != "" {
		return turnID
	}
	for j := i - 1; j >= 0; j-- {
		t := entries.At(j).Turn
		if t.OriginalOrdinal == nil && t.Kind == schema.TurnAssistant && t.TurnID != "" {
			return t.TurnID
		}
	}
	return ""
}

// deriveRestoredAskPending rebuilds the pending-ask SET from a restored
// history's tail (ask-attention-tiering spec §2). Every hold keyed on
// the pending-question set — the entry gate (session_lifecycle.go:453), the goal
// engine's arm-don't-kick paths (session_goal.go:61,:246), and Compact's
// guard (session_compaction.go:30) — reads its length, which stays
// empty unless this also runs.
//
// This shares turnResolvesAskBoundary's decisive boundary with
// DeriveRestoredState above — the two functions cannot disagree about which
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
// as determined by conversation.InheritedTurns.
func deriveRestoredAskPending(history []schema.Turn, divergenceTurn int, origins map[string]conversation.SteeringOrigin) (pending []AskQuestion, isAskRound bool) {
	inherited := conversation.InheritedTurns(divergenceTurn, len(history))
	resolvedCalls := make(map[appwire.PendingAskCall]bool)
	legacyRemaining := 0
	// roundsNewestFirst collects each non-resolving round's own ask_user
	// questions as one element, newest round first (the scan walks
	// backward); finish flattens them oldest-round-first to match the live
	// path's own append order (registerAskTool's Exec: "pending =
	// append(...)", never a replace) — each round's own call-order slice
	// from questionsFromAskCalls stays intact, only the ROUNDS reverse, not
	// the calls within one. A human-note carrier's round can post its own
	// ask_user question without ever answering an earlier one still pending
	// (its entry clear is skipped), so live askPending can hold questions
	// from more than one round at once — the scan must keep going past a
	// round that found questions but did not itself resolve the boundary,
	// rather than stopping at the first (newest) one (RoboRev #1906/#1907
	// round-2 Medium).
	var roundsNewestFirst [][]AskQuestion
	finish := func() (pending []AskQuestion, isAskRound bool) {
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
			if len(conversation.AssistantToolCalls(turn.Message)) == 0 {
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
				if part.ToolResult.Name == recordedAskToolName {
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
			remaining := make([]AskQuestion, 0, len(questions))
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
// non-error ask_user results) via the shared ParseAskQuestions — a call
// whose arguments fail to unmarshal or fail ParseAskQuestions's validation
// is skipped, not fatal (spec §2: "rebuild what parses").
func questionsFromAskCalls(history []schema.Turn, toolResultsIdx int, wantCallIDs map[string]bool) []AskQuestion {
	if toolResultsIdx < 0 || toolResultsIdx >= len(history) {
		return nil
	}
	canonical := map[string]schema.AskUserState{}
	for _, part := range history[toolResultsIdx].Message.Content {
		if result := part.ToolResult; result != nil && result.Name == recordedAskToolName && !result.IsError {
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
		var out []AskQuestion
		for _, call := range conversation.AssistantToolCalls(history[j].Message) {
			if call.Name != recordedAskToolName || !wantCallIDs[call.ID] {
				continue
			}
			if state, ok := canonical[call.ID]; ok {
				for _, q := range state.Questions {
					pending := AskQuestion{TurnID: history[j].TurnID, CallID: call.ID, Header: q.Header, Question: q.Question}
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
			normalized, err := askargs.NormalizeAskUserArgs(args)
			if err != nil {
				continue // invalid shape; skip this call, never fail the restore
			}
			parsed, err := ParseAskQuestions(normalized)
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

// DeriveExternalRestoredAskPending collects unanswered ask_user questions from
// a full-mode ACP transcript. Unlike native Evener sessions (where ask_user
// ends the turn immediately), an ACP harness may emit trailing assistant text
// or additional tool calls after calling ask_user before ending its turn, so
// this scans forward from the last resolving boundary and keeps every
// non-error ask_user result unless that turn settled as interrupted (Stop).
func DeriveExternalRestoredAskPending(turns []schema.Turn) []AskQuestion {
	start := 0
	for i, turn := range slices.Backward(turns) {
		if turnResolvesAskBoundary(turn, nil) {
			start = i + 1
			break
		}
	}
	interruptedTurns := map[string]bool{}
	for i := start; i < len(turns); i++ {
		if turns[i].Kind == schema.TurnCompletion && turns[i].Completion != nil && turns[i].Completion.Status == schema.TurnInterrupted {
			if turns[i].TurnID == "" {
				return nil
			}
			interruptedTurns[turns[i].TurnID] = true
		}
	}
	var pending []AskQuestion
	for i := start; i < len(turns); i++ {
		turn := turns[i]
		if turn.Kind != schema.TurnToolResults {
			continue
		}
		if turn.TurnID != "" && interruptedTurns[turn.TurnID] {
			continue
		}
		wantIDs := map[string]bool{}
		for _, part := range turn.Message.Content {
			if res := part.ToolResult; res != nil && res.Name == recordedAskToolName && !res.IsError && res.ToolCallID != "" {
				wantIDs[res.ToolCallID] = true
			}
		}
		if len(wantIDs) == 0 {
			continue
		}
		pending = append(pending, questionsFromAskCalls(turns, i, wantIDs)...)
	}
	return pending
}
