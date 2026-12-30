package appwire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

// captureStream is a stream whose writes are kept and whose reads report end of
// input, so a test can tell whether a Send put any bytes on the wire.
type captureStream struct{ written bytes.Buffer }

func (*captureStream) Read([]byte) (int, error)      { return 0, io.EOF }
func (c *captureStream) Write(p []byte) (int, error) { return c.written.Write(p) }
func (*captureStream) Close() error                  { return nil }

// A message that cannot be encoded (a result holding a channel) must fail the
// Send and leave the wire untouched, rather than writing an empty frame.
func TestStreamTransportSendRejectsUnencodableMessage(t *testing.T) {
	stream := &captureStream{}
	tr := NewStreamTransport(stream)

	err := tr.Send(context.Background(), ResponseMessage(NewIntID(1), make(chan int)))
	if err == nil {
		t.Fatal("Send of an unencodable message succeeded")
	}
	if stream.written.Len() != 0 {
		t.Fatalf("Send wrote %q for an unencodable message", stream.written.String())
	}
}

func TestWSTransportSendRejectsUnencodableMessage(t *testing.T) {
	frames := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.CloseNow() //nolint:errcheck // test cleanup
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			frames <- data
		}
	}))
	defer server.Close()

	ctx := t.Context()
	transport, err := DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), server.Client())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer transport.Close() //nolint:errcheck // test cleanup

	if err := transport.Send(ctx, ResponseMessage(NewIntID(1), make(chan int))); err == nil {
		t.Fatal("Send of an unencodable message succeeded")
	}
	if err := transport.Send(ctx, RequestMessage(NewIntID(2), MethodThreadList, ThreadListParams{})); err != nil {
		t.Fatalf("Send after the rejected message: %v", err)
	}
	var msg Message
	if err := json.Unmarshal(<-frames, &msg); err != nil {
		t.Fatalf("the first frame the peer received is not a message: %v", err)
	}
	if msg.Request == nil || msg.Request.ID.Int64() != 2 {
		t.Fatalf("first frame = %+v, want the request sent after the rejected message", msg)
	}
}

// Recv reports a frame that is not an AppWire message and, separately, the
// connection's own read failure with its close status intact.
func TestWSTransportRecvReportsBadFramesAndReadFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.CloseNow() //nolint:errcheck // test cleanup
		for _, frame := range []string{`not json`, `{"error":"not an error object"}`} {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(frame)); err != nil {
				t.Errorf("write: %v", err)
				return
			}
		}
		_ = conn.Close(websocket.StatusPolicyViolation, "")
	}))
	defer server.Close()

	ctx := t.Context()
	transport, err := DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), server.Client())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer transport.Close() //nolint:errcheck // test cleanup

	for _, frame := range []string{"not json", "error body that is a string"} {
		_, err := transport.Recv(ctx)
		if err == nil {
			t.Fatalf("Recv accepted a bad frame (%s)", frame)
		}
		if _, ok := errors.AsType[websocket.CloseError](err); ok {
			t.Fatalf("Recv reported a connection failure for a bad frame (%s): %v", frame, err)
		}
	}
	_, err = transport.Recv(ctx)
	closeErr, ok := errors.AsType[websocket.CloseError](err)
	if !ok || closeErr.Code != websocket.StatusPolicyViolation {
		t.Fatalf("Recv after the peer closed = %v, want a close error with status %d", err, websocket.StatusPolicyViolation)
	}
}

// An error frame whose body is not an error object is a bad frame, not an error
// response with empty fields.
func TestMessageDecodeRejectsMalformedErrorBody(t *testing.T) {
	for _, raw := range []string{
		`{"error":"not an object"}`,
		`{"id":1,"error":{"code":"not a number"}}`,
	} {
		var m Message
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			t.Errorf("decoded %s as %+v, want an error", raw, m)
		}
	}
}
