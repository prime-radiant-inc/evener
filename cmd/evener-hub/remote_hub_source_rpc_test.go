package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/fuzz/reflectfill"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

type remoteHubCall struct {
	method string
	params json.RawMessage
}

// newScriptedRemoteHub wires an initialized AppWire client to an in-memory
// server whose replies the caller scripts, recording every request. A reply
// that is an appwire.WireError is sent as that error. No SSH, no network, no
// host.
func newScriptedRemoteHub(t *testing.T, handle func(method string, params json.RawMessage) any) (*appwire.Client, func() []remoteHubCall) {
	t.Helper()
	// An older peer answers a versioned history probe with method-not-found, and
	// that typed refusal is what the client's one-step legacy fallback keys on.
	// A handler that leaves the method to its default EmptyResponse is modelling
	// exactly that older peer, so refuse the probe instead of succeeding empty.
	client, calls, _ := newPushableScriptedRemoteHub(t, func(method string, params json.RawMessage) any {
		reply := handle(method, params)
		if _, unhandled := reply.(appwire.EmptyResponse); unhandled {
			switch method {
			case appwire.MethodThreadHistoryRead, appwire.MethodThreadHistoryTurnsList:
				return appwire.WireError{Code: appwire.CodeMethodNotFound, Message: "method not found"}
			}
		}
		return reply
	})
	return client, calls
}

// scriptedRemoteHubReplying scripts a remote hub (newScriptedRemoteHub) that
// answers every request for method with reply: a response, or an
// appwire.WireError it sends back as an error.
func scriptedRemoteHubReplying(method string, reply any) func(string, json.RawMessage) any {
	return func(got string, _ json.RawMessage) any {
		switch got {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case method:
			return reply
		default:
			return appwire.EmptyResponse{}
		}
	}
}

// scriptedRemoteHubParams decodes the params of every request for method a
// scripted remote hub recorded, in order.
func scriptedRemoteHubParams[P any](t *testing.T, calls []remoteHubCall, method string) []P {
	t.Helper()
	var decoded []P
	for _, call := range calls {
		if call.method != method {
			continue
		}
		var params P
		if err := json.Unmarshal(call.params, &params); err != nil {
			t.Fatalf("decode %s params %s: %v", method, call.params, err)
		}
		decoded = append(decoded, params)
	}
	return decoded
}

// newPushableScriptedRemoteHub is newScriptedRemoteHub plus the remote hub's side
// of a subscription fan-out: the returned push writes an unsolicited notification
// onto the same transport the scripted replies answer on. StreamTransport.Send is
// mutex-guarded, so a test push and the responder loop interleave safely.
func newPushableScriptedRemoteHub(t *testing.T, handle func(method string, params json.RawMessage) any) (*appwire.Client, func() []remoteHubCall, func(method string, params any) error) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	server := appwire.NewStreamTransport(serverConn)

	var mu sync.Mutex
	var calls []remoteHubCall
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			msg, err := server.Recv(ctx)
			if err != nil {
				return
			}
			if msg.Request == nil {
				continue
			}
			mu.Lock()
			calls = append(calls, remoteHubCall{method: msg.Request.Method, params: msg.Request.Params})
			mu.Unlock()
			reply := handle(msg.Request.Method, msg.Request.Params)
			if wireErr, ok := reply.(appwire.WireError); ok {
				if err := server.Send(ctx, appwire.ErrorMessage(msg.Request.ID, wireErr)); err != nil {
					return
				}
				continue
			}
			data, err := json.Marshal(reply)
			if err != nil {
				return
			}
			if err := server.Send(ctx, appwire.ResponseMessage(msg.Request.ID, json.RawMessage(data))); err != nil {
				return
			}
		}
	}()

	client := appwire.NewClient(appwire.NewStreamTransport(clientConn))
	client.Start(ctx)
	if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		cancel()
		t.Fatalf("initialize scripted remote: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = client.Close()
		<-done
	})
	recordedCalls := func() []remoteHubCall {
		mu.Lock()
		defer mu.Unlock()
		out := make([]remoteHubCall, len(calls))
		copy(out, calls)
		return out
	}
	push := func(method string, params any) error {
		return server.Send(ctx, appwire.NotificationMessage(method, params))
	}
	return client, recordedCalls, push
}

// remoteHubPageCursor mints the kind of opaque cursor a real remote hub
// returns: an itempaging cursor carrying the remote hub's own identity.
func remoteHubPageCursor(t *testing.T, entry uint64) string {
	t.Helper()
	cursor, err := appitempaging.EncodeCursor(appitempaging.CursorIdentity{
		ThreadRef:         "local:t1",
		Incarnation:       "remote-incarnation-1",
		ProjectionVersion: 1,
	}, appwire.ThreadItemPosition{Entry: entry})
	if err != nil {
		t.Fatalf("encode remote cursor: %v", err)
	}
	return cursor
}

func remoteHubItemPage(entry uint64, next string) appwire.ThreadTurnsListResponse {
	return appwire.ThreadTurnsListResponse{
		Data: []appwire.Turn{{
			ID:        "turn-1",
			ItemsView: appwire.TurnItemsViewFragment,
			Items: []appwire.ThreadItem{{
				Type:          "text",
				ID:            "item-1",
				TranscriptKey: "key-1",
				Position:      &appwire.ThreadItemPosition{Entry: entry},
			}},
		}},
		NextCursor: next,
	}
}

// newScriptedRemoteClient wires an initialized AppWire client to an in-memory
// server answering the remote hub read path. No SSH, no network, no host.
func newScriptedRemoteClient(t *testing.T) *appwire.Client {
	t.Helper()
	client, _ := newScriptedRemoteHub(t, func(method string, raw json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadRead:
			page := remoteHubItemPage(10, "")
			return appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID:     "t1",
					Source: "local",
					Evener: appwire.EvenerThread{Ref: "local:t1"},
					Turns:  page.Data,
				},
				OlderCursor: remoteHubPageCursor(t, 10),
			}
		case appwire.MethodThreadTurnsList:
			// A hub mints NextCursor at the packed page's oldest item, so the
			// continuation the controller forwards asks for items strictly older
			// than that boundary and is answered with the next older page. A remote
			// re-serving the boundary's own page would be a stale answer and is
			// refused before it is cached.
			var params appwire.ThreadTurnsListParams
			if err := json.Unmarshal(raw, &params); err != nil {
				return appwire.EmptyResponse{}
			}
			if params.Cursor == "" {
				return remoteHubItemPage(10, remoteHubPageCursor(t, 10))
			}
			return remoteHubItemPage(9, remoteHubPageCursor(t, 9))
		default:
			return appwire.EmptyResponse{}
		}
	})
	return client
}

// remoteHubRPC serves a scripted remote hub named h1 behind a hub web source
// and returns an initialized hub RPC client on that source together with the
// calls the remote hub recorded.
func remoteHubThreadReadRPC(t *testing.T, thread appwire.Thread) *appwire.Client {
	t.Helper()
	rpc, _ := remoteHubRPC(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadRead:
			return appwire.ThreadReadResponse{Thread: thread}
		default:
			return appwire.EmptyResponse{}
		}
	})
	return rpc
}

func remoteHubRPC(t *testing.T, handle func(method string, params json.RawMessage) any) (*appwire.Client, func() []remoteHubCall) {
	t.Helper()
	remote, calls := newScriptedRemoteHub(t, handle)
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
		return remote, nil
	})
	srv := newWebSourceTestServer(t, source)
	return dialHubRPCInitialized(t, srv), calls
}

// A plain thread/read against a remote hub source must succeed and start a relay
// (the source reports the hub's default relay policy and 05b implements
// SubscribeThread, so the attach is a real subscription). An item-mode page
// carrying the remote hub's own cursor must also pack into a controller-owned
// continuation instead of failing the response.
func TestHubRPCThreadReadServesRemoteHubSource(t *testing.T) {
	remote := newScriptedRemoteClient(t)
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
		return remote, nil
	})

	srv := newWebSourceTestServer(t, source)

	client := dialHubRPCInitialized(t, srv)

	resp, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "h1:t1", IncludeTurns: true})
	if err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	if resp.Thread.Source != "h1" || resp.Thread.Evener.Ref != "h1:t1" {
		t.Fatalf("thread = %+v, want source h1 ref h1:t1", resp.Thread)
	}
	if resp.OlderCursor == "" {
		t.Fatalf("read response = %+v, want a controller-owned continuation cursor", resp)
	}

	turns, err := client.ThreadTurnsList(context.Background(), appwire.ThreadTurnsListParams{
		Ref:       "h1:t1",
		Cursor:    resp.OlderCursor,
		ItemsView: "fragment",
	})
	if err != nil {
		t.Fatalf("ThreadTurnsList: %v", err)
	}
	if turns.NextCursor == "" {
		t.Fatalf("turns = %+v, want a controller-owned continuation cursor", turns)
	}
}

// thread/shutdown for a ref the controller does not host must reach the owning
// host. The controller's shutdown path (shutdownThreadTolerateExited) resolves
// the remote source, gates on the thread's advertised capabilities, and forwards
// on the owning host's client — the same non-dialing client every remote read
// uses. Because the mask now carries Shutdown, the remote daemon's own claim
// decides the gate; with it masked off the controller refuses the action locally
// ("shutdown is not available for this session") without ever asking the host,
// which is what left a controller unable to stop a session it did not host.
func TestHubRPCThreadShutdownForwardsToRemoteHost(t *testing.T) {
	// The remote daemon's own claim carries Shutdown, which the mask must
	// preserve for the shutdown gate to pass.
	rpc, calls := remoteHubRPC(t, scriptedRemoteThreadT1With(appwire.ThreadCapabilities{Shutdown: true}))

	if err := rpc.ThreadShutdown(context.Background(), appwire.ThreadShutdownParams{Ref: "h1:t1"}); err != nil {
		t.Fatalf("ThreadShutdown on remote ref: %v", err)
	}

	shutdowns := scriptedRemoteHubParams[appwire.ThreadShutdownParams](t, calls(), appwire.MethodThreadShutdown)
	if len(shutdowns) != 1 {
		t.Fatalf("forwarded thread/shutdown calls = %d, want exactly 1: the controller stopped the session locally instead of on its host", len(shutdowns))
	}
	if shutdowns[0].Ref != "local:t1" {
		t.Fatalf("forwarded shutdown ref = %q, want the remote hub's own local:t1", shutdowns[0].Ref)
	}
}

// The web client hydrates a thread with subscribe:true. The read must still serve
// its translated snapshot, and the plain read behind it must still carry no
// controller subscription intent of its own: a forwarded Subscribe would
// register a remote subscription nothing on this side owns or can retire. What
// changed in 05b is the other half — the relay now runs for a remote source and
// attaches through SubscribeThread, which
// TestHubRPCThreadReadSubscribeStartsRemoteRelay pins. The controller-level
// ReplaceSubscription must never reach the wire at all: it is connection-scoped
// on the shared per-host client, so it would drop every other thread's remote
// subscription while their local routing entries stayed live.
func TestHubRPCThreadReadSubscribeServesRemoteSnapshot(t *testing.T) {
	remoteOlder := remoteHubPageCursor(t, 10)
	client, calls := remoteHubRPC(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadRead:
			return appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID:     "t1",
					Source: "local",
					Evener: appwire.EvenerThread{Ref: "local:t1"},
					Turns:  remoteHubItemPage(10, "").Data,
				},
				OlderCursor: remoteOlder,
			}
		default:
			return appwire.EmptyResponse{}
		}
	})

	resp, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:          "h1:t1",
		IncludeTurns: true,
		Subscribe:    true,
	})
	if err != nil {
		t.Fatalf("subscribed ThreadRead: %v", err)
	}
	if resp.Thread.Source != "h1" || resp.Thread.Evener.Ref != "h1:t1" {
		t.Fatalf("thread = %+v, want source h1 ref h1:t1", resp.Thread)
	}
	if resp.OlderCursor == "" {
		t.Fatalf("read response = %+v, want a controller-owned continuation cursor", resp)
	}
	plainReads := 0
	for _, remoteParams := range scriptedRemoteHubParams[appwire.ThreadReadParams](t, calls(), appwire.MethodThreadRead) {
		if remoteParams.ReplaceSubscription {
			t.Fatalf("remote read received replacement intent: %+v", remoteParams)
		}
		if remoteParams.Subscribe {
			// The relay's own attach (SubscribeThread), pinned by
			// TestHubRPCThreadReadSubscribeStartsRemoteRelay.
			continue
		}
		plainReads++
	}
	if plainReads != 1 {
		t.Fatalf("plain remote reads = %d, want the one snapshot this read served", plainReads)
	}
}

// A browser subscribes to a remote thread with subscribe:true. The controller
// relay must run for a remote source: startRelay attaches through the source's
// own SubscribeThread, which is the thread/read{subscribe:true} the remote hub
// answers by attaching its relay. The plain read that produced the response still
// carries no controller subscription intent of its own — the relay owns the
// subscription and retires it, so the read must not register a second one.
func TestHubRPCThreadReadSubscribeStartsRemoteRelay(t *testing.T) {
	remote, calls, _ := newPushableScriptedRemoteHub(t, scriptedRemoteThreadT1)
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
		return remote, nil
	})

	srv := newWebSourceTestServer(t, source)

	client := dialHubRPCInitialized(t, srv)

	resp, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       "h1:t1",
		Subscribe: true,
	})
	if err != nil {
		t.Fatalf("subscribed ThreadRead: %v", err)
	}
	if resp.Thread.Source != "h1" || resp.Thread.Evener.Ref != "h1:t1" {
		t.Fatalf("thread = %+v, want source h1 ref h1:t1", resp.Thread)
	}

	// startRelay issues the subscribe synchronously and only answers the read
	// once the attach is registered, so both calls are on the wire by now.
	snapshots, attaches := 0, 0
	var attach appwire.ThreadReadParams
	for _, params := range scriptedRemoteHubParams[appwire.ThreadReadParams](t, calls(), appwire.MethodThreadRead) {
		// A controller-level replacement would scope the whole shared remote
		// connection to this thread and drop every other thread's subscription.
		if params.ReplaceSubscription {
			t.Errorf("remote read received replacement intent: %+v", params)
		}
		if params.Subscribe {
			attaches++
			attach = params
			continue
		}
		snapshots++
	}
	if snapshots != 1 {
		t.Fatalf("plain remote reads = %d, want the one snapshot this read served", snapshots)
	}
	if attaches != 1 {
		t.Fatalf("relay attach reads = %d, want exactly 1: a subscribed remote read must start the relay and reach SubscribeThread", attaches)
	}
	if attach.Ref != "local:t1" {
		t.Fatalf("relay attach ref = %q, want the remote hub's own local:t1", attach.Ref)
	}
}

// The relay must not only attach: a status frame the remote hub pushes has to
// reach the subscribed browser with the capability set the read path answers
// with, not the remote daemon's own. A daemon stamps its real set on every status
// frame, and a client that re-enabled Send/Steer/Interrupt from one would hit an
// internal error the moment it used it.
func TestHubRPCThreadReadSubscribeDeliversMaskedRemoteStatus(t *testing.T) {
	remote, _, push := newPushableScriptedRemoteHub(t, scriptedRemoteThreadT1)
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
		return remote, nil
	})

	srv := newWebSourceTestServer(t, source)

	client := dialHubRPCInitialized(t, srv)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       "h1:t1",
		Subscribe: true,
	}); err != nil {
		t.Fatalf("subscribed ThreadRead: %v", err)
	}

	daemonSet := appwire.ThreadCapabilities{
		Send:         true,
		Steer:        true,
		Interrupt:    true,
		Queue:        true,
		ForkFromTurn: true,
		SkillInput:   true,
		Shutdown:     true,
	}
	if err := push(appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
		ThreadID:     "t1",
		Ref:          "local:t1",
		Status:       appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Capabilities: &daemonSet,
	}); err != nil {
		t.Fatalf("push status: %v", err)
	}

	// The relay's own leading resync rides the same stream, so skip every frame
	// that is not the status transition under test.
	deadline := time.After(10 * time.Second)
	for {
		select {
		case notification, ok := <-client.Notifications():
			if !ok {
				t.Fatal("client notification stream closed before the status frame")
			}
			if notification.Method != appwire.NotifyThreadStatusChanged {
				continue
			}
			var status appwire.ThreadStatusChangedParams
			if err := json.Unmarshal(notification.Params, &status); err != nil {
				t.Fatalf("decode relayed status params %s: %v", notification.Params, err)
			}
			if status.Ref != "h1:t1" {
				t.Fatalf("relayed status ref = %q, want h1:t1", status.Ref)
			}
			if status.Capabilities == nil {
				t.Fatal("relayed status capabilities = nil, want the read path's masked set")
			}
			// The peer advertises every hub-level feature, so the daemon's own
			// claim survives intact except for the fields the effective policy
			// still masks (PageBefore) and the ones this claim does not include.
			if want := daemonSet; *status.Capabilities != want {
				t.Fatalf("relayed status capabilities = %+v, want %+v", *status.Capabilities, want)
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for the relayed status frame: the subscription delivered no live update")
		}
	}
}

// scriptedRemoteThreadT1 answers a remote hub's attach-bridge requests for one
// thread named "t1" in the remote hub's own local namespace.
func scriptedRemoteThreadT1(method string, params json.RawMessage) any {
	return scriptedRemoteThreadT1With(appwire.ThreadCapabilities{})(method, params)
}

// scriptedRemoteThreadT1With is scriptedRemoteThreadT1 with the daemon's own
// capability claim attached to the thread it reports.
func scriptedRemoteThreadT1With(caps appwire.ThreadCapabilities) func(string, json.RawMessage) any {
	return func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{
				ProtocolVersion: appwire.ProtocolVersion,
				SourceID:        "local",
				Features:        allRemoteThreadFeatures(),
			}
		case appwire.MethodThreadRead:
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:     "t1",
				Source: "local",
				Evener: appwire.EvenerThread{Ref: "local:t1", Capabilities: caps},
			}}
		default:
			return appwire.EmptyResponse{}
		}
	}
}

// A remote item page the remote hub returned in full can still be too large for
// the controller's soft result limit. The hub's size packer then drops the
// oldest selected items and mints a continuation cursor; that cursor must
// continue to the dropped items rather than failing as stale.
func TestHubRPCThreadReadPagesSizeTruncatedCompleteRemotePage(t *testing.T) {
	largeText := strings.Repeat("x", 700*1024)
	completePage := appwire.ThreadTurnsListResponse{Data: []appwire.Turn{{
		ID: "turn-1",
		Items: []appwire.ThreadItem{
			{Type: "text", ID: "item-0", TranscriptKey: "key-0", Position: &appwire.ThreadItemPosition{Entry: 0}, Text: largeText},
			{Type: "text", ID: "item-1", TranscriptKey: "key-1", Position: &appwire.ThreadItemPosition{Entry: 1}, Text: largeText},
		},
	}}}
	rpc, _ := remoteHubRPC(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadRead:
			return appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID:     "t1",
					Source: "local",
					Evener: appwire.EvenerThread{Ref: "local:t1"},
					Turns:  completePage.Data,
				},
			}
		case appwire.MethodThreadTurnsList:
			return completePage
		default:
			return appwire.EmptyResponse{}
		}
	})

	read, err := rpc.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "h1:t1", IncludeTurns: true, ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	if read.OlderCursor == "" {
		t.Fatalf("read = %+v, want a continuation cursor from the size-truncated page", read)
	}

	turns, err := rpc.ThreadTurnsList(context.Background(), appwire.ThreadTurnsListParams{
		Ref:       "h1:t1",
		Cursor:    read.OlderCursor,
		ItemsView: "fragment",
	})
	if err != nil {
		t.Fatalf("ThreadTurnsList: %v", err)
	}
	if len(turns.Data) != 1 || len(turns.Data[0].Items) != 1 || turns.Data[0].Items[0].ID != "item-0" {
		t.Fatalf("continuation page = %+v, want the dropped oldest item", turns.Data)
	}
}

// A remote thread's CWD and tool-argument paths name the remote host's
// filesystem. The hub's file-backed output-image pass must not run against them
// as if they were controller-local: here the remote CWD coincides with a real
// local directory holding a matching image, and no descriptor may be invented
// from it.
func TestHubRPCThreadReadDoesNotEnrichRemoteFilesAsLocal(t *testing.T) {
	cwd := t.TempDir()
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'p', 'a', 'y'}
	if err := os.WriteFile(filepath.Join(cwd, "plot.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	remoteThread := appwire.Thread{
		ID:        "t1",
		SessionID: "t1",
		CWD:       cwd,
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:t1"},
		Turns: []appwire.Turn{{
			ID: "turn-1",
			Items: []appwire.ThreadItem{{
				Type:          "commandExecution",
				ID:            "item-shell",
				TranscriptKey: "key-shell",
				Position:      &appwire.ThreadItemPosition{Entry: 0},
				ToolName:      "shell",
				CallID:        "call-shell",
				ArgumentsJSON: `{}`,
				Output:        "created plot.png",
				Status:        appwire.TurnStatusCompleted,
			}},
			Status: appwire.TurnStatusCompleted,
		}},
	}
	rpc := remoteHubThreadReadRPC(t, remoteThread)

	resp, err := rpc.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "h1:t1", IncludeTurns: true, ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	if len(resp.Thread.Turns) != 1 || len(resp.Thread.Turns[0].Items) != 1 {
		t.Fatalf("turns = %+v, want the single remote command item", resp.Thread.Turns)
	}
	if images := resp.Thread.Turns[0].Items[0].OutputImages; len(images) != 0 {
		t.Fatalf("remote thread gained controller-local output images: %+v", images)
	}
}

// A remote thread's sha-addressed images live on the remote host. The hub's
// stamp pass mints /s/<session>/images/<sha>, which handleSessionImage resolves
// against this hub's own Past index; a remote session is never in it, so the
// stamp must not run for a remote source. The descriptor stays exactly as the
// remote hub returned it (here: no URL, because the remote hub could not mint
// one either).
func TestHubRPCThreadReadDoesNotStampRemoteImageURLs(t *testing.T) {
	sha := strings.Repeat("a", 64)
	remoteThread := appwire.Thread{
		ID:        "t1",
		SessionID: "t1",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:t1"},
		Turns: []appwire.Turn{{
			ID: "turn-1",
			Items: []appwire.ThreadItem{{
				Type:          "commandExecution",
				ID:            "item-image",
				TranscriptKey: "key-image",
				Position:      &appwire.ThreadItemPosition{Entry: 0},
				ToolName:      "shell",
				CallID:        "call-image",
				ArgumentsJSON: `{}`,
				Status:        appwire.TurnStatusCompleted,
				OutputImages:  []appwire.OutputImage{{Source: "tool-result", SHA: sha}},
				Images:        []appwire.InputItem{{Metadata: map[string]string{"sha": sha}}},
			}},
			Status: appwire.TurnStatusCompleted,
		}},
	}
	rpc := remoteHubThreadReadRPC(t, remoteThread)

	resp, err := rpc.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "h1:t1", IncludeTurns: true, ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	if len(resp.Thread.Turns) != 1 || len(resp.Thread.Turns[0].Items) != 1 {
		t.Fatalf("turns = %+v, want the single remote image item", resp.Thread.Turns)
	}
	item := resp.Thread.Turns[0].Items[0]
	if len(item.OutputImages) != 1 {
		t.Fatalf("output images = %+v, want the remote descriptor preserved", item.OutputImages)
	}
	if got := item.OutputImages[0].URL; got != "" {
		t.Fatalf("remote output image URL = %q, want it left unstamped (this hub cannot serve a remote session)", got)
	}
	if len(item.Images) != 1 || item.Images[0].URL != "" {
		t.Fatalf("remote input image = %+v, want it left unstamped", item.Images)
	}
}

// A remote hub stamps its own origin-relative image routes before replying:
// /s/<session>/images/<sha> for sha-addressed bytes and /doc/image?session=<...>
// &path=<...> for file-backed output images. Such a route is only meaningful
// against the remote origin, so the outbound translation rewrites both forms
// onto the host-qualified controller routes the browser must fetch them from
// (`/s/h1:<session>/...`, `/doc/image?session=h1%3A<session>...`) — the bytes
// then come from the owning host through the proxy, never from this hub's own
// filesystem. External and data: URLs still resolve directly and must survive.
//
// Old assertion: both stamped routes were blanked while the proxy was staged
// (URL == ""). New assertion: each is the host-qualified route.
func TestHubRPCThreadReadRewritesRemoteImageRoutes(t *testing.T) {
	sha := strings.Repeat("a", 64)
	const external = "https://images.example.test/plot.png"
	const docImage = "/doc/image?session=remote-session&path=shot.png"
	const inline = "data:image/png;base64,iVBORw0KGgo="
	remoteThread := appwire.Thread{
		ID:        "t1",
		SessionID: "t1",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:t1"},
		Turns: []appwire.Turn{{
			ID: "turn-1",
			Items: []appwire.ThreadItem{{
				Type:          "commandExecution",
				ID:            "item-image",
				TranscriptKey: "key-image",
				Position:      &appwire.ThreadItemPosition{Entry: 0},
				ToolName:      "shell",
				CallID:        "call-image",
				ArgumentsJSON: `{}`,
				Status:        appwire.TurnStatusCompleted,
				OutputImages: []appwire.OutputImage{
					{Source: "tool-result", SHA: sha, URL: "/s/remote-session/images/" + sha},
					{Source: "external", URL: external},
					{Source: "written-file", Path: "shot.png", URL: docImage},
					{Source: "inline", URL: inline},
				},
				Images: []appwire.InputItem{{
					Metadata: map[string]string{"sha": sha},
					URL:      "/s/remote-session/images/" + sha,
				}, {
					Metadata: map[string]string{"sha": sha},
					URL:      docImage,
				}},
			}},
			Status: appwire.TurnStatusCompleted,
		}},
	}
	rpc := remoteHubThreadReadRPC(t, remoteThread)

	resp, err := rpc.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "h1:t1", IncludeTurns: true, ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	if len(resp.Thread.Turns) != 1 || len(resp.Thread.Turns[0].Items) != 1 {
		t.Fatalf("turns = %+v, want the single remote image item", resp.Thread.Turns)
	}
	item := resp.Thread.Turns[0].Items[0]
	if len(item.OutputImages) != 4 {
		t.Fatalf("output images = %+v, want all remote descriptors preserved", item.OutputImages)
	}
	if got, want := item.OutputImages[0].URL, "/s/h1:remote-session/images/"+sha; got != want {
		t.Fatalf("remote output image route = %q, want %q", got, want)
	}
	if got := item.OutputImages[0].SHA; got != sha {
		t.Fatalf("output image sha = %q, want %q preserved for the proxy's sha form", got, sha)
	}
	if got := item.OutputImages[1].URL; got != external {
		t.Fatalf("external output image URL = %q, want %q preserved", got, external)
	}
	if got, want := item.OutputImages[2].URL, "/doc/image?session=h1%3Aremote-session&path=shot.png"; got != want {
		t.Fatalf("remote /doc/image URL = %q, want %q", got, want)
	}
	if got := item.OutputImages[2].Path; got != "shot.png" {
		t.Fatalf("remote /doc/image path = %q, want the relative path preserved for the proxy", got)
	}
	if got := item.OutputImages[3].URL; got != inline {
		t.Fatalf("data: output image URL = %q, want %q preserved", got, inline)
	}
	if len(item.Images) != 2 ||
		item.Images[0].URL != "/s/h1:remote-session/images/"+sha ||
		item.Images[1].URL != "/doc/image?session=h1%3Aremote-session&path=shot.png" {
		t.Fatalf("remote input images = %+v, want both host-qualified controller routes", item.Images)
	}
}

// evener/subagentPreview returns a remote thread's items exactly as thread/read
// does, so it must run the same image URL rewrite. Without it a remote item's
// root-relative route reaches the browser, which resolves it against the
// controller origin (404, or another session's bytes on a collision).
//
// Old assertion: the stamped route was blanked (URL == ""). New assertion: it
// is the host-qualified controller route.
func TestHubRPCSubagentPreviewRewritesRemoteImageRoutes(t *testing.T) {
	const external = "https://images.example.test/plot.png"
	sha := strings.Repeat("a", 64)
	remoteRoute := "/s/remote-session/images/" + sha
	remoteThread := appwire.Thread{
		ID:        "t1",
		SessionID: "t1",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:t1"},
		Turns: []appwire.Turn{{
			ID: "turn-1",
			Items: []appwire.ThreadItem{{
				Type:          "commandExecution",
				ID:            "item-image",
				TranscriptKey: "key-image",
				Position:      &appwire.ThreadItemPosition{Entry: 0},
				ToolName:      "shell",
				CallID:        "call-image",
				ArgumentsJSON: `{}`,
				Status:        appwire.TurnStatusCompleted,
				Images: []appwire.InputItem{
					{Metadata: map[string]string{"sha": sha}, URL: remoteRoute},
					{URL: external},
				},
			}},
			Status: appwire.TurnStatusCompleted,
		}},
	}
	rpc := remoteHubThreadReadRPC(t, remoteThread)

	var preview appwire.EvenerSubagentPreviewResponse
	if err := rpc.Request(context.Background(), appwire.MethodEvenerSubagentPreview, appwire.EvenerSubagentPreviewParams{Ref: "h1:t1"}, &preview); err != nil {
		t.Fatalf("SubagentPreview: %v", err)
	}
	if len(preview.Items) != 1 || len(preview.Items[0].Images) != 2 {
		t.Fatalf("preview items = %+v, want the single remote image item with both input images", preview.Items)
	}
	if got, want := preview.Items[0].Images[0].URL, "/s/h1:remote-session/images/"+sha; got != want {
		t.Fatalf("remote preview image route = %q, want %q", got, want)
	}
	if got := preview.Items[0].Images[1].URL; got != external {
		t.Fatalf("external preview image URL = %q, want %q preserved", got, external)
	}
}

// A remote thread's CWD names the remote host's filesystem. When that path also
// exists on the controller (a shared layout such as /home/<user>/<repo>), the
// sidebar list must not resolve it locally and stamp a controller-local project
// identity over the one the remote hub already computed: that would group the
// thread under the wrong project and aim project-scoped actions at a controller
// path.
func TestHubRPCThreadListKeepsRemoteProjectIdentity(t *testing.T) {
	// A real controller-local directory that resolves to a controller project, so
	// an ungated annotation would overwrite the remote values below.
	localDir := t.TempDir()
	remoteThread := appwire.Thread{
		ID:          "t1",
		SessionID:   "t1",
		CWD:         localDir,
		Source:      "local",
		ProjectID:   "remote-project-id",
		ProjectPath: "/remote/repo",
		Evener:      appwire.EvenerThread{Ref: "local:t1"},
		Turns: []appwire.Turn{{
			ID: "turn-1",
			Items: []appwire.ThreadItem{{
				Type:          "text",
				ID:            "item-1",
				TranscriptKey: "key-1",
				Position:      &appwire.ThreadItemPosition{Entry: 1},
			}},
		}},
	}
	rpc, _ := remoteHubRPC(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadList:
			return appwire.ThreadListResponse{Data: []appwire.Thread{remoteThread}}
		default:
			return appwire.EmptyResponse{}
		}
	})

	resp, err := rpc.ThreadList(context.Background(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("ThreadList: %v", err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("thread list = %+v, want the one remote row", resp.Data)
	}
	row := resp.Data[0]
	if row.Source != "h1" {
		t.Fatalf("row source = %q, want the remote source h1", row.Source)
	}
	if row.ProjectID != "remote-project-id" || row.ProjectPath != "/remote/repo" {
		t.Fatalf("remote project = (%q, %q), want the remote-provided (%q, %q); the controller resolved a remote CWD against its own filesystem",
			row.ProjectID, row.ProjectPath, "remote-project-id", "/remote/repo")
	}
}

// A remote hub is expected to enforce the requested item limit, but the
// controller must not depend on it: the packer selects the newest itemLimit
// candidates before the response leaves this hub, so a mixed-version or
// misbehaving remote that returns an oversized page cannot widen it.
func TestHubRPCThreadReadBoundsRemoteItemPage(t *testing.T) {
	oversized := appwire.Thread{
		ID:        "t1",
		SessionID: "t1",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:t1"},
		Turns: []appwire.Turn{{
			ID:        "turn-1",
			ItemsView: appwire.TurnItemsViewFragment,
			Items: []appwire.ThreadItem{
				{Type: "text", ID: "item-1", TranscriptKey: "key-1", Position: &appwire.ThreadItemPosition{Entry: 1}},
				{Type: "text", ID: "item-2", TranscriptKey: "key-2", Position: &appwire.ThreadItemPosition{Entry: 2}},
				{Type: "text", ID: "item-3", TranscriptKey: "key-3", Position: &appwire.ThreadItemPosition{Entry: 3}},
			},
		}},
	}
	rpc := remoteHubThreadReadRPC(t, oversized)

	resp, err := rpc.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:          "h1:t1",
		IncludeTurns: true,
		ItemsView:    "fragment",
		ItemLimit:    1,
	})
	if err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	if len(resp.Thread.Turns) != 1 || len(resp.Thread.Turns[0].Items) != 1 || resp.Thread.Turns[0].Items[0].ID != "item-3" {
		t.Fatalf("bounded read = %+v, want exactly the newest remote item", resp.Thread.Turns)
	}
}

// annotateThreadProjects must still resolve a local thread's controller-local
// project while leaving a remote thread's remote-computed identity untouched,
// even when both CWDs name a directory that exists here.
func TestAnnotateThreadProjectsSkipsRemoteThreads(t *testing.T) {
	localDir := t.TempDir()
	localProject, err := identifier.ResolveProject(localDir)
	if err != nil {
		t.Fatalf("resolve local project: %v", err)
	}
	threads := []appwire.Thread{
		{ID: "local-1", Source: "local", CWD: localDir},
		{ID: "remote-1", Source: "h1", CWD: localDir, ProjectID: "remote-project-id", ProjectPath: "/remote/repo"},
	}
	annotateThreadProjects(threads, resolveThreadProject)
	if threads[0].ProjectID != localProject.ID || threads[0].ProjectPath != localProject.CanonicalPath {
		t.Fatalf("local project = (%q, %q), want (%q, %q)",
			threads[0].ProjectID, threads[0].ProjectPath, localProject.ID, localProject.CanonicalPath)
	}
	if threads[1].ProjectID != "remote-project-id" || threads[1].ProjectPath != "/remote/repo" {
		t.Fatalf("remote project = (%q, %q), want the remote-provided values",
			threads[1].ProjectID, threads[1].ProjectPath)
	}
}

// allRemoteThreadFeatures is the handshake feature set every action-forwarding
// remote hub advertises. Tests vary it per scenario.
func allRemoteThreadFeatures() appwire.FeatureSet {
	return appwire.FeatureSet{
		ThreadList:      true,
		ThreadTurnsList: true,
		TurnStart:       true,
		TurnSteer:       true,
		ThreadClear:     true,
		ThreadShutdown:  true,
		ForkFromTurn:    true,
		FileInput:       true,
	}
}

// allRemoteDaemonCapabilities is what a healthy remote session advertises for
// its own daemon.
func allRemoteDaemonCapabilities() appwire.ThreadCapabilities {
	return appwire.ThreadCapabilities{
		VoicePresentationContextV1: true,
		Send:                       true,
		Steer:                      true,
		Interrupt:                  true,
		Compact:                    true,
		Clear:                      true,
		ForkFromTurn:               true,
		Shutdown:                   true,
		ChangeModel:                true,
		ChangeVisionModel:          true,
		Queue:                      true,
		Goal:                       true,
		SharedNotes:                true,
		Rename:                     true,
		SkillInput:                 true,
		CommandInput:               true,
		StopSubagent:               true,
		PageBefore:                 true,
		FileInput:                  true,
	}
}

// remoteCapabilityFixture builds the production source registry around one
// configured host whose remote hub advertises features in its initialize
// handshake.
func remoteCapabilityFixture(t *testing.T, status string, clientFeatures appwire.FeatureSet) *appsource.Registry {
	t.Helper()
	client, _ := newScriptedRemoteHub(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{
				ProtocolVersion: appwire.ProtocolVersion,
				SourceID:        "local",
				Features:        clientFeatures,
			}
		case appwire.MethodThreadList:
			return appwire.ThreadListResponse{Data: []appwire.Thread{{
				ID:     "t1",
				Source: "local",
				Status: appwire.ThreadStatus{Type: status},
				Evener: appwire.EvenerThread{Ref: "local:t1", Capabilities: allRemoteDaemonCapabilities()},
			}}}
		default:
			return appwire.EmptyResponse{}
		}
	})
	cfg := hubcore.WebConfig{
		RemoteHosts: []hostreg.Host{{Name: "h1", SSH: "h1.example"}},
		RemoteHostClient: func(context.Context, string) (*appwire.Client, error) {
			return client, nil
		},
		RemoteHostClientIfAttached: func(string) (*appwire.Client, bool) {
			return client, true
		},
	}
	return newHubSourceRegistry(cfg)
}

func listRemoteThreadCapabilities(t *testing.T, registry *appsource.Registry) appwire.ThreadCapabilities {
	t.Helper()
	source, ok := registry.Source("h1")
	if !ok {
		t.Fatal("production registry has no source for h1")
	}
	resp, err := source.ListThreads(t.Context(), appwire.ThreadListParams{SourceIDs: []string{"h1"}})
	if err != nil {
		t.Fatalf("list remote threads: %v", err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("remote threads = %d, want 1", len(resp.Data))
	}
	return resp.Data[0].Evener.Capabilities
}

// The capability mask must advertise the actions the peer advertises and the
// controller forwards, not the static Shutdown-only set that left remote
// sessions with no Send, Steer or Queue controls.
func TestRemoteHostEffectiveThreadCapabilitiesFollowThePeerHandshake(t *testing.T) {
	features := allRemoteThreadFeatures()
	registry := remoteCapabilityFixture(t, appwire.ThreadStatusIdle, features)

	want := appwire.ThreadCapabilities{
		Send:              true,
		Steer:             true,
		Interrupt:         true,
		Compact:           true,
		Clear:             true,
		ForkFromTurn:      true,
		Shutdown:          true,
		ChangeModel:       true,
		ChangeVisionModel: true,
		Queue:             true,
		Goal:              true,
		SharedNotes:       true,
		Rename:            true,
		SkillInput:        true,
		CommandInput:      true,
		StopSubagent:      true,
		FileInput:         true,
	}
	if got := listRemoteThreadCapabilities(t, registry); got != want {
		t.Fatalf("remote thread capabilities = %+v, want %+v", got, want)
	}
}

// File input crosses the host boundary only when the peer hub's handshake and
// the remote daemon's own projection both claim it.
func TestRemoteHostFileInputFollowsBothCapabilities(t *testing.T) {
	for _, supported := range []bool{true, false} {
		t.Run(map[bool]string{true: "supported", false: "unsupported"}[supported], func(t *testing.T) {
			features := allRemoteThreadFeatures()
			features.FileInput = supported
			registry := remoteCapabilityFixture(t, appwire.ThreadStatusIdle, features)
			if got := listRemoteThreadCapabilities(t, registry); got.FileInput != supported {
				t.Fatalf("FileInput = %v, want %v", got.FileInput, supported)
			}
		})
	}
}

// A hub-level feature the peer disclaims stays masked even when its daemon
// claims the action, while the actions with no hub-level feature bit follow the
// daemon's own claim.
func TestRemoteHostCapabilitiesMaskDisclaimedHubFeatures(t *testing.T) {
	registry := remoteCapabilityFixture(t, appwire.ThreadStatusIdle, appwire.FeatureSet{})

	got := listRemoteThreadCapabilities(t, registry)
	if got.Send || got.Steer || got.Clear || got.ForkFromTurn || got.Shutdown {
		t.Fatalf("disclaimed hub features survived the mask: %+v", got)
	}
	want := appwire.ThreadCapabilities{
		Interrupt:         true,
		Compact:           true,
		ChangeModel:       true,
		ChangeVisionModel: true,
		Queue:             true,
		Goal:              true,
		SharedNotes:       true,
		Rename:            true,
		SkillInput:        true,
		CommandInput:      true,
		StopSubagent:      true,
	}
	if got != want {
		t.Fatalf("effective capabilities = %+v, want %+v", got, want)
	}
}

// A remote session whose daemon is not running is the composer case from
// #4874: the client offers its follow-up Send only when the thread advertises
// Send, and the first Send resumes the session on its own host.
func TestRemoteHostShutDownSessionAdvertisesSend(t *testing.T) {
	features := allRemoteThreadFeatures()
	registry := remoteCapabilityFixture(t, appwire.ThreadStatusNotLoaded, features)

	got := listRemoteThreadCapabilities(t, registry)
	if !got.Send {
		t.Fatalf("notLoaded remote session capabilities = %+v, want Send advertised", got)
	}
}

// Remote turn methods reach the peer's public hub input, not its journal-backed
// voice transport. Even an explicit peer claim cannot make that path preserve
// trusted presentation evidence, so ordinary Send and Steer remain available
// while the voice capability stays masked.
func TestRemoteHostVoicePresentationStaysMaskedAtPublicHubBoundary(t *testing.T) {
	features := allRemoteThreadFeatures()
	features.VoicePresentationContextV1 = true
	registry := remoteCapabilityFixture(t, appwire.ThreadStatusIdle, features)
	if got := listRemoteThreadCapabilities(t, registry); got.VoicePresentationContextV1 || !got.Send || !got.Steer {
		t.Fatalf("remote capabilities = %+v, want ordinary Send and Steer without voice presentation", got)
	}

	peer := newHubAppServer(hubcore.WebConfig{}, appsource.NewRegistry())
	defer peer.Shutdown(t.Context())
	transport, err := peer.NewInProcessTransport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	client.Start(t.Context())
	defer client.Close()
	mustInitializeHubClient(t, client)
	if !client.Features().VoicePresentationContextV1 {
		t.Fatal("peer does not advertise its own voice presentation support")
	}
	source := appsource.NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	input := []appwire.InputItem{{Type: "text", Text: "REFERENCE-149", VoicePresentation: &appwire.VoicePresentationContext{
		Version: 1, DeliveryID: "delivery", BindingID: "binding", Epoch: "epoch", InstanceID: "instance",
		CanonicalSourceItemID: "source", OriginatingRequestID: "request", FrontierID: "frontier",
		RunGeneration: 1, PresentationGeneration: 1, GeneratedTranscript: "SPEECH-151", SampleRateHz: 24000,
		Items: []appwire.VoicePresentationItem{{ResponseID: "response", ItemID: "item", GeneratedSamples: 480, QueuedSamples: 480, PlayedSamples: 240}},
	}}}
	for _, method := range []string{appwire.MethodTurnStart, appwire.MethodTurnSteer} {
		t.Run(method, func(t *testing.T) {
			if err := appwire.ValidateVoicePresentationInput(input, method, "human", "instance"); err != nil {
				t.Fatalf("invalid presentation fixture: %v", err)
			}
			// The controller's private identity cannot cross the peer transport.
			ctx := context.WithValue(t.Context(), voicePresentationContextKey{}, true)
			var err error
			if method == appwire.MethodTurnStart {
				_, err = source.StartTurn(ctx, appwire.TurnStartParams{Ref: "host:thread", ExpectedInstanceID: "instance", ClientMutationID: "mutation", Input: input})
			} else {
				_, err = source.SteerTurn(ctx, appwire.TurnSteerParams{Ref: "host:thread", ExpectedInstanceID: "instance", ClientMutationID: "mutation", Input: input})
			}
			wire, ok := wireErrorFromError(err)
			if !ok || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("forwarded presentation reached session routing: %v", err)
			}
		})
	}
}

// An explicit Connect reads nothing from the remote hub beyond the attach
// itself: the thread mask comes from the client's initialize response, so no
// hub-scope surface is read to warm it.
func TestHostAttachReadsNoHubScopeSurfaces(t *testing.T) {
	features := allRemoteThreadFeatures()
	client, calls := newScriptedRemoteHub(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{
				ProtocolVersion: appwire.ProtocolVersion,
				SourceID:        "local",
				Features:        features,
			}
		case appwire.MethodThreadList:
			return appwire.ThreadListResponse{Data: []appwire.Thread{{
				ID:     "t1",
				Source: "local",
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener: appwire.EvenerThread{Ref: "local:t1", Capabilities: allRemoteDaemonCapabilities()},
			}}}
		default:
			return appwire.EmptyResponse{}
		}
	})
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	sources := appsource.NewRegistry()
	sources.Add(source)
	hosts, err := hostreg.New([]hostreg.Host{{Name: "h1", SSH: "h1.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	cfg := hubcore.WebConfig{
		RemoteHosts: []hostreg.Host{{Name: "h1", SSH: "h1.example"}},
		RemoteHostClient: func(context.Context, string) (*appwire.Client, error) {
			return client, nil
		},
	}
	if _, err := hubHostAttach(t.Context(), cfg, sources, hosts, appwire.HostAttachParams{Host: "h1"}); err != nil {
		t.Fatalf("attach: %v", err)
	}

	hubScope := map[string]bool{
		appwire.MethodEvenerLaunchGetLayer: true,
		appwire.MethodEvenerLaunchResolve:  true,
		appwire.MethodModelList:            true,
		appwire.MethodEvenerPluginList:     true,
		appwire.MethodEvenerAuthList:       true,
		appwire.MethodEvenerInstanceList:   true,
	}
	for _, call := range calls() {
		if hubScope[call.method] {
			t.Errorf("attach read a hub-scope surface: %s", call.method)
		}
	}
	got := listRemoteThreadCapabilities(t, sources)
	if !got.Send || !got.Steer || !got.Queue {
		t.Fatalf("thread mask did not follow the client's features: %+v", got)
	}
}

// A Clear replaces the session behind a ref that stays the same. Every action a
// person takes on the ref afterwards reaches the replacement, also when the
// session's daemon runs behind another hub.
func TestActionsReachClearedSessionOnRemoteHost(t *testing.T) {
	const (
		ref     = "local:before"
		farRef  = "far:before"
		current = "after"
	)
	text := []appwire.InputItem{{Type: "text", Text: "carry on"}}
	skill := []appwire.InputItem{{Type: "skill", Name: "review"}}
	for name, tc := range map[string]struct {
		method string
		params any
	}{
		"start":            {appwire.MethodTurnStart, appwire.TurnStartParams{Ref: farRef, ClientMutationID: "m1", ExpectedInstanceID: current, Input: text}},
		"steer":            {appwire.MethodTurnSteer, appwire.TurnSteerParams{Ref: farRef, ClientMutationID: "m1", ExpectedInstanceID: current, Input: text}},
		"steer with skill": {appwire.MethodTurnSteer, appwire.TurnSteerParams{Ref: farRef, ClientMutationID: "m1", ExpectedInstanceID: current, Input: skill}},
		"interrupt":        {appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{Ref: farRef, ClientMutationID: "m1", ExpectedInstanceID: current}},
		"approve":          {appwire.MethodEvenerSandboxEscalationResolve, appwire.SandboxEscalationResolveParams{Ref: farRef, EscalationID: "esc_1", Approve: true}},
		"stop delegate":    {appwire.MethodEvenerDelegateStop, appwire.DelegateStopParams{Ref: farRef, DelegateID: "dlg_1"}},
	} {
		t.Run(name, func(t *testing.T) {
			reached := make(chan string, 1)
			receipt := func(method, id string) appwire.MutationReceipt {
				reached <- method
				return appwire.MutationReceipt{ClientMutationID: id, ThreadID: current, InstanceID: current, TurnID: "turn_1"}
			}
			daemon := server.NewServer(server.ServerConfig{})
			for _, id := range []string{"before", current} {
				identity, err := server.PrepareAppIdentityForRef("local", id, ref, "")
				if err != nil {
					t.Fatal(err)
				}
				daemon.ReplaceAppIdentity(identity, nil)
			}
			daemon.SetRetrySafeTurnFunctions(server.RetrySafeTurnFunctions{
				Start: func(p appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
					return appwire.TurnStartResponse{Receipt: receipt(appwire.MethodTurnStart, p.ClientMutationID)}, nil
				},
				Steer: func(p appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
					return appwire.TurnSteerResponse{Receipt: receipt(appwire.MethodTurnSteer, p.ClientMutationID)}, nil
				},
				Queue: func(appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
					return appwire.TurnQueueResponse{}, nil
				},
				Drain: func(appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
					return appwire.TurnDrainAsSteerResponse{}, nil
				},
				Interrupt: func(_ context.Context, p appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
					return appwire.TurnInterruptResponse{Receipt: receipt(appwire.MethodTurnInterrupt, p.ClientMutationID)}, nil
				},
			})
			daemon.SetSandboxEscalationResolveFunc(func(string, bool) error {
				reached <- appwire.MethodEvenerSandboxEscalationResolve
				return nil
			})
			daemon.SetDelegateStopFunc(func(string) (appwire.DelegateStopOutcome, error) {
				reached <- appwire.MethodEvenerDelegateStop
				return appwire.DelegateStopStopping, nil
			})
			upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
			t.Cleanup(upstream.Close)

			far := newWebSourceTestServer(t, appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
				return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{
					SourceID: "local", ThreadID: current, SessionID: current, WorkspaceRef: ref,
					Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion,
				}}}
			}, http.DefaultClient))
			client := dialHubRPCInitialized(t, nearHubOf(t, far))

			if err := client.Request(t.Context(), tc.method, tc.params, nil); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-reached:
				if got != tc.method {
					t.Fatalf("daemon served %q, want %q", got, tc.method)
				}
			default:
				t.Fatal("the action was answered without reaching the session's daemon")
			}
		})
	}
}

// remoteMutation is one request a client's outbox delivers, addressed to the
// session h1:t1 on another machine.
type remoteMutation struct {
	method string
	params func(clientMutationID string) any
}

func remoteMutations() []remoteMutation {
	const ref, instance = "h1:t1", "inst_1"
	input := []appwire.InputItem{{Type: "text", Text: "next"}}
	return []remoteMutation{
		{appwire.MethodTurnStart, func(id string) any {
			return appwire.TurnStartParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, Input: input}
		}},
		{appwire.MethodTurnQueue, func(id string) any {
			return appwire.TurnQueueParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, Input: input}
		}},
		{appwire.MethodTurnSteer, func(id string) any {
			return appwire.TurnSteerParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, Input: input}
		}},
		{appwire.MethodTurnDrainAsSteer, func(id string) any {
			return appwire.TurnDrainAsSteerParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance}
		}},
		{appwire.MethodTurnPromoteQueuedAsSteer, func(id string) any {
			return appwire.TurnPromoteQueuedAsSteerParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, ExpectedEntryID: "q1"}
		}},
		{appwire.MethodTurnInterrupt, func(id string) any {
			return appwire.TurnInterruptParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance}
		}},
		{appwire.MethodNotesHumanSet, func(id string) any {
			return appwire.NotesHumanSetParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, Note: "note"}
		}},
		{appwire.MethodThreadClear, func(id string) any {
			return appwire.ThreadClearParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance}
		}},
	}
}

// requireMutationVerdict asserts what a refused mutation tells its client: which
// mutation it was, whether it can have happened, and whether to send it again.
func requireMutationVerdict(t *testing.T, err error, id string, outcome appwire.MutationOutcome, disposition appwire.RetryDisposition) appwire.ErrorData {
	t.Helper()
	_, data := wireErrorData(t, err)
	if data.ClientMutationID != id || data.MutationOutcome != outcome || data.RetryDisposition != disposition {
		t.Fatalf("refusal data = %+v, want mutation %q outcome %q disposition %q", data, id, outcome, disposition)
	}
	return data
}

// A client keeps every delivery attempt whose fate it was not told as evidence
// that the message may have arrived. While the hub has no channel to the host,
// nothing was sent, and the refusal has to say so for each mutation.
func TestHubRPCMutationForUnattachedHostIsNotAccepted(t *testing.T) {
	source := appsource.NewRemoteHubSource("h1", nil, unusedRemoteHostClient)
	source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return nil, false })
	client := dialHubRPCInitialized(t, newWebSourceTestServer(t, source))

	for _, mutation := range remoteMutations() {
		t.Run(mutation.method, func(t *testing.T) {
			id := "cm-" + mutation.method
			err := client.Request(context.Background(), mutation.method, mutation.params(id), nil)
			data := requireMutationVerdict(t, err, id, appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionAutomatic)
			if data.EvenerErrorInfo != appwire.ErrorSessionUnavailable {
				t.Fatalf("evenerErrorInfo = %q, want %q", data.EvenerErrorInfo, appwire.ErrorSessionUnavailable)
			}
		})
	}
}

// The channel can also go while a start is under way. Before turn/start is on
// the wire that is still a refusal with nothing sent; from then on the host may
// have run the message.
func TestHubRPCTurnStartOutcomeWhenTheHostChannelGoes(t *testing.T) {
	cases := []struct {
		name    string
		lostOn  string
		outcome appwire.MutationOutcome
	}{
		{"while the hub prepares the start", appwire.MethodThreadRead, appwire.MutationOutcomeNotAccepted},
		{"after the start was sent", appwire.MethodTurnStart, appwire.MutationOutcomeUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var remote *appwire.Client
			remote, _ = newScriptedRemoteHub(t, func(method string, params json.RawMessage) any {
				if method == tc.lostOn {
					_ = remote.Close()
				}
				return scriptedRemoteThreadT1(method, params)
			})
			source := appsource.NewRemoteHubSource("h1", nil, unusedRemoteHostClient)
			source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return remote, true })
			client := dialHubRPCInitialized(t, newWebSourceTestServer(t, source))

			_, err := client.TurnStart(context.Background(), appwire.TurnStartParams{
				Ref: "h1:t1", ClientMutationID: "cm-1", ExpectedInstanceID: "inst_1",
				Input: []appwire.InputItem{{Type: "text", Text: "next"}},
			})
			requireMutationVerdict(t, err, "cm-1", tc.outcome, appwire.RetryDispositionAutomatic)
		})
	}
}

// threadListBudgetSource is the fan-out's seam for a source that needs a
// deadline of its own; the remote hub source must satisfy it.
var _ threadListBudgetSource = (*appsource.RemoteHubSource)(nil)

// The per-source fan-out budget exists to bound a local daemon's cheap loopback
// list. A remote host's first list instead pays that host's SSH attach, so a
// caller that applies the local budget to it cuts a working attach off, and the
// timeout that results is indistinguishable from a broken host: an unfiltered
// list then drops the whole host and still reports success. Here the attach
// outlasts the local budget and the host's threads must still be listed.
func TestHubRPCThreadListServesRemoteHostWhoseAttachOutlastsLocalBudget(t *testing.T) {
	remote, _ := newScriptedRemoteHub(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadList:
			return appwire.ThreadListResponse{Data: []appwire.Thread{{
				ID:        "t1",
				SessionID: "t1",
				Source:    "local",
				Evener:    appwire.EvenerThread{Ref: "local:t1"},
			}}}
		default:
			return appwire.EmptyResponse{}
		}
	})
	// The connector stands in for sshconn.Ensure: it hands back a client only
	// once the cold attach has finished, and gives up when its context does. The
	// attach here outlasts threadListSourceTimeout, so the local budget alone
	// cannot serve this list.
	source := appsource.NewRemoteHubSource("h1", nil, func(ctx context.Context, _ string) (*appwire.Client, error) {
		select {
		case <-time.After(threadListSourceTimeout + 500*time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return remote, nil
	})

	srv := newWebSourceTestServer(t, source)

	rpc := dialHubRPCInitialized(t, srv)

	resp, err := rpc.ThreadList(context.Background(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("ThreadList: %v", err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("thread list = %+v, want the cold remote host's row: an unfiltered list dropped a host whose attach outlasted the local budget", resp.Data)
	}
	if resp.Data[0].Source != "h1" || resp.Data[0].ID != "t1" {
		t.Fatalf("row = %+v, want the h1 row", resp.Data[0])
	}
}

// budgetedThreadListSource answers only after delay, and reports its own list
// deadline so the fan-out can budget for it. A source that reports nothing
// keeps the caller's default budget (see threadListTimeoutFor).
type budgetedThreadListSource struct {
	*scriptedAppSource
	budget time.Duration
	delay  time.Duration
}

func (s *budgetedThreadListSource) ThreadListBudget() time.Duration { return s.budget }

func (s *budgetedThreadListSource) ListThreads(ctx context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	select {
	case <-time.After(s.delay):
		return appwire.ThreadListResponse{Data: []appwire.Thread{s.thread}}, nil
	case <-ctx.Done():
		return appwire.ThreadListResponse{}, ctx.Err()
	}
}

// A source that reports its own list budget is not cut off by the local-daemon
// default, and a source that reports none still is: the local daemon's semantics
// are unchanged, because it is the source — not the fan-out — that knows whether
// its list has to attach anything.
func TestHubThreadListUsesSourceReportedBudget(t *testing.T) {
	slow := 250 * time.Millisecond
	const fallback = 25 * time.Millisecond
	sources := appsource.NewRegistry()
	sources.Add(&budgetedThreadListSource{
		scriptedAppSource: &scriptedAppSource{id: "budgeted", thread: appwire.Thread{ID: "budgeted-thread", Source: "budgeted"}},
		budget:            time.Minute,
		delay:             slow,
	})
	sources.Add(&budgetedThreadListSource{
		scriptedAppSource: &scriptedAppSource{id: "unbudgeted", thread: appwire.Thread{ID: "unbudgeted-thread", Source: "unbudgeted"}},
		delay:             slow,
	})

	response, err := hubThreadListWithSourceTimeout(context.Background(), hubcore.WebConfig{}, sources, appwire.ThreadListParams{}, fallback)
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].Source != "budgeted" {
		t.Fatalf("threads = %+v, want only the source that budgeted for its list", response.Data)
	}
}

// The remote list budget is a documented number with two jobs: it must outlast
// the ssh transport's own connect bound (10s), so a host that cannot be reached
// fails on the transport rather than on the list budget, and it must stay well
// under sshconn's preflight and deploy bounds (70s and 10m), which no list may
// block on. This pins the number and that the fan-out honours it for the real
// source.
func TestRemoteHubSourceThreadListBudget(t *testing.T) {
	source := appsource.NewRemoteHubSource("h1", nil, nil)
	budget := source.ThreadListBudget()
	if budget != 15*time.Second {
		t.Fatalf("remote list budget = %s, want the documented 15s", budget)
	}
	if budget <= 10*time.Second {
		t.Fatalf("remote list budget = %s, want more than the ssh transport's 10s connect bound", budget)
	}
	if budget > 30*time.Second {
		t.Fatalf("remote list budget = %s, want a bounded list", budget)
	}
	if got := threadListTimeoutFor(source, threadListSourceTimeout); got != budget {
		t.Fatalf("fan-out budget for a remote source = %s, want the source's %s", got, budget)
	}
}

// The hub's own list rows carry a root's task progress, pending question and
// failure summary, and an in-process subagent alias carries only the fields
// it owns. Every field of live starts non-zero (reflectfill.Fill), so
// comparing the WHOLE alias entry against an explicit "want" of only the
// fields the alias is meant to carry means a field added to the root later (a
// last message) needs no field-specific "only on the root" test of its own,
// and no update to this fixture: any root-only field the alias literal in
// localDaemonEntriesFromRoster accidentally starts copying makes the
// comparison fail the moment it stops being nil/zero on one side only (S13b
// and S1b; fixes #2589).
func TestLocalDaemonEntriesFromRosterAliasCarriesOnlyItsOwnFields(t *testing.T) {
	var live hubcore.LiveEntry
	reflectfill.Fill(t, reflect.ValueOf(&live).Elem(), "hubcore.LiveEntry")
	// Fields that drive the alias's construction, rather than being carried
	// or withheld verbatim, need specific, mutually consistent values instead
	// of the filler's arbitrary ones.
	rootEntry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:50001/rpc", ThreadID: "sess_root", SessionID: "sess_root"}
	live.Entry = rootEntry
	live.SessionID = "sess_root"
	live.Crashed = false // a crashed entry is skipped entirely; must not be filled true
	live.RunningSubagentIDs = []string{"sess_child"}
	live.RunningSubagentStates = map[string]string{"sess_child": "working"}
	childWatches := []appwire.EvenerWatchInfo{{ID: "watch_child"}}
	live.ChildWatches = map[string][]appwire.EvenerWatchInfo{"sess_child": childWatches}

	entries := localDaemonEntriesFromRoster([]hubcore.LiveEntry{live})
	if len(entries) != 2 {
		t.Fatalf("entries = %+v, want the root and its one alias", entries)
	}
	if !reflect.DeepEqual(entries[0].Tasks, live.Tasks) {
		t.Fatalf("root entry tasks = %+v, want %+v", entries[0].Tasks, live.Tasks)
	}
	if !reflect.DeepEqual(entries[0].PendingQuestion, live.PendingQuestion) {
		t.Fatalf("root entry question = %+v, want %+v", entries[0].PendingQuestion, live.PendingQuestion)
	}
	if !reflect.DeepEqual(entries[0].Failure, live.Failure) {
		t.Fatalf("root entry failure = %+v, want %+v", entries[0].Failure, live.Failure)
	}
	if entries[0].LastMessage != live.LastMessage {
		t.Fatalf("root entry last message = %q, want %q", entries[0].LastMessage, live.LastMessage)
	}
	want := appsource.LocalDaemonEntry{
		Entry:             rootEntry,
		SessionID:         "sess_child",
		OwnerSessionID:    "sess_root",
		Status:            "working",
		Watches:           childWatches,
		Capabilities:      live.Capabilities,
		CapabilitiesKnown: true,
		ReadOnlyAlias:     true,
	}
	if !reflect.DeepEqual(entries[1], want) {
		t.Fatalf("alias entry = %+v, want only its own fields %+v", entries[1], want)
	}
}

// A controller reads a remote host's task progress off its list row, so the
// remote live row carries its task line like a local one (S13b).
func TestNavigationRemoteLiveRowCarriesItsTaskProgress(t *testing.T) {
	projection := remoteNavigationProjection(t, []appwire.Thread{{
		ID: "planned", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Tasks: &appwire.TaskAggregate{Total: 7, Done: 3, Remaining: 4, Current: &appwire.TaskSummary{ID: 4, Description: "Fix the settle/drain race"}}},
	}})
	want := &hubapi.NavigationTaskProgress{Total: 7, Done: 3, CurrentID: 4, Current: "Fix the settle/drain race"}
	if row := navigationProjectedSummary(t, projection, "host-a:planned"); !reflect.DeepEqual(row.Tasks, want) {
		t.Fatalf("remote row tasks = %+v, want %+v", row.Tasks, want)
	}
}

// The hub's own list rows name a root's current model and never lend it to
// the root's in-process subagent aliases.
func TestLocalDaemonEntriesFromRosterNameTheCurrentModelOnlyOnTheRoot(t *testing.T) {
	entries := localDaemonEntriesFromRoster([]hubcore.LiveEntry{{
		Entry:     rendezvous.Entry{ThreadID: "sess_root", SessionID: "sess_root", Model: "kimi-k3"},
		SessionID: "sess_root", Status: appwire.ThreadStatusIdle,
		RunningSubagentIDs: []string{"sess_child"}, CurrentModel: "gpt-5.6",
	}})
	if len(entries) != 2 || entries[0].CurrentModel != "gpt-5.6" || entries[1].CurrentModel != "" {
		t.Fatalf("entries = %+v, want the root's current model and none on its alias", entries)
	}
}

func TestNavigationRemoteRowsNameTheirModelAndCarryTheirLastMessage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		threads    []appwire.Thread
		sources    []appsource.Source
		capturedAt time.Time
		field      func(hubapi.NavigationSessionSummary) string
		fieldWords string
		want       map[string]string
	}{
		// A controller reads a remote host's model off its list row, so the remote row
		// names it like a local one: an online host's live row from the row as its
		// live entry, and an offline host's last-known row, which is not live, from
		// the row as its meta (S17).
		{
			name: "online and offline remote rows name their model",
			threads: []appwire.Thread{
				{ID: "online-thread", Source: "remote-online", ModelProvider: "gpt-5.6", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}},
				{ID: "offline-thread", Source: "remote-offline", ModelProvider: "claude-opus-4-7", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}},
			},
			sources: []appsource.Source{
				&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-online"}, online: true},
				&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false},
			},
			capturedAt: time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC),
			field:      func(row hubapi.NavigationSessionSummary) string { return row.ModelName },
			fieldWords: "model name",
			want: map[string]string{
				"remote-online:online-thread":   "Gpt 5.6",
				"remote-offline:offline-thread": "Claude Opus 4 7",
			},
		},
		// A controller reads a remote host's last message off its list row, so the
		// remote row carries it like a local one: an online host's live row from the
		// row as its live entry, and an offline host's last-known row, which is not
		// live, from the row as its meta (S1d).
		{
			name: "online and offline remote rows carry their last message",
			threads: []appwire.Thread{
				{ID: "online-thread", Source: "remote-online", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}, Evener: appwire.EvenerThread{LastMessage: "The online host's words."}},
				{ID: "offline-thread", Source: "remote-offline", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}, Evener: appwire.EvenerThread{LastMessage: "The offline host's words."}},
			},
			sources: []appsource.Source{
				&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-online"}, online: true},
				&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false},
			},
			capturedAt: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC),
			field:      func(row hubapi.NavigationSessionSummary) string { return row.LastMessage },
			fieldWords: "last message",
			want: map[string]string{
				"remote-online:online-thread":   "The online host's words.",
				"remote-offline:offline-thread": "The offline host's words.",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := &hubcore.RemoteThreadCache{}
			cache.Store(remoteThreadSnapshotForTest(tc.threads, true), nil)
			registry := appsource.NewRegistry()
			for _, source := range tc.sources {
				registry.Add(source)
			}
			web := NewWebServer(hubcore.WebConfig{RemoteThreadCache: cache})
			web.sources = registry

			captured, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", tc.capturedAt)
			if err != nil {
				t.Fatalf("Capture: %v", err)
			}
			projection, err := buildNavigationProjection(t.Context(), captured.Inputs)
			if err != nil {
				t.Fatalf("buildNavigationProjection: %v", err)
			}
			for ref, want := range tc.want {
				if row := navigationProjectedSummary(t, projection, ref); tc.field(row) != want {
					t.Errorf("%s %s = %q (live %v), want %q", ref, tc.fieldWords, tc.field(row), row.Live, want)
				}
			}
		})
	}
}

// The hub's own list rows carry a root's turn end and never lend it to the
// root's in-process subagent aliases: a child's row is not the root's turn.
func TestLocalDaemonEntriesFromRosterCarryTheTurnEndOnlyOnTheRoot(t *testing.T) {
	ended := time.Date(2026, 9, 26, 11, 58, 0, 123_000_000, time.UTC)
	entries := localDaemonEntriesFromRoster([]hubcore.LiveEntry{{
		Entry:     rendezvous.Entry{ThreadID: "sess_root", SessionID: "sess_root"},
		SessionID: "sess_root", Status: appwire.ThreadStatusIdle,
		RunningSubagentIDs: []string{"sess_child"}, LastTurnEndedAt: ended,
	}})
	if len(entries) != 2 || entries[0].LastTurnEndedAt != ended.UnixMilli() || entries[1].LastTurnEndedAt != 0 {
		t.Fatalf("entries = %+v, want the root at %d and its alias with none", entries, ended.UnixMilli())
	}
}

// A controller reads a remote host's turn end off its list row, so the remote
// live row carries turn_ended_at and unseen exactly like a local one (S4).
func TestNavigationRemoteLiveRowCarriesTurnEndAndUnseen(t *testing.T) {
	ended := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Minute)
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{{
		ID: "th_1", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
		Evener: appwire.EvenerThread{Ref: "host-a:th_1", LastTurnEndedAt: ended.UnixMilli()},
	}}, true), nil)
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "host-a"}, online: true})
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", RemoteThreadCache: cache, Past: hubcore.NewPastIndex("")})
	web.sources = registry

	snapshot := web.navigationSnapshotInputs(t.Context())
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, map[hubcore.ArchiveKey]bool{}, snapshot.sessionProjects())
	inputs := navigationBuildInputsFromTreeSnapshot("generation", 1, tree, web.apiTreeSources(), hubapi.AttentionSummary{}, snapshot.live, nil, nil, nil, nil, nil)
	inputs.SessionSeen = hubcore.SessionSeenSnapshot{Epoch: ended.Add(-time.Hour)}
	projection, err := buildNavigationProjection(t.Context(), inputs)
	if err != nil {
		t.Fatalf("buildNavigationProjection: %v", err)
	}
	row := navigationProjectedSummary(t, projection, "host-a:th_1")
	if row.TurnEndedAt == nil || !row.TurnEndedAt.Equal(ended) || !row.Unseen {
		t.Fatalf("remote row = %+v, want turn end %v and unseen", row, ended)
	}
}

// The hub's own list rows carry a root's tally and never lend it to the root's
// in-process subagent aliases.
func TestLocalDaemonEntriesFromRosterCarryTheTallyOnlyOnTheRoot(t *testing.T) {
	tally := appwire.SubagentTally{Running: 1, Done: 2}
	entries := localDaemonEntriesFromRoster([]hubcore.LiveEntry{{
		Entry:     rendezvous.Entry{ThreadID: "sess_root", SessionID: "sess_root"},
		SessionID: "sess_root", Status: appwire.ThreadStatusActive,
		RunningSubagentIDs: []string{"sess_child"}, Subagents: tally,
	}})
	if len(entries) != 2 || entries[0].Subagents != tally || entries[1].Subagents != (appwire.SubagentTally{}) {
		t.Fatalf("entries = %+v, want the root's tally %+v and none on its alias", entries, tally)
	}
}

// A controller reads a remote host's tally off its list row, so the remote
// live row carries subagents exactly like a local one (S3), and a remote row
// whose tree has no subagent carries no key.
func TestNavigationRemoteLiveRowCarriesItsSubagentTally(t *testing.T) {
	projection := remoteNavigationProjection(t, []appwire.Thread{
		{ID: "coordinating", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}, Evener: appwire.EvenerThread{Subagents: &appwire.SubagentTally{Running: 3, Failed: 1}}},
		{ID: "alone", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}},
	})
	row := navigationProjectedSummary(t, projection, "host-a:coordinating")
	if want := (hubapi.NavigationSubagentTally{Running: 3, Failed: 1}); row.Subagents == nil || *row.Subagents != want {
		t.Fatalf("remote row tally = %+v, want %+v", row.Subagents, want)
	}
	if _, carried := navigationSummaryJSONFields(t, navigationProjectedSummary(t, projection, "host-a:alone"))["subagents"]; carried {
		t.Fatal("a remote row with no subagent carries the subagents key")
	}
}

// A controller reads a remote host's failure summary off its list row, so the
// remote Failed row says why exactly like a local one (S1c).
func TestNavigationRemoteRowCarriesItsFailure(t *testing.T) {
	projection := remoteNavigationProjection(t, []appwire.Thread{{
		ID: "failed", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusSystemError},
		Evener: appwire.EvenerThread{Failure: &appwire.ThreadFailure{Title: "Usage limit reached", Cause: &appwire.DiagnosticCause{Kind: "provider", Provider: "codex-jesse-fsck.com", Status: 429}}},
	}})
	want := &hubapi.NavigationFailure{Title: "Usage limit reached", CauseKind: "provider", Provider: "codex-jesse-fsck.com", Status: 429}
	if row := navigationProjectedSummary(t, projection, "host-a:failed"); row.State != "errored" || !reflect.DeepEqual(row.Failure, want) {
		t.Fatalf("remote row = state %q, failure %+v; want errored with %+v", row.State, row.Failure, want)
	}
}

// A controller reads a remote host's pending question off its list row, so
// the remote row names it exactly like a local one (S1b).
func TestNavigationRemoteRowCarriesItsPendingQuestion(t *testing.T) {
	projection := remoteNavigationProjection(t, []appwire.Thread{{
		ID: "asking", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
		Evener: appwire.EvenerThread{AskPending: true, PendingQuestion: &appwire.PendingQuestion{Question: "Which datastore?", Options: []string{"Postgres", "SQLite"}, Count: 2}},
	}})
	want := &hubapi.NavigationQuestion{Text: "Which datastore?", Options: []string{"Postgres", "SQLite"}, Count: 2}
	if row := navigationProjectedSummary(t, projection, "host-a:asking"); !row.AskPending || !reflect.DeepEqual(row.Question, want) {
		t.Fatalf("remote row = ask %v, question %+v; want %+v", row.AskPending, row.Question, want)
	}
}

func unusedRemoteHostClient(context.Context, string) (*appwire.Client, error) {
	return nil, errors.New("remote host client is not used in this test")
}

func TestNewHubSourceRegistryRegistersRemoteHosts(t *testing.T) {
	registry := newHubSourceRegistry(hubcore.WebConfig{
		Roster: hubcore.NewRosterWithEntries(),
		RemoteHosts: []hostreg.Host{
			{Name: "h1", SSH: "h1.example"},
			{Name: "h2", SSH: "h2.example"},
		},
		RemoteHostClient: unusedRemoteHostClient,
	})
	for _, id := range []string{"local", "h1", "h2"} {
		if _, ok := registry.Source(id); !ok {
			t.Errorf("source %q not registered", id)
		}
	}
}

func TestNewHubSourceRegistryWithoutHostsOnlyLocal(t *testing.T) {
	registry := newHubSourceRegistry(hubcore.WebConfig{Roster: hubcore.NewRosterWithEntries()})
	if _, ok := registry.Source("local"); !ok {
		t.Fatal("local source not registered")
	}
	if _, ok := registry.Source("h1"); ok {
		t.Fatal("h1 registered without configured hosts")
	}
}

// A registry built without a roster has no local source at all: the hub always
// wires one (main.go), and a lookup of a local ref must fail as "source not
// found" rather than find a source that lists nothing. Remote hosts do not
// depend on the local roster, so a configured one is still registered.
func TestNewHubSourceRegistryWithoutARosterRegistersOnlyRemoteHosts(t *testing.T) {
	registry := newHubSourceRegistry(hubcore.WebConfig{
		RemoteHosts:      []hostreg.Host{{Name: "h1", SSH: "h1.example"}},
		RemoteHostClient: unusedRemoteHostClient,
	})
	if _, ok := registry.Source("local"); ok {
		t.Fatal("local source registered without a roster")
	}
	if _, ok := registry.Source("h1"); !ok {
		t.Fatal("h1 not registered although it is configured")
	}
}

func TestNewHubSourceRegistryEmptyRefDefaultsLocal(t *testing.T) {
	registry := newHubSourceRegistry(hubcore.WebConfig{
		Roster:           hubcore.NewRosterWithEntries(),
		RemoteHosts:      []hostreg.Host{{Name: "h1", SSH: "h1.example"}},
		RemoteHostClient: unusedRemoteHostClient,
	})
	source, err := sourceForThread(registry, "", "")
	if err != nil {
		t.Fatalf("sourceForThread: %v", err)
	}
	if source.ID() != "local" {
		t.Fatalf("empty-ref default source = %q, want local", source.ID())
	}
	host, err := sourceForThread(registry, "h1:session", "")
	if err != nil {
		t.Fatalf("sourceForThread(host ref): %v", err)
	}
	if host.ID() != "h1" {
		t.Fatalf("host ref source = %q, want h1", host.ID())
	}
}

func TestNewHubSourceRegistrySkipsHostsWithoutClient(t *testing.T) {
	var registry *appsource.Registry
	diagnostic := captureHubStderr(t, func() {
		registry = newHubSourceRegistry(hubcore.WebConfig{
			RemoteHosts: []hostreg.Host{
				{Name: "h1", SSH: "h1.example"},
				{Name: "h2", SSH: "h2.example"},
			},
		})
	})

	if _, ok := registry.Source("h1"); ok {
		t.Fatal("h1 registered without a remote host client")
	}
	if !strings.Contains(diagnostic, "h1") || !strings.Contains(diagnostic, "h2") {
		t.Fatalf("diagnostic = %q, want it to name both skipped hosts", diagnostic)
	}
}

// A plain (non-subscribe) thread/read starts a relay for a remote hub source,
// exactly as it does for the local daemon: the hub's default relay policy is
// true and 05b implements SubscribeThread, so the relay's attach is a real
// subscription the source can retire. 05a overrode both answers to false only
// while SubscribeThread was staged, which would have discarded every read.
func TestRemoteHubSourceRelaysPlainThreadRead(t *testing.T) {
	source := appsource.NewRemoteHubSource("h1", nil, unusedRemoteHostClient)
	if !relayOnThreadRead(source) {
		t.Fatal("RemoteHubSource does not relay a plain thread read; SubscribeThread is implemented and owns the subscription")
	}
	if !sourceSupportsThreadRelay(source) {
		t.Fatal("RemoteHubSource reports no relay fan-out; a subscribed read would never reach SubscribeThread")
	}
}

func TestRemoteHubSourceWireMethodsInHubCatalog(t *testing.T) {
	hubMethods := map[string]bool{}
	for _, name := range appwire.CatalogMethodNames(appwire.ScopeHub) {
		hubMethods[name] = true
	}
	for _, method := range []string{
		appwire.MethodThreadList,
		appwire.MethodThreadRead,
		appwire.MethodThreadTurnsList,
		appwire.MethodModelList,
	} {
		if !hubMethods[method] {
			t.Errorf("wire method %q is not in CatalogMethodNames(ScopeHub)", method)
		}
	}
}

// runMain builds one registry entry per validated [[hosts]] entry and hands the
// same slice to the web config as RemoteHosts (one source per host), so this
// mapping is the only place a configured field can be lost before either
// consumer sees it. This asserts every field on purpose, the way config_test.go
// pins the validation round-trip: a field added to HostConfig or hostreg.Host
// but not to the mapping would otherwise reach sshconn zeroed — a non-default
// ConfigPath would make the bridge attach with the wrong hub.toml, and a
// non-default Addr would make the restart/health probes address the default
// listener instead of the configured one.
func TestHostRegistryEntriesCarryEveryHostField(t *testing.T) {
	want := hostreg.Host{
		Name:       "alpha",
		SSH:        "alpha.example",
		User:       "deploy",
		EvenerPath: "/opt/evener/bin/evener",
		ConfigPath: "/etc/evener/alpha-hub.toml",
		Addr:       "127.0.0.1:9280",
		Roots:      []string{"/srv/one", "/srv/two"},
	}
	cfg := Config{Hosts: []HostConfig{{
		Name:       want.Name,
		SSH:        want.SSH,
		User:       want.User,
		EvenerPath: want.EvenerPath,
		ConfigPath: want.ConfigPath,
		Addr:       want.Addr,
		Roots:      want.Roots,
	}}}

	entries := hostRegistryEntries(loadedConfig{Config: cfg})
	if len(entries) != 1 || !reflect.DeepEqual(entries[0], want) {
		t.Fatalf("hostRegistryEntries() = %+v, want [%+v]", entries, want)
	}

	// The registry main.go hands to sshconn.New must store the same values.
	registry, err := hostreg.New(hostRegistryEntries(loadedConfig{Config: cfg}))
	if err != nil {
		t.Fatalf("hostreg.New(hostRegistryEntries(loadedConfig{Config: cfg})): %v", err)
	}
	registered, ok := registry.Get("alpha")
	if !ok {
		t.Fatal("alpha missing from the registry built from the config")
	}
	// The differences from the configured literal are exactly the fields the
	// registry owns: Add stamps the insert generation, and (registry spec 08 §1)
	// mints the incarnation id and the first presence epoch beside it, so a
	// byte-identical re-add of the name is a different identity. Everything else
	// must round-trip unchanged, and the minted pair itself must have the
	// shape the spec pins.
	if len(registered.IncarnationID) != 36 {
		t.Fatalf("registry.Get(alpha).IncarnationID = %q, want a minted 36-byte incarnation id", registered.IncarnationID)
	}
	if registered.PresenceEpoch != 1 {
		t.Fatalf("registry.Get(alpha).PresenceEpoch = %d, want the first presence value 1", registered.PresenceEpoch)
	}
	want.Generation = 1
	want.IncarnationID = registered.IncarnationID
	want.PresenceEpoch = registered.PresenceEpoch
	if !reflect.DeepEqual(registered, want) {
		t.Fatalf("registry.Get(%q) = %+v, want %+v", "alpha", registered, want)
	}
}
