package hub

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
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

type pongCountingConn struct {
	net.Conn
	pongs atomic.Int32
}

func (c *pongCountingConn) Write(p []byte) (int, error) {
	// Client-to-server WebSocket Pong frame in RFC 6455: opcode=0xA with MASK set.
	if len(p) >= 6 && p[0]&0x0f == 0x0a && p[1]&0x80 != 0 {
		c.pongs.Add(1)
	}
	return c.Conn.Write(p)
}

type multiSessionProber struct {
	sessions []*crashedSession
}

func (m multiSessionProber) Probe(entry rendezvous.Entry) hubcore.ProbeResult {
	for _, s := range m.sessions {
		if res := s.Probe(entry); res.OK {
			return res
		}
	}
	return hubcore.ProbeResult{}
}

func addLiveTestSessionToHub(t *testing.T, base *crashedSession, slot int) *crashedSession {
	t.Helper()
	other := newCrashedSession(t, true, time.Minute)
	dstStateDir := filepath.Join(base.files.root, "projects", fmt.Sprintf("project-extra-%d-0000000000", slot))
	if err := os.CopyFS(dstStateDir, os.DirFS(other.files.stateDir)); err != nil {
		t.Fatalf("copy second session into hub state root: %v", err)
	}
	other.files.stateDir = dstStateDir
	other.files.runDir = base.files.runDir
	other.first.PID += slot * 100
	other.first.StateDir = dstStateDir
	other.serve(other.first.PID)
	return other
}

// Reading an unrelated session must neither stall on a WebSocket Ping/Pong nor
// lift the forced-stop mutation fence on a different session that the client
// has not re-read.
func TestReadingAnotherSessionDoesNotLiftForcedStopFenceOrPing(t *testing.T) {
	s1 := newForceStoppableSession(t)
	s2 := addLiveTestSessionToHub(t, s1, 1)
	unrelated := addLiveTestSessionToHub(t, s1, 2)
	all := []*crashedSession{s1, s2, unrelated}
	byID := map[string]*crashedSession{
		s1.files.meta.ID:        s1,
		s2.files.meta.ID:        s2,
		unrelated.files.meta.ID: unrelated,
	}
	s1.cfg.DaemonProcesses = forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
		var events []string
		return &forceStopProcess{events: &events, onWait: func() {
			for _, s := range all {
				s.setAlive(target.PID, false)
			}
		}}, nil
	})
	s1.cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		target := byID[req.SessionID]
		if target == nil {
			return rendezvous.Entry{}, fmt.Errorf("unknown session %s", req.SessionID)
		}
		target.mu.Lock()
		target.starts++
		pid := target.first.PID + 1000*target.starts
		target.mu.Unlock()
		return target.serve(pid), nil
	}}
	if _, err := s1.cfg.Past.Rebuild(); err != nil {
		t.Fatalf("rebuild past index: %v", err)
	}
	s1.cfg.Roster = hubcore.NewRoster(s1.files.runDir, multiSessionProber{sessions: all}).SetProcessAlive(func(pid int) bool {
		for _, s := range all {
			if s.isAlive(pid) {
				return true
			}
		}
		return false
	})
	s2.cfg.Roster = s1.cfg.Roster
	unrelated.cfg.Roster = s1.cfg.Roster
	s1.cfg.Roster.Refresh()

	hub, _ := newHubRPCTestServerWithWeb(t, s1.cfg)
	t.Cleanup(hub.Close)

	var wireConn *pongCountingConn
	httpClient := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		wireConn = &pongCountingConn{Conn: conn}
		return wireConn, nil
	}}}
	transport, err := appwire.DialWebSocket(t.Context(), "ws"+hub.URL[len("http"):]+"/rpc", httpClient)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	client := appwire.NewClient(transport)
	client.Start(t.Context())
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)

	for _, s := range []*crashedSession{s1, s2, unrelated} {
		if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: s.ref}); err != nil {
			t.Fatalf("initial read %s: %v", s.ref, err)
		}
	}

	// Force-stop and resume s1 and s2 on separate connections.
	s1.forceStop(t, hub)
	s1.resumeByPerson(t, hub)
	s2.forceStop(t, hub)
	s2.resumeByPerson(t, hub)

	beforeUnrelatedPongs := wireConn.pongs.Load()
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: unrelated.ref}); err != nil {
		t.Fatalf("read unrelated session: %v", err)
	}
	if got := wireConn.pongs.Load() - beforeUnrelatedPongs; got != 0 {
		t.Fatalf("unrelated thread/read triggered %d WebSocket Ping/Pong round-trips, want 0", got)
	}

	// Because client never re-read s1 or s2 after their forced stops, mutations
	// on both s1 and s2 must remain fenced.
	for _, s := range []*crashedSession{s1, s2} {
		var steerErr, renameErr appwire.WireError
		if err := client.Request(t.Context(), appwire.MethodTurnSteer, s.steer("stale-after-unrelated-read"), nil); !errors.As(err, &steerErr) || steerErr.Code != appwire.CodeUnavailable {
			t.Fatalf("unrelated thread/read lifted forced-stop steer fence on %s: %v", s.ref, err)
		}
		if err := client.Request(t.Context(), appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: s.ref, Name: "renamed"}, nil); !errors.As(err, &renameErr) || renameErr.Code != appwire.CodeUnavailable {
			t.Fatalf("unrelated thread/read lifted forced-stop rename fence on %s: %v", s.ref, err)
		}
		s.mu.Lock()
		renames := s.renames
		s.mu.Unlock()
		if renames != 0 {
			t.Fatalf("fenced rename reached daemon on %s (%d times)", s.ref, renames)
		}
	}

	// Reading s1 renews ONLY s1 on this connection (with one peer ping); s2 stays fenced until read.
	beforeS1Pongs := wireConn.pongs.Load()
	readS1, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: s1.ref})
	if err != nil {
		t.Fatalf("read s1 after resume: %v", err)
	}
	if got := wireConn.pongs.Load() - beforeS1Pongs; got != 1 {
		t.Fatalf("renewing thread/read on s1 triggered %d WebSocket Ping/Pong round-trips, want 1", got)
	}
	// A second read of s1 pays no further ping because s1 is already renewed.
	beforeSecondS1Pongs := wireConn.pongs.Load()
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: s1.ref}); err != nil {
		t.Fatalf("second read s1 after resume: %v", err)
	}
	if got := wireConn.pongs.Load() - beforeSecondS1Pongs; got != 0 {
		t.Fatalf("already-renewed thread/read on s1 triggered %d WebSocket Ping/Pong round-trips, want 0", got)
	}
	if readS1.Thread.Evener.ResumeRequired || !readS1.Thread.Evener.Capabilities.Send {
		t.Fatalf("s1 after read still fenced: resumeRequired=%v send=%v", readS1.Thread.Evener.ResumeRequired, readS1.Thread.Evener.Capabilities.Send)
	}
	if err := client.Request(t.Context(), appwire.MethodTurnSteer, s1.steer("fresh-s1"), nil); err != nil {
		t.Fatalf("steer s1 after reading s1: %v", err)
	}
	if err := client.Request(t.Context(), appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: s1.ref, Name: "renamed-s1"}, nil); err != nil {
		t.Fatalf("rename s1 after reading s1: %v", err)
	}
	s1.mu.Lock()
	s1Renames := s1.renames
	s1.mu.Unlock()
	if s1Renames != 1 {
		t.Fatalf("rename s1 reached daemon %d times, want 1", s1Renames)
	}
	var s2SteerErr, s2RenameErr appwire.WireError
	if err := client.Request(t.Context(), appwire.MethodTurnSteer, s2.steer("still-stale-s2"), nil); !errors.As(err, &s2SteerErr) || s2SteerErr.Code != appwire.CodeUnavailable {
		t.Fatalf("reading s1 lifted forced-stop steer fence on s2: %v", err)
	}
	if err := client.Request(t.Context(), appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: s2.ref, Name: "still-stale-s2"}, nil); !errors.As(err, &s2RenameErr) || s2RenameErr.Code != appwire.CodeUnavailable {
		t.Fatalf("reading s1 lifted forced-stop rename fence on s2: %v", err)
	}
	s2.mu.Lock()
	s2RenamesBefore := s2.renames
	s2.mu.Unlock()
	if s2RenamesBefore != 0 {
		t.Fatalf("fenced rename reached daemon on s2 (%d times)", s2RenamesBefore)
	}

	// Once s2 itself is read, s2's controls return too.
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: s2.ref}); err != nil {
		t.Fatalf("read s2 after resume: %v", err)
	}
	if err := client.Request(t.Context(), appwire.MethodTurnSteer, s2.steer("fresh-s2"), nil); err != nil {
		t.Fatalf("steer s2 after reading s2: %v", err)
	}
	if err := client.Request(t.Context(), appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: s2.ref, Name: "renamed-s2"}, nil); err != nil {
		t.Fatalf("rename s2 after reading s2: %v", err)
	}
	s2.mu.Lock()
	s2RenamesAfter := s2.renames
	s2.mu.Unlock()
	if s2RenamesAfter != 1 {
		t.Fatalf("rename s2 reached daemon %d times, want 1", s2RenamesAfter)
	}
}
