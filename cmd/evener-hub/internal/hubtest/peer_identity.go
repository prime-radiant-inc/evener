package hubtest

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/rendezvous"
)

// The peer helper gives synthetic roster entries a real process identity
// without a daemon. One long-lived child per test binary takes each requested
// session livelock on demand, keeps every lock until the test binary's
// TestMain stops it, and answers with its own PID and start time. Repeated
// (stateDir, sessionID) keys reuse the cached reply, so a fixture never needs
// its own process.
const peerHelperEnv = "EVENER_HUBTEST_PEER_HELPER"

type peerRequest struct {
	StateDir  string `json:"state_dir"`
	SessionID string `json:"session_id"`
}

type peerReply struct {
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
	Error   string    `json:"error,omitempty"`
}

type peerChild struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	enc   *json.Encoder
	dec   *json.Decoder
}

var peerState struct {
	sync.Mutex
	root    string
	child   *peerChild
	replies map[string]peerReply
}

// init runs in the test binary's single helper child, re-executed from the
// test binary itself. It acquires each requested session livelock, keeps
// every lock until the parent closes stdin, and answers with its identity.
func init() {
	if os.Getenv(peerHelperEnv) != "1" {
		return
	}
	started := time.Now().UTC()
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	var releases []func()
	for {
		var req peerRequest
		if err := dec.Decode(&req); err != nil {
			break
		}
		release, applied, err := schema.AcquireSessionLivelock(req.StateDir, req.SessionID)
		if err != nil || !applied {
			_ = enc.Encode(peerReply{Error: fmt.Sprintf("acquire session livelock: applied=%v err=%v", applied, err)})
			continue
		}
		releases = append(releases, release)
		if err := enc.Encode(peerReply{PID: os.Getpid(), Started: started}); err != nil {
			break
		}
	}
	for _, release := range releases {
		release()
	}
	os.Exit(0)
}

// StopPeerChild ends the test binary's helper child and waits for it. TestMain
// calls it after m.Run on every normal pass or failure exit.
func StopPeerChild() {
	peerState.Lock()
	defer peerState.Unlock()
	if child := peerState.child; child != nil {
		_ = child.stdin.Close()
		_ = child.cmd.Process.Kill()
		_, _ = child.cmd.Process.Wait()
		peerState.child = nil
	}
	peerState.replies = nil
	if peerState.root != "" {
		_ = os.RemoveAll(peerState.root)
		peerState.root = ""
	}
}

func peerStateRootLocked() string {
	if peerState.root == "" {
		root, err := os.MkdirTemp("", "evener-hubtest-peer-identity")
		if err != nil {
			panic(err)
		}
		peerState.root = root
	}
	return peerState.root
}

func startPeerChildLocked() {
	if peerState.child != nil {
		return
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), peerHelperEnv+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		panic(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		panic(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		panic(err)
	}
	peerState.child = &peerChild{
		cmd:   cmd,
		stdin: stdin,
		enc:   json.NewEncoder(stdin),
		dec:   json.NewDecoder(stdout),
	}
}

// peerIdentityLocked returns the child's identity for one (stateDir,
// sessionID), asking the child to take that session's livelock on first use.
// The same key always returns the cached reply.
func peerIdentityLocked(dir, id string) peerReply {
	key := dir + "\x00" + id
	if reply, ok := peerState.replies[key]; ok {
		return reply
	}
	startPeerChildLocked()
	child := peerState.child
	if err := child.enc.Encode(peerRequest{StateDir: dir, SessionID: id}); err != nil {
		panic(err)
	}
	var reply peerReply
	if err := child.dec.Decode(&reply); err != nil {
		panic(err)
	}
	if reply.Error != "" {
		panic(reply.Error)
	}
	if peerState.replies == nil {
		peerState.replies = map[string]peerReply{}
	}
	peerState.replies[key] = reply
	return reply
}

// PeerIdentity returns the helper child's PID and start time for one
// (stateDir, sessionID), acquiring that session's livelock on first use.
func PeerIdentity(stateDir, sessionID string) (int, time.Time) {
	peerState.Lock()
	defer peerState.Unlock()
	reply := peerIdentityLocked(stateDir, sessionID)
	return reply.PID, reply.Started
}

// WithPeerIdentity gives a synthetic roster entry the helper child's real
// process identity, so the production dial verifier runs unchanged. The
// livelock key is the entry's owner instance when it has one, else its
// session, else its thread.
func WithPeerIdentity(entry rendezvous.Entry) rendezvous.Entry {
	id := entry.InstanceID
	if id == "" {
		id = entry.SessionID
	}
	if id == "" {
		id = entry.ThreadID
	}
	if id == "" {
		id = "test-session"
		entry.SessionID = id
	}
	peerState.Lock()
	defer peerState.Unlock()
	if strings.TrimSpace(entry.StateDir) == "" {
		entry.StateDir = peerStateRootLocked()
	}
	reply := peerIdentityLocked(entry.StateDir, id)
	entry.PID = reply.PID
	entry.StartedAt = reply.Started
	return entry
}
