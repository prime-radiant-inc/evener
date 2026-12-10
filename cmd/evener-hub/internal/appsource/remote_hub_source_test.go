package appsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
	"primeradiant.com/evener/internal/appitempaging"
)

type remoteCall struct {
	method string
	params json.RawMessage
}

type scriptedReply struct {
	result    any
	wireErr   *appwire.WireError
	closeConn bool
}

// wireCalls drops the initialize handshake so a test can count request methods.
func wireCalls(calls []remoteCall) []remoteCall {
	out := make([]remoteCall, 0, len(calls))
	for _, call := range calls {
		if call.method != appwire.MethodInitialize {
			out = append(out, call)
		}
	}
	return out
}

// newScriptedClient builds an initialized AppWire client backed by an in-memory
// StreamTransport whose server side answers canned responses and records every
// request. No SSH, no network, no host. It is the shared body behind
// newScriptedRemote and the probe tests that need to swap clients.
func newScriptedClient(t *testing.T, handle func(method string, params json.RawMessage) scriptedReply) (*appwire.Client, func() []remoteCall) {
	t.Helper()
	return newScriptedClientForFeatures(t, appwire.FeatureSet{}, handle)
}

func newScriptedClientForFeatures(t *testing.T, features appwire.FeatureSet, handle func(method string, params json.RawMessage) scriptedReply) (*appwire.Client, func() []remoteCall) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	server := appwire.NewStreamTransport(serverConn)

	var mu sync.Mutex
	var calls []remoteCall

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
			calls = append(calls, remoteCall{method: msg.Request.Method, params: msg.Request.Params})
			mu.Unlock()
			if msg.Request.Method == appwire.MethodInitialize {
				data, _ := json.Marshal(appwire.InitializeResponse{
					ProtocolVersion: appwire.ProtocolVersion,
					SourceID:        "local",
					Features:        features,
				})
				if err := server.Send(ctx, appwire.ResponseMessage(msg.Request.ID, json.RawMessage(data))); err != nil {
					return
				}
				continue
			}
			reply := handle(msg.Request.Method, msg.Request.Params)
			if reply.closeConn {
				_ = server.Close()
				return
			}
			if reply.wireErr != nil {
				if err := server.Send(ctx, appwire.ErrorMessage(msg.Request.ID, *reply.wireErr)); err != nil {
					return
				}
				continue
			}
			data, err := json.Marshal(reply.result)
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
		_ = server.Close()
		<-done
	})

	return client, func() []remoteCall {
		mu.Lock()
		defer mu.Unlock()
		out := make([]remoteCall, len(calls))
		copy(out, calls)
		return out
	}
}

// newScriptedRemote wires a RemoteHubSource to an in-memory StreamTransport
// whose server side answers canned responses. No SSH, no network, no host.
func newScriptedRemote(t *testing.T, id string, handle func(method string, params json.RawMessage) scriptedReply) (*RemoteHubSource, func() []remoteCall) {
	t.Helper()
	return newScriptedRemoteWithFeatures(t, id, appwire.FeatureSet{}, handle)
}

func newScriptedRemoteWithFeatures(t *testing.T, id string, features appwire.FeatureSet, handle func(method string, params json.RawMessage) scriptedReply) (*RemoteHubSource, func() []remoteCall) {
	t.Helper()
	client, calls := newScriptedClientForFeatures(t, features, handle)
	source := NewRemoteHubSource(id, nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	return source, calls
}

// lastMethodCall returns the params of the most recent call of method, failing
// the test when none was recorded.
func lastMethodCall(t *testing.T, calls []remoteCall, method string) json.RawMessage {
	t.Helper()
	for _, call := range slices.Backward(calls) {
		if call.method == method {
			return call.params
		}
	}
	t.Fatalf("no %s call recorded; calls = %+v", method, calls)
	return nil
}

func TestRemoteHubSourceListThreads(t *testing.T) {
	quiet := int64(2500)
	source, calls := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadList {
			t.Errorf("method = %q, want %q", method, appwire.MethodThreadList)
		}
		return scriptedReply{result: appwire.ThreadListResponse{Data: []appwire.Thread{{
			ID:     "t1",
			Source: "local",
			Evener: appwire.EvenerThread{
				Ref:                 "local:t1",
				InstanceID:          "inst-1",
				ActiveTurnID:        "remote-local-turn",
				ActiveTurnStartedAt: 1_790_000_000_123,
				QuietForMS:          &quiet,
				ProbeState:          "fresh",
				Crashed:             true,
			},
		}}}}
	})

	resp, err := source.ListThreads(context.Background(), appwire.ThreadListParams{SourceIDs: []string{"host"}})
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}

	var remote appwire.ThreadListParams
	if err := json.Unmarshal(lastMethodCall(t, calls(), appwire.MethodThreadList), &remote); err != nil {
		t.Fatalf("decode remote params: %v", err)
	}
	if len(remote.SourceIDs) != 1 || remote.SourceIDs[0] != "local" {
		t.Fatalf("remote SourceIDs = %v, want [local]", remote.SourceIDs)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("Data = %+v, want one thread", resp.Data)
	}
	if resp.Data[0].Source != "host" || resp.Data[0].Evener.Ref != "host:t1" {
		t.Fatalf("translated thread = %+v, want source host and ref host:t1", resp.Data[0])
	}
	if resp.Data[0].Evener.InstanceID != "inst-1" {
		t.Fatalf("InstanceID = %q, want inst-1", resp.Data[0].Evener.InstanceID)
	}
	fleet := resp.Data[0].Evener
	if fleet.ActiveTurnID != "" || fleet.ActiveTurnStartedAt != 0 || fleet.QuietForMS != nil || fleet.ProbeState != "" || fleet.Crashed {
		t.Fatalf("remote row kept local-only fleet facts: %+v", fleet)
	}
}

func TestRemoteHubNonDiscoveryThreadsPreserveRunningTurnFacts(t *testing.T) {
	source := NewRemoteHubSource("host", nil, nil)
	raw := json.RawMessage(`{"source":"local","evener":{"ref":"local:t1","activeTurnId":"turn","activeTurnStartedAt":1790000000123,"quietForMs":2500,"probeState":"fresh","crashed":true,"newerField":"kept"}}`)

	response := appwire.ThreadReadResponse{Thread: appwire.Thread{
		Source: "local",
		Evener: appwire.EvenerThread{
			Ref:                 "local:t1",
			ActiveTurnID:        "turn",
			ActiveTurnStartedAt: 1_790_000_000_123,
		},
	}}
	if err := source.translateOutWithForwarded(&response, appwire.ThreadCapabilities{}); err != nil {
		t.Fatal(err)
	}
	if response.Thread.Evener.ActiveTurnID != "turn" || response.Thread.Evener.ActiveTurnStartedAt != 1_790_000_000_123 {
		t.Fatalf("remote thread/read dropped running turn facts: %+v", response.Thread.Evener)
	}

	translated, err := source.translateThreadRaw(raw, appwire.ThreadCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	var thread struct {
		Evener map[string]json.RawMessage `json:"evener"`
	}
	if err := json.Unmarshal(translated, &thread); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"activeTurnId", "activeTurnStartedAt"} {
		if _, ok := thread.Evener[field]; !ok {
			t.Fatalf("raw remote thread dropped existing field %s: %s", field, translated)
		}
	}
	for _, field := range []string{"quietForMs", "probeState", "crashed"} {
		if _, ok := thread.Evener[field]; ok {
			t.Fatalf("raw remote row kept local-only field %s: %s", field, translated)
		}
	}
	if _, ok := thread.Evener["newerField"]; !ok {
		t.Fatalf("raw remote row dropped unknown field: %s", translated)
	}
}

// A controller request that names only other sources must not widen into an
// unfiltered remote list: remapRemoteSourceIDs drops every entry, so the
// request would otherwise be forwarded with no filter at all.
func TestRemoteHubSourceListThreadsForeignFilterReturnsEmptyWithoutCall(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(string, json.RawMessage) scriptedReply {
		return scriptedReply{result: appwire.ThreadListResponse{Data: []appwire.Thread{{
			ID:     "t1",
			Source: "local",
			Evener: appwire.EvenerThread{Ref: "local:t1"},
		}}}}
	})
	resp, err := source.ListThreads(context.Background(), appwire.ThreadListParams{SourceIDs: []string{"other"}})
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	if len(resp.Data) != 0 {
		t.Fatalf("Data = %+v, want an empty page", resp.Data)
	}
	for _, call := range calls() {
		if call.method == appwire.MethodThreadList {
			t.Fatalf("foreign-only filter was forwarded: %+v", calls())
		}
	}
}

// An unfiltered controller list is scoped to the remote hub's own "local"
// namespace. Forwarding no SourceIDs makes a nested remote hub return its own
// remote refs, which translateOut refuses and which abort the whole response.
func TestRemoteHubSourceListThreadsUnfilteredScopesRemoteToLocal(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(string, json.RawMessage) scriptedReply {
		return scriptedReply{result: appwire.ThreadListResponse{}}
	})
	if _, err := source.ListThreads(context.Background(), appwire.ThreadListParams{}); err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	var remote appwire.ThreadListParams
	if err := json.Unmarshal(lastMethodCall(t, calls(), appwire.MethodThreadList), &remote); err != nil {
		t.Fatalf("decode remote params: %v", err)
	}
	if !slices.Equal(remote.SourceIDs, []string{remoteHubNamespace}) {
		t.Fatalf("remote SourceIDs = %v, want [%s]", remote.SourceIDs, remoteHubNamespace)
	}
}

func TestRemoteHubTransportTextRequiresTokenBoundary(t *testing.T) {
	if remoteHubTransportText("internal error: eoffice closed unexpectedly") {
		t.Fatal("bare eof substring was reclassified as a transport failure")
	}
	for _, text := range []string{"unexpected eof", "read: eof", "eof", "websocket: unexpected eof"} {
		if !remoteHubTransportText(text) {
			t.Fatalf("%q was not classified as a transport failure", text)
		}
	}
}

// mapCallError mirrors localDaemonCallError: a request deadline is the
// caller's own context expiring, not host unavailability. The attach/dial step
// keeps the localDaemonDialError mapping.
func TestRemoteHubSourceCallErrorKeepsRequestDeadlineRaw(t *testing.T) {
	source := NewRemoteHubSource("host", nil, nil)
	if err := source.mapCallError(context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mapCallError(deadline) = %v, want context.DeadlineExceeded", err)
	}
	if err := source.mapCallError(context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("mapCallError(canceled) = %v, want context.Canceled", err)
	}
	connect := source.mapConnectError(context.DeadlineExceeded)
	requireWireError(t, connect, appwire.CodeUnavailable)
}

func TestRemoteHubSourceReadThread(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadRead {
			t.Errorf("method = %q, want %q", method, appwire.MethodThreadRead)
		}
		return scriptedReply{result: appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID:     "t2",
			Source: "local",
			Evener: appwire.EvenerThread{Ref: "local:t2", ParentRef: "local:owner", InstanceID: "inst-2"},
		}}}
	})

	resp, err := source.ReadThread(context.Background(), appwire.ThreadReadParams{Ref: "host:t2", IncludeTurns: true})
	if err != nil {
		t.Fatalf("ReadThread: %v", err)
	}

	var remote appwire.ThreadReadParams
	if err := json.Unmarshal(lastMethodCall(t, calls(), appwire.MethodThreadRead), &remote); err != nil {
		t.Fatalf("decode remote params: %v", err)
	}
	if remote.Ref != "local:t2" {
		t.Fatalf("remote Ref = %q, want local:t2", remote.Ref)
	}
	// The caller addressed the thread by ref alone, so the forwarded ThreadID
	// stays empty: the remote resolves the ref itself, which is stable-aware,
	// while a bare threadId it cannot resolve is rejected outright.
	if remote.ThreadID != "" {
		t.Fatalf("remote ThreadID = %q, want empty (the caller sent no thread id)", remote.ThreadID)
	}
	if !remote.IncludeTurns {
		t.Fatal("IncludeTurns was not forwarded")
	}
	if resp.Thread.Source != "host" || resp.Thread.Evener.Ref != "host:t2" {
		t.Fatalf("translated thread = %+v, want source host and ref host:t2", resp.Thread)
	}
	if resp.Thread.Evener.ParentRef != "host:owner" {
		t.Fatalf("ParentRef = %q, want host:owner", resp.Thread.Evener.ParentRef)
	}
	if resp.Thread.Evener.InstanceID != "inst-2" {
		t.Fatalf("InstanceID = %q, want inst-2", resp.Thread.Evener.InstanceID)
	}
}

func TestRemoteHubSourceReadThreadBareThreadIDOmitsRef(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadRead {
			t.Errorf("method = %q, want %q", method, appwire.MethodThreadRead)
		}
		return scriptedReply{result: appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID:        "orig-session",
			SessionID: "orig-session",
			Source:    "local",
			Evener:    appwire.EvenerThread{Ref: "local:orig-session"},
		}}}
	})

	resp, err := source.ReadThread(context.Background(), appwire.ThreadReadParams{
		ThreadID:     "orig-session",
		IncludeTurns: true,
	})
	if err != nil {
		t.Fatalf("ReadThread(bare ThreadID): %v", err)
	}

	var remote appwire.ThreadReadParams
	if err := json.Unmarshal(lastMethodCall(t, calls(), appwire.MethodThreadRead), &remote); err != nil {
		t.Fatalf("decode remote params: %v", err)
	}
	if remote.Ref != "" {
		t.Fatalf("remote Ref = %q, want empty when caller omitted Ref for bare ThreadID lookup", remote.Ref)
	}
	if remote.ThreadID != "orig-session" {
		t.Fatalf("remote ThreadID = %q, want orig-session", remote.ThreadID)
	}
	if resp.Thread.Evener.Ref != "host:orig-session" {
		t.Fatalf("translated Ref = %q, want host:orig-session", resp.Thread.Evener.Ref)
	}
}

// A controller read's subscribe intent must not reach the remote hub as a read:
// forwarding it would register a remote subscription nothing on this side owns
// or can retire. The controller relay is what owns a remote subscription, and it
// attaches through SubscribeThread instead, so this source must report the hub's
// defaults for RelayOnThreadRead and SupportsThreadRelay — 05a overrode both to
// false only because SubscribeThread was staged, and 05b implements it.
func TestRemoteHubSourceReadThreadStripsSubscription(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(string, json.RawMessage) scriptedReply {
		return scriptedReply{result: appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID:     "t1",
			Source: "local",
			Evener: appwire.EvenerThread{Ref: "local:t1"},
		}}}
	})
	if _, err := source.ReadThread(context.Background(), appwire.ThreadReadParams{
		Ref:                 "host:t1",
		Subscribe:           true,
		ReplaceSubscription: true,
	}); err != nil {
		t.Fatalf("ReadThread: %v", err)
	}
	var remote appwire.ThreadReadParams
	if err := json.Unmarshal(lastMethodCall(t, calls(), appwire.MethodThreadRead), &remote); err != nil {
		t.Fatalf("decode remote params: %v", err)
	}
	if remote.Subscribe || remote.ReplaceSubscription {
		t.Fatalf("forwarded subscription intent = %+v, want both cleared: the relay's SubscribeThread owns the remote subscription", remote)
	}
	// The hub reads both answers through its own optional interfaces
	// (cmd/evener-hub/app_rpc.go), where a source that does not implement one gets
	// the default true. 05a's overrides reported false and that is exactly what
	// kept the relay unreachable, so either shape must now report a relay.
	if policy, ok := any(source).(interface{ RelayOnThreadRead() bool }); ok && !policy.RelayOnThreadRead() {
		t.Fatal("RelayOnThreadRead = false; a plain remote read would never start the relay 05b implemented")
	}
	if capable, ok := any(source).(interface{ SupportsThreadRelay() bool }); ok && !capable.SupportsThreadRelay() {
		t.Fatal("SupportsThreadRelay = false; a subscribed remote read would never reach SubscribeThread")
	}
}

func TestRemoteHubSourceListTurns(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadTurnsList {
			t.Errorf("method = %q, want %q", method, appwire.MethodThreadTurnsList)
		}
		return scriptedReply{result: appwire.ThreadTurnsListResponse{NextCursor: "next"}}
	})

	resp, err := source.ListTurns(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t2", Cursor: "cur"})
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}

	var remote appwire.ThreadTurnsListParams
	if err := json.Unmarshal(lastMethodCall(t, calls(), appwire.MethodThreadTurnsList), &remote); err != nil {
		t.Fatalf("decode remote params: %v", err)
	}
	if remote.Ref != "local:t2" {
		t.Fatalf("remote Ref = %q, want local:t2", remote.Ref)
	}
	if remote.Cursor != "cur" {
		t.Fatalf("remote Cursor = %q, want cur", remote.Cursor)
	}
	if resp.NextCursor != "next" {
		t.Fatalf("NextCursor = %q, want next", resp.NextCursor)
	}
}

// A peer's window cursors bind the ref the window request named — the ref it
// was forwarded, which for a cleared thread is the workspace ref the client
// keeps. The controller translates them to and from its own ref for that same
// thread, so a continuation survives the hop even though the peer serves the
// replacement's journal.
func TestRemoteHubSourceListTurnsTranslatesReplacementCursors(t *testing.T) {
	const preClearThreadID = "02wMz5Txv1C3Hut0M8GCeB"
	const replacementThreadID = "02wMz5Txv1C3Hut0M8GCeC"
	controllerRef := appwire.Ref{SourceID: "host", ThreadID: preClearThreadID}.String()
	peerRef := appwire.Ref{SourceID: "local", ThreadID: preClearThreadID}.String()
	window := &appwire.ThreadTurnWindow{Latest: 5}
	source, _ := newScriptedRemote(t, "host", func(_ string, raw json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(raw, &remote); err != nil {
			t.Fatalf("decode remote params: %v", err)
		}
		if remote.Cursor != "" {
			if _, _, _, err := appitempaging.DecodeWindowCursorForRef(remote.Cursor, peerRef); err != nil {
				t.Errorf("forwarded cursor = %q, want the forwarded workspace ref %q: %v", remote.Cursor, peerRef, err)
			}
		}
		return scriptedReply{result: appwire.ThreadTurnsListResponse{Window: &appwire.ThreadWindowResult{
			ContinuationCursor: replacementWindowCursor(t, peerRef),
		}}}
	})

	first, err := source.ListTurns(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:" + preClearThreadID, ThreadID: replacementThreadID, TurnWindow: window,
	})
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if first.Window == nil || first.Window.ContinuationCursor == "" {
		t.Fatalf("first page window = %+v, want a continuation", first.Window)
	}
	if _, _, _, err := appitempaging.DecodeWindowCursorForRef(first.Window.ContinuationCursor, controllerRef); err != nil {
		t.Fatalf("controller cursor = %q, want the controller's own ref %q: %v", first.Window.ContinuationCursor, controllerRef, err)
	}
	if _, err := source.ListTurns(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:" + preClearThreadID, ThreadID: replacementThreadID, TurnWindow: window,
		Cursor: first.Window.ContinuationCursor,
	}); err != nil {
		t.Fatalf("ListTurns continuation: %v", err)
	}
}

func replacementWindowCursor(t *testing.T, threadRef string) string {
	t.Helper()
	cursor, err := appitempaging.EncodeWindowCursor(
		appitempaging.CursorIdentity{ThreadRef: threadRef, Incarnation: "peer-incarnation", ProjectionVersion: appitempaging.TranscriptItemProjectionVersion},
		appitempaging.WindowCursorDirectionBackward,
		appitempaging.WindowCursor{
			AnchorTurnID: "turn_2", Position: appwire.ThreadItemPosition{Entry: 2}, ItemVersion: 1,
			ResumeWindow: &appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{TurnID: "turn_2", Limit: 18}},
		},
	)
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	return cursor
}

func TestRemoteHubSourceListModels(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodModelList {
			t.Errorf("method = %q, want %q", method, appwire.MethodModelList)
		}
		return scriptedReply{result: appwire.ModelListResponse{Data: []appwire.ModelDescriptor{{Provider: "p", Model: "m"}}}}
	})

	resp, err := source.ListModels(context.Background(), appwire.ModelListParams{})
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	lastMethodCall(t, calls(), appwire.MethodModelList)
	if len(resp.Data) != 1 || resp.Data[0].Model != "m" {
		t.Fatalf("Data = %+v, want one model m", resp.Data)
	}
}

func TestRemoteHubSourceForeignRefRefusedWithoutCall(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: appwire.ThreadReadResponse{}}
	})
	_, err := source.ReadThread(context.Background(), appwire.ThreadReadParams{Ref: "other:t1"})
	if err == nil {
		t.Fatal("ReadThread accepted a foreign ref")
	}
	for _, call := range calls() {
		if call.method == appwire.MethodThreadRead {
			t.Fatalf("foreign ref was forwarded: %+v", calls())
		}
	}
}

func TestRemoteHubSourceNestedNonLocalRefRefused(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID:     "t3",
			Source: "local",
			Evener: appwire.EvenerThread{Ref: "other:t3"},
		}}}
	})
	_, err := source.ReadThread(context.Background(), appwire.ThreadReadParams{Ref: "host:t3"})
	if err == nil {
		t.Fatal("ReadThread accepted a nested non-local ref")
	}
	requireWireError(t, err, appwire.CodeInternalError)
}

func TestRemoteHubSourceEOFBecomesSessionUnavailable(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		return scriptedReply{closeConn: true}
	})
	_, err := source.ReadThread(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"})
	if err == nil {
		t.Fatal("ReadThread succeeded after the remote closed the pipe")
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %T %v, want appwire.WireError", err, err)
	}
	if wire.Code != appwire.CodeUnavailable {
		t.Fatalf("code = %d, want %d", wire.Code, appwire.CodeUnavailable)
	}
	if info := wireErrorInfo(wire); info != string(appwire.ErrorSessionUnavailable) {
		t.Fatalf("evenerErrorInfo = %q, want %q", info, appwire.ErrorSessionUnavailable)
	}
}

func TestRemoteHubSourcePreservesSemanticWireError(t *testing.T) {
	semantic := appwire.InvalidParams("boom")
	source, _ := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		return scriptedReply{wireErr: &semantic}
	})
	_, err := source.ListThreads(context.Background(), appwire.ThreadListParams{})
	if err == nil {
		t.Fatal("ListThreads succeeded despite a semantic error")
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %T %v, want appwire.WireError", err, err)
	}
	if wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("code = %d, want %d (semantic error remapped)", wire.Code, appwire.CodeInvalidParams)
	}
	if !strings.Contains(wire.Message, "boom") {
		t.Fatalf("message = %q, want it to preserve %q", wire.Message, "boom")
	}
}

// A component-04 attach failure to start the SSH bridge is host unavailability,
// not a generic internal error: the AppWire layer must see SessionUnavailable so
// the fleet view and the auto-resume gate can attribute and recover it. The
// terminal sshconn classes (authentication, protocol) stay raw so a host that
// can never attach is not retried forever.
func TestRemoteHubSourceMapsSSHAttachFailureToSessionUnavailable(t *testing.T) {
	start := fmt.Errorf("%w: host %q: %w: %s", sshconn.ErrSSHStart, "host", errors.New("exit status 255"), "ssh: connect to host host port 22: Connection refused")
	source := NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) {
		return nil, start
	})
	_, err := source.ListThreads(context.Background(), appwire.ThreadListParams{})
	if err == nil {
		t.Fatal("ListThreads succeeded despite an SSH start failure")
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable || wireErrorInfo(wire) != string(appwire.ErrorSessionUnavailable) {
		t.Fatalf("ssh start failure = %T %v, want SessionUnavailable", err, err)
	}

	for _, terminal := range []struct {
		name string
		err  error
	}{
		{"authentication", fmt.Errorf("%w: host %q: %s", sshconn.ErrSSHAuth, "host", "Permission denied (publickey)")},
		{"protocol", fmt.Errorf("%w: host %q", sshconn.ErrProtocolIncompatible, "host")},
	} {
		t.Run(terminal.name, func(t *testing.T) {
			source := NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) {
				return nil, terminal.err
			})
			_, err := source.ListThreads(context.Background(), appwire.ThreadListParams{})
			if err == nil {
				t.Fatal("ListThreads succeeded despite a terminal attach failure")
			}
			if _, mapped := errors.AsType[appwire.WireError](err); mapped {
				t.Fatalf("%s failure = %v, want the raw terminal error", terminal.name, err)
			}
		})
	}
}

// A failed hub restart is transient, not terminal: sshconn keeps retrying on the
// next Ensure (ErrRestart is not in isTerminal). The attach step surfaces it
// wrapped, so it must map like any other unreachable host and become
// SessionUnavailable, or the recovery/auto-resume gate never sees the host go
// down. Terminal configuration and authentication classes stay raw.
func TestRemoteHubSourceMapsRestartFailureToSessionUnavailable(t *testing.T) {
	restart := fmt.Errorf("%w: host %q relaunch: %w: %s", sshconn.ErrRestart, "host", errors.New("exit status 1"), "hub did not come up")
	source := NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) {
		return nil, restart
	})
	_, err := source.ListThreads(context.Background(), appwire.ThreadListParams{})
	if err == nil {
		t.Fatal("ListThreads succeeded despite a restart failure")
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable || wireErrorInfo(wire) != string(appwire.ErrorSessionUnavailable) {
		t.Fatalf("restart failure = %T %v, want SessionUnavailable", err, err)
	}
}

// wireErrorInfo extracts evenerErrorInfo whether the error was synthesized
// locally (appwire.ErrorData) or decoded from the wire (map[string]any).
func wireErrorInfo(wire appwire.WireError) string {
	switch data := wire.Data.(type) {
	case appwire.ErrorData:
		return string(data.EvenerErrorInfo)
	case map[string]any:
		info, _ := data["evenerErrorInfo"].(string)
		return info
	default:
		return ""
	}
}

// TestRemoteHubSourceReadThreadTranslatesNestedDiagnostics pins the read-path
// half of nested session-ref translation: a thread's Evener.Diagnostics carries
// the transcript handles of the child sessions (and jobs) a remote hub hosts, so
// they must move into the controller namespace with the rest of the thread.
// Opaque handles are left alone.
func TestRemoteHubSourceReadThreadTranslatesNestedDiagnostics(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadRead {
			t.Errorf("method = %q, want %q", method, appwire.MethodThreadRead)
		}
		return scriptedReply{result: appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID:     "t4",
			Source: "local",
			Evener: appwire.EvenerThread{
				Ref: "local:t4",
				Diagnostics: &appwire.EvenerDiagnostics{
					Jobs: []appwire.EvenerJobInfo{
						{JobID: "j1", TranscriptRef: "local:child"},
						{JobID: "j2", TranscriptRef: "job:job_abc"},
					},
					Delegates: []appwire.EvenerDelegateInfo{
						{DelegateID: "d1", TranscriptRef: "local:child"},
					},
				},
			},
		}}}
	})

	resp, err := source.ReadThread(context.Background(), appwire.ThreadReadParams{Ref: "host:t4"})
	if err != nil {
		t.Fatalf("ReadThread: %v", err)
	}
	diagnostics := resp.Thread.Evener.Diagnostics
	if diagnostics == nil {
		t.Fatal("diagnostics were dropped")
	}
	if got := diagnostics.Jobs[0].TranscriptRef; got != "host:child" {
		t.Fatalf("job transcriptRef = %q, want host:child", got)
	}
	if got := diagnostics.Jobs[1].TranscriptRef; got != "job:job_abc" {
		t.Fatalf("opaque job transcriptRef = %q, want job:job_abc untouched", got)
	}
	if got := diagnostics.Delegates[0].TranscriptRef; got != "host:child" {
		t.Fatalf("delegate transcriptRef = %q, want host:child", got)
	}
}

// TestRemoteHubSourceReadThreadTranslatesDelegateResultRefs pins the third
// place a remote hub's child-session handle travels: the delegate launch tool
// result. Agent code stamps it with encodeRef("", childID), so it is a
// "local:<child>" ref in the remote hub's namespace exactly like the delegate's
// diagnostic TranscriptRef. The web transcript reads that handle straight from
// the item JSON to watch the child and to match it against the translated
// delegate projection; left untranslated, the child is read from the
// controller's own local source and the delegate card falls back to "Status
// unavailable". An opaque handle stays byte-for-byte, and a payload that is not
// a delegate result is not rewritten at all.
func TestRemoteHubSourceReadThreadTranslatesDelegateResultRefs(t *testing.T) {
	delegateOutput := `{"delegate_id":"dlg_1","child_session_id":"child","status":"running","transcript_ref":"local:child"}`
	source, _ := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadRead {
			t.Errorf("method = %q, want %q", method, appwire.MethodThreadRead)
		}
		return scriptedReply{result: appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID:     "t6",
			Source: "local",
			Evener: appwire.EvenerThread{Ref: "local:t6"},
			Turns: []appwire.Turn{{ID: "turn_1", Status: "completed", Items: []appwire.ThreadItem{
				{ID: "delegate_item", TurnID: "turn_1", Type: "commandExecution", ToolName: "delegate", Output: delegateOutput},
				{ID: "shell_item", TurnID: "turn_1", Type: "commandExecution", ToolName: "shell", Output: delegateOutput},
				{ID: "job_item", TurnID: "turn_1", Type: "commandExecution", ToolName: "delegate", Output: `{"delegate_id":"dlg_2","status":"running","transcript_ref":"job:job_1"}`},
				{ID: "not_json", TurnID: "turn_1", Type: "commandExecution", ToolName: "delegate", Output: `not json`},
			}}},
		}}}
	})

	resp, err := source.ReadThread(context.Background(), appwire.ThreadReadParams{Ref: "host:t6"})
	if err != nil {
		t.Fatalf("ReadThread: %v", err)
	}
	items := resp.Thread.Turns[0].Items
	if got := delegateResultRef(t, items[0].Output); got != "host:child" {
		t.Fatalf("delegate result transcript_ref = %q, want host:child", got)
	}
	if got := delegateResultRef(t, items[1].Output); got != "local:child" {
		t.Fatalf("non-delegate tool output transcript_ref = %q, want it untouched", got)
	}
	if got := delegateResultRef(t, items[2].Output); got != "job:job_1" {
		t.Fatalf("opaque job transcript_ref = %q, want job:job_1", got)
	}
	if got := items[3].Output; got != "not json" {
		t.Fatalf("non-JSON delegate output = %q, want it byte-for-byte", got)
	}
}

func delegateResultRef(t *testing.T, output string) string {
	t.Helper()
	var parsed struct {
		TranscriptRef string `json:"transcript_ref"` //nolint:tagliatelle // the wire field is snake_case
	}
	if err := json.Unmarshal([]byte(output), &parsed); err != nil {
		t.Fatalf("decode delegate result %q: %v", output, err)
	}
	return parsed.TranscriptRef
}

// TestRemoteHubSourceReadThreadTranslatesPendingEscalationRefs pins the
// escalation-card half of the read path: a thread snapshot's
// Evener.PendingEscalations entries carry the ref a client routes the card by
// (SandboxEscalationRequested.Ref), so it must move into the controller
// namespace with the rest of the thread. Opaque handles are left alone.
func TestRemoteHubSourceReadThreadTranslatesPendingEscalationRefs(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadRead {
			t.Errorf("method = %q, want %q", method, appwire.MethodThreadRead)
		}
		return scriptedReply{result: appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID:     "t5",
			Source: "local",
			Evener: appwire.EvenerThread{
				Ref: "local:t5",
				PendingEscalations: []appwire.SandboxEscalationRequested{
					{ThreadID: "child", Ref: "local:child", EscalationID: "e1", DeniedPath: "/tmp/denied"},
					{ThreadID: "t5", Ref: "job:job_abc", EscalationID: "e2"},
				},
			},
		}}}
	})

	resp, err := source.ReadThread(context.Background(), appwire.ThreadReadParams{Ref: "host:t5"})
	if err != nil {
		t.Fatalf("ReadThread: %v", err)
	}
	escalations := resp.Thread.Evener.PendingEscalations
	if len(escalations) != 2 {
		t.Fatalf("pendingEscalations = %+v, want two entries", escalations)
	}
	if got := escalations[0].Ref; got != "host:child" {
		t.Fatalf("escalation ref = %q, want host:child", got)
	}
	if got := escalations[0].ThreadID; got != "child" {
		t.Fatalf("escalation threadId = %q, want child (never rewritten)", got)
	}
	if got := escalations[0].DeniedPath; got != "/tmp/denied" {
		t.Fatalf("escalation deniedPath = %q, want the payload preserved", got)
	}
	if got := escalations[1].Ref; got != "job:job_abc" {
		t.Fatalf("opaque escalation ref = %q, want job:job_abc untouched", got)
	}
}

func TestRemoteHubSourceListTurnsBareThreadIDOmitsRef(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadTurnsList {
			t.Errorf("method = %q, want %q", method, appwire.MethodThreadTurnsList)
		}
		return scriptedReply{result: appwire.ThreadTurnsListResponse{NextCursor: "cur-2"}}
	})

	resp, err := source.ListTurns(context.Background(), appwire.ThreadTurnsListParams{
		ThreadID: "pre-clear-sess",
		Cursor:   "cur-1",
	})
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}

	var remote appwire.ThreadTurnsListParams
	if err := json.Unmarshal(lastMethodCall(t, calls(), appwire.MethodThreadTurnsList), &remote); err != nil {
		t.Fatalf("decode remote params: %v", err)
	}
	if remote.Ref != "" {
		t.Fatalf("remote Ref = %q, want empty for bare ThreadID lookup", remote.Ref)
	}
	if remote.ThreadID != "pre-clear-sess" {
		t.Fatalf("remote ThreadID = %q, want pre-clear-sess", remote.ThreadID)
	}
	if resp.NextCursor != "cur-2" {
		t.Fatalf("NextCursor = %q, want cur-2", resp.NextCursor)
	}
}
