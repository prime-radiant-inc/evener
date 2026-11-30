package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/llm"
)

// dialHubClientForConfig builds the hub's RPC surface around cfg and returns
// an initialized client.
func dialHubClientForConfig(t *testing.T, cfg hubcore.WebConfig, sources *appsource.Registry) *appwire.Client {
	t.Helper()
	app := newHubAppServer(cfg, sources)
	hub := httptest.NewServer(http.HandlerFunc(app.ServeWebSocket))
	t.Cleanup(hub.Close)
	return dialHubRPCInitialized(t, hub)
}

func TestHubAdvertisesHistoryOutlineV1(t *testing.T) {
	hub := newWebSourceTestServer(t)
	client := dialHubRPCInitialized(t, hub)
	if !client.Features().HistoryOutlineV1 {
		t.Fatal("hub did not advertise HistoryOutlineV1")
	}
}

func TestSavedOutlineReadDeltaAndReplacement(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn", schema.NewTurn(schema.TurnUserInput, llm.User("first question"))),
		execution("turn", schema.NewTurn(schema.TurnAssistant, llm.Assistant("first answer"))),
		completedExecution("turn"),
	)
	client := dialHubClientForConfig(t, cfg, appsource.NewRegistry())
	ref := "local:" + entry.Meta.ID
	params := appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline}

	first, err := client.ThreadHistoryRead(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Thread.Turns) == 0 {
		t.Fatal("saved outline read returned no turns")
	}
	if first.DeltaOnly || first.ReplacedHeldHistory {
		t.Fatalf("fresh outline read deltaOnly=%t replacedHeldHistory=%t", first.DeltaOnly, first.ReplacedHeldHistory)
	}
	if first.Snapshot == nil || first.Snapshot.Incarnation == "" {
		t.Fatalf("fresh outline read snapshot=%+v", first.Snapshot)
	}

	deltaParams := params
	deltaParams.RequestGeneration = 2
	deltaParams.HeldSnapshot = first.Snapshot
	delta, err := client.ThreadHistoryRead(t.Context(), deltaParams)
	if err != nil {
		t.Fatal(err)
	}
	if !delta.DeltaOnly {
		t.Fatalf("held-snapshot outline read deltaOnly=%t, want a delta", delta.DeltaOnly)
	}
	if len(delta.Thread.Turns) != 0 {
		t.Fatalf("delta outline read returned %d turns, want none", len(delta.Thread.Turns))
	}
	if delta.Changes == nil {
		t.Fatal("delta outline read carried no changes")
	}
	if delta.RequestGeneration != 2 {
		t.Fatalf("delta request generation=%d, want 2", delta.RequestGeneration)
	}

	replacedParams := params
	replacedParams.HeldSnapshot = &appwire.SnapshotIdentity{Incarnation: "another-incarnation", Length: 1}
	replaced, err := client.ThreadHistoryRead(t.Context(), replacedParams)
	if err != nil {
		t.Fatal(err)
	}
	if !replaced.ReplacedHeldHistory || replaced.DeltaOnly {
		t.Fatalf("stale-snapshot outline read deltaOnly=%t replacedHeldHistory=%t", replaced.DeltaOnly, replaced.ReplacedHeldHistory)
	}
	if len(replaced.Thread.Turns) == 0 {
		t.Fatal("replacement outline read returned no turns")
	}
	if replaced.Changes != nil {
		t.Fatal("replacement outline read carried changes")
	}
}

func TestSavedOutlineTurnsListKeepsOutlineView(t *testing.T) {
	const turns = 45
	entries := make([]schema.Turn, 0, turns*2)
	for index := range turns {
		turnID := fmt.Sprintf("turn-%02d", index)
		entries = append(entries,
			execution(turnID, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("question %d", index)))),
			completedExecution(turnID),
		)
	}
	cfg, entry, _ := seedIndexedPastSession(t, entries...)
	client := dialHubClientForConfig(t, cfg, appsource.NewRegistry())
	ref := "local:" + entry.Meta.ID

	first, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline})
	if err != nil {
		t.Fatal(err)
	}
	positions := outlineItemPositions(t, first.Thread.Turns)
	if len(positions) != turns {
		t.Fatalf("outline read returned %d positions, want %d", len(positions), turns)
	}
	before := positions[len(positions)-1]
	page, err := client.ThreadHistoryTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemsView: appwire.ItemsViewOutline, ItemLimit: 41, Before: &before,
	})
	if err != nil {
		t.Fatalf("outline turns list with itemLimit 41: %v", err)
	}
	if got := len(outlineItemPositions(t, page.Data)); got != 41 {
		t.Fatalf("outline turns list returned %d items, want 41", got)
	}
	if page.ServedFrom != "saved-index" {
		t.Fatalf("outline turns list served from %q", page.ServedFrom)
	}
}

func TestOutlineUnsupportedIsNotAnsweredFromSavedHistory(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn", schema.NewTurn(schema.TurnUserInput, llm.User("saved"))),
		completedExecution("turn"),
	)
	sources := appsource.NewRegistry()
	source := &servingLiveSource{readErr: appwire.OutlineUnsupported()}
	source.canceled = make(chan struct{})
	sources.Add(source)
	client := dialHubClientForConfig(t, cfg, sources)
	ref := "local:" + entry.Meta.ID

	_, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline})
	requireOutlineUnsupported(t, err)

	before := appwire.ThreadItemPosition{Entry: 1}
	_, err = client.ThreadHistoryTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemsView: appwire.ItemsViewOutline, ItemLimit: 10, Before: &before,
	})
	requireOutlineUnsupported(t, err)
}

func TestSavedFallbackForOutlineReadIsAFullBoundedWindow(t *testing.T) {
	const turns = 45
	entries := make([]schema.Turn, 0, turns*2)
	for index := range turns {
		turnID := fmt.Sprintf("turn-%02d", index)
		entries = append(entries,
			execution(turnID, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("question %d", index)))),
			completedExecution(turnID),
		)
	}
	cfg, entry, _ := seedIndexedPastSession(t, entries...)
	for _, failed := range []bool{false, true} {
		name := "live-read-empty"
		if failed {
			name = "live-read-failed"
		}
		t.Run(name, func(t *testing.T) {
			sources := appsource.NewRegistry()
			source := &servingLiveSource{read: appwire.ThreadReadResponse{
				Thread:         appwire.Thread{ID: entry.Meta.ID, Evener: appwire.EvenerThread{Ref: "local:" + entry.Meta.ID, InstanceID: "new-instance"}},
				BootGeneration: "42", Epoch: 7,
			}}
			source.canceled = make(chan struct{})
			if failed {
				source.readErr = appwire.SessionUnavailable("fixture")
			}
			sources.Add(source)
			client := dialHubClientForConfig(t, cfg, sources)

			response, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
				Ref: "local:" + entry.Meta.ID, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline,
				ItemLimit: 100, RequestGeneration: 3,
				HeldSnapshot: &appwire.SnapshotIdentity{Incarnation: "stale-held", Length: 0},
			})
			if err != nil {
				t.Fatal(err)
			}
			if response.DeltaOnly || response.ReplacedHeldHistory {
				t.Fatalf("fallback outline read deltaOnly=%t replacedHeldHistory=%t", response.DeltaOnly, response.ReplacedHeldHistory)
			}
			if got := len(outlineItemPositions(t, response.Thread.Turns)); got != appwire.TranscriptItemPageLimit {
				t.Fatalf("fallback outline read returned %d items, want the full-view cap %d", got, appwire.TranscriptItemPageLimit)
			}
			if response.ServedFrom != "saved-index" || response.FallbackReason != name {
				t.Fatalf("fallback serving facts = %+v, want saved-index/%s", response.HistoryServingFacts, name)
			}
		})
	}
}

func TestSavedOutlineItemsFetchHydratesPositions(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn", schema.NewTurn(schema.TurnUserInput, llm.User("first question"))),
		execution("turn", schema.NewTurn(schema.TurnAssistant, llm.Assistant("first answer"))),
		completedExecution("turn"),
	)
	client := dialHubClientForConfig(t, cfg, appsource.NewRegistry())
	ref := "local:" + entry.Meta.ID

	read, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline})
	if err != nil {
		t.Fatal(err)
	}
	if read.Snapshot == nil || read.Snapshot.Incarnation == "" {
		t.Fatalf("outline read snapshot=%+v", read.Snapshot)
	}
	positions := outlineItemPositions(t, read.Thread.Turns)
	if len(positions) == 0 {
		t.Fatal("outline read returned no positions")
	}

	fetched, err := client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref: ref, Incarnation: read.Snapshot.Incarnation, Positions: positions,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fetched.Items) != len(positions) {
		t.Fatalf("items fetch returned %d items, want %d", len(fetched.Items), len(positions))
	}
	for index, item := range fetched.Items {
		if item.Position == nil || *item.Position != positions[index] {
			t.Fatalf("item %d position=%+v, want %+v", index, item.Position, positions[index])
		}
	}
	if fetched.Snapshot == nil || fetched.Snapshot.Incarnation != read.Snapshot.Incarnation {
		t.Fatalf("items fetch snapshot=%+v, want incarnation %q", fetched.Snapshot, read.Snapshot.Incarnation)
	}
	if fetched.ServedFrom != "saved-index" {
		t.Fatalf("items fetch served from %q", fetched.ServedFrom)
	}

	_, err = client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref: ref, Incarnation: "another-incarnation", Positions: positions,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("stale items fetch err=%v, want a WireError", err)
	}
	data, ok := appwire.DecodedErrorData(wireErr.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorTranscriptItemCursorStale {
		t.Fatalf("stale items fetch error data=%#v, want transcriptItemCursorStale", wireErr.Data)
	}
}

// historyItemsLiveSource is a live local source that implements the outline
// body-hydration method with one scripted reply.
type historyItemsLiveSource struct {
	servingLiveSource
	fetched appwire.ThreadHistoryItemsFetchResponse
}

func (s *historyItemsLiveSource) FetchHistoryItems(context.Context, appwire.ThreadHistoryItemsFetchParams) (appwire.ThreadHistoryItemsFetchResponse, error) {
	return s.fetched, nil
}

func TestLiveOutlineItemsFetchResolvesFileBackedImages(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "shot.png"), []byte("\x89PNG\r\n\x1a\nfixture"), 0o644); err != nil {
		t.Fatal(err)
	}
	position := appwire.ThreadItemPosition{Entry: 1}
	sources := appsource.NewRegistry()
	source := &historyItemsLiveSource{
		servingLiveSource: servingLiveSource{
			read: appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "live-session", SessionID: "live-session", CWD: cwd}},
		},
		fetched: appwire.ThreadHistoryItemsFetchResponse{
			Items: []appwire.ThreadItem{{
				Type: "commandExecution", ID: "item-1", TranscriptKey: "item-1", ToolName: "read_file",
				Status: appwire.TurnStatusCompleted, Position: &position,
				OutlineMeta: &appwire.ThreadItemOutlineMeta{OutputImagePaths: []string{"shot.png"}},
			}},
			Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc", Length: 1},
		},
	}
	source.canceled = make(chan struct{})
	sources.Add(source)
	client := dialHubClientForConfig(t, hubcore.WebConfig{Past: hubcore.NewPastIndex("")}, sources)

	fetched, err := client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref: "local:live-session", Incarnation: "inc", Positions: []appwire.ThreadItemPosition{position},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fetched.Items) != 1 {
		t.Fatalf("items fetch returned %d items, want 1", len(fetched.Items))
	}
	images := fetched.Items[0].OutputImages
	if len(images) != 1 || images[0].URL == "" {
		t.Fatalf("live items fetch output images=%+v, want one resolved file-backed route", images)
	}
	if fetched.ServedFrom != "live-daemon" {
		t.Fatalf("live items fetch served from %q", fetched.ServedFrom)
	}
}

func TestRemoteOutlineItemsFetchStripsHubRelativeRoutes(t *testing.T) {
	remote, calls := newScriptedRemoteHub(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{
				ProtocolVersion: appwire.ProtocolVersion, SourceID: "local",
				Features: appwire.FeatureSet{HistoryOutlineV1: true},
			}
		case appwire.MethodThreadHistoryItemsFetch:
			return appwire.ThreadHistoryItemsFetchResponse{
				Items: []appwire.ThreadItem{{
					Type: "commandExecution", ID: "item-1", TranscriptKey: "item-1",
					OutputImages: []appwire.OutputImage{{Source: "tool-result", SHA: "deadbeef", URL: "/s/remote-session/images/deadbeef"}},
				}},
				Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc", Length: 1},
			}
		default:
			return appwire.EmptyResponse{}
		}
	})
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) { return remote, nil })
	hub := newWebSourceTestServer(t, source)
	client := dialHubRPCInitialized(t, hub)

	position := appwire.ThreadItemPosition{Entry: 1}
	fetched, err := client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref: "h1:t1", Incarnation: "inc", Positions: []appwire.ThreadItemPosition{position},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fetched.Items) != 1 || len(fetched.Items[0].OutputImages) != 1 {
		t.Fatalf("remote items fetch response=%+v", fetched)
	}
	if url := fetched.Items[0].OutputImages[0].URL; url != "" {
		t.Fatalf("remote items fetch kept hub-relative route %q", url)
	}
	params := scriptedRemoteHubParams[appwire.ThreadHistoryItemsFetchParams](t, calls(), appwire.MethodThreadHistoryItemsFetch)
	if len(params) != 1 || params[0].Ref != "local:t1" || params[0].Incarnation != "inc" {
		t.Fatalf("remote fetch params=%+v", params)
	}
}

func outlineItemPositions(t *testing.T, turns []appwire.Turn) []appwire.ThreadItemPosition {
	t.Helper()
	var positions []appwire.ThreadItemPosition
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.Position == nil {
				t.Fatalf("outline item %q carries no position", item.ID)
			}
			positions = append(positions, *item.Position)
		}
	}
	return positions
}

func requireOutlineUnsupported(t *testing.T, err error) {
	t.Helper()
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("err=%v, want an outline-unsupported WireError", err)
	}
	data, ok := appwire.DecodedErrorData(wireErr.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorOutlineUnsupported {
		t.Fatalf("error data=%#v, want outlineUnsupported", wireErr.Data)
	}
}
