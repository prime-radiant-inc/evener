package hub

import (
	"context"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/internal/daemonprocess"
)

// newForceStoppableSession is a session whose daemon answers the hub and ends
// when the hub ends its process.
func newForceStoppableSession(t *testing.T) *crashedSession {
	t.Helper()
	s := newCrashedSession(t, true, time.Minute)
	s.serve(s.first.PID)
	s.cfg.Roster.Refresh()
	s.cfg.DaemonProcesses = forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
		var events []string
		return &forceStopProcess{events: &events, onWait: func() { s.setAlive(target.PID, false) }}, nil
	})
	return s
}

// forceStop ends the session's daemon by force, on a connection of its own as
// the apps do.
func (s *crashedSession) forceStop(t *testing.T, hub *httptest.Server) {
	t.Helper()
	if err := dialHubRPCInitialized(t, hub).Request(t.Context(), appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: s.ref}, nil); err != nil {
		t.Fatalf("end the daemon by force: %v", err)
	}
	if s.served() {
		t.Fatal("the daemon serves the session after its forced stop")
	}
}

// resumeByPerson resumes the session on a new connection, as the apps do.
func (s *crashedSession) resumeByPerson(t *testing.T, hub *httptest.Server) {
	t.Helper()
	if _, err := appwiretest.ThreadResume(t.Context(), dialHubRPCInitialized(t, hub), appwire.ThreadResumeParams{Ref: s.ref}); err != nil {
		t.Fatalf("resume the session: %v", err)
	}
}

func (s *crashedSession) steer(mutationID string) appwire.TurnSteerParams {
	return appwire.TurnSteerParams{
		Ref: s.ref, ClientMutationID: mutationID, ExpectedInstanceID: s.files.meta.ID,
		Input: []appwire.InputItem{{Type: "text", Text: "carry on"}},
	}
}

// A forced stop fences the session until somebody resumes it. From then on every
// client can use it, also one that was connected all along.
func TestAClientConnectedThroughAForcedStopCanUseTheResumedSession(t *testing.T) {
	for name, readsWhileStopped := range map[string]bool{
		"read before the stop only":  false,
		"read while it stopped, too": true,
	} {
		t.Run(name, func(t *testing.T) {
			s := newForceStoppableSession(t)
			hub, _ := newHubRPCTestServerWithWeb(t, s.cfg)
			t.Cleanup(hub.Close)
			client := dialHubRPCInitialized(t, hub)
			requireUsable := func(when string, want bool) {
				t.Helper()
				read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: s.ref, Subscribe: true})
				if err != nil {
					t.Fatalf("read the session %s: %v", when, err)
				}
				if evener := read.Thread.Evener; evener.ResumeRequired == want || evener.Capabilities.Send != want {
					t.Fatalf("%s the session needs a resume: %v, takes a message: %v", when, evener.ResumeRequired, evener.Capabilities.Send)
				}
			}
			requireUsable("before the stop", true)
			s.forceStop(t, hub)
			if readsWhileStopped {
				requireUsable("while it is stopped", false)
			}
			s.resumeByPerson(t, hub)

			requireUsable("after the resume", true)
			if err := client.Request(t.Context(), appwire.MethodTurnSteer, s.steer("m1"), nil); err != nil {
				t.Fatalf("steer the resumed session: %v", err)
			}
		})
	}
}

// heldWrites is a socket whose writes can be held back, like those of a phone
// that lost its network for a while.
type heldWrites struct {
	net.Conn
	mu       sync.Mutex
	held     bool
	kept     []byte
	nextHeld chan struct{}
}

func (c *heldWrites) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.held {
		return c.Conn.Write(p)
	}
	c.kept = append(c.kept, p...)
	if c.nextHeld != nil {
		close(c.nextHeld)
		c.nextHeld = nil
	}
	return len(p), nil
}

func (c *heldWrites) hold() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = true
}

// waiting is how many bytes are held back.
func (c *heldWrites) waiting() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.kept)
}

// releaseFirst sends the first n bytes held back. The channel it returns is
// closed when the client writes again.
func (c *heldWrites) releaseFirst(t *testing.T, n int) <-chan struct{} {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	next := make(chan struct{})
	c.nextHeld = next
	if _, err := c.Conn.Write(c.kept[:n]); err != nil {
		t.Fatalf("send the first of what was held back: %v", err)
	}
	c.kept = c.kept[n:]
	return next
}

func (c *heldWrites) release(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = false
	if _, err := c.Conn.Write(c.kept); err != nil {
		t.Fatalf("send what was held back: %v", err)
	}
}

// What a client sent before a forced stop was meant for the daemon that is gone.
// It stays refused when it arrives after the resume, also when a read from
// before the stop came through first. What the client sends after it heard of
// the resume goes in.
func TestInputHeldUpThroughAForcedStopIsRefused(t *testing.T) {
	s := newForceStoppableSession(t)
	hub, _ := newHubRPCTestServerWithWeb(t, s.cfg)
	t.Cleanup(hub.Close)
	var socket *heldWrites
	dialer := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		socket = &heldWrites{Conn: conn}
		return socket, nil
	}}}
	transport, err := appwire.DialWebSocket(t.Context(), "ws"+hub.URL[len("http"):]+"/rpc", dialer)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = transport.Close() })
	received := make(chan appwire.Message)
	go func() {
		defer close(received)
		for {
			message, err := transport.Recv(t.Context())
			if err != nil {
				return
			}
			select {
			case received <- message:
			case <-t.Context().Done():
				return
			}
		}
	}()
	send := func(id int64, method string, params any) {
		t.Helper()
		if err := transport.Send(t.Context(), appwire.RequestMessage(appwire.NewIntID(id), method, params)); err != nil {
			t.Fatalf("send %s: %v", method, err)
		}
	}
	accepted := map[string]bool{}
	// await returns once the request id has its answer, or until is closed.
	await := func(id string, until <-chan struct{}) {
		t.Helper()
		for {
			if _, answered := accepted[id]; answered {
				return
			}
			select {
			case message, open := <-received:
				switch {
				case !open:
					t.Fatalf("the connection ended before request %s had its answer", id)
				case message.Response != nil:
					accepted[message.Response.ID.String()] = true
				case message.Error != nil:
					accepted[message.Error.ID.String()] = false
				}
			case <-until:
				return
			case <-time.After(20 * time.Second):
				t.Fatalf("request %s has no answer", id)
			}
		}
	}
	send(1, appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion})
	await("1", nil)
	socket.hold()
	send(2, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: s.ref})
	read := socket.waiting()
	send(3, appwire.MethodTurnSteer, s.steer("before-the-stop"))
	s.forceStop(t, hub)
	s.resumeByPerson(t, hub)
	// The steer follows once the hub has either answered the read or asked the
	// client something first, whose answer waits behind the steer.
	await("2", socket.releaseFirst(t, read))
	socket.release(t)
	await("2", nil)
	await("3", nil)
	send(4, appwire.MethodTurnSteer, s.steer("after-the-resume"))
	await("4", nil)

	if want := map[string]bool{"1": true, "2": true, "3": false, "4": true}; !maps.Equal(accepted, want) {
		t.Fatalf("accepted requests = %v, want %v", accepted, want)
	}
}
