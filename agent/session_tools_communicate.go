package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func callIDFromContext(ctx context.Context) string {
	callID, _ := ctx.Value(ctxToolCallID).(string)
	return callID
}

// registerCommunicateTool binds the seeded or default result tool to one name.
// Register it last among intrinsic tools to catch both local and provider
// name collisions. Reserve ask_user even when unavailable because dispatch
// and restore key question handling on its name. A session without memory
// filters out every memory_ name, including unclaimed ones.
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
	_, defaultEnvelope := toolexec.UnboundDefaultCommunicateEnvelope(resultToolDef, deps.communicateOutputBound)
	structuredRequired := !defaultEnvelope
	if err := reg.Register(tool.RegisteredTool{
		Definition:             resultToolDef,
		OmitIntent:             true,
		CommunicateOutputBound: deps.communicateOutputBound,
		UnmarshalArgs:          toolexec.UnmarshalCommunicateArguments,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			if err := deps.abort(ctx); err != nil {
				return nil, err
			}
			canAwaitAnswer := deps.canAwaitAnswer != nil && deps.canAwaitAnswer()
			call, err := toolexec.ParseCommunicate(args, structuredRequired, canAwaitAnswer)
			if err != nil {
				return nil, err
			}
			if err := deps.abort(ctx); err != nil {
				return nil, err
			}
			if call.Next == tool.CommunicateNextLogQuietlyAndEndTurn {
				if deps.canQuietlyYield == nil {
					return nil, errQuietYieldWithoutWake
				}
				if err := deps.canQuietlyYield(ctx); err != nil {
					return nil, err
				}
				quietNote := schema.NormalizeQuietNote(call.Message)
				deps.recordQuietYield()
				inbox, inboxKeys := drainCommunicateInbox(deps)
				companion, _ := ctx.Value(communicateCompanionKey{}).(*communicateCompanion)
				verdict := toolexec.CommunicateVerdict{
					Next: call.Next, Accepted: true, Inbox: inbox,
					QuietNote: quietNote,
				}
				output, state := verdict.Encode()
				state.QuietCommentary = companion.claim()
				return tool.StateResult{Output: output, State: state, SchemaDisclosures: inboxSchemaSpans(output, inbox, inboxKeys)}, nil
			}

			if err := deps.deliverCommunicate(events.CommunicateData{
				CallID:      callIDFromContext(ctx),
				EndTurn:     call.EndTurn,
				AwaitAnswer: call.AwaitAnswer,
				Message:     call.Message,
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
			verdict := toolexec.CommunicateVerdict{Next: call.Next, Accepted: !call.EndTurn, Inbox: []string{}}
			// InlineOnly generations forward concise progress telemetry to the
			// owning cell without touching PendingDeliveries.
			if !call.EndTurn && deps.postDelegateUpdate != nil && (deps.inlineDelegateProgress == nil || !deps.inlineDelegateProgress(ctx, call.Message)) {
				verdict.Update = deps.postDelegateUpdate(ctx, call.Message)
			}

			var inboxKeys map[int][]string
			if call.EndTurn {
				verdict.Inbox, inboxKeys = drainCommunicateInbox(deps)
				// Atomic terminal capture (issue #570): the call's message,
				// canonical output, and raw structured value (when it carries
				// one) are handed to the setter together, so a later competing
				// terminal call can never pair its structured value with this
				// call's message — and a losing call reports accepted:false.
				if deps.setCommunicateTerminalAwaitAnswer != nil {
					verdict.Accepted = deps.setCommunicateTerminalAwaitAnswer(ctx, call.Message, call.Reply, call.StructuredText, call.CapturedOutput, call.AwaitAnswer)
				} else if deps.setCommunicateTerminal != nil {
					verdict.Accepted = deps.setCommunicateTerminal(ctx, call.Message, call.Reply, call.StructuredText, call.CapturedOutput)
				}
				if deps.runningJobIDs != nil {
					verdict.RunningJobIDs = deps.runningJobIDs()
					verdict.TurnEndsProcess = deps.turnEndsProcess
				}
			}

			output, state := verdict.Encode()
			state.BoundaryPending = verdict.Accepted && call.EndTurn && !call.AwaitAnswer && deps.communicateStopPending != nil && deps.communicateStopPending()
			return tool.StateResult{Output: output, State: state, SchemaDisclosures: inboxSchemaSpans(output, verdict.Inbox, inboxKeys)}, nil
		},
	}); err != nil {
		if resultToolName != tool.DefaultResultToolName {
			return fmt.Errorf("cannot use result tool name %q: %w; choose a different --result-tool-name", resultToolName, err)
		}
		return err
	}
	reg.SetResultToolName(resultToolName)
	if resultToolName != tool.DefaultResultToolName {
		// Drop the profile placeholder only after adopting its definition
		// and registering the new name. A second name would have no handler.
		reg.Remove(tool.DefaultResultToolName)
	}
	return nil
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
		items := toolcatalog.NoticeSchemaItems(inbox[i], deferredSchemaNoticeHeading)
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
			if err != nil || decision != children.NeedsNudge {
				return err
			}
		default:
			decision, err := s.delegateController.completionDecision(lease)
			if err != nil || decision == children.UseExistingTerminal {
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
func (s *Session) postDelegateUpdate(ctx context.Context, message string) *toolexec.DelegateUpdateDelivery {
	if !s.reportsToParent() {
		return nil
	}
	if s.delegateController == nil || s.owningDelegateID == "" {
		return &toolexec.DelegateUpdateDelivery{Status: delegateUpdateNotDelivered, Reason: "this session has no route to a parent agent"}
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
		s.emit(delivery.WarningDataFromError("deliver delegate update", err))
	}
	// A missing aggregate reads as not pending: it cannot occur while the run
	// that just posted is open.
	if s.delegateController.deliveryPending(s.owningDelegateID, deliveryID) {
		return &toolexec.DelegateUpdateDelivery{Status: delegateUpdateQueued}
	}
	return &toolexec.DelegateUpdateDelivery{Status: delegateUpdateDelivered}
}

// notDeliveredUpdate says, for the delegate's model, why its update was
// refused.
func notDeliveredUpdate(err error) *toolexec.DelegateUpdateDelivery {
	reason := "it could not be recorded: " + err.Error()
	switch {
	case errors.Is(err, errDelegateStaleLease):
		reason = "this run of yours is no longer the current one"
	case errors.Is(err, errDelegateTargetBusy), errors.Is(err, errDelegateNotControllable), errors.Is(err, ErrRetirementUnavailable):
		reason = "you are stopping or finishing, or this run can no longer report to your parent"
	}
	return &toolexec.DelegateUpdateDelivery{Status: delegateUpdateNotDelivered, Reason: reason}
}

func registerSkillTool(reg *tool.Registry, deps *toolDeps) error {
	// use_skill (progressive disclosure of skill instructions).
	// Present for provider profiles that include the use_skill tool definition.
	if reg.Get("use_skill") != nil {
		if err := deps.register(reg, tool.RegisteredTool{
			Definition: tool.DefUseSkill(),
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				_ = env
				if rawDoc, ok := args["doc"].(string); ok && rawDoc != "" {
					return deps.skillLoadDoc(ctx, fmt.Sprint(args["skill_name"]), rawDoc, callIDFromContext(ctx))
				}
				return deps.skillActivate(ctx, fmt.Sprint(args["skill_name"]), callIDFromContext(ctx))
			},
		}); err != nil {
			return err
		}
	}
	return nil
}
