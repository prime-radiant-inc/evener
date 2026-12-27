package appwire

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ThreadContentParams selects transcript content for reads, backfill and the
// subscription established by a read. Omitted fields include their category.
// These controls reduce content, not authority, delivery receipts or access.
type ThreadContentParams struct {
	// IncludeConversation includes user/assistant messages and human steering.
	IncludeConversation *bool `json:"includeConversation,omitempty"`
	// IncludeThinking includes reasoning items.
	IncludeThinking *bool `json:"includeThinking,omitempty"`
	// IncludeToolCalls includes tool arguments and results together.
	IncludeToolCalls *bool `json:"includeToolCalls,omitempty"`
	// IncludeToolCallIntents includes explicit tool descriptions. Without tool
	// calls, only their identity, description and lifecycle metadata are sent.
	IncludeToolCallIntents *bool `json:"includeToolCallIntents,omitempty"`
	// IncludeSystemMessages includes system notices and non-human steering.
	IncludeSystemMessages *bool `json:"includeSystemMessages,omitempty"`
	// IncludeDiagnostics includes detailed session diagnostics.
	IncludeDiagnostics *bool `json:"includeDiagnostics,omitempty"`
}

// ThreadContentSelection is the normalized set of excluded categories. Zero
// includes everything, making omitted and explicit-true options identical.
type ThreadContentSelection uint8

const (
	excludeConversation ThreadContentSelection = 1 << iota
	excludeThinking
	excludeToolCalls
	excludeToolCallIntents
	excludeSystemMessages
	excludeDiagnostics
)

func (p ThreadContentParams) Selection() ThreadContentSelection {
	var selection ThreadContentSelection
	for i, value := range []*bool{p.IncludeConversation, p.IncludeThinking, p.IncludeToolCalls, p.IncludeToolCallIntents, p.IncludeSystemMessages, p.IncludeDiagnostics} {
		if value != nil && !*value {
			selection |= 1 << i
		}
	}
	return selection
}

func (s ThreadContentSelection) Key() string {
	if s == 0 {
		return ""
	}
	return strconv.FormatUint(uint64(s), 16)
}

// ViewKey names the candidate-shaping parts of a windowed transcript read.
// Budget only changes how much of that view fits in one response, so it is not
// part of the identity. A zero window is the legacy view and keeps its empty key.
func (p ThreadWindowParams) ViewKey(itemLimit int) string {
	if p.TurnWindow == nil {
		return ""
	}
	itemTypes := slices.Clone(p.ItemTypes)
	slices.Sort(itemTypes)
	itemTypes = slices.Compact(itemTypes)
	previewBytes := p.PreviewBytes
	if previewBytes == 0 {
		previewBytes = ThreadWindowPreviewBytesDefault
	}
	messageBytes := p.MessageBytes
	if messageBytes == 0 {
		messageBytes = ThreadWindowMessageBytesDefault
	}
	if itemLimit == 0 {
		itemLimit = ThreadWindowItemLimitDefault
	}
	normalized := struct {
		Window       ThreadTurnWindow `json:"window"`
		ItemTypes    []string         `json:"itemTypes,omitempty"`
		Preview      int              `json:"previewBytes"`
		Message      int              `json:"messageBytes"`
		PerTurnItems int              `json:"itemLimit"`
	}{
		Window: *p.TurnWindow, ItemTypes: itemTypes,
		Preview: previewBytes, Message: messageBytes, PerTurnItems: itemLimit,
	}
	encoded, _ := json.Marshal(normalized)
	digest := sha256.Sum256(encoded)
	return "window1." + base64.RawURLEncoding.EncodeToString(digest[:])
}

// ViewIncarnation binds a source incarnation to the normalized window view.
// The legacy view remains byte-for-byte unchanged.
func (p ThreadWindowParams) ViewIncarnation(incarnation string, itemLimit int) string {
	key := p.ViewKey(itemLimit)
	if key == "" {
		return incarnation
	}
	return key + ":" + base64.RawURLEncoding.EncodeToString([]byte(incarnation))
}

// SourceIncarnation removes this normalized window's view fence. A fence from
// another view is refused so callers can mint a fresh latest read instead of
// spending a held snapshot under changed parameters.
func (p ThreadWindowParams) SourceIncarnation(incarnation string, itemLimit int) (string, bool) {
	key := p.ViewKey(itemLimit)
	if key == "" {
		return incarnation, !strings.HasPrefix(incarnation, "window1.")
	}
	prefix := key + ":"
	if !strings.HasPrefix(incarnation, prefix) {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(incarnation, prefix))
	if err != nil || len(raw) == 0 {
		return "", false
	}
	return string(raw), true
}

// ThreadWindowSourceIncarnation recovers the source fence from a normalized
// window identity when a fetch-only request no longer carries window options.
func ThreadWindowSourceIncarnation(incarnation string) (string, bool) {
	key, encoded, ok := strings.Cut(incarnation, ":")
	if !ok || !strings.HasPrefix(key, "window1.") {
		return "", false
	}
	digest, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(key, "window1."))
	if err != nil || len(digest) != sha256.Size {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) == 0 || !utf8.Valid(raw) {
		return "", false
	}
	return string(raw), true
}

func (s ThreadContentSelection) Diagnostics() bool { return s&excludeDiagnostics == 0 }

// MessageContent requests conversation text and human steering without diagnostics.
func MessageContent() ThreadContentParams {
	no := false
	return ThreadContentParams{
		IncludeThinking: &no, IncludeToolCalls: &no, IncludeToolCallIntents: &no,
		IncludeSystemMessages: &no, IncludeDiagnostics: &no,
	}
}

// MessagesOnly reports a window that selects exactly the conversation.
func (p ThreadWindowParams) MessagesOnly() bool {
	return p.TurnWindow != nil && slices.Equal(p.ItemTypes, []string{"messages"})
}

// NormalizeWindowContent translates the one coarse window selection with an
// exact-type equivalent — the messages shape — into itemTypes and clears the
// coarse flags. A windowed request carries exactly one content filter: the
// exact-type predicate its view identity names. Any other coarse selection is
// refused typed rather than silently dropped before the elision pass.
func NormalizeWindowContent(window *ThreadTurnWindow, params ThreadContentParams, itemTypes []string) (ThreadContentParams, []string, error) {
	if window == nil || params == (ThreadContentParams{}) {
		return params, itemTypes, nil
	}
	if params.Selection() != MessageContent().Selection() {
		return ThreadContentParams{}, nil, InvalidParams("window content selection must use exact itemTypes")
	}
	types := slices.Clone(itemTypes)
	if !slices.Contains(types, "messages") {
		types = append(types, "messages")
	}
	return ThreadContentParams{}, types, nil
}

func (s ThreadContentSelection) ToolCalls() bool { return s&excludeToolCalls == 0 }

func (s ThreadContentSelection) HasItems() bool {
	const content = excludeConversation | excludeThinking | excludeToolCalls | excludeToolCallIntents | excludeSystemMessages
	return s&content != content
}

// IsHTMLDisplay identifies a published conversation artifact, not its tool invocation.
func (item ThreadItem) IsHTMLDisplay() bool {
	return item.Type == "commandExecution" && item.ToolName == "display_html" && item.Status == TurnStatusCompleted && item.Error == "" && len(item.Raw) > 0
}

// IncludesItem matches exact wire types or the source-aware messages alias.
func (p ThreadWindowParams) IncludesItem(item ThreadItem) bool {
	if len(p.ItemTypes) == 0 || slices.Contains(p.ItemTypes, item.Type) {
		return true
	}
	if !slices.Contains(p.ItemTypes, "messages") {
		return false
	}
	return item.IsMessage()
}

// IsMessage includes human steering alongside user and agent messages.
func (item ThreadItem) IsMessage() bool {
	return item.Type == "userMessage" || item.Type == "agentMessage" || (item.Type == "steering" && item.Source == "user")
}

// ForMessageWindow preserves selected bodies and the identities needed to
// count excluded items, merge overlays and resume a bounded transfer.
func (item ThreadItem) ForMessageWindow() ThreadItem {
	if item.IsMessage() {
		return item
	}
	return ThreadItem{
		Type: item.Type, Source: item.Source, ID: item.ID, TurnID: item.TurnID,
		TranscriptKey: item.TranscriptKey, Version: item.Version, Position: item.Position,
	}
}

// ProjectMessageOverlay reduces a response-owned overlay in place. Streaming
// replies may have no journal entry yet, and tool keys still identify updates.
func ProjectMessageOverlay(overlay []OverlayItem) {
	for i := range overlay {
		overlay[i].Item = overlay[i].Item.ForMessageWindow()
	}
}

// Item projects a value copy. Kept payloads share immutable slices with the
// source; no shared transcript or another subscriber's view is mutated.
func (s ThreadContentSelection) Item(item ThreadItem) (ThreadItem, bool) {
	if item.IsMessage() {
		return item, s&excludeConversation == 0
	}
	switch item.Type {
	case "reasoning":
		return item, s&excludeThinking == 0
	case "commandExecution":
		if s&excludeToolCalls != 0 {
			display := item.IsHTMLDisplay() && s&excludeConversation == 0
			if !display && (s&excludeToolCallIntents != 0 || item.Description == "") {
				return ThreadItem{}, false
			}
			// Construct the small form explicitly so newly added tool payload
			// fields cannot accidentally become part of an intent-only view.
			projected := ThreadItem{
				Type: item.Type, ID: item.ID, TranscriptKey: item.TranscriptKey,
				Position: item.Position, TurnID: item.TurnID, TranscriptEntryIndex: item.TranscriptEntryIndex,
				ToolName: item.ToolName, CallID: item.CallID, Description: item.Description,
				Status: item.Status, StartedAt: item.StartedAt, CompletedAt: item.CompletedAt,
				Version: item.Version, RoundID: item.RoundID, CompletedAtEntry: item.CompletedAtEntry,
			}
			if display {
				projected.Raw = item.Raw
			}
			if s&excludeToolCallIntents != 0 {
				projected.Description = ""
			}
			return projected, true
		}
		if s&excludeToolCallIntents != 0 {
			item.Description = ""
		}
		return item, true
	default:
		return item, s&excludeSystemMessages == 0
	}
}

func (s ThreadContentSelection) Items(items []ThreadItem) []ThreadItem {
	if s == 0 {
		return items
	}
	selected := make([]ThreadItem, 0, len(items))
	for _, item := range items {
		if projected, keep := s.Item(item); keep {
			selected = append(selected, projected)
		}
	}
	return selected
}
