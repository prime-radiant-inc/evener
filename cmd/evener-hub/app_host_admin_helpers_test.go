package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hosts"
)

// hostAdminCall is one request the scripted remote hub received.
type hostAdminCall struct {
	method string
	params json.RawMessage
}

// hostAdminReply is the scripted remote hub's canned answer for one request.
type hostAdminReply struct {
	result  any
	wireErr *appwire.WireError
	// closeConn closes the connection instead of answering, simulating a
	// response lost after the remote may or may not have applied the request.
	closeConn bool
}

// recordingBroadcaster captures the controller's browser fan-out instead of
// standing up real connections.
type recordingBroadcaster struct {
	mu   sync.Mutex
	sent []recordedBroadcast
	ch   chan recordedBroadcast
}

type recordedBroadcast struct {
	method string
	params any
}

func newRecordingBroadcaster() *recordingBroadcaster {
	return &recordingBroadcaster{ch: make(chan recordedBroadcast, 16)}
}

func (r *recordingBroadcaster) BroadcastAll(method string, params any) {
	record := recordedBroadcast{method: method, params: params}
	r.mu.Lock()
	r.sent = append(r.sent, record)
	r.mu.Unlock()
	r.ch <- record
}

func (r *recordingBroadcaster) broadcasts() []recordedBroadcast {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedBroadcast, len(r.sent))
	copy(out, r.sent)
	return out
}

// assertBroadcastMethods fails t unless b recorded at least one broadcast
// for each of methods.
func assertBroadcastMethods(t *testing.T, b *recordingBroadcaster, methods ...string) {
	t.Helper()
	got := b.broadcasts()
	found := make(map[string]bool, len(got))
	for _, r := range got {
		found[r.method] = true
	}
	for _, method := range methods {
		if !found[method] {
			t.Fatalf("broadcasts = %+v, want %v", got, methods)
		}
	}
}

// assertOneBroadcast fails t unless b recorded exactly one broadcast, for
// method.
func assertOneBroadcast(t *testing.T, b *recordingBroadcaster, method string) {
	t.Helper()
	got := b.broadcasts()
	if len(got) != 1 || got[0].method != method {
		t.Fatalf("broadcasts = %+v, want exactly one %s", got, method)
	}
}

// newScriptedAdminClient is a scriptedAdminRemote that answers one request
// at a time, in order.
func newScriptedAdminClient(
	t *testing.T,
	handle func(method string, params json.RawMessage) hostAdminReply,
) (*appwire.Client, func() []hostAdminCall, func(method string, params any)) {
	t.Helper()
	return scriptedAdminRemote(t, handle, false)
}

// scriptedAdminRemote builds an initialized AppWire client backed by an
// in-memory stream pair whose peer answers canned responses, records every
// request, and can push notifications on demand. No SSH, no network, no host —
// the component-05 test harness's shape, local to this package. With
// concurrent set it answers each request through handle on a goroutine of its
// own, so a request held in handle never hides a later one and the recorded
// calls are what the client sent, in the order it sent them; otherwise it
// answers one request at a time, in order.
func scriptedAdminRemote(
	t *testing.T,
	handle func(method string, params json.RawMessage) hostAdminReply,
	concurrent bool,
) (*appwire.Client, func() []hostAdminCall, func(method string, params any)) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	server := appwire.NewStreamTransport(serverConn)

	var mu sync.Mutex
	var calls []hostAdminCall

	ctx, cancel := context.WithCancel(context.Background())
	// answer reports whether the remote should keep serving.
	answer := func(req *appwire.Request) bool {
		var result any = appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		if req.Method != appwire.MethodInitialize {
			reply := handle(req.Method, req.Params)
			if reply.closeConn {
				_ = serverConn.Close()
				return false
			}
			if reply.wireErr != nil {
				return server.Send(ctx, appwire.ErrorMessage(req.ID, *reply.wireErr)) == nil
			}
			result = reply.result
		}
		data, err := json.Marshal(result)
		if err != nil {
			// A reply the script cannot encode is a broken test, not a
			// dropped answer the client would only see as a timeout.
			t.Errorf("encode scripted reply to %s: %v", req.Method, err)
			return false
		}
		return server.Send(ctx, appwire.ResponseMessage(req.ID, json.RawMessage(data))) == nil
	}
	done := make(chan struct{})
	// answers tracks the concurrent answers, so cleanup waits for them and a
	// late one cannot report into a finished test. A handler a test holds
	// must be released by a cleanup the test registers, which runs first.
	var answers sync.WaitGroup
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
			calls = append(calls, hostAdminCall{method: msg.Request.Method, params: msg.Request.Params})
			mu.Unlock()
			if concurrent {
				answers.Go(func() { answer(msg.Request) })
				continue
			}
			if !answer(msg.Request) {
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
		answers.Wait()
	})

	emit := func(method string, params any) {
		sendCtx, sendCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer sendCancel()
		if err := server.Send(sendCtx, appwire.NotificationMessage(method, params)); err != nil {
			t.Errorf("emit %s: %v", method, err)
		}
	}

	return client, func() []hostAdminCall {
		mu.Lock()
		defer mu.Unlock()
		out := make([]hostAdminCall, len(calls))
		copy(out, calls)
		return out
	}, emit
}

// scriptedHostAdmin wires a hubHostAdminController to a scripted remote host.
// online controls the component-05 attachment signal.
func scriptedHostAdmin(
	t *testing.T,
	online bool,
	handle func(method string, params json.RawMessage) hostAdminReply,
) (*hosts.AdminController, *recordingBroadcaster, func() []hostAdminCall) {
	t.Helper()
	client, calls, _ := newScriptedAdminClient(t, handle)
	sources, hostsReg := scriptedRemoteHost(t, client, online)
	recorder := newRecordingBroadcaster()
	return hosts.NewAdminController(recorder, hostsReg, sources), recorder, calls
}

// scriptedRemoteHost registers client as remote host m4's component-05
// source; online controls the attachment signal.
func scriptedRemoteHost(t *testing.T, client *appwire.Client, online bool) (*appsource.Registry, *hostreg.Registry) {
	t.Helper()
	source := appsource.NewRemoteHubSource("m4", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostOnline(func() bool { return online })
	sources := appsource.NewRegistry()
	sources.Add(source)
	hosts, err := hostreg.New([]hostreg.Host{{Name: "m4", SSH: "m4.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	return sources, hosts
}

func okReply() hostAdminReply {
	return hostAdminReply{result: map[string]any{"ok": true}}
}

func assertWireCode(t *testing.T, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected a wire error with code %d, got nil", want)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %T %v, want appwire.WireError", err, err)
	}
	if wire.Code != want {
		t.Fatalf("wire code = %d (%s), want %d", wire.Code, wire.Message, want)
	}
}

// waitHostSubscribers waits until source reports want live host-level
// subscribers: the observable form of "the fan-out is subscribed" and "the
// replaced loop stood down".
func waitHostSubscribers(t *testing.T, source *appsource.RemoteHubSource, want int) {
	t.Helper()
	waitForHostNotificationSubscribers(t, source, want, "")
}
