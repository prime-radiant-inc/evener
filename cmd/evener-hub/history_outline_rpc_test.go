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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appitempaging"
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
	ref := "local:" + entry.Row().ID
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
	ref := "local:" + entry.Row().ID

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
	ref := "local:" + entry.Row().ID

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
				Thread:         appwire.Thread{ID: entry.Row().ID, Evener: appwire.EvenerThread{Ref: "local:" + entry.Row().ID, InstanceID: "new-instance"}},
				BootGeneration: "42", Epoch: 7,
			}}
			source.canceled = make(chan struct{})
			if failed {
				source.readErr = appwire.SessionUnavailable("fixture")
			}
			sources.Add(source)
			client := dialHubClientForConfig(t, cfg, sources)

			response, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
				Ref: "local:" + entry.Row().ID, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline,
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
	question := strings.Repeat("q", 17<<10)
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn", schema.NewTurn(schema.TurnUserInput, llm.User(question))),
		execution("turn", schema.NewTurn(schema.TurnAssistant, llm.Assistant("first answer"))),
		completedExecution("turn"),
	)
	client := dialHubClientForConfig(t, cfg, appsource.NewRegistry())
	ref := "local:" + entry.Row().ID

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
	omittedPosition, ok := outlineOmittedMessagePosition(t, read.Thread.Turns, question)
	if !ok {
		t.Fatalf("outline read of a %d-byte message carried no omitted body", len(question))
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
	hydrated := false
	for index, item := range fetched.Items {
		if item.Position == nil || *item.Position != positions[index] {
			t.Fatalf("item %d position=%+v, want %+v", index, item.Position, positions[index])
		}
		if *item.Position != omittedPosition {
			continue
		}
		hydrated = true
		if item.BodyOmitted || item.Text != question {
			t.Fatalf("fetched message omitted=%v text=%d bytes, want the full %d-byte body",
				item.BodyOmitted, len(item.Text), len(question))
		}
	}
	if !hydrated {
		t.Fatalf("items fetch returned no item at the omitted message position %+v", omittedPosition)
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

// outlineOmittedMessagePosition finds the user message the outline stripped
// for exceeding the inline body limit and checks its preview shape.
func outlineOmittedMessagePosition(t *testing.T, turns []appwire.Turn, body string) (appwire.ThreadItemPosition, bool) {
	t.Helper()
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.Type != "userMessage" || !item.BodyOmitted {
				continue
			}
			if item.Position == nil {
				t.Fatal("omitted outline message carries no position")
			}
			if len(item.Text) >= len(body) || !strings.HasPrefix(body, item.Text) {
				t.Fatalf("omitted outline message text=%d bytes, want a preview of the %d-byte body", len(item.Text), len(body))
			}
			if item.BodyBytes != len(body) {
				t.Fatalf("omitted outline message bodyBytes=%d, want %d", item.BodyBytes, len(body))
			}
			return *item.Position, true
		}
	}
	return appwire.ThreadItemPosition{}, false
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
				Type: "commandExecution", ID: "item-1", TranscriptKey: "item-1", ToolName: "shell",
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

func TestLiveDeltaOnlyReadSkipsSavedFallbackAndEnrichesChanges(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("saved", schema.NewTurn(schema.TurnUserInput, llm.User("saved-only"))),
		completedExecution("saved"),
	)
	sessionID := entry.Row().ID
	cwd := t.TempDir()
	writeOutputImageFixture(t, cwd, "shot.png", []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	sources := appsource.NewRegistry()
	source := &servingLiveSource{read: appwire.ThreadReadResponse{
		Thread: appwire.Thread{
			ID: sessionID, SessionID: sessionID, CWD: cwd,
			Evener: appwire.EvenerThread{Ref: "local:" + sessionID},
		},
		BootGeneration: "42", Epoch: 7, DeltaOnly: true,
		Changes: &appwire.HistoryChanges{Items: []appwire.ThreadItem{{
			Type: "commandExecution", ID: "change-1", TranscriptKey: "change-1",
			ToolName: "shell", Status: appwire.TurnStatusCompleted,
			OutputImages: []appwire.OutputImage{{
				Source: "tool-result", SHA: "abc", URL: "/s/" + sessionID + "/images/abc",
			}},
			OutlineMeta: &appwire.ThreadItemOutlineMeta{OutputImagePaths: []string{"shot.png"}},
		}}},
	}}
	source.canceled = make(chan struct{})
	sources.Add(source)
	client := dialHubClientForConfig(t, cfg, sources)

	response, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
		Ref: "local:" + sessionID, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline,
		HeldSnapshot: &appwire.SnapshotIdentity{Incarnation: "live-incarnation", Length: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !response.DeltaOnly {
		t.Fatalf("live delta read deltaOnly=%t, want true", response.DeltaOnly)
	}
	if len(response.Thread.Turns) != 0 {
		t.Fatalf("live delta read returned %d turns, want none", len(response.Thread.Turns))
	}
	if response.FallbackReason != "" {
		t.Fatalf("live delta read fallback=%q, want no saved fallback", response.FallbackReason)
	}
	if response.ServedFrom != "live-daemon" {
		t.Fatalf("live delta read served from %q", response.ServedFrom)
	}
	if response.Changes == nil || len(response.Changes.Items) != 1 {
		t.Fatalf("live delta changes=%+v, want one changed item", response.Changes)
	}
	images := response.Changes.Items[0].OutputImages
	if !hasOutputImage(images, func(image appwire.OutputImage) bool { return image.Path == "shot.png" && image.URL != "" }) {
		t.Fatalf("live delta output images=%#v, want the file-backed shot.png descriptor", images)
	}
	if !hasOutputImage(images, func(image appwire.OutputImage) bool { return image.URL == "/s/"+sessionID+"/images/abc" }) {
		t.Fatalf("live delta output images=%#v, want the local sha route kept", images)
	}
}

func TestRemoteDeltaOnlyReadSkipsFallbackAndStripsChangesImages(t *testing.T) {
	remote, calls := newScriptedRemoteHub(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{
				ProtocolVersion: appwire.ProtocolVersion, SourceID: "local",
				Features: appwire.FeatureSet{HistoryOutlineV1: true},
			}
		case appwire.MethodThreadHistoryRead:
			return appwire.ThreadReadResponse{
				Thread:         appwire.Thread{ID: "t1", SessionID: "t1", Source: "local", Evener: appwire.EvenerThread{Ref: "local:t1"}},
				BootGeneration: "1", Epoch: 1, DeltaOnly: true,
				Changes: &appwire.HistoryChanges{Items: []appwire.ThreadItem{{
					Type: "commandExecution", ID: "change-1",
					OutputImages: []appwire.OutputImage{{
						Source: "tool-result", SHA: "deadbeef", URL: "/s/remote-session/images/deadbeef",
					}},
				}}},
			}
		default:
			return appwire.EmptyResponse{}
		}
	})
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) { return remote, nil })
	hub := newWebSourceTestServer(t, source)
	client := dialHubRPCInitialized(t, hub)

	response, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
		Ref: "h1:t1", IncludeTurns: true, ItemsView: appwire.ItemsViewOutline,
		HeldSnapshot: &appwire.SnapshotIdentity{Incarnation: "remote-incarnation", Length: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !response.DeltaOnly {
		t.Fatalf("remote delta read deltaOnly=%t, want true", response.DeltaOnly)
	}
	if len(response.Thread.Turns) != 0 {
		t.Fatalf("remote delta read returned %d turns, want none", len(response.Thread.Turns))
	}
	if response.FallbackReason != "" {
		t.Fatalf("remote delta read fallback=%q, want no saved fallback", response.FallbackReason)
	}
	if response.Changes == nil || len(response.Changes.Items) != 1 || len(response.Changes.Items[0].OutputImages) != 1 {
		t.Fatalf("remote delta changes=%+v", response.Changes)
	}
	if url := response.Changes.Items[0].OutputImages[0].URL; url != "" {
		t.Fatalf("remote delta kept hub-relative route %q", url)
	}
	params := scriptedRemoteHubParams[appwire.ThreadReadParams](t, calls(), appwire.MethodThreadHistoryRead)
	outlineReads := 0
	for _, param := range params {
		if param.Ref == "local:t1" && param.ItemsView == appwire.ItemsViewOutline {
			outlineReads++
		}
	}
	if outlineReads == 0 {
		t.Fatalf("remote read params=%+v", params)
	}
}

func TestListItemTurnsFullViewAcceptsLargerItemLimit(t *testing.T) {
	source := &itemPackingRPCSource{readCandidates: appsource.ItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: testItemCandidates(45)},
		Identity:   appitempaging.CursorIdentity{ThreadRef: "codex:full-view", Incarnation: "full-view", ProjectionVersion: 1},
		Exhausted:  true,
	}}
	response, handled, err := listItemTurns(context.Background(), source, appwire.ThreadTurnsListParams{
		Ref: "codex:full-view", ItemsView: string(appwire.TurnItemsViewFull), ItemLimit: 45,
	}, nil)
	if err != nil {
		t.Fatalf("listItemTurns full view itemLimit 45: %v", err)
	}
	if !handled {
		t.Fatal("listItemTurns handled = false, want true")
	}
	if got := len(flattenTestItems(response.Data)); got != 45 {
		t.Fatalf("listItemTurns full view returned %d items, want 45", got)
	}
}

// seedFullViewTurns seeds a saved session with one item per turn and returns
// the hub config, the entry and the client's ref.
func seedFullViewTurns(t *testing.T, turns int) (hubcore.WebConfig, hubcore.PastEntry, string) {
	t.Helper()
	entries := make([]schema.Turn, 0, turns*2)
	for index := range turns {
		turnID := fmt.Sprintf("turn-%02d", index)
		entries = append(entries,
			execution(turnID, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("question %d", index)))),
			completedExecution(turnID),
		)
	}
	cfg, entry, _ := seedIndexedPastSession(t, entries...)
	return cfg, entry, "local:" + entry.Row().ID
}

// TestSavedFullViewReadKeepsRaisedLimit proves a saved-index read honors the
// raised full-view limit its request validation accepted instead of failing
// the legacy item page maximum.
func TestSavedFullViewReadKeepsRaisedLimit(t *testing.T) {
	const turns = 45
	cfg, _, ref := seedFullViewTurns(t, turns)
	client := dialHubClientForConfig(t, cfg, appsource.NewRegistry())

	response, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull), ItemLimit: turns,
	})
	if err != nil {
		t.Fatalf("full-view read with itemLimit %d: %v", turns, err)
	}
	if got := len(outlineItemPositions(t, response.Thread.Turns)); got != turns {
		t.Fatalf("full-view read returned %d items, want %d", got, turns)
	}
	if response.ServedFrom != "saved-index" {
		t.Fatalf("full-view read served from %q", response.ServedFrom)
	}
}

// TestSavedFullViewPackingReadsImageOnce proves a saved full-view page
// resolves its file-backed image from the canonicalized candidates once,
// instead of rereading the file on every size probe.
func TestSavedFullViewPackingReadsImageOnce(t *testing.T) {
	const turns = 40
	bulk := strings.Repeat("x", 48<<10)
	entries := make([]schema.Turn, 0, turns*3)
	for index := range turns {
		turnID := fmt.Sprintf("turn-%02d", index)
		if index == turns-1 {
			entries = append(entries,
				toolCallEntry(turnID, "call-image", "read_file", `{"file_path":"shot.png"}`),
				toolResultsEntry(turnID, "call-image", "read_file", "read"),
				completedExecution(turnID),
			)
			continue
		}
		callID := fmt.Sprintf("call-%02d", index)
		entries = append(entries,
			toolCallEntry(turnID, callID, "shell", `{"command":"true"}`),
			toolResultsEntry(turnID, callID, "shell", fmt.Sprintf("output-%02d %s", index, bulk)),
			completedExecution(turnID),
		)
	}
	cfg, entry, _ := seedIndexedPastSession(t, entries...)
	ref := "local:" + entry.Row().ID
	writeOutputImageFixture(t, entry.Row().WorkingDir, "shot.png", []byte("\x89PNG\r\n\x1a\nfixture"))

	reads := &imageReadLog{}
	originalReadFile := outputImageReadFile
	outputImageReadFile = reads.read
	t.Cleanup(func() { outputImageReadFile = originalReadFile })
	client := dialHubClientForConfig(t, cfg, appsource.NewRegistry())
	if _, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull), ItemLimit: 3,
	}); err != nil {
		t.Fatalf("small full-view read: %v", err)
	}
	imageReadsForOnePage := reads.take()
	if imageReadsForOnePage == 0 {
		t.Fatal("small full-view read resolved no file-backed image")
	}

	large, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull), ItemLimit: turns,
	})
	if err != nil {
		t.Fatalf("large full-view read: %v", err)
	}
	if got := len(outlineItemPositions(t, large.Thread.Turns)); got >= turns {
		t.Fatalf("large full-view read kept %d of %d items, want the packer to shrink the page", got, turns)
	}
	var images []appwire.OutputImage
	for _, turn := range large.Thread.Turns {
		for _, item := range turn.Items {
			images = append(images, item.OutputImages...)
		}
	}
	if !hasOutputImage(images, func(image appwire.OutputImage) bool {
		return image.Path == "shot.png" && image.URL != ""
	}) {
		t.Fatalf("large full-view read output images=%+v, want the file-backed route", images)
	}
	if got := reads.take(); got != imageReadsForOnePage {
		t.Fatalf("large full-view read read the image %d times, want %d: the packer must resolve it once before probing",
			got, imageReadsForOnePage)
	}
}

// imageReadLog records outputImageReadFile calls from the test goroutine and
// the hub's serving goroutines.
type imageReadLog struct {
	mu    sync.Mutex
	paths []string
}

func (l *imageReadLog) read(name string) ([]byte, error) {
	l.mu.Lock()
	l.paths = append(l.paths, name)
	l.mu.Unlock()
	return os.ReadFile(name)
}

// take returns the number of reads recorded since the last take.
func (l *imageReadLog) take() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := len(l.paths)
	l.paths = nil
	return count
}

// TestSavedFullViewTurnsListKeepsRaisedLimit proves a saved-index list page
// before a boundary honors the raised full-view limit instead of failing the
// legacy item page maximum.
func TestSavedFullViewTurnsListKeepsRaisedLimit(t *testing.T) {
	const turns = 45
	cfg, _, ref := seedFullViewTurns(t, turns)
	client := dialHubClientForConfig(t, cfg, appsource.NewRegistry())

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
		Ref: ref, ItemsView: string(appwire.TurnItemsViewFull), ItemLimit: turns, Before: &before,
	})
	if err != nil {
		t.Fatalf("full-view turns list with itemLimit %d: %v", turns, err)
	}
	if got := len(outlineItemPositions(t, page.Data)); got != turns-1 {
		t.Fatalf("full-view turns list returned %d items, want %d", got, turns-1)
	}
}

// TestArchivedFullViewReadKeepsRaisedLimit proves an archived session's
// production-shaped local route serves the saved index with the request's own
// full-view limit instead of the live-failure fallback's 40-item bound.
func TestArchivedFullViewReadKeepsRaisedLimit(t *testing.T) {
	const turns = 45
	cfg, _, ref := seedFullViewTurns(t, turns)
	client := archivedSessionClient(t, cfg)

	response, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull), ItemLimit: turns,
	})
	if err != nil {
		t.Fatalf("archived full-view read with itemLimit %d: %v", turns, err)
	}
	if got := len(outlineItemPositions(t, response.Thread.Turns)); got != turns {
		t.Fatalf("archived full-view read returned %d items, want %d", got, turns)
	}
	if response.FallbackReason != "" {
		t.Fatalf("archived full-view read fallback reason = %q, want none", response.FallbackReason)
	}
	if response.ServedFrom != "saved-index" {
		t.Fatalf("archived full-view read served from %q", response.ServedFrom)
	}
}

// archivedSessionClient wires the production archived-session shape onto cfg:
// the local source resolves every local ref, its dead route answers the read,
// and the roster establishes that no daemon owns the session.
func archivedSessionClient(t *testing.T, cfg hubcore.WebConfig) *appwire.Client {
	t.Helper()
	runDir := t.TempDir()
	roster := hubcore.NewRoster(runDir, nil)
	roster.Refresh()
	cfg.RunDir = runDir
	cfg.Roster = roster
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSourceWithEntries(appwire.LocalSourceID, func() []appsource.LocalDaemonEntry { return nil }, nil))
	return dialHubClientForConfig(t, cfg, sources)
}

// archivedSessionHub wires the production archived-session shape: the local
// source resolves every local ref, its dead route answers the read, and the
// roster establishes that no daemon owns the session.
func archivedSessionHub(t *testing.T) (*appwire.Client, hubcore.PastEntry) {
	t.Helper()
	const turns = 2
	entries := make([]schema.Turn, 0, turns*2)
	for index := range turns {
		turnID := fmt.Sprintf("turn-%02d", index)
		entries = append(entries,
			execution(turnID, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("question %d", index)))),
			execution(turnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("answer %d", index)))),
			completedExecution(turnID),
		)
	}
	cfg, entry, _ := seedIndexedPastSession(t, entries...)
	return archivedSessionClient(t, cfg), entry
}

// TestArchivedOutlineReadStaysOutline proves an archived session whose local
// route answers with a dead session is served as an ordinary saved outline
// read, including its held-snapshot delta, rather than as the live-failure
// full-body fallback.
func TestArchivedOutlineReadStaysOutline(t *testing.T) {
	client, entry := archivedSessionHub(t)
	ref := "local:" + entry.Row().ID
	params := appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline}

	first, err := client.ThreadHistoryRead(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if first.FallbackReason != "" {
		t.Fatalf("archived outline read fallback reason = %q, want none", first.FallbackReason)
	}
	if first.ServedFrom != "saved-index" {
		t.Fatalf("archived outline read served from %q", first.ServedFrom)
	}
	if first.Snapshot == nil || first.Snapshot.Incarnation == "" {
		t.Fatalf("archived outline read snapshot=%+v", first.Snapshot)
	}
	if len(first.Thread.Turns) == 0 {
		t.Fatal("archived outline read returned no turns")
	}

	deltaParams := params
	deltaParams.HeldSnapshot = first.Snapshot
	delta, err := client.ThreadHistoryRead(t.Context(), deltaParams)
	if err != nil {
		t.Fatal(err)
	}
	if !delta.DeltaOnly || len(delta.Thread.Turns) != 0 {
		t.Fatalf("held archived outline read deltaOnly=%t turns=%d, want a delta", delta.DeltaOnly, len(delta.Thread.Turns))
	}

	positions := outlineItemPositions(t, first.Thread.Turns)
	if len(positions) < 2 {
		t.Fatalf("archived outline read positions=%d, want at least 2", len(positions))
	}
	before := positions[len(positions)-1]
	older, err := client.ThreadHistoryTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemsView: appwire.ItemsViewOutline, Before: &before,
	})
	if err != nil {
		t.Fatalf("archived outline turns list: %v", err)
	}
	if older.FallbackReason != "" {
		t.Fatalf("archived outline turns list fallback reason = %q, want none", older.FallbackReason)
	}
	if older.ServedFrom != "saved-index" {
		t.Fatalf("archived outline turns list served from %q", older.ServedFrom)
	}
	if len(older.Data) == 0 {
		t.Fatal("archived outline turns list returned no turns")
	}
}

// TestArchivedItemsFetchUsesSavedIndex proves an archived session whose local
// route answers with a dead session hydrates item bodies from the saved index
// instead of returning the dead route's error.
func TestArchivedItemsFetchUsesSavedIndex(t *testing.T) {
	client, entry := archivedSessionHub(t)
	ref := "local:" + entry.Row().ID

	read, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline})
	if err != nil {
		t.Fatal(err)
	}
	positions := outlineItemPositions(t, read.Thread.Turns)
	if len(positions) == 0 || read.Snapshot == nil || read.Snapshot.Incarnation == "" {
		t.Fatalf("outline read positions=%d snapshot=%+v", len(positions), read.Snapshot)
	}
	fetched, err := client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref: ref, Incarnation: read.Snapshot.Incarnation, Positions: positions,
	})
	if err != nil {
		t.Fatalf("archived items fetch: %v", err)
	}
	if len(fetched.Items) != len(positions) {
		t.Fatalf("archived items fetch returned %d items, want %d", len(fetched.Items), len(positions))
	}
	if fetched.ServedFrom != "saved-index" {
		t.Fatalf("archived items fetch served from %q", fetched.ServedFrom)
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

func hasOutputImage(images []appwire.OutputImage, match func(appwire.OutputImage) bool) bool {
	return slices.ContainsFunc(images, match)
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

func TestSavedOutlineReadOmitsHistoricalDelegatesAndKeepsSkills(t *testing.T) {
	isolateThreadSkillHome(t)
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn-1", schema.NewTurn(schema.TurnUserInput, llm.User("question"))),
		execution("turn-1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("answer"))),
		completedExecution("turn-1"),
	)
	writeSkillFixture(t, filepath.Join(entry.Row().WorkingDir, "skills"), "project-skill", "project description")
	writeSkillFile(t, filepath.Join(entry.Row().WorkingDir, "skills", "broken-skill", "SKILL.md"), "---\nname: [\n---\n")

	delegateDir := filepath.Join(entry.StateDir, "sessions", entry.Row().ID)
	if err := os.MkdirAll(delegateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	childWriter, err := transcript.NewWriter(filepath.Join(entry.StateDir, "sessions", "child-hist.transcript.jsonl"), transcript.Header{
		SessionID:       "child-hist",
		ParentSessionID: entry.Row().ID,
		ProfileID:       "openai",
		Model:           "gpt-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := childWriter.Close(); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000100, 0).UTC()
	descriptor := map[string]any{
		"child_session_id":  "child-hist",
		"transcript_ref":    "local:child-hist",
		"owner_session_id":  entry.Row().ID,
		"task":              "historical delegate task",
		"description":       "historical delegate task",
		"agent_type":        "explorer",
		"tool_name_ceiling": []string{"communicate"},
		"resumable":         true,
		"config":            map[string]any{},
	}
	batch, err := json.Marshal(map[string]any{"events": []any{
		map[string]any{
			"kind": "delegate_created", "seq": 1, "ts": now,
			"delegate_id": "dlg_hist", "created": map[string]any{"descriptor": descriptor},
		},
		map[string]any{
			"kind": "delegate_run_started", "seq": 2, "ts": now.Add(time.Second),
			"delegate_id": "dlg_hist", "run_started": map[string]any{"generation": 1, "trigger": "initial", "started_at": now.Add(time.Second)},
		},
		map[string]any{
			"kind": "delegate_run_finished", "seq": 3, "ts": now.Add(2 * time.Second),
			"delegate_id": "dlg_hist", "run_finished": map[string]any{
				"generation":  1,
				"outcome":     map[string]any{"status": "completed", "ended_at": now.Add(2 * time.Second)},
				"disposition": "reported",
				"delivery_id": "dlg_hist/delivery/1",
				"packet":      map[string]any{"kind": "reported", "message": "done"},
			},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	journal := append([]byte("{\"version\":1}\n"), append(batch, '\n')...)
	if err := os.WriteFile(filepath.Join(delegateDir, "delegates.jsonl"), journal, 0o600); err != nil {
		t.Fatal(err)
	}

	client := dialHubClientForConfig(t, cfg, appsource.NewRegistry())
	ref := "local:" + entry.Row().ID
	outlineParams := appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline}

	requireSavedOutlineDiagnostics := func(t *testing.T, label string, diag *appwire.EvenerDiagnostics) {
		t.Helper()
		if diag == nil {
			t.Fatalf("%s: diagnostics = nil, want skills populated", label)
		}
		if len(diag.Delegates) != 0 {
			t.Fatalf("%s: delegates = %+v, want historical terminal delegates omitted", label, diag.Delegates)
		}
		if len(diag.DelegateDiagnostics) != 0 {
			t.Fatalf("%s: delegateDiagnostics = %+v, want none", label, diag.DelegateDiagnostics)
		}
		if len(diag.SkillDiagnostics) != 0 {
			t.Fatalf("%s: skillDiagnostics = %+v, want none", label, diag.SkillDiagnostics)
		}
		if !hasSkill(diag.Skills, "project-skill") {
			t.Fatalf("%s: skills = %+v, want project-skill", label, diag.Skills)
		}
	}

	initial, err := client.ThreadHistoryRead(t.Context(), outlineParams)
	if err != nil {
		t.Fatal(err)
	}
	requireSavedOutlineDiagnostics(t, "initial saved outline read", initial.Thread.Evener.Diagnostics)

	deltaParams := outlineParams
	deltaParams.HeldSnapshot = initial.Snapshot
	delta, err := client.ThreadHistoryRead(t.Context(), deltaParams)
	if err != nil {
		t.Fatal(err)
	}
	if !delta.DeltaOnly || len(delta.Thread.Turns) != 0 {
		t.Fatalf("saved deltaOnly=%v turns=%d, want empty delta", delta.DeltaOnly, len(delta.Thread.Turns))
	}
	requireSavedOutlineDiagnostics(t, "saved deltaOnly confirmation", delta.Thread.Evener.Diagnostics)

	full, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull),
	})
	if err != nil {
		t.Fatal(err)
	}
	fullDiag := full.Thread.Evener.Diagnostics
	if fullDiag == nil || len(fullDiag.Delegates) != 1 || fullDiag.Delegates[0].DelegateID != "dlg_hist" || !fullDiag.Delegates[0].Terminal {
		t.Fatalf("saved full read delegates = %+v, want terminal dlg_hist", fullDiag)
	}
	if !hasSkill(fullDiag.Skills, "project-skill") || len(fullDiag.SkillDiagnostics) == 0 {
		t.Fatalf("saved full read skills/diagnostics = %+v, want project-skill and skill diagnostics", fullDiag)
	}

	mergedOutline, err := mergePastThreadForRead(t.Context(), cfg, outlineParams, appwire.Thread{ID: entry.Row().ID, SessionID: entry.Row().ID}, false)
	if err != nil {
		t.Fatal(err)
	}
	requireSavedOutlineDiagnostics(t, "live-descendant outline merge", mergedOutline.Evener.Diagnostics)

	mergedFull, err := mergePastThreadForRead(t.Context(), cfg, appwire.ThreadReadParams{Ref: ref, ItemsView: string(appwire.TurnItemsViewFull)}, appwire.Thread{ID: entry.Row().ID, SessionID: entry.Row().ID}, false)
	if err != nil {
		t.Fatal(err)
	}
	if mergedFull.Evener.Diagnostics == nil || len(mergedFull.Evener.Diagnostics.Delegates) != 1 {
		t.Fatalf("full merge delegates = %+v, want dlg_hist", mergedFull.Evener.Diagnostics)
	}

	childLive := appwire.Thread{
		ID: entry.Row().ID, SessionID: entry.Row().ID,
		Evener: appwire.EvenerThread{
			Kind:      "subagent",
			ParentRef: "local:parent",
			Diagnostics: &appwire.EvenerDiagnostics{
				Tools: []appwire.EvenerToolInfo{{Name: "read_file", Source: "core"}},
			},
		},
	}
	mergedChildOutline, err := mergePastThreadForRead(t.Context(), cfg, outlineParams, childLive, false)
	if err != nil {
		t.Fatal(err)
	}
	requireSavedOutlineDiagnostics(t, "live-descendant outline merge", mergedChildOutline.Evener.Diagnostics)
	if got := mergedChildOutline.Evener.Diagnostics.Tools; len(got) != 1 || got[0].Name != "read_file" {
		t.Fatalf("live-descendant outline merge tools = %+v, want the child's own inventory", got)
	}
	mergedChildFull, err := mergePastThreadForRead(t.Context(), cfg, appwire.ThreadReadParams{Ref: ref, ItemsView: string(appwire.TurnItemsViewFull)}, childLive, false)
	if err != nil {
		t.Fatal(err)
	}
	childFullDiag := mergedChildFull.Evener.Diagnostics
	if childFullDiag == nil || len(childFullDiag.Delegates) != 1 || childFullDiag.Delegates[0].DelegateID != "dlg_hist" {
		t.Fatalf("live-descendant full merge delegates = %+v, want dlg_hist", childFullDiag)
	}
	if len(childFullDiag.Tools) != 1 || !hasSkill(childFullDiag.Skills, "project-skill") {
		t.Fatalf("live-descendant full merge diagnostics = %+v, want tools and project-skill", childFullDiag)
	}

	forkLive := appwire.Thread{
		ID: entry.Row().ID, SessionID: entry.Row().ID,
		Evener: appwire.EvenerThread{
			Kind:      "fork",
			ParentRef: "local:parent",
			Diagnostics: &appwire.EvenerDiagnostics{
				Tools: []appwire.EvenerToolInfo{{Name: "read_file", Source: "core"}},
			},
		},
	}
	mergedFork, err := mergePastThreadForRead(t.Context(), cfg, outlineParams, forkLive, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(mergedFork.Evener.Diagnostics.Tools) != 1 || hasSkill(mergedFork.Evener.Diagnostics.Skills, "project-skill") {
		t.Fatalf("fork merge diagnostics = %+v, want only the live tools", mergedFork.Evener.Diagnostics)
	}
}

func TestHubSlimsLiveOutlineDiagnosticsFromOlderDaemon(t *testing.T) {
	makeFullDiagnostics := func(nilInventory bool) *appwire.EvenerDiagnostics {
		diag := &appwire.EvenerDiagnostics{
			Skills:           []appwire.EvenerSkillInfo{{Name: "kept-skill"}},
			TurnSlots:        &appwire.EvenerTurnSlots{InUse: 1, Cap: 4, Jobs: 1, Drives: 1},
			Tools:            []appwire.EvenerToolInfo{{Name: "shell", Source: "builtin"}},
			MCP:              []appwire.EvenerMCPServerInfo{{Name: "srv", Tools: []string{"ping"}, Status: "connected"}},
			SkillDiagnostics: []appwire.EvenerSkillDiagnostic{{Category: "invalid", Name: "bad"}},
			HookEvents:       []appwire.EvenerHookEventStatus{{Event: "SessionStart", Count: 1}},
			Jobs:             []appwire.EvenerJobInfo{{JobID: "job_1", Status: "completed"}},
			Watches:          []appwire.EvenerWatchInfo{{ID: "watch_1", Source: "job_1"}},
			Agents:           []string{"explorer"},
			Delegates: []appwire.EvenerDelegateInfo{
				{DelegateID: "dlg_live", ChildSessionID: "c1", TranscriptRef: "local:c1", Terminal: false, Status: "running", Task: "huge task payload", Message: json.RawMessage(`"huge message"`)},
				{DelegateID: "dlg_done", ChildSessionID: "c2", TranscriptRef: "local:c2", Terminal: true, Status: "completed"},
			},
		}
		if !nilInventory {
			diag.Commands = []appwire.CommandDescriptor{}
			diag.Plugins = []appwire.EvenerPluginInfo{}
		}
		return diag
	}

	for _, tc := range []struct {
		name         string
		deltaOnly    bool
		nilInventory bool
	}{
		{name: "live outline window with empty inventories", deltaOnly: false, nilInventory: false},
		{name: "live deltaOnly confirmation with nil inventories", deltaOnly: true, nilInventory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testWebConfig(t, hubcore.WebConfig{StateDir: t.TempDir()})
			sources := appsource.NewRegistry()
			sessionID := "th_older_daemon"
			readResp := appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID: sessionID, SessionID: sessionID,
					Evener: appwire.EvenerThread{
						Ref:         "local:" + sessionID,
						Diagnostics: makeFullDiagnostics(tc.nilInventory),
					},
				},
				BootGeneration: "10", Epoch: 2, DeltaOnly: tc.deltaOnly,
			}
			if !tc.deltaOnly {
				readResp.Thread.Turns = []appwire.Turn{{
					ID: "turn-1", Status: appwire.TurnStatusCompleted,
					Items: []appwire.ThreadItem{{
						Type: "agentMessage", ID: "m1", TranscriptKey: "m1", Text: "hi",
						Position: &appwire.ThreadItemPosition{Entry: 1, Item: 0},
					}},
				}}
			}
			source := &servingLiveSource{read: readResp, canceled: make(chan struct{})}
			sources.Add(source)
			client := dialHubClientForConfig(t, cfg, sources)

			params := appwire.ThreadReadParams{Ref: "local:" + sessionID, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline}
			if tc.deltaOnly {
				params.HeldSnapshot = &appwire.SnapshotIdentity{Incarnation: "inc", Length: 1}
			}
			got, err := client.ThreadHistoryRead(t.Context(), params)
			if err != nil {
				t.Fatal(err)
			}
			diag := got.Thread.Evener.Diagnostics
			if diag == nil {
				t.Fatal("outline diagnostics = nil")
			}
			if (diag.Commands == nil) != tc.nilInventory || (diag.Plugins == nil) != tc.nilInventory {
				t.Fatalf("commandsNil=%v pluginsNil=%v, want %v", diag.Commands == nil, diag.Plugins == nil, tc.nilInventory)
			}
			if len(diag.Skills) != 1 || diag.Skills[0].Name != "kept-skill" || diag.TurnSlots == nil || diag.TurnSlots.Cap != 4 {
				t.Fatalf("outline lost kept fields: %+v", diag)
			}
			if len(diag.Tools) != 1 || diag.Tools[0].Name != "shell" {
				t.Fatalf("outline tools = %+v, want the session's tool inventory", diag.Tools)
			}
			if len(diag.MCP) != 0 || len(diag.Jobs) != 0 || len(diag.Watches) != 0 ||
				len(diag.HookEvents) != 0 || len(diag.Agents) != 0 || len(diag.SkillDiagnostics) != 0 {
				t.Fatalf("outline retained heavy diagnostics: %+v", diag)
			}
			if len(diag.Delegates) != 1 || diag.Delegates[0].DelegateID != "dlg_live" || len(diag.Delegates[0].Message) != 0 {
				t.Fatalf("outline delegates = %+v, want only slimmed non-terminal dlg_live", diag.Delegates)
			}

			if !tc.deltaOnly {
				full, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
					Ref: "local:" + sessionID, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull),
				})
				if err != nil {
					t.Fatal(err)
				}
				fullDiag := full.Thread.Evener.Diagnostics
				if fullDiag == nil || len(fullDiag.Tools) != 1 || len(fullDiag.Delegates) != 2 {
					t.Fatalf("full read lost diagnostics: %+v", fullDiag)
				}
			}
		})
	}
}
