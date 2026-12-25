package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func callIDFromContext(ctx context.Context) string {
	callID, _ := ctx.Value(ctxToolCallID).(string)
	return callID
}

// registerCommunicateTool registers the session's result tool under its
// configured name, refusing a name this session cannot own (issue #4218:
// `--result-tool-name` could name a native tool and leave the session with no
// usable result tool).
//
// Callers register it LAST, after every other intrinsic tool, so the live
// registry — not a hand-maintained list that drifts as tools are added — is the
// oracle. Two collisions are possible:
//
//   - Another registered tool already holds the name. The profile-definition
//     adoption below and tool.Registry.Register's silent overwrite would give
//     the session a result tool with that tool's parameters and executor.
//   - The name is a registered tool's provider-visible alias. rebuildToolDefsCache
//     drops a registry tool whose wire name is already advertised, so the
//     result tool would never be advertised at all.
//   - The name is ask_user, whose behavior is keyed on the name string rather
//     than the registration: tool.Registry.executeCall normalizes arguments by
//     the call's name, and restore keys ask semantics on "ask_user" results.
//   - The name is in the memory_ namespace while this session has no memory.
//     filterUnavailableMemoryTools removes every memory_-prefixed name by
//     prefix, so even a name no tool currently holds — memory_future, say —
//     would be stripped after registration.
//
// The default name is exempt: adopting the profile's communicate definition,
// which is always named tool.DefaultResultToolName, is the point. A non-default
// name removes that canonical registration after the configured result tool
// registers: the profile registry seeded it with profilePlaceholderExecutor, so
// leaving it would advertise a second, unwired result tool (issue #4906).
func registerCommunicateTool(reg *tool.Registry, deps *toolDeps) error {
	resultToolName := deps.resultToolName()
	if resultToolName != tool.DefaultResultToolName {
		if reg.Get(resultToolName) != nil {
			return fmt.Errorf("cannot use result tool name %q: an Evener tool of that name is already registered; choose a different --result-tool-name", resultToolName)
		}
		if deps.nativeWebSearch && resultToolName == "web_search" {
			return fmt.Errorf("cannot use result tool name %q: the provider's own web search tool uses that name for this profile; choose a different --result-tool-name", resultToolName)
		}
		for canonical, wire := range deps.toolNameMap {
			if wire == resultToolName && reg.Get(canonical) != nil {
				return fmt.Errorf("cannot use result tool name %q: it is this session's provider-visible name for Evener's %q tool; choose a different --result-tool-name", resultToolName, canonical)
			}
		}
		if resultToolName == askUserToolName {
			return fmt.Errorf("cannot use result tool name %q: that name is reserved for the ask_user question tool; choose a different --result-tool-name", resultToolName)
		}
		if deps.memoryToolsStripped && strings.HasPrefix(resultToolName, "memory_") {
			return fmt.Errorf("cannot use result tool name %q: this session has no memory namespace, so every memory_-prefixed tool name is removed; choose a different --result-tool-name", resultToolName)
		}
	}
	// communicate is the only user-facing message channel.
	// Profile overrides live on the canonical communicate definition, even when
	// this session renames the result tool. Adopt it before assigning the name so
	// output-schema replacement and allowed decisions survive the rename.
	resultToolDef := tool.DefCommunicateNamed(resultToolName)
	if existing := reg.Get(tool.DefaultResultToolName); existing != nil {
		resultToolDef = existing.Definition
		resultToolDef.Name = resultToolName
	}
	if deps.canAwaitAnswer != nil && deps.canAwaitAnswer() {
		// The registry's copy validates the model's arguments, so it must
		// advertise send_and_await_answer too; the tool-definition rebuild
		// adapts the same value idempotently.
		resultToolDef = tool.WithCommunicateAwaitAnswer(resultToolDef)
	}
	_, defaultEnvelope := unboundDefaultCommunicateEnvelope(resultToolDef, deps.communicateOutputBound)
	structuredRequired := !defaultEnvelope
	if err := reg.Register(tool.RegisteredTool{
		Definition:             resultToolDef,
		OmitIntent:             true,
		CommunicateOutputBound: deps.communicateOutputBound,
		UnmarshalArgs:          unmarshalCommunicateArguments,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			if err := deps.abort(ctx); err != nil {
				return nil, err
			}
			canAwaitAnswer := deps.canAwaitAnswer != nil && deps.canAwaitAnswer()
			if _, hasLegacy := args["end_turn"]; hasLegacy {
				if canAwaitAnswer {
					return nil, errors.New(`communicate no longer takes end_turn; pass next ("send_and_end_turn", "send_and_await_answer", "send_and_continue", or "log_quietly_and_end_turn")`)
				}
				return nil, errors.New(`communicate no longer takes end_turn; pass next ("send_and_end_turn", "send_and_continue", or "log_quietly_and_end_turn")`)
			}
			next := tool.CommunicateNextSendAndEndTurn
			if rawNext, ok := args["next"]; ok && rawNext != nil {
				s, isString := rawNext.(string)
				if !isString {
					return nil, errors.New("communicate next must be a string")
				}
				s = strings.TrimSpace(s)
				if s != "" {
					next = s
				}
			}
			if next == tool.CommunicateNextSendAndAwaitAnswer && !canAwaitAnswer {
				return nil, errors.New(`communicate with next="send_and_await_answer" needs a human partner to answer; this session has none`)
			}
			if !slices.Contains(schema.CommunicateNextValuesWithAwaitAnswer, next) {
				return nil, fmt.Errorf("unknown communicate next value %q", next)
			}
			message := ""
			if v, ok := args["content"]; ok && v != nil {
				message = strings.TrimSpace(fmt.Sprint(v))
			}
			rawOutput, outputPresent := args["output"]
			originalOutput := normalizeNodeOutput(rawOutput)
			explicitNodeOutput := hasMeaningfulNodeOutput(originalOutput)
			meaningfulOutput := outputPresent
			if !structuredRequired {
				meaningfulOutput = explicitNodeOutput || hasMeaningfulRawOutput(rawOutput)
			}
			if next == tool.CommunicateNextLogQuietlyAndEndTurn {
				if message == "" {
					return nil, errors.New(`communicate with next="log_quietly_and_end_turn" requires a non-empty content`)
				}
				if meaningfulOutput {
					return nil, errors.New(`communicate with next="log_quietly_and_end_turn" does not accept output`)
				}
				if err := deps.abort(ctx); err != nil {
					return nil, err
				}
				if deps.canQuietlyYield == nil {
					return nil, errQuietYieldWithoutWake
				}
				if err := deps.canQuietlyYield(ctx); err != nil {
					return nil, err
				}
				quietNote := schema.NormalizeQuietNote(message)
				deps.recordQuietYield()
				inbox, inboxKeys := drainCommunicateInbox(deps)
				accepted := true
				companion, _ := ctx.Value(communicateCompanionKey{}).(*communicateCompanion)
				b, _ := json.Marshal(map[string]any{"accepted": true, "next": next, "quiet": true, "inbox": inbox})
				output := string(b)
				return tool.StateResult{Output: output, State: communicateEndState{
					Accepted: &accepted, EndTurn: &accepted, Quiet: &accepted, QuietNote: quietNote,
					QuietCommentary: companion.claim(),
				}, SchemaDisclosures: inboxSchemaSpans(output, inbox, inboxKeys)}, nil
			}
			if message == "" {
				if !structuredRequired {
					message = strings.TrimSpace(originalOutput.Message)
				} else if outMap, ok := rawOutput.(map[string]any); ok {
					if outMsg, ok := outMap["message"].(string); ok {
						message = strings.TrimSpace(outMsg)
					}
				}
			}
			if message == "" {
				return nil, fmt.Errorf("communicate with next=%q requires a non-empty content", next)
			}
			awaitAnswer := next == tool.CommunicateNextSendAndAwaitAnswer
			if awaitAnswer && meaningfulOutput {
				return nil, errors.New(`communicate with next="send_and_await_answer" does not accept output`)
			}
			endTurn := next == tool.CommunicateNextSendAndEndTurn || awaitAnswer
			if next == tool.CommunicateNextSendAndEndTurn && structuredRequired && !outputPresent {
				return nil, errors.New("communicate requires output on a final reply with a result schema or allowed decisions")
			}
			effectiveOutput := originalOutput
			if strings.TrimSpace(effectiveOutput.Message) == "" {
				effectiveOutput.Message = message
			}
			resultText := message
			structuredText := canonicalNodeOutputText(effectiveOutput)
			if explicitNodeOutput {
				resultText = structuredText
			}
			if err := deps.abort(ctx); err != nil {
				return nil, err
			}

			if err := deps.deliverCommunicate(events.CommunicateData{
				CallID:      callIDFromContext(ctx),
				EndTurn:     endTurn,
				AwaitAnswer: awaitAnswer,
				Message:     message,
			}); err != nil {
				// The transcript refused the entry (a poisoned or closed
				// writer, or a served session failing closed): nothing
				// announced it, so the model must not be told it succeeded --
				// a captured terminal message it believes delivered would
				// otherwise never reach a client or history.
				return nil, err
			}

			// A delegate's send_and_continue message is an update for its parent.
			// The message is already in this transcript, so delivery never
			// fails the call; the result says where the update stands.
			var update *delegateUpdateDelivery
			// InlineOnly generations forward concise progress telemetry to the
			// owning cell without touching PendingDeliveries.
			if !endTurn && deps.postDelegateUpdate != nil && (deps.inlineDelegateProgress == nil || !deps.inlineDelegateProgress(ctx, message)) {
				update = deps.postDelegateUpdate(ctx, message)
			}

			inbox := []string{}
			var inboxKeys map[int][]string
			if endTurn {
				inbox, inboxKeys = drainCommunicateInbox(deps)
			}

			// send_and_continue calls never reach the terminal capture, so they stay
			// accepted; send_and_end_turn calls are accepted iff they won the capture.
			accepted := !endTurn
			if endTurn {
				// Atomic terminal capture (issue #570): the call's message,
				// canonical output, and raw structured value (when it carries
				// one) are handed to the setter together, so a later competing
				// terminal call can never pair its structured value with this
				// call's message — and a losing call reports accepted:false.
				var capturedOutput any
				if meaningfulOutput {
					capturedOutput = rawOutput
					if capturedOutput == nil && outputPresent {
						capturedOutput = json.RawMessage(`null`)
					}
				}
				if deps.setCommunicateTerminalAwaitAnswer != nil {
					accepted = deps.setCommunicateTerminalAwaitAnswer(ctx, message, resultText, structuredText, capturedOutput, awaitAnswer)
				} else if deps.setCommunicateTerminal != nil {
					accepted = deps.setCommunicateTerminal(ctx, message, resultText, structuredText, capturedOutput)
				}
			}

			resp, state := communicateVerdict(next, accepted, inbox)
			if update != nil {
				resp["delivery"] = update.Status
				if update.Reason != "" {
					resp["reason"] = update.Reason
				}
			}
			if endTurn && deps.runningJobIDs != nil {
				if ids := deps.runningJobIDs(); len(ids) > 0 {
					resp["warning"] = runningJobsEndTurnWarning(ids, deps.turnEndsProcess)
				}
			}
			b, _ := json.Marshal(resp)
			output := string(b)
			// Durable acceptance evidence belongs in typed state, not display
			// output: the registry may truncate the latter before transcript
			// persistence. The result remains linked to this call by ToolCallID.
			state.BoundaryPending = accepted && endTurn && !awaitAnswer && deps.communicateStopPending != nil && deps.communicateStopPending()
			return tool.StateResult{Output: output, State: state, SchemaDisclosures: inboxSchemaSpans(output, inbox, inboxKeys)}, nil
		},
	}); err != nil {
		if resultToolName != tool.DefaultResultToolName {
			return fmt.Errorf("cannot use result tool name %q: %w; choose a different --result-tool-name", resultToolName, err)
		}
		return err
	}
	reg.SetResultToolName(resultToolName)
	if resultToolName != tool.DefaultResultToolName {
		// The profile registry seeded the canonical communicate definition with
		// profilePlaceholderExecutor. This session's result tool now lives under
		// resultToolName; leaving the canonical registration behind would
		// advertise a second, unwired result tool (issue #4906).
		reg.Remove(tool.DefaultResultToolName)
	}
	return nil
}

// communicateVerdict is what the call of a delivered message answers the model,
// and the typed state its recorded result carries.
func communicateVerdict(next string, accepted bool, inbox []string) (map[string]any, communicateEndState) {
	response := map[string]any{"accepted": accepted, "next": next, "inbox": inbox}
	endTurn := next != tool.CommunicateNextSendAndContinue
	state := communicateEndState{Accepted: &accepted, EndTurn: &endTurn}
	if next == tool.CommunicateNextSendAndAwaitAnswer {
		response["await_answer"] = true
		state.AwaitAnswer = &accepted
	}
	return response, state
}

// Client-authored steering stays queued for the next wake. Daemon entries
// with images also stay queued; the terminal inbox delivers only their text.
func drainCommunicateInbox(deps *toolDeps) ([]string, map[int][]string) {
	drained := deps.drainSteering()
	inbox := make([]string, 0, len(drained))
	var deferred []steeringMessage
	var keys map[int][]string
	for _, msg := range drained {
		if strings.TrimSpace(msg.Text) != "" {
			if len(msg.SchemaDisclosureKeys) > 0 {
				if keys == nil {
					keys = make(map[int][]string)
				}
				keys[len(inbox)] = msg.SchemaDisclosureKeys
			}
			inbox = append(inbox, msg.Text)
		}
		if len(msg.Images) > 0 {
			deferred = append(deferred, msg)
		}
	}
	deps.prependSteering(deferred)
	return inbox, keys
}

// Locate each item inside its own trusted inbox entry before clipping. An
// identical item in a different entry can never satisfy this byte range.
func inboxSchemaSpans(output string, inbox []string, keys map[int][]string) []tool.SchemaDisclosureSpan {
	if len(keys) == 0 {
		return nil
	}
	const inboxField = `,"inbox":`
	_, rest, ok := strings.Cut(output, inboxField)
	if !ok {
		return nil
	}
	array := len(output) - len(rest)
	dec := json.NewDecoder(strings.NewReader(output[array:]))
	_, _ = dec.Token() // opening bracket of the array we just marshaled
	var spans []tool.SchemaDisclosureSpan
	remaining := len(keys)
	for i := range inbox {
		if remaining == 0 {
			break
		}
		var entry json.RawMessage
		if err := dec.Decode(&entry); err != nil {
			break
		}
		if len(keys[i]) == 0 {
			continue
		}
		remaining--
		items := noticeSchemaItems(inbox[i])
		if len(items) != len(keys[i]) {
			continue
		}
		start := array + int(dec.InputOffset()) - len(entry)
		from := 0
		for j, item := range items {
			encoded, _ := json.Marshal(string(item))
			itemText := encoded[1 : len(encoded)-1]
			at := bytes.Index(entry[from:], itemText)
			if at < 0 {
				break
			}
			at += from
			from = at + len(itemText)
			spans = append(spans, tool.SchemaDisclosureSpan{Key: keys[i][j], Start: start + at, End: start + from})
		}
	}
	return spans
}

var errQuietYieldWithoutWake = errors.New("nothing can wake this turn. Start the work or arm a watch before yielding, or send your final reply with the result tool")

type communicateEntryKindKey struct{}

// communicateCompanion carries the round's assistant prose when the round also
// called communicate quietly. claimed keeps a second quiet call in the same
// round from recording the prose twice.
type communicateCompanion struct {
	text    string
	claimed atomic.Bool
}

type communicateCompanionKey struct{}

// claim returns the companion prose once, or "" when it was already claimed.
func (c *communicateCompanion) claim() string {
	if c == nil || !c.claimed.CompareAndSwap(false, true) {
		return ""
	}
	return c.text
}

// quietCompanionText collects distinct trimmed text runs from content and
// joins non-empty runs with blank lines so companion prose split across tool
// calls or other non-text parts is not concatenated directly. Metadata-only
// reasoning parts leave a text run unbroken, matching internal/apptranscript.
func quietCompanionText(content []llm.ContentPart) string {
	var runs []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
			runs = append(runs, trimmed)
		}
		cur.Reset()
	}
	for _, part := range content {
		if part.Kind == llm.ContentText {
			cur.WriteString(part.Text)
			continue
		}
		if apptranscript.MetadataOnlyResponsesReasoning(part) {
			continue
		}
		flush()
	}
	flush()
	return strings.Join(runs, "\n\n")
}

func (s *Session) canQuietlyYield(ctx context.Context) error {
	kind, _ := ctx.Value(communicateEntryKindKey{}).(EntryKind)
	if !s.reportsToParent() {
		if kind == EntryNotification || s.communicatedUnblocked() {
			return nil
		}
		if s.cfg.TurnEndsProcess {
			work, err := s.hasOneShotWakeableWork()
			if err != nil || work {
				return err
			}
			return s.oneShotNoWakeRefusal()
		}
		if s.hasWakeableWork() {
			return nil
		}
		return fmt.Errorf("nothing can wake this turn. Start the work or arm a wake source before yielding, or report the result with `%s` (next=\"send_and_end_turn\", content and any required output)", s.resultToolName())
	}
	if s.communicatedUnblocked() || ctx.Value(keepingDelegateReportKey{}) == s {
		return nil
	}
	lease, leased := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease)
	if leased && s.delegateController != nil {
		switch kind {
		case EntryDelegateAttention:
			eligible, err := s.delegateController.canRecordAttentionNoAction(lease)
			if err != nil || eligible {
				return err
			}
		case EntryNotification:
			// The same input can consume another notification after an
			// attention-only acknowledgement. The lease still owns that verdict.
			decision, err := s.delegateController.completionDecision(lease)
			if err != nil || decision != delegateCompletionNeedsNudge {
				return err
			}
		default:
			decision, err := s.delegateController.completionDecision(lease)
			if err != nil || decision == delegateCompletionUseExistingTerminal {
				return err
			}
		}
	}
	if work, err := s.subagentHasDrainableWork(); work || err != nil {
		return err
	}
	if s.cfg.TurnEndsProcess {
		return s.oneShotNoWakeRefusal()
	}
	return fmt.Errorf("nothing can wake this turn, and you have not sent your report yet. Start the work, or report the result with `%s` (next=\"send_and_end_turn\", content and any required output)", s.resultToolName())
}

func (s *Session) oneShotNoWakeRefusal() error {
	return fmt.Errorf("nothing can wake this turn. Start the needed work, or report the result and any pending handoff with `%s(next=\"send_and_end_turn\", content=\"...\")`, including any required `output`", s.resultToolName())
}

// unmarshalCommunicateArguments keeps the structured output's numbers exact.
// The registry's ordinary decoder turns every JSON number into float64, which
// rounds an integer outside binary64's exact range before communicate can put
// it in the canonical report packet. Only the output subtree takes
// json.Number; every other argument keeps encoding/json's ordinary types, so
// this does not change the types any other handler or validator sees.
func unmarshalCommunicateArguments(raw []byte, args *map[string]any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return json.Unmarshal(raw, args)
	}
	outputRaw, present := fields["output"]
	if !present || string(outputRaw) == "null" {
		return json.Unmarshal(raw, args)
	}
	ordinary := map[string]any{}
	if err := json.Unmarshal(raw, &ordinary); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(outputRaw))
	decoder.UseNumber()
	var output any
	if err := decoder.Decode(&output); err != nil {
		return err
	}
	ordinary["output"] = output
	if *args == nil {
		*args = ordinary
	} else {
		maps.Copy(*args, ordinary)
	}
	return nil
}

type communicateEndState = schema.CommunicateToolState

// delegateUpdateDelivery is where a delegate's update stands when its
// communicate(next="send_and_continue") call returns: the result's delivery and reason.
type delegateUpdateDelivery struct {
	Status string
	Reason string
}

const (
	// The update is in the parent's transcript as attention.
	delegateUpdateDelivered = "delivered"
	// The update is durable in the delegate's journal and reaches the parent
	// without anyone acting: the parent holds it for its next model boundary,
	// or an earlier delivery of the same delegate is ahead of it.
	delegateUpdateQueued = "queued"
	// The journal refused the update; the message stays in the delegate's
	// own transcript only.
	delegateUpdateNotDelivered = "not_delivered"
)

// postDelegateUpdate hands a delegate's communicate(next="send_and_continue") message
// to its parent as an update. It returns nil for a root, whose send_and_continue
// message is a checkpoint for its human partner and goes nowhere else.
//
// An update carries the message and nothing else, the way a report does: it
// travels the delegate delivery path, which has never carried a watch's causal
// provenance. A feedback loop between an observer and the parent it watches is
// bounded the same way for updates as for reports: the update is a communicate
// event, which the watch on the sender delivers through its every setting, the
// runaway self-influence guard on its send rail, and the folding of its
// undelivered frames.
func (s *Session) postDelegateUpdate(ctx context.Context, message string) *delegateUpdateDelivery {
	if !s.reportsToParent() {
		return nil
	}
	if s.delegateController == nil || s.owningDelegateID == "" {
		return &delegateUpdateDelivery{Status: delegateUpdateNotDelivered, Reason: "this session has no route to a parent agent"}
	}
	actor, err := s.delegateActor(ctx)
	if err != nil {
		return notDeliveredUpdate(err)
	}
	// The parent's turn that consumes the update adopts this turn's lineage
	// plus the update itself, so what the parent does in reply is known to
	// descend from this session's message. The controller registers it while
	// queueing the delivery, so the cause exists before the update is visible.
	deliveryID, plans, err := s.delegateController.PostUpdate(actor, message, delegateCause{
		sessionID: s.id,
		lineage:   s.activeCausalProvenance(),
	})
	if err != nil {
		return notDeliveredUpdate(err)
	}
	if err := s.executeDelegateMutationPlans(plans); err != nil {
		// The update is durable in the journal. A delivery that failed stays
		// pending there, and executeDelegateMutationPlans has queued the
		// journal's pending heads and the rest of its queue for retry.
		s.emit(warningDataFromError("deliver delegate update", err))
	}
	// A missing aggregate reads as not pending: it cannot occur while the run
	// that just posted is open.
	if s.delegateController.deliveryPending(s.owningDelegateID, deliveryID) {
		return &delegateUpdateDelivery{Status: delegateUpdateQueued}
	}
	return &delegateUpdateDelivery{Status: delegateUpdateDelivered}
}

// notDeliveredUpdate says, for the delegate's model, why its update was
// refused.
func notDeliveredUpdate(err error) *delegateUpdateDelivery {
	reason := "it could not be recorded: " + err.Error()
	switch {
	case errors.Is(err, errDelegateStaleLease):
		reason = "this run of yours is no longer the current one"
	case errors.Is(err, errDelegateTargetBusy), errors.Is(err, errDelegateNotControllable), errors.Is(err, ErrRetirementUnavailable):
		reason = "you are stopping or finishing, or this run can no longer report to your parent"
	}
	return &delegateUpdateDelivery{Status: delegateUpdateNotDelivered, Reason: reason}
}

// runningJobsEndTurnWarning builds the send_and_end_turn warning naming this
// session's still-running managed jobs, detached processes, or live stable
// delegates. Warn-first (2026-08-06 ruling): the communicate call still
// succeeds, there is no refusal path.
//
// The promise the warning can make about managed jobs depends on whether the
// session outlives the turn. Where it does, the warning complements
// docs/internals/job-control.md's notification contract rather than duplicating it —
// those jobs remain notification-armed and report on their own when they
// finish.
//
// Where turnEndsProcess holds, that promise is false: a one-shot `evener run`
// exits once the turn's work is drained, so a job that keeps running is killed
// rather than reported on. The drain gives such a job a further turn to be
// disposed of (see undisposedBackgroundJobsMessage), which is a remedy, not a
// reprieve — so this warning must not imply the job is safe. That shell-job
// guidance is reserved for warnings that list a managed job; a delegate-only
// warning leaves it out.
func runningJobsEndTurnWarning(jobIDs []string, turnEndsProcess bool) string {
	hasJob := false
	detached := false
	delegate := false
	for _, id := range jobIDs {
		switch {
		case strings.HasPrefix(id, "detached process "):
			detached = true
		case strings.HasPrefix(id, "delegate "):
			delegate = true
		default:
			hasJob = true
		}
	}
	var nouns []string
	if hasJob {
		nouns = append(nouns, "job(s)")
	}
	if detached {
		nouns = append(nouns, "detached process(es)")
	}
	if delegate {
		nouns = append(nouns, "delegate(s)")
	}
	noun := strings.Join(nouns, " or ")
	outcome := ""
	switch {
	case detached:
		outcome = "a detached process has no completion notification, so its result is not collected by this run."
	case hasJob && turnEndsProcess:
		outcome = "a job that finishes is reported in a further turn, but this run's process exits once that work is drained, so a job that keeps running is killed at exit rather than reported on later."
	case hasJob:
		outcome = "each job remains notification-armed and will report separately on completion."
	}
	warning := fmt.Sprintf("ending turn while %d %s are still running: %s. The call still succeeds",
		len(jobIDs), noun, strings.Join(jobIDs, ", "))
	if outcome != "" {
		warning += "; " + outcome
	}
	return warning + "."
}

func registerSkillTool(reg *tool.Registry, deps *toolDeps) {
	// use_skill (progressive disclosure of skill instructions).
	// Present for provider profiles that include the use_skill tool definition.
	if reg.Get("use_skill") != nil {
		_ = reg.Register(tool.RegisteredTool{
			Definition: tool.DefUseSkill(),
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				_ = env
				if rawDoc, ok := args["doc"].(string); ok && rawDoc != "" {
					return deps.skillLoadDoc(ctx, fmt.Sprint(args["skill_name"]), rawDoc, callIDFromContext(ctx))
				}
				return deps.skillActivate(ctx, fmt.Sprint(args["skill_name"]), callIDFromContext(ctx))
			},
		})
	}
}

type nodeOutput struct {
	Decision  string         `json:"decision,omitempty"`
	Message   string         `json:"message"`
	Data      map[string]any `json:"data"`
	Artifacts []string       `json:"artifacts"`
}

func normalizeNodeOutput(raw any) nodeOutput {
	out := nodeOutput{
		Message:   "",
		Data:      map[string]any{},
		Artifacts: []string{},
	}
	if raw == nil {
		return out
	}
	if typed, ok := raw.(nodeOutput); ok {
		if typed.Data == nil {
			typed.Data = map[string]any{}
		}
		if typed.Artifacts == nil {
			typed.Artifacts = []string{}
		}
		return typed
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return out
	}

	if d, ok := m["decision"].(string); ok {
		out.Decision = d
	}
	if msg, ok := m["message"].(string); ok {
		out.Message = msg
	} else if v, ok := m["message"]; ok && v != nil {
		out.Message = fmt.Sprint(v)
	}
	if data, ok := m["data"].(map[string]any); ok {
		out.Data = data
	}
	if arts, ok := m["artifacts"]; ok {
		switch v := arts.(type) {
		case []string:
			out.Artifacts = append([]string{}, v...)
		case []any:
			out.Artifacts = make([]string, 0, len(v))
			for _, a := range v {
				out.Artifacts = append(out.Artifacts, fmt.Sprint(a))
			}
		}
	}
	return out
}

func hasMeaningfulNodeOutput(out nodeOutput) bool {
	return strings.TrimSpace(out.Decision) != "" ||
		strings.TrimSpace(out.Message) != "" ||
		len(out.Data) > 0 ||
		len(out.Artifacts) > 0
}

// canonicalDefaultCommunicateOutputSchema is constructed once because every
// communicate repair checks it, sometimes multiple times. It is private and
// only read by reflect.DeepEqual; callers never receive this mutable map.
var canonicalDefaultCommunicateOutputSchema = func() map[string]any {
	parameters := tool.DefCommunicateNamed("communicate").Parameters
	properties, _ := parameters["properties"].(map[string]any)
	output, _ := properties["output"].(map[string]any)
	return output
}()

// communicateEnvelopeFor reports whether t is the session's result tool with
// the exact canonical default output envelope, returning that envelope schema
// when it is.
// This is the single owner of the fill's gates (issues #627 and #831):
//   - identity: only the result tool gets the fill. A same-shaped schema on
//     any other registered tool (an MCP or plugin tool) must keep failing
//     loudly on keys the model was required to choose.
//   - no explicit binding: a caller can bind the exact default schema and
//     still require the model to supply its own output.
//   - exact schema: equality with DefCommunicateNamed's canonical output
//     schema. Same-key schemas can carry stricter types, enums, descriptions,
//     or other constraints, so key-name comparison is not sufficient.
//
// Returning the envelope it validated (rather than a bool the caller
// re-derives) is what keeps the check and the fill from diverging.
func communicateEnvelopeFor(t *tool.RegisteredTool, resultToolName string) (map[string]any, bool) {
	if t == nil || t.Definition.Name != resultToolName {
		return nil, false
	}
	return unboundDefaultCommunicateEnvelope(t.Definition, t.CommunicateOutputBound)
}

func unboundDefaultCommunicateEnvelope(def llm.ToolDefinition, bound bool) (map[string]any, bool) {
	if bound {
		return nil, false
	}
	envelope := communicateOutputSchema(def)
	return envelope, isCanonicalDefaultCommunicateOutputEnvelope(envelope)
}

// usesDefaultCommunicateOutputEnvelope reports whether def's `output` property
// equals the complete canonical output schema DefCommunicateNamed builds. A
// superset, a same-key schema with a stricter enum, or any other variation is a
// custom envelope whose fields must remain exact.
func usesDefaultCommunicateOutputEnvelope(def llm.ToolDefinition) bool {
	return isCanonicalDefaultCommunicateOutputEnvelope(communicateOutputSchema(def))
}

func communicateOutputSchema(def llm.ToolDefinition) map[string]any {
	props, _ := def.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	return output
}

func isCanonicalDefaultCommunicateOutputEnvelope(output map[string]any) bool {
	return reflect.DeepEqual(output, canonicalDefaultCommunicateOutputSchema)
}

func hasMeaningfulRawOutput(raw any) bool {
	if raw == nil {
		return false
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return true
	}
	for k, v := range m {
		switch k {
		case "decision", "message":
			if strings.TrimSpace(fmt.Sprint(v)) != "" {
				return true
			}
		case "data":
			if data, ok := v.(map[string]any); ok && len(data) == 0 {
				continue
			}
			if v != nil {
				return true
			}
		case "artifacts":
			switch arts := v.(type) {
			case []string:
				if len(arts) > 0 {
					return true
				}
			case []any:
				if len(arts) > 0 {
					return true
				}
			case nil:
			default:
				return true
			}
		default:
			return true
		}
	}
	return false
}

func canonicalNodeOutputText(raw any) string {
	return canonicalNodeOutputTextWithMarshal(raw, json.Marshal)
}

func canonicalNodeOutputTextWithMarshal(raw any, marshal func(any) ([]byte, error)) string {
	out := normalizeNodeOutput(raw)
	b, err := marshal(out)
	if err != nil {
		return "{}"
	}
	return string(b)
}
