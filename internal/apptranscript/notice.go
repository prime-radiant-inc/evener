package apptranscript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// NoticeAnnouncement is how a presentational notice displays: the
// systemMessage's event kind, description and text. The live projector
// announces the event and the transcript projects the persisted NOTICE entry
// through the same builders, so history and live never disagree about a
// notice. Raw is the structured detail a client draws from instead of
// re-parsing the text; nil when the notice has none.
type NoticeAnnouncement struct {
	EventKind   appwire.ThreadItemEventKind
	Description string
	Text        string
	Raw         json.RawMessage
}

// CommunicateItem projects a COMMUNICATE entry: the delivered message as an
// agentMessage keyed by part 0. It reports false for any other entry, or one
// with no payload.
func CommunicateItem(turnID string, entryIndex int, entry schema.Turn) (appwire.ThreadItem, bool) {
	if entry.Kind != schema.TurnCommunicate || entry.Communicate == nil {
		return appwire.ThreadItem{}, false
	}
	item := appwire.ThreadItem{
		Authorship: ProjectAuthorship(entry.Authorship),
		Type:       "agentMessage",
		ID:         fmt.Sprintf("item_assistant_%d_0", entryIndex),
		TurnID:     turnID,
		Text:       entry.Communicate.Message,
		CallID:     entry.Communicate.CallID,
		Status:     appwire.TurnStatusCompleted,
		Observation: &appwire.SessionObservationMetadata{
			TurnID: turnID, EndTurn: entry.Communicate.EndTurn,
			EndReason:   entry.Communicate.EndReason,
			CausalKnown: entry.CausalKnown, Causal: provenance.Clone(entry.Causal),
		},
	}
	// A send_and_await_answer raise ends the turn without being the reply a
	// Manager's completion watch waits for; the projection names that wait so a
	// replay reaches the same conclusion as the live observation.
	if entry.Communicate.AwaitAnswer {
		item.Observation.EndReason = "await_answer"
	}
	// Older Hub watchers still recognize terminal replies by this wire value.
	// It is a projection default, not an option in the communicate tool.
	if item.Observation.EndTurn && item.Observation.EndReason == "" {
		item.Observation.EndReason = "done"
	}
	if entry.AcceptedReply {
		item.Observation.TerminalAccepted = new(true)
	}
	if p := entry.ConversationProvenance; p != nil {
		item.ConversationProvenance = &appwire.ConversationOutputProvenance{Version: p.Version, InstanceID: p.InstanceID,
			RunGeneration: p.RunGeneration, RequestID: p.RequestID, FrontierID: p.FrontierID, SourceItemID: item.ID}
	}
	item.StartedAt = entryStartedAt(entry)
	return item, true
}

// IsCommunicateTool identifies the result tool in a recorded assistant or
// tool-result turn. Older entries only knew the default name.
func IsCommunicateTool(name, recordedName string) bool {
	return name == "communicate" || name != "" && name == recordedName
}

// IsQuietCommunicate reports typed evidence of a successful quiet yield.
func IsQuietCommunicate(result *llm.ToolResultData) bool {
	return result != nil && !result.IsError && IsQuietCommunicateState(result.ToolState)
}

// IsQuietCommunicateState decodes the typed result state shared by replay
// and the live tool-call end event.
func IsQuietCommunicateState(raw json.RawMessage) bool {
	if len(raw) == 0 || !bytes.Contains(raw, []byte("communicate_quiet")) {
		return false
	}
	return schema.IsQuietCommunicateState(raw)
}

func markAcceptedAssistantReply(items []appwire.ThreadItem, turnID string, entry schema.Turn) {
	if entry.Kind != schema.TurnAssistant || !entry.AcceptedReply {
		return
	}
	// A response can contain multiple text runs. They remain separate cards,
	// but only the last visible message carries the terminal observation.
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Type == "agentMessage" && strings.TrimSpace(items[i].Text) != "" {
			items[i].Observation = &appwire.SessionObservationMetadata{
				TurnID: turnID, EndTurn: true, EndReason: "done", TerminalAccepted: new(true),
				CausalKnown: entry.CausalKnown, Causal: provenance.Clone(entry.Causal),
			}
			return
		}
	}
}

// CommunicateTerminalAccepted reads the result of exactly this communicate
// call. A COMMUNICATE entry was written before arbitration, so neither its
// presence nor its end reason can prove that it won the terminal capture.
func CommunicateTerminalAccepted(entry schema.Turn, callID string) *bool {
	if callID == "" || entry.Kind != schema.TurnToolResults && entry.Kind != schema.TurnTool {
		return nil
	}
	for _, part := range entry.Message.Content {
		if part.Kind != llm.ContentToolResult || part.ToolResult == nil {
			continue
		}
		result := part.ToolResult
		if result.ToolCallID != callID || result.IsError {
			continue
		}
		if state, ok := schema.DecodeCommunicateToolState(result.ToolState); ok {
			if state.IsQuiet() {
				continue
			}
			if state.Accepted != nil && state.EndTurn != nil && *state.EndTurn {
				if state.BoundaryPending {
					return nil // Wait for the execution completion record, not tool arbitration.
				}
				return state.Accepted
			}
		}
		var encoded []byte
		switch value := result.Content.(type) {
		case string:
			encoded = []byte(value)
		case json.RawMessage:
			encoded = value
		}
		var state struct {
			Accepted *bool `json:"accepted"`
			EndTurn  *bool `json:"end_turn"`
		}
		if json.Unmarshal(encoded, &state) == nil && state.EndTurn != nil && *state.EndTurn {
			return state.Accepted
		}
	}
	return nil
}

// entryStartedAt is an entry's recorded instant as a startedAt, or nil when
// the entry has no timestamp.
func entryStartedAt(entry schema.Turn) *int64 {
	if entry.Timestamp.IsZero() {
		return nil
	}
	ms := entry.Timestamp.UnixMilli()
	return &ms
}

// NoticeItem projects a NOTICE entry as the systemMessage the live projector
// announces for the same event. It reports false for any other entry, for a
// notice whose payload is missing or does not match its kind, and for one
// with nothing to show.
func NoticeItem(turnID string, entryIndex int, entry schema.Turn) (appwire.ThreadItem, bool) {
	if entry.Kind != schema.TurnNotice || entry.Notice == nil {
		return appwire.ThreadItem{}, false
	}
	announcement, ok := noticeAnnouncement(*entry.Notice)
	if !ok {
		return appwire.ThreadItem{}, false
	}
	item, ok := SystemMessage(announcement, fmt.Sprintf("item_%s_%d", announcement.EventKind, entryIndex), turnID)
	if !ok {
		return appwire.ThreadItem{}, false
	}
	item.TranscriptEntryIndex = entryIndex
	item.Actor = projectedActor(entry.Notice.Actor)
	item.StartedAt = entryStartedAt(entry)
	return item, true
}

// CompletionItem projects the explanation a completion record carries for
// an unconfirmed outcome: the harness stopped before its reply, so the row
// is the one account of the settle anyone can read after a reload. A
// status-only completion (the native shape, and any confirmed outcome)
// projects nothing.
func CompletionItem(turnID string, entryIndex int, entry schema.Turn) (appwire.ThreadItem, bool) {
	if entry.Kind != schema.TurnCompletion {
		return appwire.ThreadItem{}, false
	}
	announcement := NoticeAnnouncement{
		EventKind: appwire.ThreadItemEventKindTurnUncertain,
		Text:      entry.Message.Text(),
	}
	return SystemMessage(announcement, fmt.Sprintf("item_turn_uncertain_%d", entryIndex), turnID)
}

func projectedActor(actor schema.SessionActor) *appwire.SessionActor {
	if actor.Kind == "" {
		return nil
	}
	return &appwire.SessionActor{Kind: actor.Kind, ManagerRef: actor.ManagerRef}
}

func noticeAnnouncement(notice schema.NoticeInfo) (NoticeAnnouncement, bool) {
	switch {
	case notice.Kind == schema.NoticeToolRepair && notice.ToolRepair != nil:
		return ToolRepairAnnouncement(*notice.ToolRepair), true
	case notice.Kind == schema.NoticeGoalEnded && notice.GoalEnded != nil:
		return GoalEndedAnnouncement(*notice.GoalEnded), true
	case notice.Kind == schema.NoticeTurnLimit && notice.TurnLimit != nil:
		return TurnLimitAnnouncement(*notice.TurnLimit), true
	case notice.Kind == schema.NoticeSkillActivated && notice.SkillActivated != nil:
		return SkillActivatedAnnouncement(*notice.SkillActivated), true
	case notice.Kind == schema.NoticeApprovalDecision && notice.ApprovalDecision != nil:
		return ApprovalDecisionAnnouncement(*notice.ApprovalDecision), true
	default:
		return NoticeAnnouncement{}, false
	}
}

// ToolRepairAnnouncement reports that a tool call needed a small, automatic
// correction before it ran. The notice's Changes entries are the repair
// engine's own machine format ("kind:field:detail", e.g.
// "drop_unknown:artifacts:dropped artifacts") — telemetry for the CLI's raw
// event trace, never meant for a reader parsing their transcript (kata k4v8).
// This builds the reader-facing sentence instead: what changed, named by the
// tool argument involved, with no internal enum or punctuation leaking through.
func ToolRepairAnnouncement(notice schema.ToolRepairNotice) NoticeAnnouncement {
	name := strings.TrimSpace(notice.ToolName)
	if name == "" {
		name = "tool call"
	}
	text := "Repaired " + name
	if len(notice.Changes) > 0 {
		phrases := make([]string, 0, len(notice.Changes))
		for _, raw := range notice.Changes {
			phrases = append(phrases, repairChangePhrase(raw))
		}
		text = fmt.Sprintf("Fixed the %s call: %s.", name, strings.Join(phrases, "; "))
	}
	return NoticeAnnouncement{EventKind: appwire.ThreadItemEventKindToolRepair, Description: "Tool call repaired", Text: text}
}

// repairChangePhrase turns one "kind:field:detail" repair entry into a plain
// sentence fragment. An unrecognized kind (e.g. a newer daemon's repair
// category this build predates) falls back to naming just the field, never
// the raw encoding.
func repairChangePhrase(raw string) string {
	parts := strings.SplitN(raw, ":", 3)
	kind := parts[0]
	var field string
	if len(parts) > 1 {
		field = parts[1]
	}
	switch kind {
	case "alias":
		if oldName, _, ok := strings.Cut(fieldDetail(parts), "→"); ok && oldName != "" {
			return fmt.Sprintf("renamed %q to %q", oldName, field)
		}
		return fmt.Sprintf("renamed a field to %q", field)
	case "coerce_type":
		return fmt.Sprintf("adjusted the %q field's type", field)
	case "drop_unknown":
		return fmt.Sprintf("removed the unrecognized %q field", field)
	case "unicode_repair":
		return "fixed an invalid character in the arguments"
	case "fill_required":
		if fieldKey, ok := strings.CutPrefix(field, "output."); ok && fieldDetail(parts) == "filled default" && fieldKey != "" {
			return fmt.Sprintf("filled the required %q key", fieldKey)
		}
		if key, ok := strings.CutPrefix(fieldDetail(parts), "filled "); ok && key != "" {
			return fmt.Sprintf("filled the required %q key", key)
		}
		return fmt.Sprintf("filled a required key in the %q field", field)
	case "synthesize":
		if field == "output" && fieldDetail(parts) == "synthesized default envelope" {
			return "created the required output object"
		}
	case "copy":
		if field == "message" && fieldDetail(parts) == "copied output.message" {
			return "copied nested output.message to the required message"
		}
	case "promote_json_object":
		if field == "output" && fieldDetail(parts) == "promoted JSON object string" {
			return "converted the output JSON string to an object"
		}
	}
	if field == "" {
		return "adjusted the arguments"
	}
	return fmt.Sprintf("adjusted the %q field", field)
}

// fieldDetail returns the third ("detail") segment of a split "kind:field:detail"
// entry, or "" when the entry has fewer than three segments.
func fieldDetail(parts []string) string {
	if len(parts) < 3 {
		return ""
	}
	return parts[2]
}

// GoalEndedAnnouncement renders the terminal /goal report line. A completed
// goal reads "✓ Goal achieved"; a blocked goal "⊘ Goal blocked" (with the
// reason appended when present); any other terminal status falls back to
// "⊘ Goal stopped".
func GoalEndedAnnouncement(notice schema.GoalEndedNotice) NoticeAnnouncement {
	var text string
	switch notice.Status {
	case "complete":
		text = "✓ Goal achieved"
	case "blocked":
		text = "⊘ Goal blocked"
		if reason := strings.TrimSpace(notice.Reason); reason != "" {
			text += ": " + reason
		}
	default:
		text = "⊘ Goal stopped"
	}
	return NoticeAnnouncement{EventKind: appwire.ThreadItemEventKindGoalEnded, Description: "Goal", Text: text}
}

// TurnLimitAnnouncement names each limit that was reached, one per line.
func TurnLimitAnnouncement(notice schema.TurnLimitNotice) NoticeAnnouncement {
	var lines []string
	if notice.MaxTurns > 0 {
		lines = append(lines, fmt.Sprintf("Maximum turns reached: %d", notice.MaxTurns))
	}
	if notice.MaxToolRoundsPerInput > 0 {
		lines = append(lines, fmt.Sprintf("Maximum tool rounds per input reached: %d", notice.MaxToolRoundsPerInput))
	}
	text := "Turn limit reached"
	if len(lines) > 0 {
		text = strings.Join(lines, "\n")
	}
	return NoticeAnnouncement{EventKind: appwire.ThreadItemEventKindTurnLimit, Description: "Turn limit", Text: text}
}

// SkillActivatedAnnouncement is the standalone line for a skill activation
// that no use_skill tool item absorbed.
func SkillActivatedAnnouncement(notice schema.SkillActivatedNotice) NoticeAnnouncement {
	return NoticeAnnouncement{EventKind: appwire.ThreadItemEventKindSkillActivated, Description: "Skill activated", Text: "Activated skill: " + notice.Name}
}

// ApprovalDecisionAnnouncement is the history line a human's Allow or Deny on
// a sandbox escalation leaves (S16). Its Raw carries the decision under
// "approvalDecision", so a client draws the approval history row without
// parsing the text.
func ApprovalDecisionAnnouncement(notice schema.ApprovalDecisionNotice) NoticeAnnouncement {
	text := fmt.Sprintf("Denied %s access to %s", notice.Tool, notice.DeniedPath)
	if notice.Approved {
		text = fmt.Sprintf("Allowed %s to access %s", notice.Tool, notice.DeniedPath)
	}
	// The conversion keeps the wire's field list tied to
	// ApprovalDecisionNotice's: Go ignores tags when converting between
	// struct types with identical fields.
	// Marshal cannot fail: every field is a string or a bool.
	raw, _ := json.Marshal(map[string]any{
		"approvalDecision": struct {
			EscalationID string `json:"escalationId"` //nolint:tagliatelle // AppWire Raw payload the clients read (camelCase wire).
			Approved     bool   `json:"approved"`
			Tool         string `json:"tool"`
			Kind         string `json:"kind"`
			DeniedPath   string `json:"deniedPath"` //nolint:tagliatelle // AppWire Raw payload the clients read (camelCase wire).
		}(notice),
	})
	return NoticeAnnouncement{EventKind: appwire.ThreadItemEventKindApprovalDecision, Description: "Approval", Text: text, Raw: raw}
}

// QuietYieldAnnouncement builds the muted notice for a successful quiet
// communicate turn or bare-text live-work quiet park. When note is empty (such
// as legacy empty-object records), it falls back to a neutral caption. When
// companion assistant commentary prose was emitted in the same response (or a
// multiline bare-text note was normalized to a single paragraph), it rides in Raw under "commentary" so
// clients keep it inspectable behind the muted notice instead of as an unread
// chat bubble.
func QuietYieldAnnouncement(note, commentary string) NoticeAnnouncement {
	text := strings.TrimSpace(note)
	if text == "" {
		text = "Ended turn quietly"
	}
	var raw json.RawMessage
	if trimmed := strings.TrimSpace(commentary); trimmed != "" {
		raw, _ = json.Marshal(struct {
			Commentary string `json:"commentary"`
		}{Commentary: trimmed})
	}
	return NoticeAnnouncement{
		EventKind:   appwire.ThreadItemEventKindQuietYield,
		Description: "Quiet yield",
		Text:        text,
		Raw:         raw,
	}
}
