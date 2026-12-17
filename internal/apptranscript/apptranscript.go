package apptranscript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/argrepair"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/invariant"
	"primeradiant.com/evener/llm"
)

// ToolCallRegistry threads per-call metadata across ProjectTurnParts calls so the
// result turn can recover state set on the assistant turn. Names maps a call
// ID to the tool name (for results with Name omitted); CommRawArgs carries
// deferred communicate raw bytes from the assistant turn to the paired result
// turn. Kept as separate maps so name resolution and raw-argument display are
// independent — a communicate result with Name="" must still resolve to
// "communicate", not to deferred raw bytes.
type ToolCallRegistry struct {
	Names             map[string]string
	CommRawArgs       map[string]string
	CommAuthorship    map[string]*schema.TranscriptAuthorship
	LastAssistantText string
	// LastAssistantTurnID is the logical turn ID of the ASSISTANT record that
	// set LastAssistantText. The healed-communicate echo check scopes by turn
	// to mirror the live projector's matchesLastAssistantMessage: an echo
	// only counts within the turn that showed the text. Set alongside
	// LastAssistantText (only when text is non-empty), and persisted in the
	// round-8 StartsGroup snapshot the same way.
	LastAssistantTurnID string
	LastAssistantEntry  int
	// CommAwaitingText carries, per communicate call ID, the text of the
	// assistant entry that announced the call (see AssistantEchoText). A
	// communicate delivery only echoes the entry that announced it, so the
	// check stays scoped to that entry rather than to whatever text the turn
	// showed last.
	CommAwaitingText map[string]string
}

// NewToolCallRegistry returns a ready-to-use ToolCallRegistry with both maps
// initialized.
func NewToolCallRegistry() *ToolCallRegistry {
	return &ToolCallRegistry{
		Names:            map[string]string{},
		CommRawArgs:      map[string]string{},
		CommAuthorship:   map[string]*schema.TranscriptAuthorship{},
		CommAwaitingText: map[string]string{},
	}
}

// EntryProjector converts one already-decoded transcript turn into AppWire
// items. The caller (the item reader or turn index's scan/range readers) has
// already decoded the entry's raw JSON once — for its own Usage/Timestamp/
// failure stamping — so the projector receives that same schema.Turn directly
// rather than decoding the entry a second time (kata j13r).
type EntryProjector func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem

// ImageProjector converts transcript image content into an AppWire image item.
type ImageProjector func(image llm.ImageData) appwire.InputItem

// OutputImageProjector converts a transcript tool result into AppWire output
// image descriptors. The descriptors carry fetch metadata only, not image bytes.
type OutputImageProjector func(result *llm.ToolResultData) []appwire.OutputImage

// ToolResultOutputImages is the OutputImageProjector for a tool result's own
// image bytes: the persisted counterpart of the live descriptor the agent puts
// on TOOL_CALL_END. Both are decided by events.ToolResultOutputImage, so a
// reloaded session describes an image exactly the way the live stream did.
//
// URL is left empty on purpose — see events.ToolResultOutputImage. The server
// publishing the thread stamps the route it serves the sha on.
func ToolResultOutputImages(result *llm.ToolResultData) []appwire.OutputImage {
	if result == nil {
		return nil
	}
	img, ok := events.ToolResultOutputImage(result.Name, result.ImageData, result.ImageMediaType)
	if !ok {
		return nil
	}
	return []appwire.OutputImage{{
		Source:    img.Source,
		Name:      img.Name,
		MediaType: img.MediaType,
		Size:      img.Size,
		URL:       img.URL,
		SHA:       img.SHA,
		Path:      img.Path,
	}}
}

// PreludeTurn projects semantic transcript header context into the synthetic
// system turn shown before conversation entries. launchPrompt is the prompt the
// session saved to its meta when the header records none (a role- or
// plugin-changing fork starts with an empty header); a header prompt wins.
func PreludeTurn(header transcript.Header, launchPrompt string) *appwire.Turn {
	var items []appwire.ThreadItem
	systemPrompt := strings.TrimSpace(header.SystemPrompt)
	if systemPrompt == "" {
		systemPrompt = strings.TrimSpace(launchPrompt)
	}
	if systemPrompt != "" {
		items = append(items, appwire.ThreadItem{
			Type:        "systemMessage",
			ID:          "item_system_prompt",
			TurnID:      appwire.SystemPreludeTurnID,
			Description: "System prompt",
			Text:        systemPrompt,
			Version:     preludeItemVersion,
			Status:      appwire.TurnStatusCompleted,
			EventKind:   appwire.ThreadItemEventKindSystemPrompt,
		})
	}
	if len(items) == 0 {
		return nil
	}
	return &appwire.Turn{ID: appwire.SystemPreludeTurnID, Items: items, ItemsView: "full", Status: appwire.TurnStatusCompleted}
}

// preludeItemVersion is the stable version of the synthesized prelude item. A
// transcript incarnation's prelude never changes, so this version never moves;
// it is nonzero so an item elided by a window budget settles instead of
// reading as in flight forever. Only a settled item gets a fetch cursor, which
// is how the caller reads back the exact bytes the budget withheld.
const preludeItemVersion uint64 = 1

// CompactionDescription returns the user-facing label for compaction turns.
func CompactionDescription(kind string) string {
	switch strings.ToUpper(strings.TrimSpace(kind)) {
	case string(schema.TurnSummary):
		return "Context summary"
	default:
		return "Context checkpoint"
	}
}

// ImagePlaceholder returns compact transcript text for image-only messages.
func ImagePlaceholder(count int) string {
	switch count {
	case 0:
		return ""
	case 1:
		return "[image]"
	default:
		return fmt.Sprintf("[%d images]", count)
	}
}

// turnItemID mints the ID of an item keyed by one turn index. Transcript
// projection mints one of these per item, so the ID is built with
// strconv.AppendInt rather than fmt.Sprintf's format parsing and reflection.
func turnItemID(prefix string, turnIndex int) string {
	var b strings.Builder
	b.Grow(len(prefix) + decimalLen(turnIndex))
	b.WriteString(prefix)
	var digits [20]byte
	b.Write(strconv.AppendInt(digits[:0], int64(turnIndex), 10))
	return b.String()
}

// turnPartItemID mints the ID of a content part within a turn.
func turnPartItemID(prefix string, turnIndex, part int) string {
	var b strings.Builder
	b.Grow(len(prefix) + decimalLen(turnIndex) + 1 + decimalLen(part))
	b.WriteString(prefix)
	var digits [20]byte
	b.Write(strconv.AppendInt(digits[:0], int64(turnIndex), 10))
	b.WriteByte('_')
	b.Write(strconv.AppendInt(digits[:0], int64(part), 10))
	return b.String()
}

// decimalLen is the number of decimal digits in a non-negative index.
func decimalLen(n int) int {
	digits := 1
	for n >= 10 {
		n /= 10
		digits++
	}
	return digits
}

// quietYieldItemIDPrefix is the quiet-yield item's ID stem. It is a constant
// expression so the prefix is not re-concatenated per projected item.
const quietYieldItemIDPrefix = "item_" + string(appwire.ThreadItemEventKindQuietYield) + "_"

// CommunicateMessageFromArguments extracts the user-facing message from a
// communicate tool call.
func CommunicateMessageFromArguments(raw json.RawMessage) string {
	var args struct {
		Content  string          `json:"content"`
		Contents string          `json:"contents"`
		Message  string          `json:"message"` // legacy transcripts
		Output   json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return ""
	}
	if msg := strings.TrimSpace(args.Content); msg != "" {
		return msg
	}
	if msg := strings.TrimSpace(args.Contents); msg != "" {
		return msg
	}
	if msg := strings.TrimSpace(args.Message); msg != "" {
		return msg
	}
	var output struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(args.Output, &output) == nil {
		return strings.TrimSpace(output.Message)
	}
	return ""
}

// CommunicateArgumentsWithoutMessage distinguishes a valid empty-message
// object from malformed bytes that should keep the raw transcript fallback.
func CommunicateArgumentsWithoutMessage(raw json.RawMessage) bool {
	var object map[string]any
	if json.Unmarshal(raw, &object) == nil && object != nil {
		return communicateArgumentKeys(object) && communicateMessageFromObject(object) == ""
	}
	// The value decode rejected the bytes (invalid JSON, a non-object root, or
	// a number outside float64). Keep the byte-view key check and the plain
	// extraction for that case so the verdict is unchanged.
	var rawObject map[string]json.RawMessage
	if json.Unmarshal(raw, &rawObject) != nil || rawObject == nil {
		return false
	}
	return communicateArgumentKeys(rawObject) && CommunicateMessageFromArguments(NormalizeCommunicateArguments(raw)) == ""
}

// communicateArgumentKeys reports whether every key belongs to the
// communicate argument vocabulary.
func communicateArgumentKeys[V any](object map[string]V) bool {
	for key := range object {
		switch key {
		case "content", "contents", "message", "next", "end_turn", "output", "end_reason": // message is the legacy spelling
		default:
			return false // Preserve raw evidence for a non-communicate argument shape.
		}
	}
	return true
}

// NormalizeCommunicateArguments replays the communicate-specific
// normalization the live path applies (repairDefaultCommunicateEnvelope in
// agent/session_tool_repair.go) on read-only healed bytes: promote a
// JSON-object-string output to an object, then copy output.message into
// content when no top-level message field is present. CommunicateMessageFromArguments alone
// only decodes output as an object, so a string-valued output — the shape
// prepareToolCall's decodeDefaultCommunicateOutputString promotes live —
// yields "" without this promotion. This is a thin read-only adapter (the
// agent/argrepair pattern); it does not modify the repair machinery itself.
func NormalizeCommunicateArguments(raw json.RawMessage) json.RawMessage {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw
	}
	normalizeCommunicateObject(m)
	normalized, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return normalized
}

// normalizeCommunicateObject replays the live path's communicate envelope
// repair (repairDefaultCommunicateEnvelope) on a decoded argument object:
// promote a JSON-object-string output to an object, then copy output.message
// into content when content, contents, and message are absent.
func normalizeCommunicateObject(object map[string]any) {
	if encoded, ok := object["output"].(string); ok {
		var decoded map[string]any
		if json.Unmarshal([]byte(encoded), &decoded) == nil {
			object["output"] = decoded
		}
	}
	_, hasContent := object["content"]
	_, hasContents := object["contents"]
	_, hasMessage := object["message"]
	if !hasContent && !hasContents && !hasMessage {
		if output, ok := object["output"].(map[string]any); ok {
			if message, ok := output["message"].(string); ok && strings.TrimSpace(message) != "" {
				object["content"] = message
			}
		}
	}
}

// communicateMessageFromArguments extracts the delivered message with the same
// normalization NormalizeCommunicateArguments replays — promote a
// JSON-object-string output, prefer message, then fall back to output.message —
// without the composition's marshal-then-decode round-trip. The map decode is
// the same one NormalizeCommunicateArguments starts with, so a value it rejects
// (a number outside float64) falls back to the plain extraction exactly as the
// composition does.
func communicateMessageFromArguments(raw json.RawMessage) string {
	var object map[string]any
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return CommunicateMessageFromArguments(raw)
	}
	return communicateMessageFromObject(object)
}

// communicateMessageFromObject extracts the message from a freshly decoded
// communicate argument object. It normalizes the object in place, then
// reproduces the struct decode that follows NormalizeCommunicateArguments's
// marshal: field names match case-insensitively, the last key in sorted order
// wins, and JSON null leaves the field unchanged.
func communicateMessageFromObject(object map[string]any) string {
	normalizeCommunicateObject(object)
	message, valid := communicateMessageField(object, "content", "contents", "message")
	if !valid {
		return ""
	}
	if message = strings.TrimSpace(message); message != "" {
		return message
	}
	if outputObject, ok := communicateLastField(object, "output").(map[string]any); ok {
		outputMessage, outputValid := communicateMessageField(outputObject, "message")
		if !outputValid {
			return ""
		}
		return strings.TrimSpace(outputMessage)
	}
	return ""
}

// communicateMessageField returns the message a struct decode of object reads
// from its case-insensitive message fields: the last key in sorted order wins,
// and JSON null leaves the field unchanged. valid is false when a matching
// field holds a non-string value, which fails the whole decode.
func communicateMessageField(object map[string]any, names ...string) (message string, valid bool) {
	resolved := make(map[string]string, len(names))
	for _, name := range names {
		var key string
		found := false
		var value string
		for candidate, raw := range object {
			if !strings.EqualFold(candidate, name) {
				continue
			}
			if raw == nil {
				continue
			}
			s, isString := raw.(string)
			if !isString {
				return "", false
			}
			if !found || candidate > key {
				key, value, found = candidate, s, true
			}
		}
		if found {
			resolved[name] = value
		}
	}
	for _, name := range names {
		if v := resolved[name]; v != "" {
			return v, true
		}
	}
	return "", true
}

// communicateLastField returns the value of the last case-insensitive match for
// name in sorted key order, matching a struct decode's field precedence.
func communicateLastField(object map[string]any, name string) any {
	var key string
	var selected any
	found := false
	for candidate, value := range object {
		if !strings.EqualFold(candidate, name) {
			continue
		}
		if !found || candidate > key {
			key, selected, found = candidate, value, true
		}
	}
	if !found {
		return nil
	}
	return selected
}

// EchoesAssistantText reports whether a communicate message repeats assistant
// text the reader has already been shown, ignoring surrounding whitespace. A
// model that streams its answer and then communicates the same content said
// one thing, so the echo is not rendered a second time. Text nobody was shown
// (empty or whitespace-only) can never be echoed.
//
// This is the single definition of "counts as a duplicate" for all three
// surfaces that display bare assistant text: the live projector
// (matchesLastAssistantMessage in internal/appprojector), the reload path
// below in projectTurn, and the non-interactive CLI printer (drainEventsHuman
// in cmd/evener). Turn scoping is the projector's own state, not part of this
// comparison.
func EchoesAssistantText(shown, message string) bool {
	shown = strings.TrimSpace(shown)
	return shown != "" && shown == strings.TrimSpace(message)
}

// AssistantEchoText reports the text a communicate delivery must repeat to be
// an echo of turn: the entry's last visible text run. A quiet yield or quiet
// companion entry shows no prose, so nothing of it can be echoed.
func AssistantEchoText(turn schema.Turn) string {
	if turn.QuietYield || turn.QuietCompanion {
		return ""
	}
	return lastTextRun(turn.Message.Content)
}

// lastTextRun is the text of the run the entry's last agentMessage shows:
// consecutive text parts, which metadata-only reasoning parts do not break.
// Surrounding whitespace never carries meaning here, so a trailing blank run
// falls back to the prose before it.
func lastTextRun(content []llm.ContentPart) string {
	for end := len(content); end > 0; {
		for end > 0 && content[end-1].Kind != llm.ContentText && !MetadataOnlyResponsesReasoning(content[end-1]) {
			end--
		}
		start := end
		for start > 0 && (content[start-1].Kind == llm.ContentText || MetadataOnlyResponsesReasoning(content[start-1])) {
			start--
		}
		var run strings.Builder
		for _, part := range content[start:end] {
			if part.Kind == llm.ContentText {
				run.WriteString(part.Text)
			}
		}
		if trimmed := strings.TrimSpace(run.String()); trimmed != "" {
			return trimmed
		}
		end = start
	}
	return ""
}

// HTMLDisplayMetadata projects the snapshot handle, never source or future private fields.
func HTMLDisplayMetadata(raw json.RawMessage) json.RawMessage {
	var display struct {
		Version int    `json:"version"`
		ID      string `json:"display_id"`
		Ref     string `json:"snapshot_ref"`
		Path    string `json:"path"`
		OID     string `json:"blob_oid"`
		Size    *int   `json:"size_bytes"`
	}
	if json.Unmarshal(raw, &display) != nil || display.Version != 1 || display.ID == "" || display.Ref == "" || display.Path == "" || display.OID == "" || display.Size == nil || *display.Size < 0 {
		return nil
	}
	result, _ := json.Marshal(display)
	return result
}

// ExitCodeFromToolState extracts a shell tool call's process exit code from
// its raw ToolState JSON snapshot (the "exit_code" field of shellToolResult,
// agent/session_tools_shell.go:483), so the live projector and transcript
// reload can both promote it onto the settled commandExecution item's typed
// ExitCode field (wire-honesty spec Part A). Returns nil when the snapshot is
// empty, unparseable, or simply omits the field (any non-shell tool) — the
// absence is honest, never fabricated as zero.
//
// The read itself belongs to the transcript package, which owns the failure
// rule this exit code feeds: an exit code read one way here and another way
// where the failure count is computed is a row whose glyph and whose tally
// disagree.
func ExitCodeFromToolState(raw json.RawMessage) *int64 {
	return transcript.ExitCodeFromToolState(raw)
}

// SettledToolStatus is the wire-honest terminal status for a settled
// commandExecution item: TurnStatusFailed when the tool result carries an
// error, TurnStatusCompleted otherwise. Both the live projector
// (EventToolCallEnd, internal/appprojector/appwire_projection.go) and reload
// (projectTurn's TurnToolResults case below) call this, so a settled item's
// Status agrees with its own Error field instead of unconditionally claiming
// "completed" regardless of outcome — previously clients had to infer error
// state by checking Error's presence instead of trusting Status.
func SettledToolStatus(isError bool) string {
	if isError {
		return appwire.TurnStatusFailed
	}
	return appwire.TurnStatusCompleted
}

// FailedTurnFallbackText is what a persisted turn failure reads as when it
// carries no diagnostic text of its own. Saying the turn failed without
// detail still beats the old behaviour, where the failure left no trace and
// the session read as a hang.
const FailedTurnFallbackText = "The turn failed."

// StampTurnFailure applies a persisted TurnFailure entry's terminal status and
// diagnostic to the reloaded turn that wraps it, so a reloaded failure carries
// the same status/error shape the live NotifyTurnCompleted did instead of the
// blanket "completed" every reloaded turn otherwise claims. Both bounded and
// whole-file reads call this, so the two paths cannot disagree. Non-failure
// entries are left untouched.
func StampTurnFailure(turn *appwire.Turn, entryTurn schema.Turn) {
	if turn == nil || entryTurn.Kind != schema.TurnFailure {
		return
	}
	turn.Status = appwire.TurnStatusFailed
	info := entryTurn.Error
	if info == nil {
		message := strings.TrimSpace(entryTurn.Message.Text())
		if message == "" {
			message = FailedTurnFallbackText
		}
		turn.Error = &appwire.TurnError{Message: message}
		return
	}
	turnError := &appwire.TurnError{
		Message: strings.TrimSpace(info.Message),
		Source:  info.Source,
		Title:   info.Title,
		Hint:    info.Hint,
	}
	if turnError.Message == "" {
		turnError.Message = FailedTurnFallbackText
	}
	if info.Cause != nil {
		turnError.Cause = &appwire.DiagnosticCause{
			Kind:     info.Cause.Kind,
			Provider: info.Cause.Provider,
			Model:    info.Cause.Model,
			Status:   info.Cause.Status,
		}
	}
	turn.Error = turnError
}

// StringifyToolContent returns transcript text for arbitrary tool result
// content.
func StringifyToolContent(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(data)
}

// DefaultImageProjector preserves the image media type without exposing bytes
// in transcript list responses.
func DefaultImageProjector(image llm.ImageData) appwire.InputItem {
	return appwire.InputItem{
		Type:      "input_image",
		MediaType: image.MediaType,
		Name:      "",
	}
}

// AddressedImageProjector is DefaultImageProjector plus the image's content
// address: the sha and size a reader fetches the bytes back by, from the
// transcript, over the hub's /s/<session>/images/<sha> route.
func AddressedImageProjector(image llm.ImageData) appwire.InputItem {
	item := DefaultImageProjector(image)
	if len(image.Data) == 0 {
		return item
	}
	item.Metadata = map[string]string{"sha": events.ImageSHA(image.Data), "size": strconv.Itoa(len(image.Data))}
	return item
}

// UserFacingTextForTurn concatenates a message's text parts the way
// Message.Text does, except parts flagged as machinery —
// llm.ContentPart.Machinery, the notifications the session manufactured for
// the model (e.g. the stored-attachment path note for a pasted image), which
// the live stream keeps out of the user bubble and reload must match.
// Filtering matches the flag alone, never the text shape: an unflagged part is
// the user's own words even when it is exactly a machinery block pasted
// verbatim. Entries written before the flag existed get their block-shaped
// parts flagged by transcript.DecodeEntry's migration before they reach here.
//
// hasFiles names a recorded turn that also carries non-inline attachments
// (schema.Turn.Files). A file-only turn has no user prose of its own — its
// bubble is the attachment list — so it projects an empty text instead of
// falling back to the machinery manifest the model reads. hasFiles false keeps
// the machinery-only fallback: a message whose only content is machinery (a
// cancelled-watches notice routed as steering) keeps its full text, because
// the live stream projects that text as-is and stripping it would delete the
// reloaded item outright. An image-bearing turn keeps its stripped text even
// when empty: the image is the bubble.
//
// Exported because agent's fork/edit surface (ForkSessionAtUserTurn) hands a
// stored turn's text back as editable input and must apply the same rule.
func UserFacingTextForTurn(msg llm.Message, hasFiles bool) string {
	var b strings.Builder
	hasInline := false
	for _, p := range msg.Content {
		if p.Kind == llm.ContentImage {
			hasInline = true
			continue
		}
		if p.Kind == llm.ContentText && p.Text != "" && !p.Machinery {
			b.WriteString(p.Text)
		}
	}
	if b.Len() == 0 && !hasInline && !hasFiles {
		return msg.Text()
	}
	return b.String()
}

// FilesFromTurn projects a turn's recorded attachments onto the wire shape.
// The path rides along because it names the upload on the host serving the
// thread; no raw bytes ever do.
func FilesFromTurn(files []schema.AttachedFile) []appwire.AttachedFile {
	if len(files) == 0 {
		return nil
	}
	out := make([]appwire.AttachedFile, 0, len(files))
	for _, file := range files {
		out = append(out, appwire.AttachedFile{
			Name:      file.Name,
			MediaType: file.MediaType,
			Size:      file.Size,
			SHA:       file.SHA,
			Path:      file.Path,
			Marker:    file.Marker,
		})
	}
	return out
}

// communicateRawFallbackMaxRunes bounds the raw-arguments fallback a healed
// communicate renders when repair cannot recover a message, mirroring the
// hub's resultLineMaxRunes limit (agent/transcript_render.go).
const communicateRawFallbackMaxRunes = 300

// communicateRawFallbackText renders a healed communicate's raw bytes for the
// no-message fallback exactly as the hub does: truncate to
// communicateRawFallbackMaxRunes runes, appending an ellipsis (so the result
// may be one rune longer), then collapse newlines to spaces and strip carriage
// returns — agent/transcript_render.go's oneLine(truncRunes(...)) order. The
// agent package cannot be imported here (it imports this package), so the
// mirror lives locally; keep it in step with the hub's helper.
func communicateRawFallbackText(s string) string {
	if r := []rune(s); len(r) > communicateRawFallbackMaxRunes {
		s = string(r[:communicateRawFallbackMaxRunes]) + "…"
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", "")
}

// ProjectTurnParts maps a typed transcript turn into AppWire transcript items
// and, for each item, a part index that names the item within its entry; no two
// items of an entry share one. For most kinds it is the index of the entry
// content part the item came from, and each content part projects at most one
// item. A kind that projects the whole entry as one item reports part 0. A
// memory-context entry is the
// exception: its one content part splits into a section per item, which
// report 0..n-1, so only part 0 there names a content part; never index
// Message.Content with a memory-context part. Hidden parts (an echoed
// communicate, empty text) still occupy their index, so a part's index never
// depends on its neighbours.
func ProjectTurnParts(turnID string, turnIndex int, turn schema.Turn, reg *ToolCallRegistry, imageProjector ImageProjector, outputImageProjector OutputImageProjector) ([]appwire.ThreadItem, []int) {
	var parts []int
	items := projectTurn(turnID, turnIndex, turn, reg, imageProjector, outputImageProjector, &parts)
	if parts == nil && len(items) == 1 {
		parts = []int{0}
	}
	invariant.Hold(len(parts) == len(items),
		"apptranscript: ProjectTurnParts reported %d parts for %d items (kind %s)", len(parts), len(items), turn.Kind)
	return items, parts
}

// ProjectEntryParts is ProjectTurnParts under the transcript read model's
// rules: a new-format entry (Format == schema.TurnFormatIdentity) projects
// its text runs, one reasoning item, its COMMUNICATE message and its NOTICE,
// hides its communicate call and status entries, and projects nothing for a
// fold copy. A legacy entry, and any new-format kind those rules leave
// alone, projects exactly as ProjectTurnParts does.
func ProjectEntryParts(turnID string, entryIndex int, turn schema.Turn, reg *ToolCallRegistry, imageProjector ImageProjector, outputImageProjector OutputImageProjector) (items []appwire.ThreadItem, parts []int) {
	if turn.Format != schema.TurnFormatIdentity {
		return ProjectTurnParts(turnID, entryIndex, turn, reg, imageProjector, outputImageProjector)
	}
	// A fold copy is model history for resume; the original it copies
	// already projected.
	if turn.OriginalOrdinal != nil {
		return nil, nil
	}
	switch turn.Kind {
	case schema.TurnAssistant:
		if reg == nil {
			reg = NewToolCallRegistry()
		}
		if reg.Names == nil {
			reg.Names = map[string]string{}
		}
		items = projectIdentityAssistant(turnID, entryIndex, turn, reg, &parts)
		markAcceptedAssistantReply(items, turnID, turn)
		for i := range items {
			if items[i].Authorship == nil {
				items[i].Authorship = ProjectAuthorship(turn.Authorship)
			}
		}
		return items, parts
	case schema.TurnCommunicate:
		// Ordinary forks retain the dedicated delivery. Only context-only
		// copies that omit it need reconstruction from the call and result.
		awaitingText, hasAwaitingText := "", false
		if reg != nil && turn.Communicate != nil {
			delete(reg.CommRawArgs, turn.Communicate.CallID)
			delete(reg.CommAuthorship, turn.Communicate.CallID)
			if reg.CommAwaitingText != nil {
				awaitingText, hasAwaitingText = reg.CommAwaitingText[turn.Communicate.CallID]
				delete(reg.CommAwaitingText, turn.Communicate.CallID)
			}
		}
		if item, ok := CommunicateItem(turnID, entryIndex, turn); ok {
			// A delivery whose message repeats the assistant text already shown
			// in this turn renders once, not twice — the index suppresses the
			// same echo (build.go's echoesAwaiting).
			// The repeat must be of the entry that announced the call; a later
			// textless round repeating an earlier round's text delivers its own
			// message.
			echoes := false
			if item.Text != "" {
				if hasAwaitingText {
					echoes = awaitingText != "" && EchoesAssistantText(awaitingText, item.Text)
				} else if reg != nil {
					echoes = turnID == reg.LastAssistantTurnID && EchoesAssistantText(reg.LastAssistantText, item.Text)
				}
			}
			if echoes {
				return nil, nil
			}
			return []appwire.ThreadItem{item}, []int{0}
		}
		return nil, nil
	case schema.TurnNotice:
		if item, ok := NoticeItem(turnID, entryIndex, turn); ok {
			return []appwire.ThreadItem{item}, []int{0}
		}
		return nil, nil
	case schema.TurnCompletion:
		// A status-only completion renders nothing (the native shape). A
		// completion carrying a message is the explanation of an unconfirmed
		// outcome - the only account of the settle that survives a reload -
		// so it renders as the turn's uncertain-outcome row.
		if item, ok := CompletionItem(turnID, entryIndex, turn); ok {
			return []appwire.ThreadItem{item}, []int{0}
		}
		return nil, nil
	case schema.TurnReopen:
		// These set the turn's status; they display nothing.
		return nil, nil
	default:
		return ProjectTurnParts(turnID, entryIndex, turn, reg, imageProjector, outputImageProjector)
	}
}

// projectTurn implements ProjectTurnParts. When parts is non-nil, the kinds that project
// one item per content part (assistant and tool results) record each item's
// part index in it.
func projectTurn(turnID string, turnIndex int, turn schema.Turn, reg *ToolCallRegistry, imageProjector ImageProjector, outputImageProjector OutputImageProjector, parts *[]int) (out []appwire.ThreadItem) {
	defer func() {
		markAcceptedAssistantReply(out, turnID, turn)
		if turn.Kind != schema.TurnTool && turn.Kind != schema.TurnToolResults {
			for i := range out {
				out[i].Authorship = ProjectAuthorship(turn.Authorship)
			}
		}
	}()
	// A persisted message has the entry's recorded instant, not a duration.
	defer func() {
		if turn.Timestamp.IsZero() {
			return
		}
		for i := range out {
			if out[i].Type == "userMessage" || out[i].Type == "agentMessage" || (out[i].Type == "steering" && out[i].Source == "user") {
				ms := turn.Timestamp.UnixMilli()
				out[i].StartedAt = &ms
			}
		}
	}()

	if imageProjector == nil {
		imageProjector = DefaultImageProjector
	}
	if reg == nil {
		reg = NewToolCallRegistry()
	}
	if reg.Names == nil {
		reg.Names = map[string]string{}
	}
	if reg.CommRawArgs == nil {
		reg.CommRawArgs = map[string]string{}
	}
	if reg.CommAuthorship == nil {
		reg.CommAuthorship = map[string]*schema.TranscriptAuthorship{}
	}
	if invariant.Enabled {
		// Every item ProjectTurnParts emits belongs to the turn it was asked to
		// project (TurnID == the turnID argument) and carries a non-empty id the
		// client can address it by. Each construction below sets TurnID: turnID
		// and an item_..._N id, so these hold across all turn kinds.
		defer func() {
			for _, item := range out {
				invariant.Hold(item.TurnID == turnID,
					"apptranscript: ProjectTurnParts item %q has TurnID %q, want %q", item.ID, item.TurnID, turnID)
				invariant.Hold(item.ID != "",
					"apptranscript: ProjectTurnParts emitted item with empty ID (type=%s, turnID=%s)", item.Type, turnID)
			}
		}()
	}
	switch turn.Kind {
	case schema.TurnCheckpoint, schema.TurnSummary:
		text := strings.TrimSpace(turn.Message.Text())
		if text == "" {
			return nil
		}
		return []appwire.ThreadItem{{
			Type:                 "systemMessage",
			ID:                   turnItemID("item_compaction_", turnIndex),
			TurnID:               turnID,
			TranscriptEntryIndex: turnIndex,
			Description:          CompactionDescription(string(turn.Kind)),
			Text:                 text,
			Status:               appwire.TurnStatusCompleted,
			EventKind:            appwire.ThreadItemEventKindCompaction,
		}}
	case schema.TurnModelSwitch:
		text := strings.TrimSpace(turn.Message.Text())
		if text == "" {
			return nil
		}
		return []appwire.ThreadItem{{
			Type:                 "systemMessage",
			ID:                   turnItemID("item_model_switch_", turnIndex),
			TurnID:               turnID,
			TranscriptEntryIndex: turnIndex,
			Description:          "Model switch",
			Text:                 text,
			Status:               appwire.TurnStatusCompleted,
			EventKind:            appwire.ThreadItemEventKindModelSwitch,
		}}
	case schema.TurnEnvironment, schema.TurnNotesContext:
		text := strings.TrimSpace(turn.Message.Text())
		if text == "" {
			return nil
		}
		id, description, eventKind := turnItemID("item_environment_", turnIndex), "Environment", appwire.ThreadItemEventKindEnvironment
		if turn.Kind == schema.TurnNotesContext {
			id, description, eventKind = turnItemID("item_notes_context_", turnIndex), "Shared notes", appwire.ThreadItemEventKindNotesContext
		}
		return []appwire.ThreadItem{{
			Type:                 "systemMessage",
			ID:                   id,
			TurnID:               turnID,
			TranscriptEntryIndex: turnIndex,
			Description:          description,
			Text:                 text,
			Status:               appwire.TurnStatusCompleted,
			EventKind:            eventKind,
		}}
	case schema.TurnMemoryContext:
		// Unlike the other context kinds, a memory-context body is preserved
		// exactly as recorded — boundary whitespace included — because the
		// client shows the complete original text when the index cannot be
		// decoded (spec: no content loss). An entirely empty body records
		// nothing and projects nothing.
		text := turn.Message.Text()
		if text == "" {
			return nil
		}
		items := memoryContextItems(turnID, turnIndex, text)
		// The message is one content part split into a section per item;
		// each section takes its own index so it names one item.
		for i := range items {
			recordPart(parts, i)
		}
		return items
	case schema.TurnFailure:
		// Unlike the marker kinds above, a failure with no text still renders:
		// the whole point of persisting it is that a returning reader can tell
		// a broken turn from an unanswered one (kata mcgh).
		text := strings.TrimSpace(turn.Message.Text())
		if turn.Error != nil && strings.TrimSpace(turn.Error.Message) != "" {
			text = strings.TrimSpace(turn.Error.Message)
		}
		if text == "" {
			text = FailedTurnFallbackText
		}
		return []appwire.ThreadItem{{
			Type:                 "systemMessage",
			ID:                   turnItemID("item_turn_failure_", turnIndex),
			TurnID:               turnID,
			TranscriptEntryIndex: turnIndex,
			Description:          "Turn failed",
			Text:                 text,
			Error:                text,
			Status:               appwire.TurnStatusFailed,
			EventKind:            appwire.ThreadItemEventKindError,
		}}
	case schema.TurnHookCompleted:
		// The reload counterpart of the live projector's hook_completed
		// systemMessage. The typed exit code rides ThreadItem.ExitCode, which
		// is what Settings → Transcript's two hook-exit toggles split on —
		// without this case they governed nothing at all after a reload
		// (kata qm9y).
		text := strings.TrimSpace(turn.Message.Text())
		if turn.Hook != nil && text == "" {
			text = turn.Hook.Announcement()
		}
		if text == "" {
			return nil
		}
		item := appwire.ThreadItem{
			Type:                 "systemMessage",
			ID:                   turnItemID("item_hook_", turnIndex),
			TurnID:               turnID,
			TranscriptEntryIndex: turnIndex,
			Description:          "Hook",
			Text:                 text,
			Status:               appwire.TurnStatusCompleted,
			EventKind:            appwire.ThreadItemEventKindHookCompleted,
		}
		// Absent, never a fabricated zero: a nil ExitCode means this entry
		// records no code, which the normal-only toggle deliberately hides.
		if turn.Hook != nil {
			code := int64(turn.Hook.ExitCode)
			item.ExitCode = &code
		}
		return []appwire.ThreadItem{item}
	case schema.TurnUserInput:
		images := ImagesFromContent(turn.Message.Content, imageProjector)
		files := FilesFromTurn(turn.Files)
		return []appwire.ThreadItem{{
			Actor:                projectedActor(turn.Actor),
			Type:                 "userMessage",
			ID:                   turnItemID("item_user_", turnIndex),
			TurnID:               turnID,
			TranscriptEntryIndex: turnIndex,
			Text:                 UserFacingTextForTurn(turn.Message, len(files) > 0),
			Images:               images,
			Files:                files,
			Status:               appwire.TurnStatusCompleted,
			ClientMutationID:     turn.ClientMutationID,
			Observation:          answerObservation(turnID, turn),
		}}
	case schema.TurnSteering:
		if turn.GoalContinuation != nil {
			return []appwire.ThreadItem{{
				Type:                 "systemMessage",
				ID:                   turnItemID("item_goal_continuation_", turnIndex),
				TurnID:               turnID,
				TranscriptEntryIndex: turnIndex,
				Description:          "Goal",
				Text:                 turn.GoalContinuation.Text,
				Status:               appwire.TurnStatusCompleted,
			}}
		}
		images := ImagesFromContent(turn.Message.Content, imageProjector)
		files := FilesFromTurn(turn.Files)
		text := UserFacingTextForTurn(turn.Message, len(files) > 0)
		if text == "" && len(images) > 0 {
			text = ImagePlaceholder(len(images))
		}
		return []appwire.ThreadItem{{
			Type:   "steering",
			Actor:  projectedActor(turn.Actor),
			ID:     turnItemID("item_steering_", turnIndex),
			TurnID: turnID,
			Text:   text,
			Images: images,
			Files:  files,
			Status: appwire.TurnStatusCompleted,
			// SteeringSource persists who sent the steering (issue #24):
			// "user" reaches the web UI so reload renders human-sent
			// steering as a user message, matching the live path.
			Source:               turn.SteeringSource,
			SteeringKind:         turn.SteeringKind,
			ClientMutationID:     turn.ClientMutationID,
			ConversationInputIDs: append([]string(nil), turn.ConversationInputIDs...),
			Observation:          answerObservation(turnID, turn),
		}}
	case schema.TurnAssistant:
		var items []appwire.ThreadItem
		var quietTexts []string
		// lastAssistantText feeds EchoesAssistantText: a communicate tool call
		// whose message echoes the assistant text already shown in this turn is
		// rendered once, not twice. Reload must collapse the echo the same way
		// the live projector does.
		var lastAssistantText string
		for i, part := range turn.Message.Content {
			switch part.Kind {
			case llm.ContentText:
				if part.Text != "" {
					if turn.QuietYield {
						if trimmed := strings.TrimSpace(part.Text); trimmed != "" {
							quietTexts = append(quietTexts, trimmed)
						}
						continue
					}
					if turn.QuietCompanion {
						// The producer stamped this prose as the companion of a
						// quiet communicate call in the same round. The quiet
						// yield notice shows instead of a chat bubble.
						continue
					}
					item := appwire.ThreadItem{
						Type:       "agentMessage",
						ID:         turnPartItemID("item_assistant_", turnIndex, i),
						TurnID:     turnID,
						Authorship: ProjectAuthorship(turn.Authorship),
						Text:       part.Text,
						Status:     appwire.TurnStatusCompleted,
					}
					items = append(items, item)
					recordPart(parts, i)
					lastAssistantText = strings.TrimSpace(part.Text)
				}
			case llm.ContentThinking:
				if part.Thinking != nil && part.Thinking.Text != "" {
					items = append(items, appwire.ThreadItem{
						Type:   "reasoning",
						ID:     turnPartItemID("item_reasoning_", turnIndex, i),
						TurnID: turnID,
						Text:   part.Thinking.Text,
						Status: appwire.TurnStatusCompleted,
					})
					recordPart(parts, i)
				}
			case llm.ContentRedThinking:
				items = append(items, appwire.ThreadItem{
					Type:   "reasoning",
					ID:     turnPartItemID("item_reasoning_", turnIndex, i),
					TurnID: turnID,
					Text:   redactedThinkingText,
					Status: appwire.TurnStatusCompleted,
				})
				recordPart(parts, i)
			case llm.ContentWebSearch:
				if part.WebSearch == nil {
					continue
				}
				items = append(items, webSearchItem(turnID, turnIndex, i, part.WebSearch))
				recordPart(parts, i)
			case llm.ContentToolCall:
				if part.ToolCall == nil {
					continue
				}
				reg.Names[part.ToolCall.ID] = part.ToolCall.Name
				if IsCommunicateTool(part.ToolCall.Name, turn.ResultToolName) {
					// Defer ALL communicate messages to the paired tool result.
					// The assistant turn alone cannot disambiguate: a valid-JSON
					// communicate rejected at prevalidation (PrevalOnly) has the
					// same Arguments shape as one that will execute and succeed;
					// a malformed communicate (Arguments={}, RawArguments set)
					// may be rejected OR healed-and-executed. The result turn
					// carries the IsError/PrevalOnly status that disambiguates,
					// so seed CommRawArgs with the faithful sent bytes (raw for
					// malformed, parsed for valid-JSON) and render nothing here.
					// The result turn renders successful calls as agentMessages
					// (recovered from CommRawArgs) and rejected calls
					// (IsError&&PrevalOnly) as failed commandExecution items.
					// This makes live and reload agree: both defer, both render
					// the same item at the result turn.
					reg.CommRawArgs[part.ToolCall.ID] = part.ToolCall.SentArguments()
					reg.CommAuthorship[part.ToolCall.ID] = turn.Authorship.Clone()
					continue
				}
				items = append(items, toolCallItem(turnID, turnIndex, i, turn))
				recordPart(parts, i)
			}
		}
		if turn.QuietYield {
			if item, qpart, ok := quietYieldAssistantItem(turnID, turnIndex, turn, quietTexts); ok {
				items = append(items, item)
				recordPart(parts, qpart)
			}
			return items
		}
		// Only record non-empty assistant text, mirroring the live projector's
		// recordAssistantMessage (which returns early on empty text). A text-less
		// ASSISTANT record must not zero LastAssistantText: doing so lets a later
		// healed communicate echo the text of a PREVIOUS turn and renders a
		// duplicate agentMessage on reload that live suppressed. The turnID scopes
		// the echo check below so a cross-turn message is still rendered.
		if lastAssistantText != "" {
			reg.noteAssistantText(lastAssistantText, turnID, turnIndex)
		}
		return items
	case schema.TurnTool, schema.TurnToolResults:
		var items []appwire.ThreadItem
		resultOrdinal := -1
		for i, part := range turn.Message.Content {
			if part.Kind != llm.ContentToolResult || part.ToolResult == nil {
				continue
			}
			resultOrdinal++
			name := part.ToolResult.Name
			if name == "" {
				name = reg.Names[part.ToolResult.ToolCallID]
			}
			quiet := IsQuietCommunicate(part.ToolResult)
			if IsCommunicateTool(name, turn.ResultToolName) || quiet {
				first := len(items)
				// A rejected communicate (IsError=true, PrevalOnly=true) was
				// never executed — live suppresses it entirely (no
				// EventCommunicate). Render the raw bytes as a tool/error item,
				// not an agentMessage, so the user does not see an "assistant
				// message" the assistant never said. A runtime failure
				// (IsError=true, PrevalOnly=false) executed and returned an
				// error; its raw bytes are not the delivered message, so do not
				// surface them.
				if part.ToolResult.IsError && part.ToolResult.PrevalOnly {
					if rawArgs, ok := reg.CommRawArgs[part.ToolResult.ToolCallID]; ok {
						item := appwire.ThreadItem{
							Type:          "commandExecution",
							ID:            turnPartItemID("item_tool_result_", turnIndex, i),
							TurnID:        turnID,
							RoundID:       turn.RoundID,
							ToolName:      name,
							CallID:        part.ToolResult.ToolCallID,
							ArgumentsJSON: rawArgs,
							Status:        appwire.TurnStatusFailed,
							PrevalOnly:    true,
							Error:         StringifyToolContent(part.ToolResult.Content),
						}
						if !turn.Timestamp.IsZero() {
							ms := turn.Timestamp.UnixMilli()
							item.CompletedAt = &ms
						}
						items = append(items, item)
						recordPart(parts, i)
					}
				}
				// A healed communicate (IsError=false) delivered its message
				// live. The durable record stores Arguments={} + RawArguments,
				// so CommunicateMessageFromArguments returns "". Recover the
				// delivered message by repairing RawArguments with the same
				// RepairJSON machinery the live path used (read-only reuse via
				// argrepair), then extract the message — reload then renders
				// the same text live delivered.
				if !part.ToolResult.IsError && !quiet {
					if rawArgs, ok := reg.CommRawArgs[part.ToolResult.ToolCallID]; ok && rawArgs != "" {
						repaired := argrepair.RepairJSON([]byte(rawArgs))
						// Scope the echo check to the logical turn that
						// showed the text, mirroring the live projector's
						// matchesLastAssistantMessage: an echo only counts
						// within the turn it repeats. A cross-turn healed
						// communicate with the same text is a genuine
						// message, not an echo.
						msg := communicateMessageFromArguments(repaired)
						if msg != "" && (turnID != reg.LastAssistantTurnID || !EchoesAssistantText(reg.LastAssistantText, msg)) {
							items = append(items, appwire.ThreadItem{
								Type:    "agentMessage",
								ID:      turnPartItemID("item_assistant_", turnIndex, i),
								TurnID:  turnID,
								RoundID: turn.RoundID,
								CallID:  part.ToolResult.ToolCallID,
								Text:    msg,
								Status:  appwire.TurnStatusCompleted,
							})
							recordPart(parts, i)
						} else if msg == "" && strings.TrimSpace(rawArgs) != "" && !CommunicateArgumentsWithoutMessage(json.RawMessage(rawArgs)) {
							// Repair recovered no message (the healed bytes
							// carry neither "message" nor output.message, or
							// could not be repaired at all). Mirror the hub's
							// raw-arguments fallback
							// (agent/transcript_render.go
							// writeResultToolMessage): surface the bounded raw
							// bytes the model sent instead of dropping the call
							// silently.
							items = append(items, appwire.ThreadItem{
								Type:    "agentMessage",
								ID:      turnPartItemID("item_assistant_", turnIndex, i),
								TurnID:  turnID,
								RoundID: turn.RoundID,
								CallID:  part.ToolResult.ToolCallID,
								Text:    communicateRawFallbackText(rawArgs),
								Status:  appwire.TurnStatusCompleted,
							})
							recordPart(parts, i)
						}
					}
				}
				if quiet {
					note := schema.QuietCommunicateNote(part.ToolResult.ToolState)
					commentary := schema.QuietCommunicateCommentary(part.ToolResult.ToolState)
					authorship := reg.CommAuthorship[part.ToolResult.ToolCallID]
					if item, ok := quietYieldSystemItem(turnID, turnIndex, i, turn, part.ToolResult.ToolCallID, note, commentary, authorship); ok {
						items = append(items, item)
						recordPart(parts, i)
					}
				}
				for j := first; j < len(items); j++ {
					if items[j].Authorship == nil {
						items[j].Authorship = ProjectAuthorship(reg.CommAuthorship[part.ToolResult.ToolCallID])
					}
				}
				delete(reg.CommAuthorship, part.ToolResult.ToolCallID)
				delete(reg.Names, part.ToolResult.ToolCallID)
				delete(reg.CommRawArgs, part.ToolResult.ToolCallID)
				delete(reg.CommAwaitingText, part.ToolResult.ToolCallID)
				continue
			}
			raw := part.ToolResult.ToolState
			if ev, ok := matchingCodeCallEvidence(turn.CodeCalls.Slice(), part.ToolResult.ToolCallID, resultOrdinal); ok {
				raw = attachCodeCallEvidence(raw, ev)
			}
			item := appwire.ThreadItem{
				Type:     "commandExecution",
				ID:       turnPartItemID("item_tool_result_", turnIndex, i),
				TurnID:   turnID,
				ToolName: name,
				CallID:   part.ToolResult.ToolCallID,
				Status:   SettledToolStatus(part.ToolResult.IsError),
				Raw:      raw,
				ExitCode: ExitCodeFromToolState(part.ToolResult.ToolState),
			}
			// The entry's recorded timestamp is the server truth for when the
			// result landed (issue #37); a zero timestamp mints no stamp. The
			// matching StartedAt rides the earlier assistant entry's item; the
			// client merges the two by call id.
			if !turn.Timestamp.IsZero() {
				ms := turn.Timestamp.UnixMilli()
				item.CompletedAt = &ms
			}
			if part.ToolResult.IsError {
				item.Error = StringifyToolContent(part.ToolResult.Content)
				item.PrevalOnly = part.ToolResult.PrevalOnly
			} else if name != "display_html" {
				item.Output = StringifyToolContent(part.ToolResult.Content)
			}
			if name == "display_html" {
				item.Raw = nil
				item.ExitCode = nil
				if !part.ToolResult.IsError {
					item.Raw = HTMLDisplayMetadata(part.ToolResult.ToolState)
				}
			} else if outputImageProjector != nil {
				item.OutputImages = outputImageProjector(part.ToolResult)
			}
			items = append(items, item)
			recordPart(parts, i)
		}
		return items
	default:
		return nil
	}
}

// matchingCodeCallEvidence finds the CodeCallEvidence belonging to the tool
// result identified by callID and 0-based tool-result ordinal. Callers treat
// the returned value as read-only (slices alias codeCalls).
func matchingCodeCallEvidence(codeCalls []schema.CodeCallEvidence, callID string, resultOrdinal int) (schema.CodeCallEvidence, bool) {
	var firstIDMatch, firstUnnamedMatch *schema.CodeCallEvidence
	for i := range codeCalls {
		ev := &codeCalls[i]
		if callID != "" && ev.OuterCallID == callID {
			if ev.ResultOrdinal == resultOrdinal {
				return *ev, true
			}
			if firstIDMatch == nil {
				firstIDMatch = ev
			}
		} else if ev.OuterCallID == "" && ev.ResultOrdinal == resultOrdinal && firstUnnamedMatch == nil {
			firstUnnamedMatch = ev
		}
	}
	if firstIDMatch != nil {
		return *firstIDMatch, true
	}
	if firstUnnamedMatch != nil {
		return *firstUnnamedMatch, true
	}
	return schema.CodeCallEvidence{}, false
}

// attachCodeCallEvidence embeds ev under the "code_call" key of a tool item's
// Raw JSON payload while preserving any existing ToolState fields.
func attachCodeCallEvidence(existing json.RawMessage, ev schema.CodeCallEvidence) json.RawMessage {
	encodedEv, err := json.Marshal(ev)
	if err != nil {
		return existing
	}
	obj := map[string]json.RawMessage{}
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &obj); err != nil || obj == nil {
			obj = map[string]json.RawMessage{"tool_state": existing}
		}
	}
	obj["code_call"] = encodedEv
	merged, err := json.Marshal(obj)
	if err != nil {
		return existing
	}
	return merged
}

// answerObservation exposes only admission's recorded relationship. Older
// inputs have no link, even if their surrounding history looks like an answer.
//
// ResolvedAskCalls is the CAPTURE admission recorded for this input
// (schema.Turn.AskResolution): which ask_user calls, by execution turn AND call
// id, admission had resolved when the input was admitted. It is not a record
// of which calls this reply cleared - two fenced replies admitted against the
// same pending revision carry the same capture and only one settles them.
// Several calls in one execution share one AnswerToTurnIDs link, so this list
// is the only evidence that names a call (#6323).
//
// It rides the observation only where a link is already recorded: a removal of
// the observation is how consumers recognize "not an answer input". A turn
// that records no link (one admitted before the evidence existed, or a fenced
// steer answering a call in its own still-active execution, which admission
// will not link) keeps none, and the client's composed-reply shape fallback
// covers it as before. The converse does not hold: an UNFENCED whole-set
// answer can record turn links without a capture, so a consumer must not read
// the presence of a link as the presence of this list.
//
// ResolvedAskLegacyCount is the population ResolvedAskCalls cannot express:
// admission also consumed this many questions it could not name, restored from
// records that predate call ids. Their headers never reach the wire, so a
// client attributing a composed answer line by header must treat a nonzero
// count as unattributable (#6323).
func answerObservation(turnID string, turn schema.Turn) *appwire.SessionObservationMetadata {
	if len(turn.AnswerToTurnIDs) == 0 {
		return nil
	}
	observation := &appwire.SessionObservationMetadata{
		TurnID: turnID, AnswerToTurnIDs: append([]string(nil), turn.AnswerToTurnIDs...),
		CausalKnown: turn.CausalKnown, Causal: turn.Causal,
	}
	if turn.AskResolution != nil {
		observation.ResolvedAskCalls = append([]appwire.PendingAskCall(nil), turn.AskResolution.Calls...)
		observation.ResolvedAskLegacyCount = turn.AskResolution.LegacyCount
	}
	return observation
}

// projectIdentityAssistant projects a new-format ASSISTANT entry the way live
// displays it: one agentMessage per maximal run of consecutive text parts,
// keyed by the run's first part, and one reasoning item for the whole entry,
// keyed by its first thinking part. A communicate call projects nothing: its
// COMMUNICATE entry carries the delivered message and consumes any pending
// reconstruction. Inherited calls without that entry defer to their result,
// because delegate context copies exclude transcript-only entries. Every item
// names the entry's round.
func projectIdentityAssistant(turnID string, turnIndex int, turn schema.Turn, reg *ToolCallRegistry, parts *[]int) []appwire.ThreadItem {
	var items []appwire.ThreadItem
	var lastAssistantText string
	var quietTexts []string
	reasoningPart, reasoningText := identityReasoning(turn.Message.Content)
	var run strings.Builder
	runStart := -1
	flushRun := func() {
		if runStart >= 0 && run.Len() > 0 {
			if turn.QuietYield {
				if trimmed := strings.TrimSpace(run.String()); trimmed != "" {
					quietTexts = append(quietTexts, trimmed)
				}
				run.Reset()
				runStart = -1
				return
			}
			if turn.QuietCompanion {
				// The producer stamped this prose as the companion of a quiet
				// communicate call in the same round.
				run.Reset()
				runStart = -1
				return
			}
			item := appwire.ThreadItem{
				Type:       "agentMessage",
				ID:         turnPartItemID("item_assistant_", turnIndex, runStart),
				TurnID:     turnID,
				RoundID:    turn.RoundID,
				Authorship: ProjectAuthorship(turn.Authorship),
				Text:       run.String(),
				Status:     appwire.TurnStatusCompleted,
			}
			// A persisted message has the entry's recorded instant.
			if !turn.Timestamp.IsZero() {
				ms := turn.Timestamp.UnixMilli()
				item.StartedAt = &ms
			}
			items = append(items, item)
			recordPart(parts, runStart)
			lastAssistantText = strings.TrimSpace(run.String())
		}
		run.Reset()
		runStart = -1
	}
	for i, part := range turn.Message.Content {
		if part.Kind == llm.ContentText {
			if runStart < 0 {
				runStart = i
			}
			run.WriteString(part.Text)
			continue
		}
		if MetadataOnlyResponsesReasoning(part) {
			continue
		}
		flushRun()
		switch part.Kind {
		case llm.ContentThinking, llm.ContentRedThinking:
			if i == reasoningPart && reasoningText != "" {
				items = append(items, appwire.ThreadItem{
					Type:   "reasoning",
					ID:     turnPartItemID("item_reasoning_", turnIndex, i),
					TurnID: turnID,
					Text:   reasoningText,
					Status: appwire.TurnStatusCompleted,
				})
				recordPart(parts, i)
			}
		case llm.ContentWebSearch:
			if part.WebSearch == nil {
				continue
			}
			items = append(items, webSearchItem(turnID, turnIndex, i, part.WebSearch))
			recordPart(parts, i)
		case llm.ContentToolCall:
			if part.ToolCall == nil {
				continue
			}
			reg.Names[part.ToolCall.ID] = part.ToolCall.Name
			if IsCommunicateTool(part.ToolCall.Name, turn.ResultToolName) {
				if reg.CommAwaitingText == nil {
					reg.CommAwaitingText = map[string]string{}
				}
				reg.CommAwaitingText[part.ToolCall.ID] = AssistantEchoText(turn)
				if turn.Authorship != nil {
					if reg.CommRawArgs == nil {
						reg.CommRawArgs = map[string]string{}
					}
					if reg.CommAuthorship == nil {
						reg.CommAuthorship = map[string]*schema.TranscriptAuthorship{}
					}
					// The result projects the quiet yield notice or the
					// delivered message, and both need the announcing entry's
					// authorship. Only inherited calls defer their delivered
					// message bytes to the result; a non-inherited entry's
					// message is already visible as the entry's own text.
					if turn.Authorship.Inherited {
						reg.CommRawArgs[part.ToolCall.ID] = part.ToolCall.SentArguments()
					}
					reg.CommAuthorship[part.ToolCall.ID] = turn.Authorship.Clone()
				}
				continue
			}
			items = append(items, toolCallItem(turnID, turnIndex, i, turn))
			recordPart(parts, i)
		}
	}
	flushRun()
	if turn.QuietYield {
		if item, qpart, ok := quietYieldAssistantItem(turnID, turnIndex, turn, quietTexts); ok {
			items = append(items, item)
			recordPart(parts, qpart)
		}
	} else if lastAssistantText != "" {
		reg.noteAssistantText(lastAssistantText, turnID, turnIndex)
	}
	for i := range items {
		items[i].RoundID = turn.RoundID
	}
	return items
}

func quietYieldAssistantItem(turnID string, turnIndex int, turn schema.Turn, textParts []string) (appwire.ThreadItem, int, bool) {
	fullText := strings.Join(textParts, "\n\n")
	note := schema.NormalizeQuietNote(fullText)
	commentary := ""
	if fullText != "" && fullText != note {
		commentary = fullText
	}
	// Synthetic assistant quiet-yield notice always lands after all loop-emitted
	// content parts so item positions stay strictly ascending for transcriptindex
	// binary search even when text preceded thinking.
	part := len(turn.Message.Content)
	item, ok := quietYieldSystemItem(turnID, turnIndex, part, turn, "", note, commentary, turn.Authorship)
	return item, part, ok
}

func quietYieldSystemItem(turnID string, turnIndex, part int, turn schema.Turn, callID, note, commentary string, authorship *schema.TranscriptAuthorship) (appwire.ThreadItem, bool) {
	item, ok := SystemMessage(QuietYieldAnnouncement(note, commentary), turnPartItemID(quietYieldItemIDPrefix, turnIndex, part), turnID)
	if !ok {
		return appwire.ThreadItem{}, false
	}
	item.RoundID = turn.RoundID
	item.CallID = callID
	item.Authorship = ProjectAuthorship(authorship)
	if !turn.Timestamp.IsZero() {
		ms := turn.Timestamp.UnixMilli()
		item.CompletedAt = &ms
	}
	return item, true
}

func (r *ToolCallRegistry) noteAssistantText(text, turnID string, entryIndex int) {
	r.LastAssistantText = text
	r.LastAssistantTurnID = turnID
	r.LastAssistantEntry = entryIndex
}

// redactedThinkingText stands in for a redacted-thinking part's content.
const redactedThinkingText = "[redacted thinking]"

// MetadataOnlyResponsesReasoning reports whether a reasoning part is invisible
// to the transcript and leaves surrounding text in the same run. Responses
// native parts and signature-only Google thought steps are both invisible.
func MetadataOnlyResponsesReasoning(part llm.ContentPart) bool {
	t := part.Thinking
	return part.Kind == llm.ContentThinking && t != nil && t.Text == "" && len(t.Summary) == 0 && t.EncryptedContent == "" &&
		(len(t.ResponsesContentParts) != 0 || len(t.ResponsesSummaryParts) != 0 || t.GoogleInteraction || t.Signature != "")
}

// identityReasoning returns the index of the entry's first thinking or
// redacted-thinking part (-1 when there is none) and the entry's reasoning
// text: each thinking part's Text, or its Summary when Text is empty, and
// redactedThinkingText for a redacted part, joined with blank lines.
func identityReasoning(content []llm.ContentPart) (int, string) {
	first := -1
	var texts []string
	for i, part := range content {
		if (part.Kind != llm.ContentThinking && part.Kind != llm.ContentRedThinking) || MetadataOnlyResponsesReasoning(part) {
			continue
		}
		if first < 0 {
			first = i
		}
		if part.Kind == llm.ContentRedThinking {
			texts = append(texts, redactedThinkingText)
			continue
		}
		if part.Thinking == nil {
			continue
		}
		text := part.Thinking.Text
		if text == "" {
			text = strings.Join(part.Thinking.Summary, "\n\n")
		}
		if text != "" {
			texts = append(texts, text)
		}
	}
	return first, strings.Join(texts, "\n\n")
}

// webSearchItem projects a provider-native web-search part through the
// web_search tool card.
func webSearchItem(turnID string, turnIndex, part int, ws *llm.WebSearchData) appwire.ThreadItem {
	query, results := WebSearchProjection(ws)
	args := "{}"
	if query != "" {
		if encoded, err := json.Marshal(map[string]string{"query": query}); err == nil {
			args = string(encoded)
		}
	}
	return appwire.ThreadItem{
		Type:          "commandExecution",
		ID:            turnPartItemID("item_websearch_", turnIndex, part),
		TurnID:        turnID,
		ToolName:      "web_search",
		ArgumentsJSON: args,
		Output:        results,
		Status:        appwire.TurnStatusCompleted,
	}
}

// toolCallItem projects the tool call at content part part of an ASSISTANT
// entry as an in-progress tool item; its result settles it.
func toolCallItem(turnID string, turnIndex, part int, turn schema.Turn) appwire.ThreadItem {
	call := turn.Message.Content[part].ToolCall
	// Rejected call: show raw bytes, skip intent (mirrors #2162).
	argumentsJSON := call.SentArguments()
	description := ""
	// Suppress intent when RawArguments is set (invalid JSON) OR when the
	// arguments exceed the size cap (oversized valid JSON is rejected by
	// ValidateRawArguments on the live path, which suppresses Description
	// there). The durable record only sets RawArguments for !json.Valid, so
	// oversized valid JSON has RawArguments="" and would otherwise show
	// intent on reload.
	if call.RawArguments == "" && argrepair.ValidateRawArguments([]byte(call.WireArguments())) == nil {
		description = schema.ToolIntent(call.Arguments)
	}
	item := appwire.ThreadItem{
		Type:          "commandExecution",
		ID:            turnPartItemID("item_tool_", turnIndex, part),
		TurnID:        turnID,
		ToolName:      call.Name,
		CallID:        call.ID,
		ArgumentsJSON: argumentsJSON,
		Description:   description,
		Status:        appwire.TurnStatusInProgress,
	}
	if p := turn.ConversationProvenance; call.Name == "ask_user" && p != nil {
		item.ConversationProvenance = &appwire.ConversationOutputProvenance{Version: p.Version, InstanceID: p.InstanceID,
			RunGeneration: p.RunGeneration, RequestID: p.RequestID, FrontierID: p.FrontierID, SourceItemID: item.ID}
	}
	// The entry's recorded timestamp is the server truth for when the call
	// was issued (issue #37); a zero timestamp mints no stamp.
	if !turn.Timestamp.IsZero() {
		ms := turn.Timestamp.UnixMilli()
		item.StartedAt = &ms
	}
	return item
}

// recordPart appends a projected item's part index when the caller asked for
// part indices.
func recordPart(parts *[]int, part int) {
	if parts != nil {
		*parts = append(*parts, part)
	}
}

// webSearchRaw captures the provider-native web-search payload shapes evener's
// adapters store in WebSearchData.Raw: OpenAI's web_search_call (action.query),
// Anthropic's server_tool_use (input.query) and web_search_tool_result
// (content[]), and Gemini's grounding metadata (webSearchQueries +
// groundingChunks[]).
type webSearchRaw struct {
	Action           struct{ Query string } `json:"action"`
	Input            struct{ Query string } `json:"input"`
	WebSearchQueries []string               `json:"webSearchQueries"` //nolint:tagliatelle // Gemini grounding-metadata wire field name (camelCase, fixed by the Gemini API).
	GroundingChunks  []struct {
		Web struct {
			URI   string `json:"uri"`
			Title string `json:"title"`
		} `json:"web"`
	} `json:"groundingChunks"` //nolint:tagliatelle // Gemini grounding-metadata wire field name (camelCase, fixed by the Gemini API).
	Content []struct {
		Type  string `json:"type"`
		URL   string `json:"url"`
		Title string `json:"title"`
	} `json:"content"`
}

// WebSearchProjection derives a display query and newline-separated result
// lines ("Title — URL") from a provider-native web-search content part, so it
// can render through the existing web_search tool card. Citation sources win
// over the raw payload, which historical generateContent parts still carry.
// Unrecognized payloads still yield the part's Query, keeping the search
// visible.
func WebSearchProjection(ws *llm.WebSearchData) (query string, results string) {
	if ws == nil {
		return "", ""
	}
	query = strings.TrimSpace(ws.Query)
	var raw webSearchRaw
	if len(ws.Raw) > 0 {
		_ = json.Unmarshal(ws.Raw, &raw)
	}
	if query == "" {
		query = envvars.FirstNonEmpty(raw.Action.Query, raw.Input.Query, strings.Join(raw.WebSearchQueries, "; "))
	}
	var lines []string
	if len(ws.Sources) > 0 {
		for _, s := range ws.Sources {
			if line := webSearchResultLine(s.Title, s.URL); line != "" {
				lines = append(lines, line)
			}
		}
		return query, strings.Join(lines, "\n")
	}
	for _, chunk := range raw.GroundingChunks {
		if line := webSearchResultLine(chunk.Web.Title, chunk.Web.URI); line != "" {
			lines = append(lines, line)
		}
	}
	for _, c := range raw.Content {
		if c.Type != "" && c.Type != "web_search_result" {
			continue
		}
		if line := webSearchResultLine(c.Title, c.URL); line != "" {
			lines = append(lines, line)
		}
	}
	return query, strings.Join(lines, "\n")
}

func webSearchResultLine(title, url string) string {
	title = strings.TrimSpace(title)
	url = strings.TrimSpace(url)
	switch {
	case title != "" && url != "":
		return title + " — " + url
	case title != "":
		return title
	default:
		return url
	}
}

// ImagesFromContent maps image content parts into AppWire image items.
func ImagesFromContent(parts []llm.ContentPart, imageProjector ImageProjector) []appwire.InputItem {
	if imageProjector == nil {
		imageProjector = DefaultImageProjector
	}
	var images []appwire.InputItem
	for _, part := range parts {
		if part.Kind != llm.ContentImage || part.Image == nil || len(part.Image.Data) == 0 {
			continue
		}
		images = append(images, imageProjector(*part.Image))
	}
	return images
}

// ItemTurnProjection is a persisted logical-turn projection plus the absolute
// ordinal the next live turn must reserve. NextEntry counts the optional
// prelude and every logical group, including groups that emitted no items and
// therefore do not appear in Turns.
type ItemTurnProjection struct {
	Turns     []appwire.Turn
	NextEntry uint64
	// Entries is the number of entry lines projected over, transcript-only
	// ones included: the highest entry index the transcript holds.
	Entries int
}

// ItemTurnProjectionFromFile projects a transcript and returns both its
// visible logical turns and the absolute next entry ordinal.
func ItemTurnProjectionFromFile(path string, maxLineBytes int, project EntryProjector) (ItemTurnProjection, error) {
	return itemTurnProjectionFromFileContext(context.Background(), path, maxLineBytes, project)
}

func itemTurnProjectionFromFileContext(ctx context.Context, path string, maxLineBytes int, project EntryProjector) (ItemTurnProjection, error) {
	var acc logicalTurnAccumulator
	entryIndex := 0
	header, err := scanSemanticTranscriptContext(ctx, path, maxLineBytes, func(raw json.RawMessage) error {
		entry, decodeErr := transcript.DecodeEntry(raw)
		if decodeErr != nil {
			// The scanner already strictly validated every entry it admits,
			// so this cannot arise from durable bytes. Returning the error
			// (rather than skipping the entry) keeps a partial read from
			// silently dropping history.
			return fmt.Errorf("decode transcript entry: %w", decodeErr)
		}
		entryIndex++
		appendProjectedEntry(&acc, project, entry.Turn, entryIndex)
		return ctx.Err()
	})
	if err != nil {
		return ItemTurnProjection{}, err
	}
	if err := ctx.Err(); err != nil {
		return ItemTurnProjection{}, err
	}
	launchPrompt := ""
	if strings.TrimSpace(header.SystemPrompt) == "" {
		launchPrompt = schema.LaunchSystemPromptBesideTranscript(path)
	}
	projection, err := groupedAppTurnProjection(&acc, header, launchPrompt)
	if ctx.Err() != nil {
		return ItemTurnProjection{}, ctx.Err()
	}
	projection.Entries = entryIndex
	return projection, err
}

// persistedTurnID names the turn one persisted entry projects into.
//
// An id the daemon reserved for the entry and persisted with it wins: a
// client-authored input is minted outside the entry-index namespace on purpose
// (appwire.ClientMutationTurnID, kata rk09), so renumbering it by position
// would rename it onto an unrelated entry's turn. Entry-index numbering is the
// fallback for every entry that carries no reserved id.
//
// Every reader resolves an entry's persisted identity here. Item-mode grouping
// subsequently assigns continuation items to the opener's resolved identity.
func persistedTurnID(turn schema.Turn, entryIndex int) string {
	if turn.StableTurnID != "" {
		return turn.StableTurnID
	}
	return turnItemID("turn_", entryIndex)
}

func positionProjectedItemsAt(items []appwire.ThreadItem, turnID string, entryOrdinal uint64) ([]appwire.ThreadItem, error) {
	if uint64(len(items)) > uint64(^uint32(0)) {
		return nil, fmt.Errorf("projected item count for entry ordinal %d exceeds uint32", entryOrdinal)
	}
	positioned := make([]appwire.ThreadItem, len(items))
	for i, item := range items {
		position := appwire.ThreadItemPosition{Entry: entryOrdinal, Item: uint32(i)}
		item.Position = &position
		item.TranscriptKey = appitempaging.TranscriptItemKey(turnID, position)
		positioned[i] = item
	}
	return positioned, nil
}

// positionPreludeItems assigns the prelude turn's items their fixed entry-0
// positions and transcript keys: the prelude holds content from before the
// session's first real entry, so it is pinned at entry 0 regardless of when
// (or whether) a later reducer inserts it.
func positionPreludeItems(items []appwire.ThreadItem) ([]appwire.ThreadItem, error) {
	positioned := make([]appwire.ThreadItem, len(items))
	for i, item := range items {
		if uint64(i) > uint64(^uint32(0)) {
			return nil, errors.New("prelude item index exceeds uint32")
		}
		position := appwire.ThreadItemPosition{Entry: 0, Item: uint32(i)}
		item.Position = &position
		item.TranscriptKey = appitempaging.TranscriptItemKey(appwire.SystemPreludeTurnID, position)
		positioned[i] = item
	}
	return positioned, nil
}

func scanSemanticTranscript(path string, maxLineBytes int, visit func(json.RawMessage) error) (transcript.Header, error) {
	return scanSemanticTranscriptContext(context.Background(), path, maxLineBytes, visit)
}

// narrowScan is the one read loop behind the full-transcript derived scans
// (usage total, failure count, and their combined pass): walk the transcript
// once, decode each entry into T with decode, and hand it and its 1-based
// ordinal to visit. Entries before skipBefore are not decoded at all, so a
// scan that only counts from the divergence cut pays nothing for the inherited
// prefix; pass 1 to see every entry. It reuses scanSemanticTranscript, so the
// format gate (v1 rejection, unknown-field strictness, header validation) is
// exactly the one every other reader in this package applies.
func narrowScan[T any](path string, maxLineBytes, skipBefore int, decode func(json.RawMessage) (T, error), visit func(T, int) error) error {
	ordinal := 0
	_, err := scanSemanticTranscript(path, maxLineBytes, func(raw json.RawMessage) error {
		ordinal++
		if ordinal < skipBefore {
			return nil
		}
		record, err := decode(raw)
		if err != nil {
			return err
		}
		return visit(record, ordinal)
	})
	return err
}

// decodeNarrowEntry builds the per-line decode for one derived scan's narrow
// entry view. scanSemanticTranscript has already strictly decoded the whole
// entry into transcript.Entry, of which this is a field-for-field subset, so a
// failure here is unreachable for any line it admits: it means the view has
// drifted from schema.Turn, and skipping the record would silently undercount.
// Reporting a wrong figure is worse than reporting none, so surface it — label
// names the view so the error stays diagnosable.
func decodeNarrowEntry[T any](label string) func(json.RawMessage) (T, error) {
	return func(raw json.RawMessage) (T, error) {
		var record T
		if err := json.Unmarshal(raw, &record); err != nil {
			return record, fmt.Errorf("decode transcript entry %s: %w", label, err)
		}
		return record, nil
	}
}

func scanSemanticTranscriptContext(ctx context.Context, path string, maxLineBytes int, visit func(json.RawMessage) error) (transcript.Header, error) {
	if err := ctx.Err(); err != nil {
		return transcript.Header{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return transcript.Header{}, fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only file; close error is not actionable
	result, err := transcript.Scan(ctx, f, maxLineBytes, func(line []byte, _ transcript.Entry) error {
		if visit == nil {
			return nil
		}
		return visit(json.RawMessage(line))
	})
	return result.Header, err
}
