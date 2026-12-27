package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

func TestSlowMessageWindowAcrossHubs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		cfg := hubcore.WebConfig{HubStateRoot: t.TempDir(), Log: slog.New(slog.NewJSONHandler(&logs, nil))}
		daemonDelay := 600 * time.Millisecond
		cfg.RelayHooks.BeforeReadThread = func() { time.Sleep(daemonDelay) }
		thread := appwire.Thread{ID: "private-thread", SessionID: "private-thread", Source: "local", Evener: appwire.EvenerThread{Ref: "local:private-thread"}}
		daemon := &windowReadCapableManagerSource{&managerReadSource{
			scriptedAppSource: &scriptedAppSource{id: "local", thread: thread},
			pages: map[string]appwire.ThreadTurnsListResponse{"": {Data: []appwire.Turn{{
				ID: "private-turn", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFull,
				Items: []appwire.ThreadItem{
					{Type: "reasoning", ID: "private-a", Text: "private-trace", TranscriptKey: "private-a", Position: &appwire.ThreadItemPosition{Entry: 1}},
					{Type: "userMessage", ID: "private-b", Text: "private-π", TranscriptKey: "private-b", Position: &appwire.ThreadItemPosition{Entry: 2}},
				},
			}}}},
		}}
		owner := newProjectReadOperations(t, cfg, daemon)
		appserver.HandleTyped(owner.server.Router(), appwire.MethodThreadTurnsList, owner.turns)
		peer := slowReadTestClient(t, owner.server)
		defer peer.Close()
		remote := appsource.NewRemoteHubSource("private-host", nil, func(context.Context, string) (*appwire.Client, error) {
			time.Sleep(100 * time.Millisecond)
			return peer, nil
		})
		controller := newProjectReadOperations(t, cfg, remote)
		params := appwire.ThreadTurnsListParams{
			Ref: "private-host:private-thread", TurnWindow: &appwire.ThreadTurnWindow{Latest: 2},
			ItemTypes: []string{"messages"},
		}
		page, err := controller.turns(t.Context(), params)
		if err != nil || len(page.Data) != 1 || len(page.Data[0].Items) != 1 {
			t.Fatalf("message window = %+v, %v", page, err)
		}
		if bytes.Contains(logs.Bytes(), []byte("private-")) {
			t.Fatal("window log includes private request or response data")
		}
		dec := json.NewDecoder(&logs)
		for _, want := range []struct {
			source               string
			ms, items, bodyBytes float64
		}{
			{"daemon", 600, 2, 23},
			{"remote", 700, 1, 10},
		} {
			var got map[string]any
			if err := dec.Decode(&got); err != nil {
				t.Fatalf("%s timing: %v", want.source, err)
			}
			if got["source"] != want.source || got["source_ms"] != want.ms || got["total_ms"] != want.ms ||
				got["source_items"] != want.items || got["source_body_bytes"] != want.bodyBytes ||
				got["items"] != float64(1) || got["body_bytes"] != float64(10) || got["failed"] != false {
				t.Errorf("%s timing = %v", want.source, got)
			}
		}
		if dec.More() {
			t.Fatal("duplicate window timings")
		}
		daemonDelay = 0
		if _, err := controller.turns(t.Context(), params); err != nil || logs.Len() != 0 {
			t.Fatalf("fast window returned %v and logged %d bytes", err, logs.Len())
		}
	})
}

func TestFailedMessageWindowTimingIsPrivate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		cfg := hubcore.WebConfig{HubStateRoot: t.TempDir(), Log: slog.New(slog.NewJSONHandler(&logs, nil))}
		cfg.RelayHooks.RetryWait = func(context.Context, time.Duration) error {
			time.Sleep(50 * time.Millisecond)
			return nil
		}
		attempts := 0
		refuse := scriptedRemoteHubReplying(appwire.MethodThreadTurnsList, appwire.InvalidRequest("private-error"))
		peer, _ := newScriptedRemoteHub(t, func(method string, params json.RawMessage) any {
			if method == appwire.MethodThreadTurnsList {
				attempts++
				if attempts < 3 {
					return appwire.RetryableSessionUnavailable("private-retry")
				}
			}
			return refuse(method, params)
		})
		remote := appsource.NewRemoteHubSource("private-host", nil, func(context.Context, string) (*appwire.Client, error) {
			time.Sleep(200 * time.Millisecond)
			return peer, nil
		})
		controller := newProjectReadOperations(t, cfg, remote)
		_, err := controller.turns(t.Context(), appwire.ThreadTurnsListParams{
			Ref: "private-host:private-thread", TurnWindow: &appwire.ThreadTurnWindow{Turn: "private-turn"},
			ItemTypes: []string{"messages"},
		})
		requireWireError(t, err, appwire.CodeInvalidRequest)
		if bytes.Contains(logs.Bytes(), []byte("private-")) {
			t.Fatal("window log includes private request or failure details")
		}
		var got map[string]any
		if err := json.Unmarshal(logs.Bytes(), &got); err != nil || got["failed"] != true ||
			got["attempts"] != float64(3) || got["source_ms"] != float64(600) || got["total_ms"] != float64(650) {
			t.Fatalf("failed window timing = %v, %v", got, err)
		}
	})
}
