package appwire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

type memoryTransport struct {
	writes chan Message
	reads  chan Message
}

func newMemoryTransport() *memoryTransport {
	return &memoryTransport{
		writes: make(chan Message, 8),
		reads:  make(chan Message, 8),
	}
}

func (m *memoryTransport) Send(_ context.Context, msg Message) error {
	m.writes <- msg
	return nil
}

func (m *memoryTransport) Recv(ctx context.Context) (Message, error) {
	select {
	case msg := <-m.reads:
		return msg, nil
	case <-ctx.Done():
		return Message{}, ctx.Err()
	}
}

func (m *memoryTransport) Close() error { return nil }

func TestClientRoutesResponsesAndNotifications(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)

	ctx := t.Context()
	client.Start(ctx)

	done := make(chan struct {
		resp ThreadListResponse
		err  error
	}, 1)
	go func() {
		resp, err := client.ThreadList(ctx, ThreadListParams{Limit: 10})
		done <- struct {
			resp ThreadListResponse
			err  error
		}{resp: resp, err: err}
	}()

	var written Message
	select {
	case written = <-transport.writes:
	case <-time.After(time.Second):
		t.Fatal("request was not written")
	}
	if written.Request.Method != MethodThreadList {
		t.Fatalf("method=%q", written.Request.Method)
	}

	transport.reads <- NotificationMessage(NotifyThreadStatusChanged, map[string]string{"threadId": "th_1"})
	transport.reads <- ResponseMessage(written.Request.ID, ThreadListResponse{Data: []Thread{{ID: "th_1", Source: "evener"}}})

	select {
	case notif := <-client.Notifications():
		if notif.Method != NotifyThreadStatusChanged {
			t.Fatalf("notification method=%q", notif.Method)
		}
	case <-time.After(time.Second):
		t.Fatal("notification was not routed")
	}

	var result struct {
		resp ThreadListResponse
		err  error
	}
	select {
	case result = <-done:
	case <-time.After(time.Second):
		t.Fatal("response was not routed")
	}
	if result.err != nil {
		t.Fatalf("ThreadList: %v", result.err)
	}
	if len(result.resp.Data) != 1 || result.resp.Data[0].ID != "th_1" {
		t.Fatalf("resp=%+v", result.resp)
	}

	var params ThreadListParams
	if err := json.Unmarshal(written.Request.Params, &params); err != nil {
		t.Fatalf("params decode: %v", err)
	}
	if params.Limit != 10 {
		t.Fatalf("limit=%d, want 10", params.Limit)
	}
}

func TestClientRoutesNotifications(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)

	ctx := t.Context()
	client.Start(ctx)

	done := make(chan error, 1)
	go func() {
		_, err := client.ThreadList(ctx, ThreadListParams{Limit: 10})
		done <- err
	}()

	var written Message
	select {
	case written = <-transport.writes:
	case <-time.After(time.Second):
		t.Fatal("request was not written")
	}

	transport.reads <- NotificationMessage(NotifyThreadStatusChanged, map[string]string{"threadId": "th_1"})
	transport.reads <- ResponseMessage(written.Request.ID, ThreadListResponse{Data: []Thread{{ID: "th_1", Source: "evener"}}})

	select {
	case notif := <-client.Notifications():
		if notif.Method != NotifyThreadStatusChanged {
			t.Fatalf("notification method=%q", notif.Method)
		}
	case <-time.After(time.Second):
		t.Fatal("notification was not routed")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ThreadList: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("response was not routed")
	}
}

func TestClientGoalSetRoundTrip(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)

	ctx := t.Context()
	client.Start(ctx)

	done := make(chan struct {
		resp GoalSetResponse
		err  error
	}, 1)
	go func() {
		resp, err := client.GoalSet(ctx, GoalSetParams{Ref: "local:th_1", Objective: "improve coverage"})
		done <- struct {
			resp GoalSetResponse
			err  error
		}{resp: resp, err: err}
	}()

	var written Message
	select {
	case written = <-transport.writes:
	case <-time.After(time.Second):
		t.Fatal("request was not written")
	}
	if written.Request.Method != MethodGoalSet {
		t.Fatalf("method=%q", written.Request.Method)
	}
	var params GoalSetParams
	if err := json.Unmarshal(written.Request.Params, &params); err != nil {
		t.Fatalf("params decode: %v", err)
	}
	if params.Ref != "local:th_1" || params.Objective != "improve coverage" {
		t.Fatalf("params=%+v", params)
	}

	transport.reads <- ResponseMessage(written.Request.ID, GoalSetResponse{Started: true})

	var result struct {
		resp GoalSetResponse
		err  error
	}
	select {
	case result = <-done:
	case <-time.After(time.Second):
		t.Fatal("response was not routed")
	}
	if result.err != nil {
		t.Fatalf("GoalSet: %v", result.err)
	}
	if !result.resp.Started {
		t.Fatalf("started=%v, want true", result.resp.Started)
	}
}

func TestClientInitializeRejectsMismatchedProtocolBeforeInitialized(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)

	done := make(chan error, 1)
	go func() {
		_, err := client.Initialize(ctx, InitializeParams{ProtocolVersion: ProtocolVersion})
		done <- err
	}()

	request := <-transport.writes
	transport.reads <- ResponseMessage(request.Request.ID, InitializeResponse{ProtocolVersion: "evener-appwire-v1"})
	err := <-done
	if err == nil {
		t.Fatal("mismatched initialize response accepted")
	}
	select {
	case msg := <-transport.writes:
		t.Fatalf("unexpected post-mismatch write: %+v", msg)
	default:
	}

	// The mismatch must be matchable by type (kata zedg), not by parsing the
	// message: hubstart's incompatible-hub screen depends on errors.As here
	// to tell "hub speaks a different protocol" apart from any other dial
	// failure.
	var mismatch ProtocolVersionMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("err = %v (%T), want errors.As match for ProtocolVersionMismatchError", err, err)
	}
	if mismatch.Got != "evener-appwire-v1" || mismatch.Want != ProtocolVersion {
		t.Fatalf("mismatch = %+v, want Got=%q Want=%q", mismatch, "evener-appwire-v1", ProtocolVersion)
	}
}

func TestClientInitializeTranslatesLegacyProtocolRefusal(t *testing.T) {
	for _, wanted := range []string{"evener-appwire-v5", "evener-appwire-v99"} {
		t.Run(wanted, func(t *testing.T) {
			transport := newMemoryTransport()
			client := NewClient(transport)
			ctx := t.Context()
			client.Start(ctx)

			done := make(chan error, 1)
			go func() {
				_, err := client.Initialize(ctx, InitializeParams{ProtocolVersion: ProtocolVersion})
				done <- err
			}()

			request := <-transport.writes
			transport.reads <- ErrorMessage(request.Request.ID, InvalidRequest(
				`protocol version "`+ProtocolVersion+`" is incompatible; want "`+wanted+`"`))
			err := <-done
			var mismatch ProtocolVersionMismatchError
			if !errors.As(err, &mismatch) {
				t.Fatalf("err = %v (%T), want ProtocolVersionMismatchError", err, err)
			}
			if mismatch.Got != wanted || mismatch.Want != ProtocolVersion {
				t.Fatalf("mismatch = %+v, want Got=%q Want=%q", mismatch, wanted, ProtocolVersion)
			}
		})
	}
}

func TestLegacyProtocolVersion(t *testing.T) {
	prefix := `appwire initialize: protocol version "`
	for _, tc := range []struct {
		name    string
		message string
		want    string
		ok      bool
	}{
		{"older", prefix + ProtocolVersion + `" is incompatible; want "evener-appwire-v5"`, "evener-appwire-v5", true},
		{"newer", prefix + ProtocolVersion + `" is incompatible; want "evener-appwire-v99"`, "evener-appwire-v99", true},
		{"announced-other", prefix + "evener-appwire-v6" + `" is incompatible; want "evener-appwire-v5"`, "", false},
		{"wanted-current", prefix + ProtocolVersion + `" is incompatible; want "` + ProtocolVersion + `"`, "", false},
		{"wanted-noncanonical", prefix + ProtocolVersion + `" is incompatible; want "evener-appwire-v05"`, "", false},
		{"wanted-nonversion", prefix + ProtocolVersion + `" is incompatible; want "old-protocol"`, "", false},
		{"missing-prefix", `protocol version "` + ProtocolVersion + `" is incompatible; want "evener-appwire-v5"`, "", false},
		{"trailing-text", prefix + ProtocolVersion + `" is incompatible; want "evener-appwire-v5" extra`, "", false},
		{"empty", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := legacyProtocolVersion(tc.message)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("legacyProtocolVersion(%q) = %q, %v; want %q, %v", tc.message, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestClientInitializeDoesNotTranslateAnotherErrorCode(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)

	done := make(chan error, 1)
	go func() {
		_, err := client.Initialize(ctx, InitializeParams{ProtocolVersion: ProtocolVersion})
		done <- err
	}()

	request := <-transport.writes
	transport.reads <- ErrorMessage(request.Request.ID, WireError{
		Code:    CodeInternalError,
		Message: `protocol version "` + ProtocolVersion + `" is incompatible; want "evener-appwire-v5"`,
		Data:    ErrorData{EvenerErrorInfo: ErrorInternal},
	})
	err := <-done
	if mismatch, ok := errors.AsType[ProtocolVersionMismatchError](err); ok {
		t.Fatalf("a non-InvalidRequest error became a protocol mismatch: %+v", mismatch)
	}
	wire, ok := errors.AsType[WireError](err)
	if !ok || wire.Code != CodeInternalError {
		t.Fatalf("err = %v (%T), want the original InternalError", err, err)
	}
}

func TestClientInitializeLeavesGenericInvalidRequestAlone(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)

	done := make(chan error, 1)
	go func() {
		_, err := client.Initialize(ctx, InitializeParams{ProtocolVersion: ProtocolVersion})
		done <- err
	}()

	request := <-transport.writes
	transport.reads <- ErrorMessage(request.Request.ID, InvalidRequest("unsupported appwire protocol"))
	err := <-done
	if _, ok := errors.AsType[WireError](err); !ok {
		t.Fatalf("err = %v (%T), want WireError", err, err)
	}
	if mismatch, ok := errors.AsType[ProtocolVersionMismatchError](err); ok {
		t.Fatalf("generic invalid request became a protocol mismatch: %+v", mismatch)
	}
}

// TestClientInitializeRefusals covers the protocol-version mismatch paths:
// a mismatched response, the legacy InvalidRequest refusal, an error carrying
// another code whose message matches that refusal, and a generic
// InvalidRequest. Every refused initialize leaves no frame after the error.
func TestClientInitializeRefusals(t *testing.T) {
	legacyRefusalMessage := func(wanted string) string {
		return `protocol version "` + ProtocolVersion + `" is incompatible; want "` + wanted + `"`
	}
	legacyMismatch := func(wanted string) func(*testing.T, error) {
		return func(t *testing.T, err error) {
			var mismatch ProtocolVersionMismatchError
			if !errors.As(err, &mismatch) {
				t.Fatalf("err = %v (%T), want ProtocolVersionMismatchError", err, err)
			}
			if mismatch.Got != wanted || mismatch.Want != ProtocolVersion {
				t.Fatalf("mismatch = %+v, want Got=%q Want=%q", mismatch, wanted, ProtocolVersion)
			}
		}
	}
	cases := []struct {
		name     string
		response func(ID) Message
		check    func(*testing.T, error)
	}{
		{
			name: "mismatched protocol response",
			response: func(id ID) Message {
				return ResponseMessage(id, InitializeResponse{ProtocolVersion: "evener-appwire-v1"})
			},
			check: func(t *testing.T, err error) {
				if err == nil {
					t.Fatal("mismatched initialize response accepted")
				}
				// The mismatch must be matchable by type (kata zedg), not by
				// parsing the message: hubstart's incompatible-hub screen
				// depends on errors.As here to tell "hub speaks a different
				// protocol" apart from any other dial failure.
				var mismatch ProtocolVersionMismatchError
				if !errors.As(err, &mismatch) {
					t.Fatalf("err = %v (%T), want errors.As match for ProtocolVersionMismatchError", err, err)
				}
				if mismatch.Got != "evener-appwire-v1" || mismatch.Want != ProtocolVersion {
					t.Fatalf("mismatch = %+v, want Got=%q Want=%q", mismatch, "evener-appwire-v1", ProtocolVersion)
				}
			},
		},
		{
			name: "legacy refusal evener-appwire-v5",
			response: func(id ID) Message {
				return ErrorMessage(id, InvalidRequest(legacyRefusalMessage("evener-appwire-v5")))
			},
			check: legacyMismatch("evener-appwire-v5"),
		},
		{
			name: "legacy refusal evener-appwire-v99",
			response: func(id ID) Message {
				return ErrorMessage(id, InvalidRequest(legacyRefusalMessage("evener-appwire-v99")))
			},
			check: legacyMismatch("evener-appwire-v99"),
		},
		{
			name: "another error code carrying the legacy refusal message",
			response: func(id ID) Message {
				return ErrorMessage(id, WireError{
					Code:    CodeInternalError,
					Message: legacyRefusalMessage("evener-appwire-v5"),
					Data:    ErrorData{EvenerErrorInfo: ErrorInternal},
				})
			},
			check: func(t *testing.T, err error) {
				if mismatch, ok := errors.AsType[ProtocolVersionMismatchError](err); ok {
					t.Fatalf("a non-InvalidRequest error became a protocol mismatch: %+v", mismatch)
				}
				wire, ok := errors.AsType[WireError](err)
				if !ok || wire.Code != CodeInternalError {
					t.Fatalf("err = %v (%T), want the original InternalError", err, err)
				}
			},
		},
		{
			name: "generic invalid request",
			response: func(id ID) Message {
				return ErrorMessage(id, InvalidRequest("unsupported appwire protocol"))
			},
			check: func(t *testing.T, err error) {
				if _, ok := errors.AsType[WireError](err); !ok {
					t.Fatalf("err = %v (%T), want WireError", err, err)
				}
				if mismatch, ok := errors.AsType[ProtocolVersionMismatchError](err); ok {
					t.Fatalf("generic invalid request became a protocol mismatch: %+v", mismatch)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := newMemoryTransport()
			client := NewClient(transport)
			ctx := t.Context()
			client.Start(ctx)

			done := make(chan error, 1)
			go func() {
				_, err := client.Initialize(ctx, InitializeParams{ProtocolVersion: ProtocolVersion})
				done <- err
			}()

			request := <-transport.writes
			transport.reads <- tc.response(request.Request.ID)
			err := <-done
			select {
			case msg := <-transport.writes:
				t.Fatalf("unexpected write after refused initialize: %+v", msg)
			default:
			}
			tc.check(t, err)
		})
	}
}

func TestClientUpgradeRoundTrip(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)

	ctx := t.Context()
	client.Start(ctx)

	done := make(chan struct {
		resp UpgradeResponse
		err  error
	}, 1)
	go func() {
		resp, err := client.Upgrade(ctx, UpgradeParams{Requested: "snapshot"})
		done <- struct {
			resp UpgradeResponse
			err  error
		}{resp: resp, err: err}
	}()

	var written Message
	select {
	case written = <-transport.writes:
	case <-time.After(time.Second):
		t.Fatal("request was not written")
	}
	if written.Request.Method != MethodEvenerUpgrade {
		t.Fatalf("method=%q", written.Request.Method)
	}
	var params UpgradeParams
	if err := json.Unmarshal(written.Request.Params, &params); err != nil {
		t.Fatalf("params decode: %v", err)
	}
	if params.Requested != "snapshot" {
		t.Fatalf("params=%+v", params)
	}

	transport.reads <- ResponseMessage(written.Request.ID, UpgradeResponse{
		Channel:        "snapshot",
		Archive:        "evener_linux_amd64.tar.gz",
		RestartMessage: "Restart evener to use the upgraded binary.",
	})

	var result struct {
		resp UpgradeResponse
		err  error
	}
	select {
	case result = <-done:
	case <-time.After(time.Second):
		t.Fatal("response was not routed")
	}
	if result.err != nil {
		t.Fatalf("Upgrade: %v", result.err)
	}
	if result.resp.Channel != "snapshot" || result.resp.Archive != "evener_linux_amd64.tar.gz" {
		t.Fatalf("response=%+v", result.resp)
	}
}

// A legitimate notification burst that lands while no consumer has drained yet
// (a large initial-turn replay can be ~160 messages; consumers can be a scheduling
// slice behind) must ride the buffer, not kill the connection. The overflow
// guard exists for pathological stalls, so the buffer needs real headroom
// above any single legitimate burst. Flake root cause, full-suite load,
// 2026-06-12: 160-message burst vs a 128-cap buffer.
func TestClientBuffersBurstLargerThanLegacyCapWithoutOverflow(t *testing.T) {
	const burst = 512
	transport := &memoryTransport{
		writes: make(chan Message, 1),
		reads:  make(chan Message, burst+8),
	}
	client := NewClient(transport)

	startCtx := t.Context()
	client.Start(startCtx)

	requestCtx, cancelRequest := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelRequest()
	done := make(chan struct {
		resp ThreadListResponse
		err  error
	}, 1)
	go func() {
		resp, err := client.ThreadList(requestCtx, ThreadListParams{Limit: 1})
		done <- struct {
			resp ThreadListResponse
			err  error
		}{resp: resp, err: err}
	}()

	var written Message
	select {
	case written = <-transport.writes:
	case <-time.After(time.Second):
		t.Fatal("request was not written")
	}
	// The whole burst arrives before anyone consumes Notifications().
	for i := range burst {
		transport.reads <- NotificationMessage(NotifyOverlayDelta, map[string]int{"seq": i})
	}
	transport.reads <- ResponseMessage(written.Request.ID, ThreadListResponse{Data: []Thread{{ID: "th_burst", Source: "evener"}}})

	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("ThreadList must survive a %d-notification burst: %v", burst, result.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("response was not routed during the burst")
	}
	// Every burst notification is still deliverable to a late consumer.
	for i := range burst {
		select {
		case <-client.Notifications():
		case <-time.After(time.Second):
			t.Fatalf("notification %d/%d never delivered to the late consumer", i+1, burst)
		}
	}
}

func TestClientFailsPendingWhenNotificationsOverflow(t *testing.T) {
	transport := &memoryTransport{
		writes: make(chan Message, 1),
		reads:  make(chan Message, 256),
	}
	client := NewClient(transport)

	client.Start(t.Context())

	// No deadline on the request or on the waits below: the overflow is what
	// must end the request, and a wall-clock bound races the read loop's
	// drain of the burst, which a loaded -race runner can starve past it.
	done := make(chan struct {
		resp ThreadListResponse
		err  error
	}, 1)
	go func() {
		resp, err := client.ThreadList(t.Context(), ThreadListParams{Limit: 1})
		done <- struct {
			resp ThreadListResponse
			err  error
		}{resp: resp, err: err}
	}()

	written := <-transport.writes
	for i := 0; i < cap(client.notifications)+1; i++ {
		transport.reads <- NotificationMessage(NotifyThreadStatusChanged, map[string]int{"seq": i})
	}
	transport.reads <- ResponseMessage(written.Request.ID, ThreadListResponse{Data: []Thread{{ID: "th_backpressure", Source: "evener"}}})

	if result := <-done; !errors.Is(transportCause(result.err), ErrNotificationOverflow) {
		t.Fatalf("ThreadList err=%v resp=%+v, want notification overflow", result.err, result.resp)
	}
}

func TestClientOrderedFrameHandlerOwnsNotificationsWithoutBufferOverflow(t *testing.T) {
	const burst = NotificationBufferCap + 1
	transport := &memoryTransport{
		writes: make(chan Message, 1),
		reads:  make(chan Message, burst+2),
	}
	client := NewClient(transport)
	observed := make(chan Message, burst+1)
	client.SetOrderedFrameHandler(func(message Message, err error) {
		if err == nil {
			observed <- message
		}
	})
	client.Start(t.Context())

	done := make(chan error, 1)
	go func() {
		_, err := client.ThreadList(t.Context(), ThreadListParams{Limit: 1})
		done <- err
	}()
	request := <-transport.writes
	for i := range burst {
		transport.reads <- NotificationMessage(NotifyOverlayDelta, map[string]int{"seq": i})
	}
	transport.reads <- ResponseMessage(request.Request.ID, ThreadListResponse{})

	for range burst + 1 {
		<-observed
	}
	if err := <-done; err != nil {
		t.Fatalf("request failed after ordered observer consumed %d notifications: %v", burst, err)
	}
	if got := len(client.notifications); got != 0 {
		t.Fatalf("ordinary notification buffer length = %d, want 0 when ordered handler owns delivery", got)
	}
}

func TestClientFailPendingPreservesRequestID(t *testing.T) {
	client := NewClient(newMemoryTransport())
	id := NewIntID(42)
	ch := make(chan pendingResult, 1)
	client.pending[id.String()] = pendingRequest{id: id, ch: ch}

	client.failPending(context.Canceled)

	select {
	case res := <-ch:
		msg := res.msg
		if msg.Error == nil {
			t.Fatalf("message=%+v, want error response", msg)
		}
		if msg.Error.ID.String() != id.String() {
			t.Fatalf("error id=%s, want %s", msg.Error.ID.String(), id.String())
		}
		if !res.local {
			t.Fatal("failPending delivery not marked as client-synthesized")
		}
	case <-time.After(time.Second):
		t.Fatal("pending request was not failed")
	}
}

// transportCause is the read-loop failure a TransportFailureError carries, or
// nil when err is not one.
func transportCause(err error) error {
	tf, ok := errors.AsType[TransportFailureError](err)
	if !ok {
		return nil
	}
	return tf.Cause
}

// The cause is provenance for whoever inspects the failure, not part of its
// error chain: the hub classifies request errors with errors.Is against
// context, EOF and closed-connection sentinels, and a lost connection whose
// read loop happened to end with one of those must still read as the
// transport failure it is.
func TestTransportFailureCauseStaysOutOfTheErrorChain(t *testing.T) {
	err := error(TransportFailureError{WireError: InternalError("lost"), Cause: context.Canceled})
	if errors.Is(err, context.Canceled) {
		t.Fatal("a transport failure matched its read loop's cause as if the caller had cancelled")
	}
	if !IsTransportFailure(err) || !errors.Is(transportCause(err), context.Canceled) {
		t.Fatalf("err = %v, want a transport failure that keeps its cause", err)
	}
}

func TestClientFailPendingMarksTransportFailure(t *testing.T) {
	client := NewClient(newMemoryTransport())
	id := NewIntID(7)
	ch := make(chan pendingResult, 1)
	client.pending[id.String()] = pendingRequest{id: id, ch: ch}

	client.failPending(errors.New("websocket: unexpected eof"))

	res := <-ch
	if !res.local || res.msg.Error == nil {
		t.Fatalf("failPending delivery = %+v, want a client-synthesized error", res)
	}
}

// A request that finds the read loop already gone gets a synthesized failure
// the peer never sent. It is wrapped as TransportFailureError so an adapter can
// tell it from an InternalError that arrived intact, while errors.As still
// reaches the CodeInternalError WireError generic callers match.
func TestClientRequestSynthesizedFailureIsTransportFailure(t *testing.T) {
	recvErr := errors.New("websocket: unexpected eof")
	transport := &deadPeerTransport{recvErr: recvErr}
	client := NewClient(transport)
	client.Start(t.Context())
	for range client.Notifications() {
	}

	err := client.Request(context.Background(), "turn/start", EmptyParams{}, nil)
	if err == nil {
		t.Fatal("request returned nil error on a dead connection")
	}
	tf, ok := errors.AsType[TransportFailureError](err)
	if !ok {
		t.Fatalf("error = %T=%v, want appwire.TransportFailureError", err, err)
	}
	var wire WireError
	if !errors.As(err, &wire) || wire.Code != CodeInternalError {
		t.Fatalf("wrapped error = %+v, want an InternalError WireError via errors.As", wire)
	}
	if !errors.Is(tf.Cause, recvErr) {
		t.Fatalf("error = %v, want the transport failure retained as its cause", tf)
	}
}

// An ordered-frame handler sees every response the connection carries, so a
// caller whose correctness depends on its own response being the cut has to
// know which frame that is. WithRequestIDObserver reports the id before the
// request goes on the wire, and the receive loop hands that response frame to
// the handler before it wakes the caller.
func TestClientRequestIDObserverNamesTheCallersResponseFrame(t *testing.T) {
	transport := &memoryTransport{
		writes: make(chan Message, 2),
		reads:  make(chan Message, 4),
	}
	client := NewClient(transport)
	frames := make(chan Message, 4)
	client.SetOrderedFrameHandler(func(message Message, err error) {
		if err == nil {
			frames <- message
		}
	})
	client.Start(t.Context())

	observed := make(chan ID, 2)
	done := make(chan error, 2)
	call := func(limit int) Message {
		go func() {
			_, err := client.ThreadList(WithRequestIDObserver(t.Context(), func(id ID) { observed <- id }), ThreadListParams{Limit: limit})
			done <- err
		}()
		return <-transport.writes
	}

	first := call(1)
	firstObserved := <-observed
	second := call(2)
	secondObserved := <-observed

	if firstObserved.String() != first.Request.ID.String() || secondObserved.String() != second.Request.ID.String() {
		t.Fatalf("observed ids %q/%q, want the sent request ids %q/%q", firstObserved, secondObserved, first.Request.ID, second.Request.ID)
	}
	if firstObserved.String() == secondObserved.String() {
		t.Fatalf("both calls observed id %q; concurrent requests must be distinguishable", firstObserved)
	}

	// Answer the second call first: only the id tells the two response frames
	// apart in the shared feed.
	transport.reads <- ResponseMessage(second.Request.ID, ThreadListResponse{})
	if frame := <-frames; frame.IDString() != secondObserved.String() {
		t.Fatalf("ordered frame id=%q, want the second call's observed id %q", frame.IDString(), secondObserved)
	}
	transport.reads <- ResponseMessage(first.Request.ID, ThreadListResponse{})
	if frame := <-frames; frame.IDString() != firstObserved.String() {
		t.Fatalf("ordered frame id=%q, want the first call's observed id %q", frame.IDString(), firstObserved)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatalf("request failed: %v", err)
		}
	}
}

// deadPeerTransport models the terminal state of a daemon that dropped the
// connection: Recv fails immediately (the read loop exits), while Send still
// succeeds — a first write after a TCP half-close lands in the kernel buffer
// and reports no error. This is exactly the state a CI timeout dump caught
// LocalDaemonSource.StartTurn in (appsource_program_fuzz_test.go's
// dropped-transport scenario): request parked forever on a Background context
// with no read loop left to fail its pending entry.
type deadPeerTransport struct {
	recvErr error
}

func (d *deadPeerTransport) Send(context.Context, Message) error { return nil }

func (d *deadPeerTransport) Recv(context.Context) (Message, error) {
	return Message{}, d.recvErr
}

func (d *deadPeerTransport) Close() error { return nil }

// TestClientRequestFailsAfterReadLoopExit pins the missed-failure race: a
// request registered AFTER the read loop has already failed all pending
// entries and exited must still fail promptly, not wait forever for a response
// no goroutine can deliver. The request deliberately carries a context with no
// deadline, because that is how hub call sites drive it.
func TestClientRequestFailsAfterReadLoopExit(t *testing.T) {
	recvErr := errors.New("websocket: close 1006 (abnormal closure): dropped")
	transport := &deadPeerTransport{recvErr: recvErr}
	client := NewClient(transport)
	client.Start(t.Context())

	// The notifications channel closes when the read loop exits; draining it is
	// the deterministic "read loop is dead" barrier, so the request below is
	// guaranteed to register its pending entry after failPending already ran.
	for range client.Notifications() {
	}

	done := make(chan error, 1)
	go func() {
		done <- client.Request(context.Background(), "turn/start", EmptyParams{}, nil)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("request returned nil error on a dead connection")
		}
		if !errors.Is(transportCause(err), recvErr) {
			t.Fatalf("request error = %v, want the transport failure preserved", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request hung after the read loop exited (missed-failure race)")
	}
}

func TestClientReady(t *testing.T) {
	if (&Client{}).Ready() {
		t.Fatal("zero-value client reported ready")
	}
	var nilClient *Client
	if nilClient.Ready() {
		t.Fatal("nil client reported ready")
	}
	if !NewClient(newMemoryTransport()).Ready() {
		t.Fatal("client constructed with a transport reported not ready")
	}
}

// A large response's result is decoded into storage resolved from the pending
// request its id names, while the frame carrying it is read. Two requests are in
// flight and their answers arrive in the reverse of the order their requests did,
// so each answer fits either target: a decode that resolved the wrong pending
// entry fills one caller's target with the other's result and reports no error.
// Each caller asserts that the result it got back names the id it observed for
// its own request, which only binding by id satisfies.
func TestClientBindsLargeResponseToItsOwnRequest(t *testing.T) {
	payload := strings.Repeat("delegate-task ", 6000)

	// boundResult is one caller's view of its own request: the id it observed
	// before the frame went out, and the id the result it received carries.
	type boundResult struct {
		observed string
		got      string
		err      error
	}

	// exchange runs both calls concurrently over a real stream and answers them
	// in the reverse of their arrival, so the answer that resolves second
	// belongs to the request that arrived first.
	exchange := func(t *testing.T, callA, callB func(context.Context, *Client) boundResult, answer func(Request) (any, error)) {
		t.Helper()
		a, b := net.Pipe()
		defer a.Close() //nolint:errcheck // test cleanup
		defer b.Close() //nolint:errcheck // test cleanup

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// The serving side reports its own failures. It must not touch t: it can
		// outlive the subtest, and a report that lands after the subtest ended
		// panics the package instead of failing this test.
		serverErr := make(chan error, 1)
		go func() {
			server := NewStreamTransport(b)
			requests := make([]Request, 0, 2)
			for range 2 {
				msg, err := server.Recv(ctx)
				if err != nil {
					serverErr <- fmt.Errorf("server recv: %w", err)
					return
				}
				if msg.Request == nil {
					serverErr <- fmt.Errorf("server got %+v, want a request", msg)
					return
				}
				requests = append(requests, *msg.Request)
			}
			for i, req := range slices.Backward(requests) {
				result, err := answer(requests[i])
				if err != nil {
					serverErr <- fmt.Errorf("build answer: %w", err)
					return
				}
				if err := server.Send(ctx, ResponseMessage(req.ID, result)); err != nil {
					serverErr <- fmt.Errorf("server send: %w", err)
					return
				}
			}
			serverErr <- nil
		}()

		client := NewClient(NewStreamTransport(a))
		client.Start(ctx)
		defer client.Close() //nolint:errcheck // test cleanup

		outs := make(chan boundResult, 2)
		go func() { outs <- callA(ctx, client) }()
		go func() { outs <- callB(ctx, client) }()

		for range 2 {
			select {
			case got := <-outs:
				if got.err != nil {
					t.Fatalf("request: %v", got.err)
				}
				if got.got != got.observed {
					t.Fatalf("result names request %q, want this caller's own %q: a result was decoded into another request's target", got.got, got.observed)
				}
			case <-ctx.Done():
				t.Fatalf("both requests did not complete: %v", ctx.Err())
			}
		}
		// A serving side that failed did not prove what this test claims. The
		// wait is bounded so a serving side that cannot finish fails the test
		// rather than hanging the package.
		select {
		case err := <-serverErr:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatalf("server did not finish: %v", ctx.Err())
		}
	}

	// readCall issues a thread/read whose answer is large enough to be decoded
	// on the direct path, and reports the id its result names.
	readCall := func(threadID string) func(context.Context, *Client) boundResult {
		return func(ctx context.Context, client *Client) boundResult {
			var observed ID
			out, err := client.ThreadRead(WithRequestIDObserver(ctx, func(id ID) { observed = id }), ThreadReadParams{ThreadID: threadID})
			return boundResult{observed: observed.String(), got: out.Thread.ID, err: err}
		}
	}
	answerRead := func(req Request) (any, error) {
		return ThreadReadResponse{Thread: Thread{ID: req.ID.String(), Source: payload}}, nil
	}

	t.Run("different response types", func(t *testing.T) {
		exchange(t,
			readCall("a-thread"),
			func(ctx context.Context, client *Client) boundResult {
				var observed ID
				out, err := client.ThreadList(WithRequestIDObserver(ctx, func(id ID) { observed = id }), ThreadListParams{SearchTerm: "a-search"})
				got := ""
				if len(out.Data) > 0 {
					got = out.Data[0].ID
				}
				return boundResult{observed: observed.String(), got: got, err: err}
			},
			func(req Request) (any, error) {
				if req.Method != MethodThreadList {
					return answerRead(req)
				}
				return ThreadListResponse{Data: []Thread{{ID: req.ID.String(), Source: payload}}}, nil
			})
	})

	t.Run("same response type", func(t *testing.T) {
		exchange(t, readCall("first-thread"), readCall("second-thread"), answerRead)
	})
}

// slowWriteConn pauses after completing each 64 KiB write, so a request frame
// takes longer to upload than the caller's reply timeout while still making
// progress. It stands in for a host bridge whose link is slow, not dead.
type slowWriteConn struct {
	net.Conn
	perChunk time.Duration
}

func (c *slowWriteConn) Write(p []byte) (int, error) {
	const chunk = 64 << 10
	written := 0
	for written < len(p) {
		end := min(written+chunk, len(p))
		n, err := c.Conn.Write(p[written:end])
		written += n
		if err != nil {
			return written, err
		}
		time.Sleep(c.perChunk)
	}
	return written, nil
}

// TestClient_WithResponseTimeoutStartsAfterSend pins when the reply clock
// starts: after transport.Send has finished writing the request frame, not
// while it is still uploading. A peer that answers promptly after a slow but
// progressing upload succeeds and leaves expired false; a peer that receives
// the frame and stays silent trips the post-send deadline and sets expired.
func TestClient_WithResponseTimeoutStartsAfterSend(t *testing.T) {
	const (
		// One tiny frame uploads in a single write that pauses well past the
		// reply timeout, so a clock started before the upload would expire
		// before the frame reached the peer.
		perChunkDelay = 350 * time.Millisecond
		replyTimeout  = 150 * time.Millisecond
	)

	serve := func(t *testing.T, answer func(context.Context, *StreamTransport, Request)) (*Client, context.Context) {
		t.Helper()
		clientConn, serverConn := net.Pipe()
		channelCtx, cancel := context.WithCancel(t.Context())
		t.Cleanup(func() {
			cancel()
			_ = clientConn.Close()
			_ = serverConn.Close()
		})
		client := NewClient(NewSharedStreamTransport(channelCtx,
			&slowWriteConn{Conn: clientConn, perChunk: perChunkDelay}, 10*time.Second))
		client.Start(channelCtx)
		server := NewStreamTransport(serverConn)
		go func() {
			msg, err := server.Recv(channelCtx)
			if err != nil || msg.Request == nil {
				return
			}
			answer(channelCtx, server, *msg.Request)
		}()
		return client, channelCtx
	}

	call := func(t *testing.T, client *Client, ctx context.Context) (error, bool) {
		t.Helper()
		// The guard keeps a client that ignores the reply timeout from hanging
		// the package: the assertion below still reports the wrong error.
		guardCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		reqCtx, expired := WithResponseTimeout(guardCtx, replyTimeout)
		var out ThreadListResponse
		err := client.Request(reqCtx, MethodThreadList,
			ThreadListParams{SearchTerm: "probe"}, &out)
		return err, expired()
	}

	t.Run("slow upload completes when the peer replies promptly", func(t *testing.T) {
		client, ctx := serve(t, func(ctx context.Context, server *StreamTransport, req Request) {
			_ = server.Send(ctx, ResponseMessage(req.ID, ThreadListResponse{}))
		})
		err, expired := call(t, client, ctx)
		if err != nil {
			t.Fatalf("Request after a slow but progressing upload = %v, want the peer's prompt reply", err)
		}
		if expired {
			t.Fatal("the post-send reply timeout fired for a request the peer answered")
		}
	})

	t.Run("stalled reply after send expires and marks expired", func(t *testing.T) {
		received := make(chan struct{})
		client, ctx := serve(t, func(ctx context.Context, _ *StreamTransport, _ Request) {
			close(received)
			// A peer that read the whole request and never answers it.
			<-ctx.Done()
		})
		err, expired := call(t, client, ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Request with a peer that never replies = %v, want context.DeadlineExceeded", err)
		}
		if !expired {
			t.Fatal("a reply timeout on a live channel did not report expired")
		}
		select {
		case <-received:
		case <-time.After(2 * time.Second):
			t.Fatal("the request frame never reached the peer")
		}
	})
}
