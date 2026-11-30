package appwire

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestOutlineWireConstants(t *testing.T) {
	if ItemsViewOutline != "outline" {
		t.Fatalf("ItemsViewOutline = %q, want %q", ItemsViewOutline, "outline")
	}
	if ErrorOutlineUnsupported != ErrorInfo("outlineUnsupported") {
		t.Fatalf("ErrorOutlineUnsupported = %q, want %q", ErrorOutlineUnsupported, "outlineUnsupported")
	}
}

func TestNormalizeTranscriptItemLimitForView(t *testing.T) {
	tests := []struct {
		name    string
		view    string
		in      int
		want    int
		wantErr bool
	}{
		{"outline default", ItemsViewOutline, 0, 1000, false},
		{"outline at default", ItemsViewOutline, 1000, 1000, false},
		{"outline max", ItemsViewOutline, 2000, 2000, false},
		{"outline over max", ItemsViewOutline, 2001, 0, true},
		{"outline negative", ItemsViewOutline, -1, 0, true},
		{"full default", string(TurnItemsViewFull), 0, 40, false},
		{"full at legacy max", string(TurnItemsViewFull), 40, 40, false},
		{"full max", string(TurnItemsViewFull), 200, 200, false},
		{"full over max", string(TurnItemsViewFull), 201, 0, true},
		{"full negative", string(TurnItemsViewFull), -1, 40, false},
		{"fragment default", string(TurnItemsViewFragment), 0, 40, false},
		{"fragment max", string(TurnItemsViewFragment), 200, 200, false},
		{"fragment over max", string(TurnItemsViewFragment), 201, 0, true},
		{"fragment negative", string(TurnItemsViewFragment), -1, 40, false},
		{"legacy default", "", 0, 40, false},
		{"legacy max", "", 40, 40, false},
		{"legacy over max", "", 41, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeTranscriptItemLimitForView(tc.in, tc.view)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizeTranscriptItemLimitForView(%d, %q) accepted, want error", tc.in, tc.view)
				}
				if got != 0 {
					t.Fatalf("NormalizeTranscriptItemLimitForView(%d, %q) returned %d on error, want zero unusable value", tc.in, tc.view, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeTranscriptItemLimitForView(%d, %q): %v", tc.in, tc.view, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeTranscriptItemLimitForView(%d, %q) = %d, want %d", tc.in, tc.view, got, tc.want)
			}
		})
	}
}

func TestValidateThreadReadParamsOutlineExclusivity(t *testing.T) {
	rev := uint64(1)
	excludeConversation := false
	held := &SnapshotIdentity{Incarnation: "inc", Length: 5}
	valid := ThreadReadParams{
		Ref: "local:thread", IncludeTurns: true, ItemsView: ItemsViewOutline, ItemLimit: 1000, HeldSnapshot: held,
	}
	if err := ValidateThreadReadParams(valid); err != nil {
		t.Fatalf("outline read with a held snapshot: %v", err)
	}

	invalid := []struct {
		name   string
		params ThreadReadParams
	}{
		{"content selection", ThreadReadParams{
			Ref: "local:thread", ItemsView: ItemsViewOutline, IncludeConversation: &excludeConversation,
		}},
		{"turn window", ThreadReadParams{
			Ref: "local:thread", ItemsView: ItemsViewOutline, TurnWindow: &ThreadTurnWindow{Latest: 1},
		}},
		{"fetch cursor", ThreadReadParams{
			Ref: "local:thread", ItemsView: ItemsViewOutline, FetchCursor: "opaque",
		}},
		{"answer continuation", ThreadReadParams{
			Ref: "local:thread", ItemsView: ItemsViewOutline,
			AnswerContinuation: &AnswerContinuationQuery{AncestorTurnID: "turn_a", CandidateTurnID: "turn_b"},
		}},
		{"pending ask page", ThreadReadParams{
			Ref: "local:thread", ItemsView: ItemsViewOutline, ExpectedAskRevision: &rev, ExpectedAskBootGeneration: "boot",
		}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateThreadReadParams(tc.params); err == nil {
				t.Fatalf("outline read with %s accepted, want error", tc.name)
			}
			legacy := tc.params
			legacy.ItemsView = ""
			if err := ValidateThreadReadParams(legacy); err != nil {
				t.Fatalf("legacy read with %s: %v", tc.name, err)
			}
		})
	}
}

func TestValidateThreadReadParamsOutlineLimit(t *testing.T) {
	for _, tc := range []struct {
		limit   int
		wantErr bool
	}{
		{0, false},
		{1000, false},
		{2000, false},
		{2001, true},
		{-1, true},
	} {
		params := ThreadReadParams{Ref: "local:thread", IncludeTurns: true, ItemsView: ItemsViewOutline, ItemLimit: tc.limit}
		err := ValidateThreadReadParams(params)
		if tc.wantErr && err == nil {
			t.Errorf("outline read limit %d accepted, want error", tc.limit)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("outline read limit %d: %v", tc.limit, err)
		}
	}
}

func TestValidateThreadTurnsListParamsViewLimits(t *testing.T) {
	tests := []struct {
		name    string
		view    string
		limit   int
		wantErr bool
	}{
		{"outline default", ItemsViewOutline, 0, false},
		{"outline max", ItemsViewOutline, 2000, false},
		{"outline over max", ItemsViewOutline, 2001, true},
		{"outline negative", ItemsViewOutline, -1, true},
		{"full max", string(TurnItemsViewFull), 200, false},
		{"full over max", string(TurnItemsViewFull), 201, true},
		{"fragment max", string(TurnItemsViewFragment), 200, false},
		{"fragment over max", string(TurnItemsViewFragment), 201, true},
		{"legacy max", "", 40, false},
		{"legacy over max", "", 41, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := ThreadTurnsListParams{ThreadID: "thread", Cursor: "opaque", ItemsView: tc.view, ItemLimit: tc.limit}
			err := ValidateThreadTurnsListParams(params)
			if tc.wantErr && err == nil {
				t.Fatalf("view %q limit %d accepted, want error", tc.view, tc.limit)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("view %q limit %d: %v", tc.view, tc.limit, err)
			}
		})
	}
}

func TestValidateThreadTurnsListParamsOutlineExclusivity(t *testing.T) {
	excludeConversation := false
	tests := []struct {
		name          string
		contentParams ThreadContentParams
		windowParams  ThreadWindowParams
	}{
		{"content selection", ThreadContentParams{IncludeConversation: &excludeConversation}, ThreadWindowParams{}},
		{"turn window", ThreadContentParams{}, ThreadWindowParams{TurnWindow: &ThreadTurnWindow{Latest: 1}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := ThreadTurnsListParams{
				ThreadID:            "thread",
				Cursor:              "opaque",
				ThreadContentParams: tc.contentParams,
				ThreadWindowParams:  tc.windowParams,
				ItemsView:           ItemsViewOutline,
			}
			if err := ValidateThreadTurnsListParams(params); err == nil {
				t.Fatalf("outline list with %s accepted, want error", tc.name)
			}
			params.ItemsView = ""
			if err := ValidateThreadTurnsListParams(params); err != nil {
				t.Fatalf("legacy list with %s: %v", tc.name, err)
			}
		})
	}
}

func TestValidateThreadWindowParamsCapsItemLimit(t *testing.T) {
	window := ThreadWindowParams{TurnWindow: &ThreadTurnWindow{Latest: 1}}
	if err := ValidateThreadWindowParams(window, TranscriptItemPageLimit); err != nil {
		t.Fatalf("window limit %d: %v", TranscriptItemPageLimit, err)
	}
	if err := ValidateThreadWindowParams(window, TranscriptItemPageLimit+1); err == nil {
		t.Fatalf("window limit %d accepted, want error", TranscriptItemPageLimit+1)
	}
	outlineWindow := ThreadReadParams{
		Ref: "local:thread", ItemsView: ItemsViewOutline, ItemLimit: 1000, ThreadWindowParams: window,
	}
	if err := ValidateThreadReadParams(outlineWindow); err == nil {
		t.Fatal("outline read with a turn window accepted, want error")
	}
}

func TestThreadItemOutlineWireRoundTrip(t *testing.T) {
	taskMutation := false
	watchHasBody := true
	routineNotification := true
	item := ThreadItem{
		Type: "commandExecution", ID: "item_1",
		BodyOmitted: true, BodyBytes: 40000, EphemeralFlush: true,
		OutlineMeta: &ThreadItemOutlineMeta{
			SummaryTarget: "internal/apptranscript/outline.go",
			SummaryDetail: "lines 1-20",
			TaskMutation:  &taskMutation,
			TaskSummary:   "2 tasks",
			Delegate: &OutlineDelegateMeta{
				DelegateID: "dlg_1", TranscriptRef: "local:child", Status: "running",
				Reason: "waiting", Error: "boom", ExhaustionBudget: "0 of 3", ExhaustionLimit: 3,
				PromptPreview: "do the thing", Action: "delegate", RunningInBackground: true,
			},
			FirstSubstantiveLine: "first line",
			JobSummary:           "job running",
			WatchSummary:         "watching",
			WatchHasBody:         &watchHasBody,
			WatchRecords: []OutlineWatchRecord{{
				ID: "watch_1", State: "watching", Source: "transcript",
				Condition: "when ready", Deliveries: 2, Note: "note", EndReason: "done",
			}},
			AskUser: &OutlineAskUserMeta{Questions: []OutlineAskUserQuestion{{
				Header: "Pick one", Question: "Which?", OptionLabels: []string{"A", "B"},
			}}},
			BinaryPayloadKind:       "image",
			OutputImagePaths:        []string{"/tmp/out.png"},
			ThoughtCharCount:        1200,
			ThoughtPreview:          "considering",
			RoutineNotification:     &routineNotification,
			NotificationHeaders:     []OutlineNotificationHeader{{Type: "delegate", Title: "delegate finished", Tone: "neutral"}},
			HasQuietYieldCommentary: true,
			EchoesTurnError:         true,
		},
	}

	fields := outlineJSONFields(t, item)
	for _, key := range []string{"bodyOmitted", "bodyBytes", "ephemeralFlush", "outlineMeta"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("outlined item wire lacks %q: %s", key, fields)
		}
	}
	var decoded ThreadItem
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, item) {
		t.Fatalf("thread item round trip:\n got %+v\nwant %+v", decoded, item)
	}

	legacy := outlineJSONFields(t, ThreadItem{})
	for _, key := range []string{"bodyOmitted", "bodyBytes", "ephemeralFlush", "outlineMeta"} {
		if _, ok := legacy[key]; ok {
			t.Fatalf("zero-value item serialized outline field %q: %v", key, legacy)
		}
	}
}

func TestThreadReadResponseOutlineWire(t *testing.T) {
	response := ThreadReadResponse{DeltaOnly: true, ReplacedHeldHistory: true}
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ThreadReadResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.DeltaOnly || !decoded.ReplacedHeldHistory {
		t.Fatalf("read response round trip lost outline flags: %+v", decoded)
	}
	fields := outlineJSONFields(t, response)
	if string(fields["deltaOnly"]) != "true" || string(fields["replacedHeldHistory"]) != "true" {
		t.Fatalf("read response wire flags = %s / %s", fields["deltaOnly"], fields["replacedHeldHistory"])
	}

	legacy := outlineJSONFields(t, ThreadReadResponse{})
	for _, key := range []string{"deltaOnly", "replacedHeldHistory"} {
		if _, ok := legacy[key]; ok {
			t.Fatalf("zero-value read response serialized %q: %v", key, legacy)
		}
	}
}

func TestThreadHistoryItemsFetchWireRoundTrip(t *testing.T) {
	params := ThreadHistoryItemsFetchParams{
		Ref: "local:thread", Incarnation: "inc",
		Positions: []ThreadItemPosition{{Entry: 1, Item: 2}, {Entry: 3, Item: 4, Sub: 5}},
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	var decodedParams ThreadHistoryItemsFetchParams
	if err := json.Unmarshal(raw, &decodedParams); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decodedParams, params) {
		t.Fatalf("fetch params round trip:\n got %+v\nwant %+v", decodedParams, params)
	}

	response := ThreadHistoryItemsFetchResponse{
		Items:              []ThreadItem{{Type: "agentMessage", ID: "item_1", Text: "hello"}},
		RemainingPositions: []ThreadItemPosition{{Entry: 9, Item: 1}},
		MissingPositions:   []ThreadItemPosition{{Entry: 9, Item: 2}},
		Snapshot:           &SnapshotIdentity{Incarnation: "inc", Length: 12},
		BootGeneration:     "3",
		Epoch:              2,
		ServedFrom:         "live-daemon", AsOf: "2026-11-30T00:00:00Z", InstanceID: "inst",
	}
	raw, err = json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	var decodedResponse ThreadHistoryItemsFetchResponse
	if err := json.Unmarshal(raw, &decodedResponse); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decodedResponse, response) {
		t.Fatalf("fetch response round trip:\n got %+v\nwant %+v", decodedResponse, response)
	}
	fields := outlineJSONFields(t, response)
	for _, key := range []string{"items", "remainingPositions", "missingPositions", "snapshot", "bootGeneration", "epoch", "servedFrom", "asOf", "instanceId"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("fetch response wire lacks %q: %v", key, fields)
		}
	}
}

func TestFeatureSetHistoryOutlineV1Wire(t *testing.T) {
	fields := outlineJSONFields(t, FeatureSet{HistoryOutlineV1: true})
	if string(fields["historyOutlineV1"]) != "true" {
		t.Fatalf("historyOutlineV1 wire = %s, want true", fields["historyOutlineV1"])
	}
	legacy := outlineJSONFields(t, FeatureSet{})
	if _, ok := legacy["historyOutlineV1"]; ok {
		t.Fatalf("zero-value feature set serialized historyOutlineV1: %v", legacy)
	}
}

func outlineJSONFields(t *testing.T, value any) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %T: %v", value, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("marshal %T produced a non-object: %v", value, err)
	}
	return fields
}

func TestValidateThreadHistoryItemsFetchParams(t *testing.T) {
	position := []ThreadItemPosition{{Entry: 1, Item: 2}}
	tooMany := make([]ThreadItemPosition, 65)
	for i := range tooMany {
		tooMany[i] = ThreadItemPosition{Entry: uint64(i + 1)}
	}
	cases := []struct {
		name    string
		params  ThreadHistoryItemsFetchParams
		wantErr bool
	}{
		{"ref target", ThreadHistoryItemsFetchParams{Ref: "local:thread", Incarnation: "inc", Positions: position}, false},
		{"thread target", ThreadHistoryItemsFetchParams{ThreadID: "thread", Incarnation: "inc", Positions: position}, false},
		{"missing incarnation", ThreadHistoryItemsFetchParams{Ref: "local:thread", Positions: position}, true},
		{"blank incarnation", ThreadHistoryItemsFetchParams{Ref: "local:thread", Incarnation: "  ", Positions: position}, true},
		{"no positions", ThreadHistoryItemsFetchParams{Ref: "local:thread", Incarnation: "inc"}, true},
		{"too many positions", ThreadHistoryItemsFetchParams{Ref: "local:thread", Incarnation: "inc", Positions: tooMany}, true},
		{"no target", ThreadHistoryItemsFetchParams{Incarnation: "inc", Positions: position}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateThreadHistoryItemsFetchParams(tc.params); (err != nil) != tc.wantErr {
				t.Fatalf("ValidateThreadHistoryItemsFetchParams(%+v) = %v, want error=%v", tc.params, err, tc.wantErr)
			}
		})
	}
}
