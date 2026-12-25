package appoverlay

import (
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

func newOverlay() *Overlay {
	return New(NewBudget(DefaultBudgetBytes))
}

func textPart(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentText, Text: text}
}

func callPart(id, name string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id, Name: name}}
}

func assistantRecord(ordinal uint64, turnID, roundID string, parts ...llm.ContentPart) transcript.Record {
	return transcript.Record{Recorded: true, Ordinal: ordinal, Turn: schema.Turn{
		Kind:    schema.TurnAssistant,
		TurnID:  turnID,
		RoundID: roundID,
		Message: llm.Message{Role: llm.RoleAssistant, Content: parts},
	}}
}

func toolResultsRecord(ordinal uint64, turnID string, callIDs ...string) transcript.Record {
	parts := make([]llm.ContentPart, 0, len(callIDs))
	for _, id := range callIDs {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Content: "ok"}})
	}
	return transcript.Record{Recorded: true, Ordinal: ordinal, Turn: schema.Turn{
		Kind:    schema.TurnToolResults,
		TurnID:  turnID,
		Message: llm.Message{Role: llm.RoleTool, Content: parts},
	}}
}

func communicateRecord(ordinal uint64, turnID, callID string) transcript.Record {
	return transcript.Record{Recorded: true, Ordinal: ordinal, Turn: schema.Turn{
		Kind:        schema.TurnCommunicate,
		TurnID:      turnID,
		Communicate: &schema.CommunicateInfo{CallID: callID, Message: "hi"},
	}}
}

func upserted(t *testing.T, change Change) appwire.OverlayItem {
	t.Helper()
	params, ok := change.Params.(appwire.OverlayUpsertedParams)
	if change.Method != appwire.NotifyOverlayUpserted || !ok {
		t.Fatalf("change = %s %T, want %s", change.Method, change.Params, appwire.NotifyOverlayUpserted)
	}
	if params.ThreadID != "" || params.Ref != "" {
		t.Fatalf("upsert carries thread %q ref %q; the server stamps them", params.ThreadID, params.Ref)
	}
	return params.Item
}

func delta(t *testing.T, change Change) appwire.OverlayDeltaParams {
	t.Helper()
	params, ok := change.Params.(appwire.OverlayDeltaParams)
	if change.Method != appwire.NotifyOverlayDelta || !ok {
		t.Fatalf("change = %s %T, want %s", change.Method, change.Params, appwire.NotifyOverlayDelta)
	}
	return params
}

func one(t *testing.T, changes []Change) Change {
	t.Helper()
	if len(changes) != 1 {
		t.Fatalf("changes = %+v, want exactly one", changes)
	}
	return changes[0]
}

func none(t *testing.T, changes []Change) {
	t.Helper()
	if len(changes) != 0 {
		t.Fatalf("changes = %+v, want none", changes)
	}
}

func snapshotKeys(o *Overlay) []string {
	var keys []string
	for _, item := range o.Snapshot() {
		keys = append(keys, item.Key)
	}
	return keys
}

func TestStreamDeltasUpsertTheAttemptThenAppend(t *testing.T) {
	o := newOverlay()
	none(t, o.Event(events.New(events.ExecutionStartedData{TurnID: "t_1"})))
	none(t, o.Event(events.New(events.RoundStartedData{RoundID: "r_1"})))

	item := upserted(t, one(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "he"}))))
	want := appwire.OverlayItem{
		Key:      "stream:r_1/1:agentMessage",
		Kind:     appwire.OverlayStream,
		TurnID:   "t_1",
		RoundID:  "r_1",
		StreamID: "r_1/1",
		Item:     appwire.ThreadItem{Type: "agentMessage", ID: "stream:r_1/1:agentMessage", TurnID: "t_1", RoundID: "r_1", Text: "he", Status: appwire.TurnStatusInProgress},
	}
	if item.Key != want.Key || item.Kind != want.Kind || item.TurnID != want.TurnID || item.RoundID != want.RoundID || item.StreamID != want.StreamID ||
		item.Item.Type != want.Item.Type || item.Item.ID != want.Item.ID || item.Item.TurnID != want.Item.TurnID ||
		item.Item.RoundID != want.Item.RoundID || item.Item.Text != want.Item.Text || item.Item.Status != want.Item.Status {
		t.Fatalf("first delta upserted %+v, want %+v", item, want)
	}

	got := delta(t, one(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "llo"}))))
	if got != (appwire.OverlayDeltaParams{Key: "stream:r_1/1:agentMessage", Field: appwire.OverlayDeltaText, Delta: "llo"}) {
		t.Fatalf("second delta = %+v", got)
	}

	reasoning := upserted(t, one(t, o.Event(events.New(events.ReasoningSummaryDeltaData{Delta: "think"}))))
	if reasoning.Key != "stream:r_1/1:reasoning" || reasoning.Item.Type != "reasoning" || reasoning.StreamID != "r_1/1" {
		t.Fatalf("reasoning delta upserted %+v", reasoning)
	}

	snapshot := o.Snapshot()
	if len(snapshot) != 2 || snapshot[0].Item.Text != "hello" || snapshot[1].Item.Text != "think" {
		t.Fatalf("snapshot = %+v, want the text stream holding hello then the reasoning stream", snapshot)
	}
}

// TestStreamTextAccumulationStaysLinear pins the overlay's streamed-text append
// to amortized-linear allocation. Holding the text in a Go string and doing
// `Text += delta` recopies the whole prefix on every delta, so a fixed chunk
// streamed over N deltas moves O(N^2) bytes; the append-efficient buffer keeps
// it amortized O(N). The check is a scaling ratio rather than an absolute byte
// bound: doubling the delta count doubles a linear cost but quadruples a
// quadratic one, and constant background allocation only pulls the ratio toward
// one, so no absolute global-counter bound is relied on.
func TestStreamTextAccumulationStaysLinear(t *testing.T) {
	const (
		chunk = "abcdefgh" // 8 bytes
		base  = 4096
	)
	allocatedFor := func(deltas int) uint64 {
		o := newOverlay()
		o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		for range deltas {
			o.Event(events.New(events.AssistantTextDeltaData{Delta: chunk}))
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}

	small := allocatedFor(base)
	large := allocatedFor(base * 2)
	ratio := float64(large) / float64(small)
	t.Logf("%d deltas allocated %d bytes, %d deltas allocated %d bytes (ratio %.2f)", base, small, base*2, large, ratio)
	if ratio > 3 {
		t.Fatalf("doubling the delta count grew allocation %.2fx (%d -> %d bytes); the append is superlinear", ratio, small, large)
	}

	// The append must still produce the exact text, not merely fewer bytes.
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	for range base {
		o.Event(events.New(events.AssistantTextDeltaData{Delta: chunk}))
	}
	items := o.Snapshot()
	want := strings.Repeat(chunk, base)
	if len(items) != 1 || items[0].Item.Text != want {
		t.Fatalf("snapshot = %d items; want one stream whose text is %d bytes", len(items), len(want))
	}

	// A preview shares the same buffer, so two deltas must round-trip its exact
	// concatenation through Snapshot too.
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))
	o.Event(events.New(events.CommunicatePreviewDeltaData{CallID: "c_1", Delta: "pre"}))
	o.Event(events.New(events.CommunicatePreviewDeltaData{CallID: "c_1", Delta: "view"}))
	items = o.Snapshot()
	if len(items) != 2 || items[0].Item.Text != want || items[1].Item.Text != "preview" {
		t.Fatalf("snapshot = %d items; want the stream plus a preview reading %q", len(items), "preview")
	}
}

func TestResetDiscardsTheAttemptAndItsPreviewsThenStreamsTheNextAttempt(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "first"}))
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))

	change := one(t, o.Event(events.New(events.AssistantTextResetData{})))
	if params, ok := change.Params.(appwire.OverlayResetParams); change.Method != appwire.NotifyOverlayReset || !ok || params.StreamID != "r_1/1" {
		t.Fatalf("reset change = %s %+v, want overlay/reset of r_1/1", change.Method, change.Params)
	}
	if keys := snapshotKeys(o); len(keys) != 0 {
		t.Fatalf("snapshot after reset = %v, want empty", keys)
	}

	item := upserted(t, one(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "second"}))))
	if item.Key != "stream:r_1/2:agentMessage" || item.StreamID != "r_1/2" || item.Item.Text != "second" {
		t.Fatalf("next attempt upserted %+v, want a new stream r_1/2", item)
	}
}

func TestResetWithNothingStreamedEmitsNothingButStillStartsANewAttempt(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	none(t, o.Event(events.New(events.AssistantTextResetData{})))
	item := upserted(t, one(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "x"}))))
	if item.StreamID != "r_1/2" {
		t.Fatalf("stream after an empty reset = %q, want r_1/2", item.StreamID)
	}
}

// TestADeltaAfterANewRoundOrAttemptNamesThatRoundAndAttempt pins the stream key
// a delta appends to across every way the attempt changes. The overlay caches
// the attempt's stream key so a delta does not rebuild it, and a key that
// outlived its attempt would append a new round's text to the old round's
// stream.
func TestADeltaAfterANewRoundOrAttemptNamesThatRoundAndAttempt(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "one"}))

	o.Event(events.New(events.RoundStartedData{RoundID: "r_2"}))
	second := upserted(t, one(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "two"}))))
	if second.Key != "stream:r_2/1:agentMessage" || second.Item.Text != "two" {
		t.Fatalf("first delta of round r_2 = %+v, want a new stream r_2/1 holding only its own text", second)
	}

	o.Event(events.New(events.AssistantTextResetData{}))
	third := upserted(t, one(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "three"}))))
	if third.Key != "stream:r_2/2:agentMessage" || third.Item.Text != "three" {
		t.Fatalf("first delta of attempt r_2/2 = %+v, want a new stream r_2/2", third)
	}
}

// TestADeltaPublishesExactlyKeyFieldAndDelta pins the published overlay/delta
// frame: one frame per delta, carrying the key, the field and the delta, and
// nothing else beyond the thread and ref the server stamps. A test asserting on
// the struct would still pass if a field were renamed on the wire, so this
// asserts the encoded object's own keys.
func TestADeltaPublishesExactlyKeyFieldAndDelta(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "he"}))
	change := one(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "llo"})))

	// The server stamps thread and ref on the way out (server/appwire_status_stamps.go);
	// the overlay must leave them empty.
	stamped := change.Params.(appwire.OverlayDeltaParams).WithNotificationTarget("th_1", "ref_1")
	encoded, err := json.Marshal(stamped)
	if err != nil {
		t.Fatalf("marshal delta params: %v", err)
	}
	var frame map[string]string
	if err := json.Unmarshal(encoded, &frame); err != nil {
		t.Fatalf("decode delta frame %s: %v", encoded, err)
	}
	keys := make([]string, 0, len(frame))
	for key := range frame {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if want := []string{"delta", "field", "key", "ref", "threadId"}; !slices.Equal(keys, want) {
		t.Fatalf("delta frame carries keys %v, want %v (frame %s)", keys, want, encoded)
	}
	if frame["key"] != "stream:r_1/1:agentMessage" || frame["field"] != string(appwire.OverlayDeltaText) || frame["delta"] != "llo" {
		t.Fatalf("delta frame = %v, want the stream key, the text field and the delta", frame)
	}
}

func TestTheRoundsAssistantRecordCoversItsStreamsAndLaterDeltas(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "hello"}))
	o.Event(events.New(events.ReasoningSummaryDeltaData{Delta: "think"}))

	o.Recorded(assistantRecord(3, "t_1", "r_1", textPart("hello")))

	if o.Contains("stream:r_1/1:agentMessage") || o.Contains("stream:r_1/1:reasoning") {
		t.Fatal("the round's streams survived its ASSISTANT record")
	}
	none(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "late"})))
	none(t, o.Event(events.New(events.ReasoningSummaryDeltaData{Delta: "late"})))
	if keys := snapshotKeys(o); len(keys) != 0 {
		t.Fatalf("snapshot = %v, want empty", keys)
	}
}

func TestARecordOfAnotherRoundLeavesTheStreamAlone(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_2"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "hello"}))
	o.Recorded(assistantRecord(3, "t_1", "r_1", textPart("earlier")))
	if !o.Contains("stream:r_2/1:agentMessage") {
		t.Fatal("a record of round r_1 covered round r_2's stream")
	}
}

func TestAnUnrecordedRecordChangesNothing(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "hello"}))
	record := assistantRecord(3, "t_1", "r_1", textPart("hello"))
	record.Recorded = false
	o.Recorded(record)
	if !o.Contains("stream:r_1/1:agentMessage") {
		t.Fatal("a record that is not in the file covered the stream")
	}
	item := upserted(t, one(t, o.Event(events.New(events.LoopDetectionData{Message: "loop"}))))
	if item.Anchor.Entry != 0 {
		t.Fatalf("anchor = %+v; an unrecorded record must not advance it", item.Anchor)
	}
}

func TestAPreviewSurvivesTheAssistantRecordUntilItsCommunicate(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.ExecutionStartedData{TurnID: "t_1"}))
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))

	item := upserted(t, one(t, o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))))
	if item.Key != "preview:c_1" || item.Kind != appwire.OverlayPreview || item.CallID != "c_1" || item.RoundID != "r_1" ||
		item.StreamID != "r_1/1" || item.TurnID != "t_1" || item.Item.Type != "agentMessage" || item.Item.CallID != "c_1" ||
		item.Item.ID != "preview:c_1" || item.Item.Status != appwire.TurnStatusInProgress {
		t.Fatalf("preview upserted %+v", item)
	}
	got := delta(t, one(t, o.Event(events.New(events.CommunicatePreviewDeltaData{CallID: "c_1", Delta: "hi"}))))
	if got != (appwire.OverlayDeltaParams{Key: "preview:c_1", Field: appwire.OverlayDeltaText, Delta: "hi"}) {
		t.Fatalf("preview delta = %+v", got)
	}

	o.Recorded(assistantRecord(3, "t_1", "r_1", callPart("c_1", "communicate")))
	snapshot := o.Snapshot()
	if len(snapshot) != 1 || snapshot[0].Key != "preview:c_1" || snapshot[0].Item.Text != "hi" {
		t.Fatalf("snapshot after the ASSISTANT record = %+v, want the preview", snapshot)
	}

	o.Recorded(communicateRecord(4, "t_1", "c_1"))
	if o.Contains("preview:c_1") {
		t.Fatal("the COMMUNICATE record left its preview")
	}
	none(t, o.Event(events.New(events.CommunicatePreviewDeltaData{CallID: "c_1", Delta: "late"})))
	none(t, o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"})))
}

func TestToolStateIsKeyedByTheHistoryKeyTheAssistantRecordTeaches(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.ExecutionStartedData{TurnID: "t_1"}))
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Recorded(assistantRecord(4, "t_1", "r_1", textPart("running"), callPart("c_1", "shell")))
	historyKey := transcriptindex.ItemKey("t_1", appwire.ThreadItemPosition{Entry: 5, Item: 1})

	item := upserted(t, one(t, o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_1", ArgumentsJSON: `{"cmd":"ls"}`}))))
	if item.Key != "tool:"+historyKey || item.Kind != appwire.OverlayTool || item.HistoryKey != historyKey || item.CallID != "c_1" ||
		item.RoundID != "r_1" || item.TurnID != "t_1" || item.Item.Type != "commandExecution" || item.Item.CallID != "c_1" ||
		item.Item.Status != appwire.TurnStatusInProgress {
		t.Fatalf("tool start upserted %+v", item)
	}

	got := delta(t, one(t, o.Event(events.New(events.ToolCallOutputDeltaData{ToolName: "shell", CallID: "c_1", Delta: "out"}))))
	if got != (appwire.OverlayDeltaParams{Key: "tool:" + historyKey, Field: appwire.OverlayDeltaOutput, Delta: "out"}) {
		t.Fatalf("output delta = %+v", got)
	}

	ended := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "shell", CallID: "c_1", Output: "out", Error: "exit 1"}))))
	if ended.Key != "tool:"+historyKey || ended.Item.Status != apptranscript.SettledToolStatus(true) || ended.Item.Error != "exit 1" || ended.Item.Output != "out" {
		t.Fatalf("tool end upserted %+v", ended)
	}

	o.Recorded(toolResultsRecord(5, "t_1", "c_1"))
	if o.Contains("tool:" + historyKey) {
		t.Fatal("TOOL_RESULTS left the call's tool state")
	}
	none(t, o.Event(events.New(events.ToolCallOutputDeltaData{ToolName: "shell", CallID: "c_1", Delta: "late"})))
	none(t, o.Event(events.New(events.ToolCallEndData{ToolName: "shell", CallID: "c_1"})))
}

func TestASettledSuccessfulWriteFileOverlayShowsTheRecoveredSource(t *testing.T) {
	raw := `{"file_path":"notes.txt","content":"hello"`
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	started := upserted(t, one(t, o.Event(events.New(events.ToolCallStartData{ToolName: "write_file", CallID: "c_1", ArgumentsJSON: raw}))))
	if started.Item.ArgumentsJSON != raw {
		t.Fatalf("start argumentsJson = %q, want the recorded bytes", started.Item.ArgumentsJSON)
	}
	ended := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "write_file", CallID: "c_1", Output: "wrote 5 bytes to notes.txt"}))))
	var args struct {
		Path    string  `json:"file_path"`
		Content *string `json:"content"`
	}
	if err := json.Unmarshal([]byte(ended.Item.ArgumentsJSON), &args); err != nil || args.Path != "notes.txt" || args.Content == nil || *args.Content != "hello" {
		t.Fatalf("settled write argumentsJson = %q, want the recovered literal source", ended.Item.ArgumentsJSON)
	}
}

func TestWriteFileOverlayKeepsItsRecordedArgumentsOutsideRecoverableSuccess(t *testing.T) {
	raw := `{"file_path":"notes.txt","content":"hello"`
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.ToolCallStartData{ToolName: "write_file", CallID: "c_1", ArgumentsJSON: raw}))
	failed := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "write_file", CallID: "c_1", Error: "permission denied"}))))
	if failed.Item.ArgumentsJSON != raw {
		t.Fatalf("failed write argumentsJson = %q, want the recorded bytes", failed.Item.ArgumentsJSON)
	}
	sourceless := `{"file_path":"notes.txt"`
	o.Event(events.New(events.ToolCallStartData{ToolName: "write_file", CallID: "c_2", ArgumentsJSON: sourceless}))
	missing := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "write_file", CallID: "c_2"}))))
	if missing.Item.ArgumentsJSON != sourceless {
		t.Fatalf("sourceless write argumentsJson = %q, want the recorded bytes", missing.Item.ArgumentsJSON)
	}
	alias := `{"filename":"notes.txt","contents":"hello"}`
	o.Event(events.New(events.ToolCallStartData{ToolName: "write_file", CallID: "c_3", ArgumentsJSON: alias}))
	failedAlias := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "write_file", CallID: "c_3", Error: "permission denied"}))))
	if failedAlias.Item.ArgumentsJSON != alias {
		t.Fatalf("failed alias write argumentsJson = %q, want the recorded bytes", failedAlias.Item.ArgumentsJSON)
	}
	sourcelessAlias := `{"filename":"notes.txt"}`
	o.Event(events.New(events.ToolCallStartData{ToolName: "write_file", CallID: "c_4", ArgumentsJSON: sourcelessAlias}))
	missingAlias := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "write_file", CallID: "c_4"}))))
	if missingAlias.Item.ArgumentsJSON != sourcelessAlias {
		t.Fatalf("sourceless alias write argumentsJson = %q, want the recorded bytes", missingAlias.Item.ArgumentsJSON)
	}
}

func TestASettledWriteFileOverlayShowsAcceptedAliases(t *testing.T) {
	for _, tc := range []struct {
		name        string
		raw         string
		wantPath    string
		wantContent string
		wantIntent  string
	}{
		{"contents and filename", `{"filename":"notes.txt","contents":"hello"}`, "notes.txt", "hello", ""},
		{"contents and filepath", `{"filepath":"notes.txt","contents":"hello"}`, "notes.txt", "hello", ""},
		{"contents and path", `{"path":"notes.txt","contents":"hello"}`, "notes.txt", "hello", ""},
		{"empty contents", `{"filename":"notes.txt","contents":""}`, "notes.txt", "", ""},
		{"canonical wins over alias", `{"file_path":"notes.txt","content":"canonical","contents":"alias"}`, "notes.txt", "canonical", ""},
		{"literal and intent survive", `{"filename":"notes.txt","contents":"a<b>&c","intent":"write the note"}`, "notes.txt", "a<b>&c", "write the note"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newOverlay()
			o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
			o.Event(events.New(events.ToolCallStartData{ToolName: "write_file", CallID: "c_1", ArgumentsJSON: tc.raw}))
			ended := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "write_file", CallID: "c_1", Output: "wrote 5 bytes to notes.txt"}))))
			var args struct {
				Path    string  `json:"file_path"`
				Content *string `json:"content"`
				Intent  string  `json:"intent"`
			}
			if err := json.Unmarshal([]byte(ended.Item.ArgumentsJSON), &args); err != nil || args.Path != tc.wantPath || args.Content == nil || *args.Content != tc.wantContent {
				t.Fatalf("settled alias write argumentsJson = %q", ended.Item.ArgumentsJSON)
			}
			if args.Intent != tc.wantIntent {
				t.Fatalf("argumentsJson %q lost unrelated intent %q", ended.Item.ArgumentsJSON, tc.wantIntent)
			}
		})
	}
}

func TestAToolWithNoKnownHistoryKeyIsKeyedByItsCallID(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	item := upserted(t, one(t, o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_9"}))))
	if item.Key != "tool:call:c_9" || item.HistoryKey != "" || item.RoundID != "r_1" {
		t.Fatalf("tool start upserted %+v, want tool:call:c_9", item)
	}
}

func TestCommunicateCallsHaveNoToolState(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	none(t, o.Event(events.New(events.ToolCallStartData{ToolName: "communicate", CallID: "c_1"})))
	none(t, o.Event(events.New(events.ToolCallEndData{ToolName: "communicate", CallID: "c_1"})))
	none(t, o.Event(events.New(events.ToolCallStartData{ToolName: "respond", CallID: "c_2", IsResultTool: true})))
	none(t, o.Event(events.New(events.ToolCallEndData{ToolName: "respond", CallID: "c_2"})))
}

func TestHeldToolResultImagesArriveWhenPersisted(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.ToolCallStartData{ToolName: "read_file", CallID: "c_1"}))
	images := []events.OutputImage{
		{Source: events.OutputImageSourceToolResult, SHA: "sha1", MediaType: "image/png"},
		{Source: "file", URL: "/doc/image/a.png", SHA: "sha2"},
	}
	ended := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "read_file", CallID: "c_1", OutputImages: images}))))
	if len(ended.Item.OutputImages) != 1 || ended.Item.OutputImages[0].SHA != "sha2" {
		t.Fatalf("settled images = %+v, want only the fetchable one", ended.Item.OutputImages)
	}

	none(t, o.Event(events.New(events.ToolResultImagesPersistedData{CallIDs: []string{"c_other"}})))
	released := upserted(t, one(t, o.Event(events.New(events.ToolResultImagesPersistedData{CallIDs: []string{"c_1"}}))))
	if len(released.Item.OutputImages) != 2 || released.Item.OutputImages[0].SHA != "sha1" {
		t.Fatalf("released images = %+v, want both", released.Item.OutputImages)
	}
	none(t, o.Event(events.New(events.ToolResultImagesPersistedData{CallIDs: []string{"c_1"}})))
}

func TestRunningOutputTrimsBackTo192KBWithOneUpsertPastTheCap(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_1"}))

	// 4097-byte chunks of three-byte runes, so a cut lands inside a rune.
	chunk := strings.Repeat("€", 1365) + "ab"
	var full strings.Builder
	clientHolds := 0 // what a client applying the changes holds
	trims := 0
	for full.Len() < 1<<20 {
		full.WriteString(chunk)
		change := one(t, o.Event(events.New(events.ToolCallOutputDeltaData{ToolName: "shell", CallID: "c_1", Delta: chunk})))
		if clientHolds+len(chunk) <= maxRunningOutputBytes {
			delta(t, change)
			clientHolds += len(chunk)
			continue
		}
		item := upserted(t, change)
		output := item.Item.Output
		if len(output) > trimmedRunningOutputBytes || len(output) < trimmedRunningOutputBytes-utf8.UTFMax || !utf8.ValidString(output) {
			t.Fatalf("trim kept %d bytes (valid UTF-8 %v), want the last 192 KB", len(output), utf8.ValidString(output))
		}
		if !strings.HasSuffix(full.String(), output) {
			t.Fatal("trimmed output is not the tail of what streamed")
		}
		clientHolds = len(output)
		trims++
	}
	// 1 MB past a 256 KB cap, trimming to 192 KB: one trim per 64 KB.
	if want := ((1 << 20) - maxRunningOutputBytes) / (maxRunningOutputBytes - trimmedRunningOutputBytes); trims < want-1 || trims > want+1 {
		t.Fatalf("%d trims for 1 MB of output, want about %d", trims, want)
	}
	output := o.Snapshot()[0].Item.Output
	if len(output) != clientHolds || len(output) > maxRunningOutputBytes || !strings.HasSuffix(full.String(), output) {
		t.Fatalf("held output is %d bytes, the client holds %d; want the same tail within 256 KB", len(output), clientHolds)
	}
}

// TestASettledSlotKeepsItsTailAndAColdOneTakesTheEvent pins the settled output
// contract: TOOL_CALL_END carries a bounded excerpt of the output plus its true
// byte count, because the same bytes already streamed as deltas. A slot that
// watched those deltas holds the tail and keeps it, since the excerpt is less.
// A slot that saw no deltas has only the event, so it takes the event's text.
func TestASettledSlotKeepsItsTailAndAColdOneTakesTheEvent(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))

	o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_warm"}))
	o.Event(events.New(events.ToolCallOutputDeltaData{ToolName: "shell", CallID: "c_warm", Delta: "the tail the client streamed"}))
	warm := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{
		ToolName: "shell", CallID: "c_warm", Output: "excerpt", OutputBytes: 1 << 20,
	}))))
	if warm.Item.Output != "the tail the client streamed" {
		t.Fatalf("settled output = %q, want the tail its deltas carried", warm.Item.Output)
	}

	// The event's text is all a slot that missed the stream will ever have, so
	// it is taken whole when it fits and trimmed only past the running cap.
	cold := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "shell", CallID: "c_cold", Output: "done"}))))
	if cold.Item.Output != "done" {
		t.Fatalf("cold settled output = %q, want the event's own text", cold.Item.Output)
	}
}

func TestTheSettledToolItemCarriesWhatTheLiveProjectorSettles(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_1"}))
	state := json.RawMessage(`{"exit_code":3}`)
	ended := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "shell", CallID: "c_1", PrevalOnly: true, ToolState: state}))))
	if ended.Item.ExitCode == nil || *ended.Item.ExitCode != 3 || !ended.Item.PrevalOnly || string(ended.Item.Raw) != string(state) || ended.Item.RoundID != "r_1" {
		t.Fatalf("settled item = %+v, want exit code 3, preval only, the tool state as Raw and round r_1", ended.Item)
	}
}

func TestADuplicateCallIDKeysByItsFirstPartAsTheIndexDoes(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Recorded(assistantRecord(0, "t_1", "r_1", callPart("c_1", "shell"), callPart("c_1", "shell")))
	item := upserted(t, one(t, o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_1"}))))
	if want := transcriptindex.ItemKey("t_1", appwire.ThreadItemPosition{Entry: 1, Item: 0}); item.HistoryKey != want {
		t.Fatalf("history key = %q, want the first part's %q", item.HistoryKey, want)
	}
}

func TestAPreviewResetWithoutATextResetResetsTheAttempt(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "primary"}))
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))

	change := one(t, o.Event(events.New(events.CommunicatePreviewResetData{CallID: "c_1"})))
	if params, ok := change.Params.(appwire.OverlayResetParams); change.Method != appwire.NotifyOverlayReset || !ok || params.StreamID != "r_1/1" {
		t.Fatalf("preview reset = %s %+v, want overlay/reset of r_1/1", change.Method, change.Params)
	}
	if keys := snapshotKeys(o); len(keys) != 0 {
		t.Fatalf("snapshot = %v, want the attempt discarded", keys)
	}
	item := upserted(t, one(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "fallback"}))))
	if item.StreamID != "r_1/2" {
		t.Fatalf("fallback streamed into %q, want r_1/2", item.StreamID)
	}
}

func TestAPreviewResetAfterItsTextResetSendsNothingMore(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))
	one(t, o.Event(events.New(events.AssistantTextResetData{})))
	none(t, o.Event(events.New(events.CommunicatePreviewResetData{CallID: "c_1"})))
	item := upserted(t, one(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "x"}))))
	if item.StreamID != "r_1/2" {
		t.Fatalf("stream = %q, want r_1/2", item.StreamID)
	}
}

func TestToolResultsNamingACommunicateCallLeaveItsPreview(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))
	o.Recorded(assistantRecord(0, "t_1", "r_1", callPart("c_1", "communicate")))
	o.Recorded(toolResultsRecord(1, "t_1", "c_1"))
	if !o.Contains("preview:c_1") {
		t.Fatal("TOOL_RESULTS covered a preview only its COMMUNICATE covers")
	}
}

func TestARoundEndingWithCoveredStreamsButARunningToolIsInterrupted(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "text"}))
	o.Recorded(assistantRecord(0, "t_1", "r_1", textPart("text"), callPart("c_1", "shell")))
	o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_1"}))

	changes := o.Event(events.New(events.RoundEndedData{RoundID: "r_1"}))
	if len(changes) != 2 || upserted(t, changes[0]).Item.EventKind != appwire.ThreadItemEventKindInterrupted || changes[1].Method != appwire.NotifyOverlayEnd {
		t.Fatalf("round end = %+v, want an interrupted notice then overlay/end", changes)
	}
}

func TestSnapshotItemsAreCopies(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundTimings{Round: 1}))
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.ToolCallEndData{ToolName: "read_file", CallID: "c_1", OutputImages: []events.OutputImage{{Source: "file", URL: "/u", SHA: "s"}}}))

	for _, item := range o.Snapshot() {
		if item.Anchor != nil {
			item.Anchor.Sub = 99
		}
		for i := range item.Item.Raw {
			item.Item.Raw[i] = 'X'
		}
		for i := range item.Item.OutputImages {
			item.Item.OutputImages[i].URL = "changed"
		}
	}
	for _, item := range o.Snapshot() {
		if item.Anchor != nil && item.Anchor.Sub == 99 {
			t.Fatal("a snapshot anchor aliases the overlay's")
		}
		if len(item.Item.Raw) > 0 && item.Item.Raw[0] == 'X' {
			t.Fatal("a snapshot Raw aliases the overlay's")
		}
		if len(item.Item.OutputImages) > 0 && item.Item.OutputImages[0].URL == "changed" {
			t.Fatal("snapshot images alias the overlay's")
		}
	}
}

func TestARoundEndingWithUnrecordedContentCollapsesIntoOneInterruptedNotice(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.ExecutionStartedData{TurnID: "t_1"}))
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.ReasoningSummaryDeltaData{Delta: "thinking"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "partial"}))
	o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_1"}))
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_2"}))

	changes := o.Event(events.New(events.RoundEndedData{RoundID: "r_1"}))
	if len(changes) != 2 {
		t.Fatalf("round end changes = %+v, want an interrupted notice then overlay/end", changes)
	}
	notice := upserted(t, changes[0])
	if notice.Kind != appwire.OverlayNotice || notice.Item.EventKind != appwire.ThreadItemEventKindInterrupted || notice.Item.Type != "systemMessage" || notice.TurnID != "t_1" {
		t.Fatalf("notice = %+v, want an interrupted systemMessage", notice)
	}
	if params, ok := changes[1].Params.(appwire.OverlayEndParams); changes[1].Method != appwire.NotifyOverlayEnd || !ok || params.RoundID != "r_1" {
		t.Fatalf("second change = %s %+v, want overlay/end r_1", changes[1].Method, changes[1].Params)
	}
	if keys := snapshotKeys(o); len(keys) != 1 || keys[0] != notice.Key {
		t.Fatalf("snapshot after round end = %v, want only the notice", keys)
	}
}

func TestARoundEndingWithEverythingRecordedOnlyEnds(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "text"}))
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_2"}))
	o.Recorded(assistantRecord(0, "t_1", "r_1", textPart("text"), callPart("c_1", "shell"), callPart("c_2", "communicate")))
	o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_1"}))
	o.Recorded(toolResultsRecord(1, "t_1", "c_1", "c_2"))

	change := one(t, o.Event(events.New(events.RoundEndedData{RoundID: "r_1"})))
	if params, ok := change.Params.(appwire.OverlayEndParams); change.Method != appwire.NotifyOverlayEnd || !ok || params.RoundID != "r_1" {
		t.Fatalf("round end = %s %+v, want only overlay/end r_1", change.Method, change.Params)
	}
	if keys := snapshotKeys(o); len(keys) != 0 {
		t.Fatalf("snapshot after round end = %v, want empty (the uncommunicated preview is dropped)", keys)
	}
}

func TestARoundEndingWithOnlyAResetAttemptOnlyEnds(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "discarded"}))
	o.Event(events.New(events.AssistantTextResetData{}))
	one(t, o.Event(events.New(events.RoundEndedData{RoundID: "r_1"})))
}

func TestExecutionEventsSetTheRunningTurn(t *testing.T) {
	o := newOverlay()
	if o.RunningTurnID() != "" {
		t.Fatalf("running turn = %q before any execution", o.RunningTurnID())
	}
	o.Event(events.New(events.ExecutionStartedData{TurnID: "t_1"}))
	if o.RunningTurnID() != "t_1" {
		t.Fatalf("running turn = %q, want t_1", o.RunningTurnID())
	}
	o.Event(events.New(events.ExecutionEndedData{TurnID: "t_1", Status: "completed"}))
	if o.RunningTurnID() != "" {
		t.Fatalf("running turn = %q after its end", o.RunningTurnID())
	}
}

func TestEventsTheOverlayDoesNotHoldReturnNothing(t *testing.T) {
	o := newOverlay()
	for _, data := range []events.EventData{
		events.QueueChangedData{Depth: 1},
		events.UserInputData{Text: "hi"},
		events.AssistantTextEndData{Text: "done"},
		events.ErrorData{Error: "recorded failure", Recorded: true},
	} {
		none(t, o.Event(events.New(data)))
	}
	// Streams need a round to belong to.
	none(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "orphan"})))
	if keys := snapshotKeys(o); len(keys) != 0 {
		t.Fatalf("snapshot = %v, want empty", keys)
	}
}

func TestSnapshotHoldsStreamsPreviewsToolsAndNotices(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "text"}))
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))
	o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_2"}))
	o.Event(events.New(events.WarningData{Message: "careful"}))

	kinds := map[appwire.OverlayKind]string{}
	for _, item := range o.Snapshot() {
		kinds[item.Kind] = item.Key
		if !o.Contains(item.Key) {
			t.Fatalf("Contains(%q) = false for a snapshot item", item.Key)
		}
	}
	if len(kinds) != 4 {
		t.Fatalf("snapshot kinds = %v, want stream, preview, tool and notice", kinds)
	}
	if o.Contains("stream:r_9/1:agentMessage") {
		t.Fatal("Contains reports a key the overlay never held")
	}
}

func TestRecordedAndEventRunConcurrently(t *testing.T) {
	o := newOverlay()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 200 {
			o.Recorded(assistantRecord(uint64(i), "t_1", "r_1", textPart("x"), callPart("c_1", "shell")))
			o.Recorded(toolResultsRecord(uint64(i), "t_1", "c_1"))
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
			o.Event(events.New(events.AssistantTextDeltaData{Delta: "x"}))
			o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_1"}))
			o.Event(events.New(events.ToolCallOutputDeltaData{ToolName: "shell", CallID: "c_1", Delta: "y"}))
			o.Event(events.New(events.LoopDetectionData{Message: "loop"}))
			o.Snapshot()
			o.Event(events.New(events.RoundEndedData{RoundID: "r_1"}))
		}
	}()
	wg.Wait()
}

func TestARoundWhoseTextAPreviewResetDiscardedStillEndsInterrupted(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "partial reply"}))
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))

	// A cancelled input resets its previews before the round ends.
	reset := one(t, o.Event(events.New(events.CommunicatePreviewResetData{CallID: "c_1"})))
	if reset.Method != appwire.NotifyOverlayReset {
		t.Fatalf("preview reset = %s, want overlay/reset", reset.Method)
	}
	changes := o.Event(events.New(events.RoundEndedData{RoundID: "r_1"}))
	if len(changes) != 2 || upserted(t, changes[0]).Item.EventKind != appwire.ThreadItemEventKindInterrupted || changes[1].Method != appwire.NotifyOverlayEnd {
		t.Fatalf("round end = %+v, want an interrupted notice then overlay/end", changes)
	}
}

func TestARoundAFallbackRecordsAfterAPreviewResetEndsQuietly(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "primary"}))
	o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))
	one(t, o.Event(events.New(events.CommunicatePreviewResetData{CallID: "c_1"})))
	o.Event(events.New(events.AssistantTextDeltaData{Delta: "fallback"}))
	o.Recorded(assistantRecord(0, "t_1", "r_1", textPart("fallback")))

	change := one(t, o.Event(events.New(events.RoundEndedData{RoundID: "r_1"})))
	if change.Method != appwire.NotifyOverlayEnd {
		t.Fatalf("round end = %s, want only overlay/end", change.Method)
	}
}

func TestTrimmedOutputDoesNotPinTheBufferItGrewIn(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_1"}))
	o.Event(events.New(events.ToolCallOutputDeltaData{ToolName: "shell", CallID: "c_1", Delta: strings.Repeat("x", 4<<20)}))
	c, _ := o.calls.get("c_1")
	s := o.slots[c.toolKey]
	if len(s.output) != trimmedRunningOutputBytes || cap(s.output) != len(s.output) {
		t.Fatalf("running output holds %d bytes in a %d-byte buffer, want %d in a right-sized one", len(s.output), cap(s.output), trimmedRunningOutputBytes)
	}
	o.Event(events.New(events.ToolCallEndData{ToolName: "shell", CallID: "c_1", Output: strings.Repeat("y", 4<<20)}))
	// The end event's payload is a bounded excerpt, and this slot already holds
	// the tail its deltas built, so settling leaves that buffer untouched: it
	// still holds the trimmed tail in its own right-sized allocation rather
	// than being replaced by (or pinning) the event's text.
	if len(s.output) != trimmedRunningOutputBytes || cap(s.output) != len(s.output) {
		t.Fatalf("settled output holds %d bytes in a %d-byte buffer, want %d in a right-sized one", len(s.output), cap(s.output), trimmedRunningOutputBytes)
	}
	if !strings.HasPrefix(string(s.output), "x") {
		t.Fatal("settled output is not the tail the deltas streamed")
	}
}

func TestTheOverlaysMemoryDoesNotGrowWithHistory(t *testing.T) {
	o := newOverlay()
	for i := range 1000 {
		roundID := fmt.Sprintf("r_%d", i)
		callID := fmt.Sprintf("c_%d", i)
		o.Event(events.New(events.RoundStartedData{RoundID: roundID}))
		o.Event(events.New(events.AssistantTextDeltaData{Delta: "text"}))
		o.Recorded(assistantRecord(uint64(3*i), "t_1", roundID, textPart("text"), callPart(callID, "shell")))
		o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: callID}))
		o.Recorded(toolResultsRecord(uint64(3*i+1), "t_1", callID))
		o.Event(events.New(events.RoundEndedData{RoundID: roundID}))
		// Entries of rounds this overlay never runs (restored or forked
		// history) still cover rounds and teach calls.
		o.Recorded(assistantRecord(uint64(3*i+2), "t_0", fmt.Sprintf("r_old_%d", i), callPart(fmt.Sprintf("c_old_%d", i), "shell")))
	}
	if o.coveredRounds.len() > maxRememberedRounds || o.discardedRounds.len() > maxRememberedRounds || o.calls.len() > maxRememberedCalls {
		t.Fatalf("overlay remembers %d covered rounds, %d discarded rounds and %d calls; want at most %d, %d and %d",
			o.coveredRounds.len(), o.discardedRounds.len(), o.calls.len(), maxRememberedRounds, maxRememberedRounds, maxRememberedCalls)
	}
	if len(o.slots) != 0 {
		t.Fatalf("overlay holds %d slots after every round ended", len(o.slots))
	}

	// Late events after the last round ended bring nothing back.
	none(t, o.Event(events.New(events.AssistantTextDeltaData{Delta: "late"})))
	none(t, o.Event(events.New(events.ReasoningSummaryDeltaData{Delta: "late"})))
	none(t, o.Event(events.New(events.ToolCallOutputDeltaData{ToolName: "shell", CallID: "c_999", Delta: "late"})))
	none(t, o.Event(events.New(events.ToolCallStartData{ToolName: "shell", CallID: "c_999"})))
	none(t, o.Event(events.New(events.ToolCallEndData{ToolName: "shell", CallID: "c_999"})))
	none(t, o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_late"})))
	if keys := snapshotKeys(o); len(keys) != 0 {
		t.Fatalf("snapshot after late events = %v, want empty", keys)
	}
}

func TestRecentSetForgetsItsOldestPastCapacity(t *testing.T) {
	set := newRecentSet[int](3)
	for i := range 5 {
		set.put(strconv.Itoa(i), i)
	}
	set.put("4", 40) // replacing a key keeps its place
	if set.len() != 3 {
		t.Fatalf("len = %d, want 3", set.len())
	}
	for _, key := range []string{"0", "1"} {
		if _, ok := set.get(key); ok {
			t.Fatalf("%s survived past capacity", key)
		}
	}
	if v, ok := set.get("4"); !ok || v != 40 {
		t.Fatalf("get(4) = %d, %v", v, ok)
	}
	set.delete("3")
	set.put("5", 5)
	set.put("6", 6)
	if _, ok := set.get("2"); ok || set.len() != 3 {
		t.Fatalf("after a delete and two puts: len %d, 2 present %v; want 3 and false", set.len(), ok)
	}
}

func TestAuthorshipOverlay(t *testing.T) {
	o := newOverlay()
	t.Cleanup(o.Close)
	send := func(_ *Overlay, data events.EventData) []Change { return o.Event(events.SessionEvent{Data: data}) }
	author := &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "parent"}, Inherited: true}
	send(o, events.ExecutionStartedData{TurnID: "turn"})
	send(o, events.RoundStartedData{RoundID: "round", Authorship: author})
	author.Author.SessionID = "mutated"
	check := func(items []appwire.OverlayItem) {
		t.Helper()
		for _, item := range items {
			b, err := json.Marshal(item.Item)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(b, &fields); err != nil {
				t.Fatal(err)
			}
			if string(fields["authorship"]) != `{"author":{"kind":"agent","sessionRef":"local:parent"},"inherited":true}` {
				t.Errorf("%s authorship=%s", item.Key, fields["authorship"])
			}
		}
	}
	for _, data := range []events.EventData{events.AssistantTextDeltaData{Delta: "first"}, events.ReasoningSummaryDeltaData{Delta: "thought"}, events.CommunicatePreviewStartData{CallID: "call", Authorship: &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "parent"}, Inherited: true}}} {
		changes := send(o, data)
		if len(changes) != 1 {
			t.Fatalf("changes=%v", changes)
		}
		check([]appwire.OverlayItem{upserted(t, changes[0])})
	}
	check(o.Snapshot())
	send(o, events.AssistantTextResetData{})
	send(o, events.AssistantTextDeltaData{Delta: "retry"})
	snap := o.Snapshot()
	if len(snap) != 1 || snap[0].StreamID != "round/2" || snap[0].Item.Text != "retry" {
		t.Fatalf("retry=%+v", snap)
	}
	check(snap)
	o.Recorded(transcript.Record{Recorded: true, Turn: schema.Turn{Kind: schema.TurnAssistant, RoundID: "round"}})
	if len(o.Snapshot()) != 0 {
		t.Fatal("recorded stream still present")
	}
}

// The accessors a measurement reads start at zero, and a closed overlay
// ignores later recorded entries rather than growing its anchor.
func TestOverlayAccessorsStartCleanAndClosedIgnoresRecords(t *testing.T) {
	t.Parallel()
	o := newOverlay()
	if got := o.NoticeBytes(); got != 0 {
		t.Fatalf("NoticeBytes = %d on a fresh overlay", got)
	}
	o.Close()
	before := o.Snapshot()
	o.Recorded(assistantRecord(1, "t1", "r1", textPart("after close")))
	if after := o.Snapshot(); len(after) != len(before) {
		t.Fatalf("a record after Close changed the snapshot: %d -> %d", len(before), len(after))
	}
}

// Before recording, the live display_html slot carries neither the tool
// output nor the snapshot handle.
func TestDisplayHTMLOverlayWithholdsPrivateOutputBeforeRecording(t *testing.T) {
	t.Parallel()
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r"}))
	o.Event(events.New(events.ToolCallStartData{ToolName: "display_html", CallID: "c"}))
	none(t, o.Event(events.New(events.ToolCallOutputDeltaData{CallID: "c", Delta: "private"})))
	state := json.RawMessage(`{"version":1,"display_id":"id","snapshot_ref":"html:id","path":"a.html","blob_oid":"oid","size_bytes":0,"source":"private"}`)
	ended := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{ToolName: "display_html", CallID: "c", Output: "private", ToolState: state}))))
	if ended.Item.Output != "" || string(ended.Item.Raw) != "" {
		t.Fatalf("live item carries the private output or a snapshot handle before recording: %+v", ended.Item)
	}
}

func TestCodeCallActivityAppendsProgressLinesToRunningOuterCall(t *testing.T) {
	t.Parallel()
	o := newOverlay()
	o.Event(events.New(events.ExecutionStartedData{TurnID: "t_1"}))
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Recorded(assistantRecord(0, "t_1", "r_1", callPart("c_rc", "run_code")))
	o.Event(events.New(events.ToolCallStartData{ToolName: "run_code", CallID: "c_rc"}))

	// An activity event with no outer call is ignored.
	none(t, o.Event(events.New(events.CodeCallActivityData{})))

	// Unknown outer call produces no changes.
	none(t, o.Event(events.New(events.CodeCallActivityData{
		OuterCallID: "c_unknown",
		Kind:        "tool",
		Name:        "read_file",
		Intent:      "Reading file",
		Status:      "started",
	})))

	// A phase publishes the appended line and the latest phase in the live
	// item's raw state as one upsert, so a running step's progress line can
	// read the phase the way it reads the settled evidence.
	firstPhase := upserted(t, one(t, o.Event(events.New(events.CodeCallActivityData{
		OuterCallID: "c_rc",
		Kind:        "phase",
		Phase:       "scan",
		Intent:      "Scanning repository",
		Status:      "started",
	}))))
	if firstPhase.Item.Output == "" || !strings.HasSuffix(firstPhase.Item.Output, "\n") {
		t.Fatalf("phase output = %q, want a non-empty newline-terminated line", firstPhase.Item.Output)
	}
	if got := codeCallPhase(t, firstPhase.Item.Raw); got != "scan" {
		t.Fatalf("live phase = %q, want scan", got)
	}

	// A later phase replaces the live phase rather than accumulating history.
	secondPhase := upserted(t, one(t, o.Event(events.New(events.CodeCallActivityData{
		OuterCallID: "c_rc",
		Kind:        "phase",
		Phase:       "draft",
		Intent:      "Drafting answer",
		Status:      "started",
	}))))
	if secondPhase.Key != firstPhase.Key {
		t.Fatalf("second phase key = %q, want %q", secondPhase.Key, firstPhase.Key)
	}
	if got := codeCallPhase(t, secondPhase.Item.Raw); got != "draft" {
		t.Fatalf("live phase after replacement = %q, want draft", got)
	}
	if want := strings.Count(firstPhase.Item.Output, "\n") + 1; strings.Count(secondPhase.Item.Output, "\n") != want {
		t.Fatalf("second phase output = %q, want the first line kept plus one new line", secondPhase.Item.Output)
	}

	dTool := delta(t, one(t, o.Event(events.New(events.CodeCallActivityData{
		OuterCallID: "c_rc",
		InnerCallID: "inner_1",
		Kind:        "tool",
		Name:        "read_file",
		Intent:      "Reading config",
		Status:      "started",
	}))))
	if dTool.Field != appwire.OverlayDeltaOutput || dTool.Key != firstPhase.Key || dTool.Delta == "" || !strings.HasSuffix(dTool.Delta, "\n") {
		t.Fatalf("tool delta = %+v, want non-empty newline-terminated output delta on same key", dTool)
	}

	dLog := delta(t, one(t, o.Event(events.New(events.CodeCallActivityData{
		OuterCallID: "c_rc",
		Kind:        "log",
		Intent:      "Processed batch 1",
	}))))
	if dLog.Key != firstPhase.Key || !strings.HasSuffix(dLog.Delta, "\n") {
		t.Fatalf("log delta = %+v, want newline-terminated output delta on same key", dLog)
	}

	dErr := delta(t, one(t, o.Event(events.New(events.CodeCallActivityData{
		OuterCallID: "c_rc",
		Kind:        "tool",
		Name:        "shell",
		Status:      "error",
		Error:       "exit status 1",
	}))))
	if dErr.Key != firstPhase.Key || !strings.HasSuffix(dErr.Delta, "\n") {
		t.Fatalf("error delta = %+v, want newline-terminated output delta on same key", dErr)
	}

	dDone := delta(t, one(t, o.Event(events.New(events.CodeCallActivityData{
		OuterCallID:    "c_rc",
		Kind:           "tool",
		Name:           "shell",
		Status:         "completed",
		LaunchedHandle: "job_123",
	}))))
	if dDone.Key != firstPhase.Key || !strings.Contains(dDone.Delta, "job_123") || !strings.HasSuffix(dDone.Delta, "\n") {
		t.Fatalf("completed handle delta = %+v, want handle line on same key", dDone)
	}

	// Completed without a launched handle emits no extra line.
	none(t, o.Event(events.New(events.CodeCallActivityData{
		OuterCallID: "c_rc",
		Kind:        "tool",
		Name:        "read_file",
		Status:      "completed",
	})))

	// Once the outer tool ends, late activity events are ignored.
	o.Event(events.New(events.ToolCallEndData{ToolName: "run_code", CallID: "c_rc", Output: "done"}))
	none(t, o.Event(events.New(events.CodeCallActivityData{
		OuterCallID: "c_rc",
		Kind:        "tool",
		Name:        "read_file",
		Intent:      "Late event",
		Status:      "started",
	})))
}

// codeCallPhase reads the single live phase from an overlay item's raw state,
// which carries the same code_call shape the settled evidence uses.
func codeCallPhase(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var envelope struct {
		CodeCall schema.CodeCallEvidence `json:"code_call"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("raw %s: %v", raw, err)
	}
	if len(envelope.CodeCall.Phases) != 1 {
		t.Fatalf("raw %s: phases = %+v, want exactly one", raw, envelope.CodeCall.Phases)
	}
	return envelope.CodeCall.Phases[0].Phase
}

// foldCopy is rec re-appended by a compaction at ordinal.
func foldCopy(rec transcript.Record, ordinal uint64) transcript.Record {
	original := rec.Ordinal
	rec.Ordinal, rec.Turn.OriginalOrdinal = ordinal, &original
	return rec
}

func TestFoldCopiesOfAnEndedRoundLeaveItsCallIDsUnused(t *testing.T) {
	ended := func(call transcript.Record, settled transcript.Record) *Overlay {
		o := newOverlay()
		o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
		o.Recorded(call)
		o.Recorded(settled)
		o.Event(events.New(events.RoundEndedData{RoundID: "r_1"}))
		o.Recorded(foldCopy(call, 3))
		return o
	}

	t.Run("a late event brings no tool state back", func(t *testing.T) {
		o := ended(assistantRecord(0, "t_1", "r_1", callPart("c_1", "shell")), toolResultsRecord(1, "t_1", "c_1"))
		none(t, o.Event(events.New(events.ToolCallStartData{CallID: "c_1", ToolName: "shell"})))
	})
	t.Run("a new communicate call previews", func(t *testing.T) {
		delivery := communicateRecord(1, "t_1", "c_1")
		o := ended(assistantRecord(0, "t_1", "r_1", callPart("c_1", "communicate")), delivery)
		o.Recorded(foldCopy(delivery, 4))
		o.Event(events.New(events.RoundStartedData{RoundID: "r_2"}))
		item := upserted(t, one(t, o.Event(events.New(events.CommunicatePreviewStartData{CallID: "c_1"}))))
		if item.Kind != appwire.OverlayPreview || item.RoundID != "r_2" {
			t.Fatalf("preview = %+v, want round r_2's", item)
		}
	})
}

// A provider can give a call the id of one it already settled. Entries reach
// the overlay ahead of the events emitted before them, so the new call can be
// recorded while the settled call's round is still ending.
func TestACallWithASettledCallsIDIsLiveUntilItsOwnResult(t *testing.T) {
	const (
		recordedBeforeSettledRoundEnds = "recorded before the settled call's round ends"
		recordedBeforeStart            = "recorded before its start"
		recordedAfterStart             = "recorded after its start"
	)
	start := events.ToolCallStartData{CallID: "c_1", ToolName: "shell", ArgumentsJSON: `{"command":"old"}`}
	output := events.ToolCallOutputDeltaData{CallID: "c_1", ToolName: "shell", Delta: "old output"}
	end := events.ToolCallEndData{CallID: "c_1", ToolName: "shell", Output: "old output", Error: "exit 1"}
	quiet := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":false,"communicate_quiet":true}`)
	for _, settled := range []struct {
		name, tool string
		// seen are the settled call's events that arrive ahead of its result,
		// and late those that arrive after it.
		seen, late []events.EventData
	}{
		{name: "every event seen", tool: "shell", seen: []events.EventData{start, output, end}},
		{name: "a late end", tool: "shell", seen: []events.EventData{start}, late: []events.EventData{output, end}},
		{name: "every event late", tool: "shell", late: []events.EventData{start, output, end}},
		{name: "a quiet communicate call, every event late", tool: "communicate", late: []events.EventData{
			events.CommunicatePreviewStartData{CallID: "c_1"},
			events.CommunicatePreviewDeltaData{CallID: "c_1", Delta: "old message"},
			events.ToolCallStartData{CallID: "c_1", ToolName: "communicate", IsResultTool: true},
			events.ToolCallEndData{CallID: "c_1", ToolName: "communicate", IsResultTool: true, ToolState: quiet},
		}},
	} {
		for _, order := range []string{recordedBeforeSettledRoundEnds, recordedBeforeStart, recordedAfterStart} {
			t.Run(settled.name+"/"+order, func(t *testing.T) {
				o := newOverlay()
				o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
				o.Recorded(assistantRecord(0, "t_1", "r_1", callPart("c_1", settled.tool)))
				for _, data := range settled.seen {
					o.Event(events.New(data))
				}
				o.Recorded(toolResultsRecord(1, "t_1", "c_1"))

				reused := assistantRecord(2, "t_1", "r_2", callPart("c_1", "shell"))
				historyKey := transcriptindex.ItemKey("t_1", appwire.ThreadItemPosition{Entry: 3, Item: 0})
				if order == recordedBeforeSettledRoundEnds {
					o.Recorded(reused)
				}
				for _, data := range settled.late {
					none(t, o.Event(events.New(data)))
				}
				if ended := one(t, o.Event(events.New(events.RoundEndedData{RoundID: "r_1"}))); ended.Method != appwire.NotifyOverlayEnd {
					t.Fatalf("the settled call's round ended with %+v, want only its end", ended)
				}
				o.Event(events.New(events.RoundStartedData{RoundID: "r_2"}))
				if order == recordedBeforeStart {
					o.Recorded(reused)
				}
				if order == recordedAfterStart {
					historyKey = ""
				}
				live := upserted(t, one(t, o.Event(events.New(events.ToolCallStartData{CallID: "c_1", ToolName: "shell", ArgumentsJSON: `{"command":"new"}`}))))
				if live.HistoryKey != historyKey || live.RoundID != "r_2" || live.Item.Status != appwire.TurnStatusInProgress ||
					live.Item.ArgumentsJSON != `{"command":"new"}` || live.Item.Output != "" || live.Item.Error != "" {
					t.Fatalf("the new call is live as %+v, want it running under history key %q", live, historyKey)
				}
				if order == recordedAfterStart {
					o.Recorded(reused)
				}
				got := delta(t, one(t, o.Event(events.New(events.ToolCallOutputDeltaData{CallID: "c_1", ToolName: "shell", Delta: "new output"}))))
				if got.Key != live.Key || got.Delta != "new output" {
					t.Fatalf("output delta = %+v, want the new call's", got)
				}

				o.Recorded(toolResultsRecord(3, "t_1", "c_1"))
				if items := o.Snapshot(); len(items) != 0 {
					t.Fatalf("the new call's own result left %+v", items)
				}
			})
		}
	}
}

// An observed run opens a round per call, so a call still runs after the next
// call's round has opened.
func TestACallStaysLiveWhenALaterRoundOpens(t *testing.T) {
	o := newOverlay()
	o.Event(events.New(events.RoundStartedData{RoundID: "r_1"}))
	o.Recorded(assistantRecord(0, "t_1", "r_1", callPart("c_1", "shell")))
	live := upserted(t, one(t, o.Event(events.New(events.ToolCallStartData{CallID: "c_1", ToolName: "shell"}))))
	o.Event(events.New(events.RoundStartedData{RoundID: "r_2"}))
	ended := upserted(t, one(t, o.Event(events.New(events.ToolCallEndData{CallID: "c_1", ToolName: "shell", Output: "out"}))))
	if ended.Key != live.Key || ended.Item.Output != "out" || ended.Item.Status != apptranscript.SettledToolStatus(false) {
		t.Fatalf("the first call ended as %+v, want its own live state %q settled", ended, live.Key)
	}
}
