package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func outlineReadParams(ref string) appwire.ThreadReadParams {
	return appwire.ThreadReadParams{
		Ref:          ref,
		IncludeTurns: true,
		ItemsView:    appwire.ItemsViewOutline,
		ItemLimit:    appwire.OutlineTranscriptItemPageLimit,
	}
}

func historyRead(t *testing.T, client *appwire.Client, params appwire.ThreadReadParams) appwire.ThreadHistoryReadResponse {
	t.Helper()
	response, err := client.ThreadHistoryRead(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func outlineItems(turns []appwire.Turn) []appwire.ThreadItem {
	var items []appwire.ThreadItem
	for _, turn := range turns {
		items = append(items, turn.Items...)
	}
	return items
}

func findOutlineItem(t *testing.T, items []appwire.ThreadItem, itemType string) appwire.ThreadItem {
	t.Helper()
	for _, item := range items {
		if item.Type == itemType {
			return item
		}
	}
	t.Fatalf("no %s item among %d items", itemType, len(items))
	return appwire.ThreadItem{}
}

func requireFragmentTurns(t *testing.T, turns []appwire.Turn) {
	t.Helper()
	for _, turn := range turns {
		if turn.ItemsView != appwire.TurnItemsViewFragment {
			t.Fatalf("turn %q itemsView = %q, want %q", turn.ID, turn.ItemsView, appwire.TurnItemsViewFragment)
		}
	}
}

func TestAppWireInitializeAdvertisesHistoryOutlineV1(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	client := dialServerAppWire(t, srv)
	if !client.Features().HistoryOutlineV1 {
		t.Fatal("initialize does not advertise HistoryOutlineV1")
	}
}

func TestOutlineReadStripsBodiesAndCarriesOutlineMetadata(t *testing.T) {
	bigText := strings.Repeat("m", (16<<10)+1)
	bigOutput := strings.Repeat("o", 4096)
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("run")),
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: bigText},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_1", Name: "read_file", Type: "function", Arguments: json.RawMessage(`{"path":"/repo/big.go"}`)}},
		}}},
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_1", "read_file", bigOutput, false)),
	}
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_outline", turns...)
	st.settle(t)
	client := dialServerAppWire(t, st.srv)
	response := historyRead(t, client, outlineReadParams("local:th_outline"))
	if response.ServedFrom != "live-daemon" {
		t.Fatalf("outline read served from %q, want live-daemon", response.ServedFrom)
	}
	requireFragmentTurns(t, response.Thread.Turns)
	items := outlineItems(response.Thread.Turns)
	agent := findOutlineItem(t, items, "agentMessage")
	if !agent.BodyOmitted || agent.BodyBytes != len(bigText) {
		t.Fatalf("agent message bodyOmitted=%v bodyBytes=%d, want omitted %d", agent.BodyOmitted, agent.BodyBytes, len(bigText))
	}
	tool := findOutlineItem(t, items, "commandExecution")
	if !tool.BodyOmitted || tool.BodyBytes != len(bigOutput) {
		t.Fatalf("command bodyOmitted=%v bodyBytes=%d, want omitted %d", tool.BodyOmitted, tool.BodyBytes, len(bigOutput))
	}
	if tool.OutlineMeta == nil || tool.OutlineMeta.SummaryTarget != "/repo/big.go" {
		t.Fatalf("command outline meta = %+v, want summary target /repo/big.go", tool.OutlineMeta)
	}
}

func TestOutlineReadCaughtUpDeltaIsDeltaOnly(t *testing.T) {
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_delta", schema.NewTurn(schema.TurnUserInput, llm.User("one")))
	st.settle(t)
	client := dialServerAppWire(t, st.srv)
	params := outlineReadParams("local:th_delta")
	first := historyRead(t, client, params)
	if first.Snapshot == nil {
		t.Fatal("first outline read carried no snapshot")
	}
	params.HeldSnapshot = first.Snapshot
	second := historyRead(t, client, params)
	if !second.DeltaOnly || second.ReplacedHeldHistory {
		t.Fatalf("caught-up read deltaOnly=%v replacedHeldHistory=%v, want delta only", second.DeltaOnly, second.ReplacedHeldHistory)
	}
	if second.Thread.Turns != nil {
		t.Fatalf("delta-only read returned %d turns", len(second.Thread.Turns))
	}
	if second.Changes == nil {
		t.Fatal("delta-only read carried no changes")
	}
	if len(second.Changes.Items) != 0 || len(second.Changes.Turns) != 0 {
		t.Fatalf("caught-up changes = %+v, want empty", second.Changes)
	}
	if second.Snapshot == nil || second.Snapshot.Length != first.Snapshot.Length {
		t.Fatalf("caught-up snapshot = %+v, want length %d", second.Snapshot, first.Snapshot.Length)
	}
}

func TestOutlineReadAppendedDeltaCarriesChanges(t *testing.T) {
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_delta", schema.NewTurn(schema.TurnUserInput, llm.User("one")))
	st.settle(t)
	client := dialServerAppWire(t, st.srv)
	params := outlineReadParams("local:th_delta")
	first := historyRead(t, client, params)
	if first.Snapshot == nil {
		t.Fatal("first outline read carried no snapshot")
	}
	st.record(t, schema.NewTurn(schema.TurnUserInput, llm.User("two")))
	st.settle(t)
	params.HeldSnapshot = first.Snapshot
	second := historyRead(t, client, params)
	if !second.DeltaOnly || second.ReplacedHeldHistory {
		t.Fatalf("appended read deltaOnly=%v replacedHeldHistory=%v, want delta only", second.DeltaOnly, second.ReplacedHeldHistory)
	}
	if second.Changes == nil || len(second.Changes.Items) == 0 {
		t.Fatalf("appended changes = %+v, want the new item", second.Changes)
	}
	if second.Snapshot == nil || second.Snapshot.Length <= first.Snapshot.Length {
		t.Fatalf("appended snapshot = %+v, want a length past %d", second.Snapshot, first.Snapshot.Length)
	}
	if second.Thread.Turns != nil {
		t.Fatalf("delta-only read returned %d turns", len(second.Thread.Turns))
	}
}

func TestOutlineReadOverBudgetDeltaReplacesHeldHistory(t *testing.T) {
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_delta", schema.NewTurn(schema.TurnUserInput, llm.User("one")))
	st.settle(t)
	client := dialServerAppWire(t, st.srv)
	params := outlineReadParams("local:th_delta")
	first := historyRead(t, client, params)
	if first.Snapshot == nil {
		t.Fatal("first outline read carried no snapshot")
	}
	st.record(t, schema.NewTurn(schema.TurnUserInput, llm.User("two")))
	st.record(t, schema.NewTurn(schema.TurnUserInput, llm.User("three")))
	st.settle(t)
	params.HeldSnapshot = first.Snapshot
	params.ItemLimit = 1
	second := historyRead(t, client, params)
	if !second.ReplacedHeldHistory || second.DeltaOnly {
		t.Fatalf("over-budget read deltaOnly=%v replacedHeldHistory=%v, want a replacement", second.DeltaOnly, second.ReplacedHeldHistory)
	}
	if second.Changes != nil {
		t.Fatalf("replacement carried changes: %+v", second.Changes)
	}
	if len(outlineItems(second.Thread.Turns)) == 0 {
		t.Fatal("replacement carried no turns")
	}
}

func TestOutlineReadReplacesHeldHistoryFromAnotherIncarnation(t *testing.T) {
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_delta", schema.NewTurn(schema.TurnUserInput, llm.User("one")))
	st.settle(t)
	client := dialServerAppWire(t, st.srv)
	params := outlineReadParams("local:th_delta")
	first := historyRead(t, client, params)
	if first.Snapshot == nil {
		t.Fatal("first outline read carried no snapshot")
	}
	params.HeldSnapshot = &appwire.SnapshotIdentity{Incarnation: "stale-incarnation", Length: first.Snapshot.Length}
	second := historyRead(t, client, params)
	if !second.ReplacedHeldHistory || second.DeltaOnly {
		t.Fatalf("stale-incarnation read deltaOnly=%v replacedHeldHistory=%v, want a replacement", second.DeltaOnly, second.ReplacedHeldHistory)
	}
	if second.Changes != nil {
		t.Fatalf("replacement carried changes: %+v", second.Changes)
	}
	if len(outlineItems(second.Thread.Turns)) == 0 {
		t.Fatal("replacement carried no turns")
	}
}

func TestOutlineReadReplacesHeldHistoryWhileCommunicateIsPending(t *testing.T) {
	call := llm.ToolCallData{ID: "call_1", Name: "communicate", Type: "function", Arguments: json.RawMessage(`{"message":"hi","next":"send_and_end_turn"}`)}
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_pending",
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}},
	)
	st.settle(t)
	client := dialServerAppWire(t, st.srv)
	params := outlineReadParams("local:th_pending")
	first := historyRead(t, client, params)
	if first.Snapshot == nil {
		t.Fatal("first outline read carried no snapshot")
	}
	params.HeldSnapshot = first.Snapshot
	second := historyRead(t, client, params)
	if !second.ReplacedHeldHistory || second.DeltaOnly {
		t.Fatalf("pending-communicate read deltaOnly=%v replacedHeldHistory=%v, want a replacement", second.DeltaOnly, second.ReplacedHeldHistory)
	}
	if second.Changes != nil {
		t.Fatalf("replacement carried changes: %+v", second.Changes)
	}
	if len(outlineItems(second.Thread.Turns)) == 0 {
		t.Fatal("replacement carried no turns")
	}
}

func TestOutlineTurnsListPagesBackward(t *testing.T) {
	var turns []schema.Turn
	for i := range 60 {
		turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("message %d", i))))
	}
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_list", turns...)
	st.settle(t)
	client := dialServerAppWire(t, st.srv)
	params := outlineReadParams("local:th_list")
	params.ItemLimit = 50
	first := historyRead(t, client, params)
	if first.OlderCursor == "" {
		t.Fatal("first outline page carried no older cursor")
	}
	page, err := client.ThreadHistoryTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref:       "local:th_list",
		ItemsView: appwire.ItemsViewOutline,
		ItemLimit: appwire.OutlineTranscriptItemPageMax,
		Cursor:    first.OlderCursor,
	})
	if err != nil {
		t.Fatal(err)
	}
	requireFragmentTurns(t, page.Data)
	if got := len(outlineItems(page.Data)); got != 10 {
		t.Fatalf("older outline page served %d items, want 10", got)
	}
}

func TestHistoryItemsFetchHydratesWithinBudget(t *testing.T) {
	big := strings.Repeat("b", (2<<20)+64)
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_fetch",
		schema.NewTurn(schema.TurnUserInput, llm.User(big)),
		schema.NewTurn(schema.TurnUserInput, llm.User("small")),
	)
	st.settle(t)
	client := dialServerAppWire(t, st.srv)
	first := historyRead(t, client, outlineReadParams("local:th_fetch"))
	if first.Snapshot == nil {
		t.Fatal("outline read carried no snapshot")
	}
	var bigPos, smallPos appwire.ThreadItemPosition
	var foundBig, foundSmall bool
	for _, item := range outlineItems(first.Thread.Turns) {
		if item.Type != "userMessage" || item.Position == nil {
			continue
		}
		if item.BodyBytes == len(big) && item.BodyOmitted {
			bigPos, foundBig = *item.Position, true
		}
		if item.Text == "small" {
			smallPos, foundSmall = *item.Position, true
		}
	}
	if !foundBig || !foundSmall {
		t.Fatalf("outline positions found big=%v small=%v", foundBig, foundSmall)
	}
	incarnation := first.Snapshot.Incarnation
	fetched, err := client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref:         "local:th_fetch",
		Incarnation: incarnation,
		Positions:   []appwire.ThreadItemPosition{bigPos, smallPos},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fetched.ServedFrom != "live-daemon" {
		t.Fatalf("fetch served from %q, want live-daemon", fetched.ServedFrom)
	}
	if len(fetched.Items) != 1 || fetched.Items[0].Text != big || fetched.Items[0].BodyOmitted {
		t.Fatalf("fetch items = %d, want the full %d-byte item", len(fetched.Items), len(big))
	}
	if len(fetched.RemainingPositions) != 1 || fetched.RemainingPositions[0] != smallPos {
		t.Fatalf("remaining positions = %+v, want [%+v]", fetched.RemainingPositions, smallPos)
	}
	if len(fetched.MissingPositions) != 0 {
		t.Fatalf("missing positions = %+v, want none", fetched.MissingPositions)
	}
	if fetched.Snapshot == nil || fetched.Snapshot.Incarnation != incarnation || fetched.Snapshot.Length != first.Snapshot.Length {
		t.Fatalf("fetch snapshot = %+v, want incarnation %q length %d", fetched.Snapshot, incarnation, first.Snapshot.Length)
	}
	if fetched.BootGeneration != "1" {
		t.Fatalf("fetch boot generation = %q, want 1", fetched.BootGeneration)
	}

	alone, err := client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref:         "local:th_fetch",
		Incarnation: incarnation,
		Positions:   []appwire.ThreadItemPosition{bigPos},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(alone.Items) != 1 || len(alone.RemainingPositions) != 0 {
		t.Fatalf("lone oversized fetch items=%d remaining=%+v, want the item alone", len(alone.Items), alone.RemainingPositions)
	}

	missing, err := client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref:         "local:th_fetch",
		Incarnation: incarnation,
		Positions:   []appwire.ThreadItemPosition{{Entry: 9999, Item: 99}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(missing.Items) != 0 || len(missing.MissingPositions) != 1 {
		t.Fatalf("missing fetch items=%d missing=%+v, want the position reported missing", len(missing.Items), missing.MissingPositions)
	}

	_, err = client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref:         "local:th_fetch",
		Incarnation: "stale-incarnation",
		Positions:   []appwire.ThreadItemPosition{smallPos},
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("stale-incarnation fetch = %v, want a wire error", err)
	}
	data, ok := wireErr.Data.(map[string]any)
	if !ok || fmt.Sprint(data["evenerErrorInfo"]) != string(appwire.ErrorTranscriptItemCursorStale) {
		t.Fatalf("stale-incarnation fetch data = %#v, want a stale cursor", wireErr.Data)
	}
}

func TestHistoryItemsFetchIsAReadForRetirementAdmission(t *testing.T) {
	srv := NewServer(ServerConfig{})
	var got string
	srv.SetRetirementAdmission(func(_ context.Context, kind string) (func(), error) {
		got = kind
		return func() {}, nil
	})
	raw := json.RawMessage(`{"ref":"local:th_1","incarnation":"stale","positions":[{"entry":1}]}`)
	if _, err := srv.AppServer().Router().Dispatch(context.Background(), appwire.Request{Method: appwire.MethodThreadHistoryItemsFetch, Params: raw}); err == nil {
		t.Fatal("fetch dispatch against an unserved thread succeeded")
	}
	if got != "read" {
		t.Fatalf("retirement admission classified items/fetch as %q, want read", got)
	}
}

// A full view accepts up to TranscriptItemPageMax, and the daemon's indexed
// window must serve that limit instead of re-clamping to the legacy 40.
func TestFullViewReadHonorsViewPageLimit(t *testing.T) {
	const older = 20
	turns := make([]schema.Turn, 0, appwire.TranscriptItemPageMax+older)
	for i := range appwire.TranscriptItemPageMax + older {
		turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("m%d", i))))
	}
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_full", turns...)
	st.settle(t)
	client := dialServerAppWire(t, st.srv)
	response := historyRead(t, client, appwire.ThreadReadParams{
		Ref:          "local:th_full",
		IncludeTurns: true,
		ItemsView:    string(appwire.TurnItemsViewFull),
		ItemLimit:    appwire.TranscriptItemPageMax,
	})
	items := outlineItems(response.Thread.Turns)
	if len(items) != appwire.TranscriptItemPageMax {
		t.Fatalf("full read served %d items, want %d", len(items), appwire.TranscriptItemPageMax)
	}
	if response.OlderCursor == "" {
		t.Fatal("full read with older items returned no older cursor")
	}
	page, err := client.ThreadHistoryTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref:       "local:th_full",
		ItemsView: string(appwire.TurnItemsViewFull),
		ItemLimit: appwire.TranscriptItemPageMax,
		Before:    items[0].Position,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(outlineItems(page.Data)); got != older {
		t.Fatalf("continuation served %d items, want %d", got, older)
	}
}
