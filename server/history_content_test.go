package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// Each test owns its server. Reconnecting opens a new socket to the same producer.
func serveHistoryContent(t *testing.T, srv *Server) func(context.Context) *appwire.WSTransport {
	t.Helper()
	httpServer := httptest.NewServer(http.HandlerFunc(srv.AppServer().ServeWebSocket))
	t.Cleanup(httpServer.Close)
	return func(ctx context.Context) *appwire.WSTransport {
		t.Helper()
		transport, err := appwire.DialWebSocket(ctx, "ws"+httpServer.URL[len("http"):], httpServer.Client())
		if err != nil {
			t.Fatal(err)
		}
		return transport
	}
}

func TestHistoryContentRealProducerPagingRefreshAndReconnect(t *testing.T) {
	// Not parallel: servedTranscript installs a package-wide publication observer.
	st := newServedTranscript(t, NewServer(ServerConfig{}), "selected")
	var want []string
	for i := range 7 {
		text := fmt.Sprintf("fixture-%d", i)
		want = append(want, text)
		st.record(t, schema.NewTurn(schema.TurnUserInput, llm.User(text)))
		for range 12 {
			st.record(t, schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "reasoning-data"}}}}))
		}
	}
	st.settle(t)
	dial := serveHistoryContent(t, st.srv)
	connect := func() *appwire.Client {
		client := appwire.NewClient(dial(t.Context()))
		client.Start(t.Context())
		t.Cleanup(func() { _ = client.Close() })
		if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			t.Fatal(err)
		}
		return client
	}
	no := false
	options := appwire.ThreadContentParams{IncludeThinking: &no, IncludeToolCalls: &no, IncludeToolCallIntents: &no, IncludeSystemMessages: &no, IncludeDiagnostics: &no}
	params := appwire.ThreadReadParams{ThreadContentParams: options, Ref: "local:selected", IncludeTurns: true, Subscribe: true, ItemLimit: 2}
	compact, full := connect(), connect()
	r, err := compact.ThreadRead(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if r.Thread.Evener.Diagnostics != nil || !r.Thread.Evener.MutationStateAuthoritative {
		t.Fatal("selected read changed mutation authority or retained diagnostics")
	}
	all := readTexts(r)
	for cursor := r.OlderCursor; cursor != ""; {
		page, err := compact.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{ThreadContentParams: options, Ref: params.Ref, Cursor: cursor, ItemLimit: 2})
		if err != nil {
			t.Fatal(err)
		}
		texts := turnTexts(page.Data)
		if len(texts) == 0 {
			t.Fatal("empty selected page")
		}
		all = append(texts, all...)
		cursor = page.NextCursor
	}
	if !reflect.DeepEqual(all, want) {
		t.Fatalf("paged text=%v want=%v", all, want)
	}
	fullParams := params
	fullParams.ThreadContentParams = appwire.ThreadContentParams{}
	fullRead, err := full.ThreadRead(t.Context(), fullParams)
	if err != nil {
		t.Fatal(err)
	}
	if fullRead.Snapshot.Incarnation == r.Snapshot.Incarnation {
		t.Fatal("full/selected snapshots share view identity")
	}
	st.record(t, schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "live-reasoning"}}, {Kind: llm.ContentText, Text: "live-data"}}}))
	st.settle(t)
	for client, expected := range map[*appwire.Client]int{compact: 1, full: 2} {
		for {
			var n appwire.Notification
			select {
			case n = <-client.Notifications():
			case <-t.Context().Done():
				t.Fatal(context.Cause(t.Context()))
			}
			if n.Method != appwire.NotifyHistoryUpdated {
				continue
			}
			var p appwire.HistoryUpdatedParams
			if err = json.Unmarshal(n.Params, &p); err != nil {
				t.Fatal(err)
			}
			if len(p.Items) != expected {
				t.Fatalf("live items=%d want=%d", len(p.Items), expected)
			}
			if client == compact && p.Snapshot.Incarnation != r.Snapshot.Incarnation {
				t.Fatal("live update changed selected identity")
			}
			break
		}
	}
	params.HeldSnapshot = r.Snapshot
	refresh, err := compact.ThreadRead(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if got := readTexts(refresh); !reflect.DeepEqual(got, []string{want[6], "live-data"}) {
		t.Fatalf("refresh=%v", got)
	}
	if err = compact.Close(); err != nil {
		t.Fatal(err)
	}
	reconnected := connect()
	again, err := reconnected.ThreadRead(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(readTexts(again), readTexts(refresh)) {
		t.Fatal("reconnect lost selected latest window")
	}
	// A cursor saved after loading a later page remains usable after reconnect.
	older, err := reconnected.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{ThreadContentParams: options, Ref: params.Ref, Cursor: r.OlderCursor, ItemLimit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := turnTexts(older.Data); !reflect.DeepEqual(got, want[3:5]) {
		t.Fatalf("reconnected older page=%v", got)
	}
}

func TestHistoryContentFailedDaemonReadPreservesSelectionAndStream(t *testing.T) {
	no := false
	selected := appwire.ThreadContentParams{IncludeThinking: &no}
	for _, tc := range []struct {
		name            string
		initial, failed appwire.ThreadContentParams
		wantItems       int
		resync          bool
	}{
		{"selected-refresh", selected, selected, 1, false},
		{"selected-to-full", selected, appwire.ThreadContentParams{}, 1, false},
		{"full-to-selected", appwire.ThreadContentParams{}, selected, 2, false},
		{"resync-selected-refresh", selected, selected, 1, true},
		{"resync-selected-to-full", selected, appwire.ThreadContentParams{}, 1, true},
		{"resync-full-to-selected", appwire.ThreadContentParams{}, selected, 2, true},
	} {
		for _, replace := range []bool{false, true} {
			name := tc.name
			if replace {
				name += "-replace"
			}
			t.Run(name, func(t *testing.T) {
				// The package-wide cut hook holds the real daemon read while its
				// transcript becomes unavailable and live notifications arrive.
				st := newServedTranscript(t, NewServer(ServerConfig{}), "selected", schema.NewTurn(schema.TurnUserInput, llm.User("input-data")))
				srv := st.srv
				st.settle(t)
				srv.RecordAppEvent(threadEvent(st.threadID, events.RoundStartedData{RoundID: "round"}))
				srv.RecordAppEvent(threadEvent(st.threadID, events.AssistantTextDeltaData{Delta: "initial-data"}))
				dial := serveHistoryContent(t, srv)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				transport := dial(ctx)
				t.Cleanup(func() { _ = transport.Close() })
				request := func(id int64, method string, params any) appwire.Message {
					t.Helper()
					if err := transport.Send(ctx, appwire.RequestMessage(appwire.NewIntID(id), method, params)); err != nil {
						t.Fatal(err)
					}
					msg, err := transport.Recv(ctx)
					if err != nil {
						t.Fatal(err)
					}
					return msg
				}
				if msg := request(1, appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); msg.Response == nil {
					t.Fatalf("initialize=%+v", msg)
				}
				params := appwire.ThreadReadParams{ThreadContentParams: tc.initial, Ref: "local:selected", IncludeTurns: true, Subscribe: true, ItemLimit: 2}
				msg := request(2, appwire.MethodThreadRead, params)
				if msg.Response == nil {
					t.Fatalf("initial read=%+v", msg)
				}
				raw, err := json.Marshal(msg.Response.Result)
				if err != nil {
					t.Fatal(err)
				}
				var initial appwire.ThreadReadResponse
				if err := json.Unmarshal(raw, &initial); err != nil {
					t.Fatal(err)
				}
				if len(initial.Overlay) != 1 {
					t.Fatalf("initial overlays=%d", len(initial.Overlay))
				}
				if tc.resync {
					// Environment resync invalidates the history envelope without
					// ending the producer's active assistant stream.
					srv.RecordAppEvent(threadEvent(st.threadID, events.EnvironmentChangedData{WorkingDir: t.TempDir()}))
					for {
						frame, err := transport.Recv(ctx)
						if err != nil {
							t.Fatal(err)
						}
						if frame.Notification != nil && frame.Notification.Method == appwire.NotifyEvenerThreadResync {
							break
						}
					}
				}
				threadReadAfterCutHook = func() {
					if err := os.Rename(st.path, st.path+".unavailable"); err != nil {
						t.Error(err)
					}
					srv.RecordAppEvent(threadEvent(st.threadID, events.AssistantTextDeltaData{Delta: "buffered-data"}))
				}
				t.Cleanup(func() { threadReadAfterCutHook = nil })
				params.ThreadContentParams = tc.failed
				params.ReplaceSubscription = replace
				msg = request(3, appwire.MethodThreadRead, params)
				if msg.Error == nil || msg.IDString() != "3" {
					t.Fatalf("failed read=%+v", msg)
				}
				threadReadAfterCutHook = nil
				if err := os.Rename(st.path+".unavailable", st.path); err != nil {
					t.Fatal(err)
				}
				srv.RecordAppEvent(threadEvent(st.threadID, events.AssistantTextDeltaData{Delta: "continued-data"}))
				st.record(t, schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "reasoning-data"}}, {Kind: llm.ContentText, Text: "completed-data"}}}))
				st.settle(t)
				// Recovery frames must still follow a failed read. This terminal
				// marker also bounds the delta assertions without a timing race.
				srv.AppServer().Broadcast(srv.appNotificationTarget(st.threadID), appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{ThreadID: st.threadID})
				deltas, items, recovery := 0, 0, false
				for !recovery {
					frame, err := transport.Recv(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if frame.Notification == nil {
						t.Fatalf("notification=%+v", frame)
					}
					switch frame.Notification.Method {
					case appwire.NotifyOverlayDelta:
						deltas++
					case appwire.NotifyHistoryUpdated:
						var update appwire.HistoryUpdatedParams
						if err := json.Unmarshal(frame.Notification.Params, &update); err != nil {
							t.Fatal(err)
						}
						items += len(update.Items)
					case appwire.NotifyEvenerThreadResync:
						recovery = true
					}
				}
				if deltas != 2 || items != tc.wantItems {
					t.Fatalf("after failed read: deltas=%d items=%d, want 2 and %d", deltas, items, tc.wantItems)
				}
				params.ThreadContentParams = tc.initial
				if msg := request(4, appwire.MethodThreadRead, params); msg.Response == nil {
					t.Fatalf("recovered read=%+v", msg)
				}
			})
		}
	}
}
