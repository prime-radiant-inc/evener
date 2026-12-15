package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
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
	call := llm.ToolCallData{ID: "call_1", Name: "communicate", Type: "function", Arguments: json.RawMessage(`{"content":"hi","next":"send_and_end_turn"}`)}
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

func TestOutlineReadSlimsDiagnostics(t *testing.T) {
	exitCode := 0
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_outline_diag",
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
	)
	st.settle(t)
	setEnvelope(st.srv, func(e *stubThreadEnvelopeSource) {
		e.detailedStatus = DetailedStatus{
			Commands: []appwire.CommandDescriptor{{Name: "deploy", Source: "project"}},
			Plugins: []PluginStatusInfo{{
				Name: "tools-plugin", Version: "1.0.0", SkillCount: 1, AgentCount: 1, HookCount: 1, MCPCount: 1,
			}},
			Skills: []SkillInfo{{
				Name: "review", Description: "review changes", UserInvocable: true, Available: true, AllowedTools: []string{"read_file"},
			}},
			TurnSlots: &TurnSlotStatus{InUse: 2, Cap: 50, Jobs: 1, Drives: 1},
			Delegates: []DelegateStatusInfo{
				{
					DelegateID: "dlg_live", OwnerSessionID: "th_outline_diag", RootSessionID: "th_outline_diag",
					ChildSessionID: "child_live", TranscriptRef: "local:child_live", Type: "delegate",
					Lifecycle: "running", Phase: "running", Status: "running", Terminal: false,
					Task: "live work", Description: "live work", Message: json.RawMessage(`"raw"`),
				},
				{
					DelegateID: "dlg_done", OwnerSessionID: "th_outline_diag", RootSessionID: "th_outline_diag",
					ChildSessionID: "child_done", TranscriptRef: "local:child_done", Type: "delegate",
					Lifecycle: "idle", Phase: "idle", Status: "idle", Outcome: "completed", Terminal: true,
					Task: "finished work",
				},
			},
			Jobs:       []JobStatusInfo{{JobID: "job_1", JobType: "shell", Status: "completed", ExitCode: &exitCode, Command: "make"}},
			Tools:      []ToolInfo{{Name: "read_file", Source: "builtin"}},
			MCP:        []MCPServerInfo{{Name: "mcp_srv", Tools: []string{"query"}, Status: "connected"}},
			HookEvents: []HookEventStatus{{Event: "PreToolUse", Count: 1, Tier: "claude-compatible-subset", Supported: true}},
			Watches:    []agent.WatchStatusInfo{{ID: "watch_1", Source: "timer", Active: true}},
			Agents:     []string{"explorer"},
			SkillDiagnostics: []SkillDiagnosticInfo{{
				Category: "collision", Name: "review", Source: "/a", OtherSource: "/b", Message: "duplicate",
			}},
		}
	})
	client := dialServerAppWire(t, st.srv)

	requireSlimDiagnostics := func(t *testing.T, label string, diag *appwire.EvenerDiagnostics) {
		t.Helper()
		if diag == nil {
			t.Fatalf("%s: diagnostics = nil", label)
		}
		wantCommands := []appwire.CommandDescriptor{{Name: "deploy", Source: "project"}}
		if !reflect.DeepEqual(diag.Commands, wantCommands) {
			t.Fatalf("%s: commands = %+v, want %+v", label, diag.Commands, wantCommands)
		}
		wantPlugins := []appwire.EvenerPluginInfo{{Name: "tools-plugin", Version: "1.0.0", SkillCount: 1, AgentCount: 1, HookCount: 1, MCPCount: 1}}
		if !reflect.DeepEqual(diag.Plugins, wantPlugins) {
			t.Fatalf("%s: plugins = %+v, want %+v", label, diag.Plugins, wantPlugins)
		}
		wantSkills := []appwire.EvenerSkillInfo{{
			Name: "review", Description: "review changes", UserInvocable: true, Available: true, AllowedTools: []string{"read_file"},
		}}
		if !reflect.DeepEqual(diag.Skills, wantSkills) {
			t.Fatalf("%s: skills = %+v, want %+v", label, diag.Skills, wantSkills)
		}
		wantSlots := &appwire.EvenerTurnSlots{InUse: 2, Cap: 50, Jobs: 1, Drives: 1}
		if !reflect.DeepEqual(diag.TurnSlots, wantSlots) {
			t.Fatalf("%s: turnSlots = %+v, want %+v", label, diag.TurnSlots, wantSlots)
		}
		if len(diag.Delegates) != 1 || diag.Delegates[0].DelegateID != "dlg_live" || diag.Delegates[0].Terminal {
			t.Fatalf("%s: delegates = %+v, want only non-terminal dlg_live", label, diag.Delegates)
		}
		if diag.Delegates[0].Description != "" || len(diag.Delegates[0].Message) != 0 {
			t.Fatalf("%s: non-terminal delegate was not slimmed for roster: %+v", label, diag.Delegates[0])
		}
		wantTools := []appwire.EvenerToolInfo{{Name: "read_file", Source: "builtin"}}
		if !reflect.DeepEqual(diag.Tools, wantTools) {
			t.Fatalf("%s: tools = %+v, want %+v", label, diag.Tools, wantTools)
		}
		if len(diag.Jobs) != 0 || len(diag.MCP) != 0 || len(diag.HookEvents) != 0 ||
			len(diag.Watches) != 0 || len(diag.Agents) != 0 || len(diag.SkillDiagnostics) != 0 {
			t.Fatalf("%s: outline diagnostics retained omitted fields: %+v", label, diag)
		}
	}

	params := outlineReadParams("local:th_outline_diag")
	initial := historyRead(t, client, params)
	requireSlimDiagnostics(t, "initial outline read", initial.Thread.Evener.Diagnostics)

	if initial.Snapshot == nil {
		t.Fatal("initial outline read carried no snapshot")
	}
	deltaParams := params
	deltaParams.HeldSnapshot = initial.Snapshot
	delta := historyRead(t, client, deltaParams)
	if !delta.DeltaOnly || len(delta.Thread.Turns) != 0 {
		t.Fatalf("caught-up outline read deltaOnly=%v turns=%d, want empty delta", delta.DeltaOnly, len(delta.Thread.Turns))
	}
	requireSlimDiagnostics(t, "deltaOnly outline confirmation", delta.Thread.Evener.Diagnostics)

	full := historyRead(t, client, appwire.ThreadReadParams{
		Ref:          "local:th_outline_diag",
		IncludeTurns: true,
		ItemsView:    string(appwire.TurnItemsViewFull),
	})
	fullDiag := full.Thread.Evener.Diagnostics
	if fullDiag == nil {
		t.Fatal("full read diagnostics = nil")
	}
	if len(fullDiag.Delegates) != 2 || len(fullDiag.Jobs) != 1 || len(fullDiag.Tools) != 1 ||
		len(fullDiag.MCP) != 1 || len(fullDiag.HookEvents) != 1 || len(fullDiag.Watches) != 1 ||
		len(fullDiag.Agents) != 1 || len(fullDiag.SkillDiagnostics) != 1 {
		t.Fatalf("full read lost diagnostics fields: %+v", fullDiag)
	}
}

func TestOutlineReadDiagnosticsPreservesNilVsEmptyCommandsAndPlugins(t *testing.T) {
	for _, tc := range []struct {
		name     string
		commands []appwire.CommandDescriptor
		plugins  []PluginStatusInfo
		wantNil  bool
	}{
		{name: "nil inventories stay absent", commands: nil, plugins: nil, wantNil: true},
		{name: "empty inventories stay present", commands: []appwire.CommandDescriptor{}, plugins: []PluginStatusInfo{}, wantNil: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newServedTranscript(t, NewServer(ServerConfig{}), "th_outline_inv",
				schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
			)
			st.settle(t)
			setEnvelope(st.srv, func(e *stubThreadEnvelopeSource) {
				e.detailedStatus = DetailedStatus{
					Commands: tc.commands,
					Plugins:  tc.plugins,
					Tools:    []ToolInfo{{Name: "read_file", Source: "builtin"}},
				}
			})
			client := dialServerAppWire(t, st.srv)
			resp := historyRead(t, client, outlineReadParams("local:th_outline_inv"))
			diag := resp.Thread.Evener.Diagnostics
			if diag == nil {
				t.Fatal("outline diagnostics = nil")
			}
			if (diag.Commands == nil) != tc.wantNil || (diag.Plugins == nil) != tc.wantNil {
				t.Fatalf("commandsNil=%v pluginsNil=%v, want %v", diag.Commands == nil, diag.Plugins == nil, tc.wantNil)
			}
			if len(diag.Tools) != 1 || diag.Tools[0].Name != "read_file" {
				t.Fatalf("outline diagnostics tools = %+v, want the session's tool inventory", diag.Tools)
			}
		})
	}
}
