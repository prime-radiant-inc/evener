package hubtest

import (
	"context"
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
// without a daemon. One long-lived child per slot per test binary takes each
// requested session livelock on demand, keeps every lock until the test
// binary's TestMain stops it, and answers with its own PID and start time.
// Repeated (stateDir, sessionID) keys within a slot reuse the cached reply, so
// a fixture never needs its own process. Fixtures that must distinguish two
// owners give them different slots.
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
	stdin io.WriteCloser
	enc   *json.Encoder
	dec   *json.Decoder
	done  chan struct{}
	stop  context.CancelFunc
}

type peerSlot struct {
	child   *peerChild
	replies map[string]peerReply
}

var peerState struct {
	sync.Mutex
	root  string
	slots map[int]*peerSlot
}

// init runs in the test binary's helper child, re-executed from the test
// binary itself. It acquires each requested session livelock, keeps every
// lock until the parent closes stdin, and answers with its identity.
func init() {
	if os.Getenv(peerHelperEnv) != "1" {
		return
	}
	started := peerStartTimestamp()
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

func stopPeerSlotLocked(slot *peerSlot) {
	if slot == nil || slot.child == nil {
		return
	}
	child := slot.child
	_ = child.stdin.Close()
	child.stop()
	<-child.done
	slot.child = nil
	slot.replies = nil
}

// alive reports whether the slot's helper child still owns its livelocks.
func (c *peerChild) alive() bool {
	if c == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// StopPeerChild ends every slot's helper child and waits for each. TestMain
// calls it after m.Run on every normal pass or failure exit.
func StopPeerChild() {
	peerState.Lock()
	defer peerState.Unlock()
	for _, slot := range peerState.slots {
		stopPeerSlotLocked(slot)
	}
	peerState.slots = nil
	if peerState.root != "" {
		_ = os.RemoveAll(peerState.root)
		peerState.root = ""
	}
}

// ReleasePeerIdentitySlot ends a dedicated slot's helper child, waits for it,
// and clears its cached replies, so the OS releases every livelock it held and
// the next identity request on that slot lazily starts a fresh child. Other
// slots keep their long-lived children.
func ReleasePeerIdentitySlot(slotID int) {
	peerState.Lock()
	defer peerState.Unlock()
	slot := peerState.slots[slotID]
	if slot == nil {
		return
	}
	stopPeerSlotLocked(slot)
	delete(peerState.slots, slotID)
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

func peerSlotLocked(slot int) *peerSlot {
	if peerState.slots == nil {
		peerState.slots = map[int]*peerSlot{}
	}
	state := peerState.slots[slot]
	if state == nil {
		state = &peerSlot{}
		peerState.slots[slot] = state
	}
	return state
}

func startPeerChildLocked(slot *peerSlot) {
	if slot.child != nil {
		return
	}
	// A new child is a new owner, so replies cached for a previous child
	// no longer describe the slot. The context lives for the child, not the
	// test that first uses a slot: the default child is package-long.
	slot.replies = nil
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Env = append(os.Environ(), peerHelperEnv+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		panic(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		panic(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		panic(err)
	}
	child := &peerChild{
		stdin: stdin,
		enc:   json.NewEncoder(stdin),
		dec:   json.NewDecoder(stdout),
		done:  make(chan struct{}),
		stop:  cancel,
	}
	slot.child = child
	go func() {
		_ = cmd.Wait()
		close(child.done)
	}()
}

func peerRoundTrip(child *peerChild, dir, id string) (peerReply, error) {
	if err := child.enc.Encode(peerRequest{StateDir: dir, SessionID: id}); err != nil {
		return peerReply{}, err
	}
	var reply peerReply
	if err := child.dec.Decode(&reply); err != nil {
		return peerReply{}, err
	}
	return reply, nil
}

// peerIdentityLocked returns the slot child's identity for one (stateDir,
// sessionID), asking that child to take the session's livelock on first use.
// The same key within one live child returns the cached reply. A child that
// has exited is replaced, and a request that races its exit is retried once
// on the fresh child; a reply that reports a livelock conflict still panics.
func peerIdentityLocked(dir, id string, slotID int) peerReply {
	slot := peerSlotLocked(slotID)
	key := dir + "\x00" + id
	if slot.child != nil && slot.child.alive() {
		if reply, ok := slot.replies[key]; ok {
			return reply
		}
	} else if slot.child != nil {
		stopPeerSlotLocked(slot)
	}
	startPeerChildLocked(slot)
	reply, err := peerRoundTrip(slot.child, dir, id)
	if err != nil {
		stopPeerSlotLocked(slot)
		startPeerChildLocked(slot)
		reply, err = peerRoundTrip(slot.child, dir, id)
		if err != nil {
			panic(err)
		}
	}
	if reply.Error != "" {
		panic(reply.Error)
	}
	if slot.replies == nil {
		slot.replies = map[string]peerReply{}
	}
	slot.replies[key] = reply
	return reply
}

// PeerIdentity returns slot 0's helper child PID and start time for one
// (stateDir, sessionID), acquiring that session's livelock on first use.
func PeerIdentity(stateDir, sessionID string) (int, time.Time) {
	return PeerIdentitySlot(stateDir, sessionID, 0)
}

// PeerIdentitySlot returns the given slot's helper child PID and start time
// for one (stateDir, sessionID), acquiring that session's livelock on first
// use. Distinct slots are distinct owners.
func PeerIdentitySlot(stateDir, sessionID string, slot int) (int, time.Time) {
	peerState.Lock()
	defer peerState.Unlock()
	reply := peerIdentityLocked(stateDir, sessionID, slot)
	return reply.PID, reply.Started
}

// WithPeerIdentity gives a synthetic roster entry slot 0's real process
// identity, so the production dial verifier runs unchanged. The livelock key
// is the entry's owner instance when it has one, else its session, else its
// thread.
func WithPeerIdentity(entry rendezvous.Entry) rendezvous.Entry {
	return WithPeerIdentitySlot(entry, 0)
}

// WithPeerIdentitySlot is WithPeerIdentity for a fixture that must present a
// specific owner slot. Distinct slots are distinct owners.
func WithPeerIdentitySlot(entry rendezvous.Entry, slot int) rendezvous.Entry {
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
	reply := peerIdentityLocked(entry.StateDir, id, slot)
	entry.PID = reply.PID
	entry.StartedAt = reply.Started
	return entry
}
