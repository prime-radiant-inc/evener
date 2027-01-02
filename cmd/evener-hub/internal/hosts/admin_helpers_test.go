package hosts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/internal/testwait"
)

type hostAdminCall struct {
	method string
	params json.RawMessage
}

type hostAdminReply struct {
	result    any
	wireErr   *appwire.WireError
	closeConn bool
}

type recordedBroadcast struct {
	method string
	params any
}

type recordingBroadcaster struct {
	mu   sync.Mutex
	sent []recordedBroadcast
	ch   chan recordedBroadcast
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

func newScriptedAdminClient(
	t *testing.T,
	handle func(method string, params json.RawMessage) hostAdminReply,
) (*appwire.Client, func() []hostAdminCall, func(method string, params any)) {
	t.Helper()
	return scriptedAdminRemote(t, handle, false)
}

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
			t.Errorf("encode scripted reply to %s: %v", req.Method, err)
			return false
		}
		return server.Send(ctx, appwire.ResponseMessage(req.ID, json.RawMessage(data))) == nil
	}
	done := make(chan struct{})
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

func scriptedHostAdmin(
	t *testing.T,
	online bool,
	handle func(method string, params json.RawMessage) hostAdminReply,
) (*AdminController, *recordingBroadcaster, func() []hostAdminCall) {
	t.Helper()
	client, calls, _ := newScriptedAdminClient(t, handle)
	sources, hostsReg := scriptedRemoteHost(t, client, online)
	recorder := newRecordingBroadcaster()
	return NewAdminController(recorder, hostsReg, sources), recorder, calls
}

func scriptedRemoteHost(t *testing.T, client *appwire.Client, online bool) (*appsource.Registry, *hostreg.Registry) {
	t.Helper()
	source := appsource.NewRemoteHubSource("m4", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostOnline(func() bool { return online })
	sources := appsource.NewRegistry()
	sources.Add(source)
	hostsReg, err := hostreg.New([]hostreg.Host{{Name: "m4", SSH: "m4.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	return sources, hostsReg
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

func waitHostSubscribers(t *testing.T, source *appsource.RemoteHubSource, want int) {
	t.Helper()
	waitForHostNotificationSubscribers(t, source, want, "")
}

func waitForHostNotificationSubscribers(t *testing.T, source *appsource.RemoteHubSource, want int, why string) {
	t.Helper()
	testwait.UntilSeen(t, fmt.Sprintf("the host-notification subscriber count to reach %d", want), func() (bool, string) {
		got := source.HostNotificationSubscribers()
		seen := fmt.Sprintf("subscribers = %d, want %d", got, want)
		if why != "" {
			seen = why + ": " + seen
		}
		return got == want, seen
	})
}
