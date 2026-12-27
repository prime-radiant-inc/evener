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

func messageWindowBridge(t *testing.T, owner *sessionOperations) *appwire.Client {
	t.Helper()
	appserver.HandleThreadHistory(owner.server.Router(), func(ctx context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return owner.Read(withHostRoutingOrigin(ctx, hostRoutingOriginBridge), p)
	}, owner.turns)
	return slowReadTestClient(t, owner.server)
}

func TestSlowMessageWindowAcrossHubs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		cfg := hubcore.WebConfig{HubStateRoot: t.TempDir(), Log: slog.New(slog.NewJSONHandler(&logs, nil))}
		daemonDelay := 600 * time.Millisecond
		cfg.RelayHooks.BeforeReadThread = func() { time.Sleep(daemonDelay) }
		thread := appwire.Thread{ID: "private-thread", SessionID: "private-thread", Source: "local", Evener: appwire.EvenerThread{Ref: "local:private-thread"}}
		daemon := &windowReadCapableManagerSource{&managerReadSource{
			scriptedAppSource: &scriptedAppSource{id: "local", thread: thread},
			overlay: []appwire.OverlayItem{{
				Kind: appwire.OverlayStream, Key: "stream:private-id:agentMessage", TurnID: "private-turn",
				Item: appwire.ThreadItem{Type: "agentMessage", Text: "private-live"},
			}},
			pages: map[string]appwire.ThreadTurnsListResponse{"": {LatestExecutionTurnID: "private-turn", Data: []appwire.Turn{{
				ID: "private-turn", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFull,
				Items: []appwire.ThreadItem{
					{Type: "reasoning", ID: "private-a", Text: "private-trace", TranscriptKey: "private-a", Position: &appwire.ThreadItemPosition{Entry: 1}},
					{Type: "userMessage", ID: "private-b", Text: "private-π", TranscriptKey: "private-b", Position: &appwire.ThreadItemPosition{Entry: 2}},
				},
			}}}},
		}}
		owner := newProjectReadOperations(t, cfg, daemon)
		peer := messageWindowBridge(t, owner)
		defer peer.Close()
		remote := appsource.NewRemoteHubSource("private-host", nil, func(context.Context, string) (*appwire.Client, error) {
			time.Sleep(100 * time.Millisecond)
			return peer, nil
		})
		cfg.RelayHooks.BeforeReadThread = nil
		controller := newProjectReadOperations(t, cfg, remote)
		params := appwire.ThreadTurnsListParams{
			Ref: "private-host:private-thread", TurnWindow: &appwire.ThreadTurnWindow{Latest: 2},
			ItemTypes: []string{"messages"},
		}
		for _, servingFacts := range []bool{false, true} {
			ctx := t.Context()
			remoteItems, remoteBytes := 2.0, 22.0
			if servingFacts {
				ctx = appwire.WithHistoryServingFacts(ctx)
				// The snapshot includes the live overlay alongside its packed turns.
				remoteItems, remoteBytes = 3, 34
			}
			page, err := controller.turns(ctx, params)
			if err != nil || len(page.Data) != 1 || len(page.Data[0].Items) != 2 || page.Data[0].Items[1].Text != "private-live" {
				t.Fatalf("message window = %+v, %v", page, err)
			}
			if servingFacts && (page.LatestExecutionTurnID != "private-turn" || page.ServingFacts == nil || page.ServingFacts.ServedFrom != "live-daemon") {
				t.Fatalf("missing execution frontier or serving identity: %+v", page)
			}
			if p := daemon.readParams[len(daemon.readParams)-1]; p.Selection().Diagnostics() || p.Subscribe {
				t.Errorf("message window (serving facts = %v) requested diagnostics or a subscription", servingFacts)
			}
			if bytes.Contains(logs.Bytes(), []byte("private-")) {
				t.Fatal("window log includes private request or response data")
			}
			dec := json.NewDecoder(&logs)
			for _, want := range []struct {
				source               string
				ms, items, bodyBytes float64
			}{
				{"daemon", 600, 3, 35},
				{"remote", 700, remoteItems, remoteBytes},
			} {
				var got map[string]any
				if err := dec.Decode(&got); err != nil {
					t.Fatalf("%s timing: %v", want.source, err)
				}
				if got["source"] != want.source || got["source_ms"] != want.ms || got["total_ms"] != want.ms ||
					got["source_items"] != want.items || got["source_body_bytes"] != want.bodyBytes ||
					got["items"] != float64(2) || got["body_bytes"] != float64(22) || got["failed"] != false {
					t.Errorf("%s timing = %v", want.source, got)
				}
			}
			if dec.More() {
				t.Fatal("duplicate window timings")
			}
		}
		daemonDelay = 0
		// A source may supply a complete snapshot even when the bridge asks
		// for conversation content. Its next reader still owns the full view.
		daemon.thread.CWD = "/private-root"
		daemon.thread.Evener.Diagnostics = &appwire.EvenerDiagnostics{Agents: []string{"private-agent"}}
		daemon.overlay = append(daemon.overlay, appwire.OverlayItem{
			Kind: appwire.OverlayTool, Key: "tool:private-tool", TurnID: "private-turn",
			Item: appwire.ThreadItem{Type: "commandExecution", TranscriptKey: "private-tool", Version: 7, Output: "private-output"},
		})
		snapshot := appwire.ThreadReadParams{
			Ref: thread.Evener.Ref, IncludeTurns: true, ThreadWindowParams: params.ThreadWindowParams,
			ThreadContentParams: appwire.MessageContent(),
		}
		compact, err := peer.ThreadRead(appwire.WithHistoryServingFacts(t.Context()), snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if compact.Thread.Evener.Diagnostics != nil || len(compact.Overlay) != 2 || compact.Overlay[1].Item.Output != "" {
			t.Errorf("compact snapshot diagnostics=%t overlay=%+v", compact.Thread.Evener.Diagnostics != nil, compact.Overlay)
		}
		if len(compact.Overlay) != 2 || compact.Overlay[0].Item.Text != "private-live" ||
			compact.Overlay[1].Key != "tool:private-tool" || compact.Overlay[1].Item.Version != 7 ||
			compact.Thread.CWD != daemon.thread.CWD || compact.ServingFacts == nil || compact.ServingFacts.ServedFrom != "live-daemon" {
			t.Error("compact snapshot lost the stream, tool identity, attachment root or serving facts")
		}
		snapshot.ThreadContentParams = appwire.ThreadContentParams{}
		ordinary, err := peer.ThreadRead(t.Context(), snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if !daemon.readParams[len(daemon.readParams)-1].Selection().Diagnostics() || ordinary.Thread.Evener.Diagnostics == nil ||
			len(ordinary.Overlay) != 2 || ordinary.Overlay[1].Item.Output != "private-output" {
			t.Error("ordinary snapshot lost diagnostics or tool output")
		}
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
