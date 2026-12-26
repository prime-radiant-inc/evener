package appsource

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/appwire"
)

type remoteCall struct {
	method string
	params json.RawMessage
}

type scriptedReply struct {
	result    any
	wireErr   *appwire.WireError
	closeConn bool
	park      bool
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

// remoteHubHarness options select the handshake features, whether teardown
// unsubscribe requests are answered by the harness or delivered to the
// scenario, and whether requests may be answered concurrently. A scenario can
// observe its request context or answer each request without it.
type remoteHubHarnessOptions struct {
	id                    string
	features              appwire.FeatureSet
	autoAnswerUnsubscribe bool
	concurrent            bool
	wrapClientTransport   func(appwire.Transport) appwire.Transport
	handle                func(method string, params json.RawMessage) scriptedReply
	handleCtx             func(ctx context.Context, method string, params json.RawMessage) scriptedReply
}

// remoteHubHarness wires a RemoteHubSource to an in-memory StreamTransport
// whose server side answers canned responses and records every request. No
// SSH, no network, no host. The serial default answers each request in receive
// order; concurrent mode answers each request on its own goroutine for tests
// whose ordering depends on two requests overlapping.
type remoteHubHarness struct {
	source *RemoteHubSource
	server *appwire.StreamTransport
	client *appwire.Client
	ctx    context.Context
	calls  func() []remoteCall
	push   func(method string, params any) error
}

type pushableRemote = remoteHubHarness

func newRemoteHubHarness(t *testing.T, opts remoteHubHarnessOptions) *remoteHubHarness {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	server := appwire.NewStreamTransport(serverConn)

	var mu sync.Mutex
	var calls []remoteCall

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	send := func(msg appwire.Message) error {
		return server.Send(ctx, msg)
	}
	replyFor := func(method string, params json.RawMessage) scriptedReply {
		if opts.handleCtx != nil {
			return opts.handleCtx(ctx, method, params)
		}
		if opts.handle != nil {
			return opts.handle(method, params)
		}
		return scriptedReply{result: appwire.EmptyResponse{}}
	}
	answer := func(request appwire.Request) {
		if request.Method == appwire.MethodInitialize {
			data, _ := json.Marshal(appwire.InitializeResponse{
				ProtocolVersion: appwire.ProtocolVersion,
				SourceID:        "local",
				Features:        opts.features,
			})
			_ = send(appwire.ResponseMessage(request.ID, json.RawMessage(data)))
			return
		}
		if opts.autoAnswerUnsubscribe && request.Method == appwire.MethodThreadUnsubscribe {
			data, _ := json.Marshal(appwire.EmptyResponse{})
			_ = send(appwire.ResponseMessage(request.ID, json.RawMessage(data)))
			return
		}
		reply := replyFor(request.Method, request.Params)
		if reply.park {
			<-ctx.Done()
			return
		}
		if reply.closeConn {
			_ = server.Close()
			return
		}
		if reply.wireErr != nil {
			_ = send(appwire.ErrorMessage(request.ID, *reply.wireErr))
			return
		}
		data, err := json.Marshal(reply.result)
		if err != nil {
			return
		}
		_ = send(appwire.ResponseMessage(request.ID, json.RawMessage(data)))
	}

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
			request := *msg.Request
			mu.Lock()
			calls = append(calls, remoteCall{method: request.Method, params: request.Params})
			mu.Unlock()
			if request.Method == appwire.MethodInitialize {
				answer(request)
				continue
			}
			if opts.concurrent {
				go answer(request)
				continue
			}
			answer(request)
		}
	}()

	var transport appwire.Transport = appwire.NewStreamTransport(clientConn)
	if opts.wrapClientTransport != nil {
		transport = opts.wrapClientTransport(transport)
	}
	client := appwire.NewClient(transport)
	client.Start(ctx)
	if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		cancel()
		_ = client.Close()
		_ = server.Close()
		<-done
		t.Fatalf("initialize scripted remote: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = client.Close()
		_ = server.Close()
		<-done
	})

	source := NewRemoteHubSource(opts.id, nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	return &remoteHubHarness{
		source: source,
		server: server,
		client: client,
		ctx:    ctx,
		calls: func() []remoteCall {
			mu.Lock()
			defer mu.Unlock()
			out := make([]remoteCall, len(calls))
			copy(out, calls)
			return out
		},
		push: func(method string, params any) error {
			return server.Send(ctx, appwire.NotificationMessage(method, params))
		},
	}
}

func newPushableRemote(t *testing.T, id string, handle func(method string, params json.RawMessage) scriptedReply) *pushableRemote {
	t.Helper()
	return newRemoteHubHarness(t, remoteHubHarnessOptions{
		id:                    id,
		features:              allForwardedFeatures(),
		autoAnswerUnsubscribe: true,
		handle:                handle,
	})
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
	harness := newRemoteHubHarness(t, remoteHubHarnessOptions{
		id:       "host",
		features: features,
		handle:   handle,
	})
	return harness.client, harness.calls
}

// newScriptedRemote wires a RemoteHubSource to an in-memory StreamTransport
// whose server side answers canned responses. No SSH, no network, no host.
func newScriptedRemote(t *testing.T, id string, handle func(method string, params json.RawMessage) scriptedReply) (*RemoteHubSource, func() []remoteCall) {
	t.Helper()
	return newScriptedRemoteWithFeatures(t, id, appwire.FeatureSet{}, handle)
}

func newScriptedRemoteWithFeatures(t *testing.T, id string, features appwire.FeatureSet, handle func(method string, params json.RawMessage) scriptedReply) (*RemoteHubSource, func() []remoteCall) {
	t.Helper()
	harness := newRemoteHubHarness(t, remoteHubHarnessOptions{
		id:       id,
		features: features,
		handle:   handle,
	})
	return harness.source, harness.calls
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
