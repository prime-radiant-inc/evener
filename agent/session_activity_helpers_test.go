package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func newActivitySession(t *testing.T, missingDoc string) *Session {
	t.Helper()
	return newSession(t, withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), missingDoc),
	}))
}

func requireSessionActivityInvalidation(t *testing.T, stream <-chan events.SessionEvent, target, owner string, resource appwire.SessionActivityResource) {
	t.Helper()
	for {
		select {
		case event := <-stream:
			if payload, ok := event.Data.(events.SessionActivityChangedData); ok && payload.ThreadID == target && payload.SessionID == owner && slices.Contains(payload.Resources, resource) {
				if payload.Ref != bucketref.RefFor("", target) || event.SessionID == "" {
					t.Fatalf("invalid bridge routing: %+v", event)
				}
				return
			}
		default:
			t.Fatalf("missing %s invalidation target=%s owner=%s", resource, target, owner)
		}
	}
}

// dropSessionActivityIndexCache evicts this root's cached session-activity
// index so a retained read must reconstruct the journals from scratch. The
// key shape must stay in sync with the acquire sites in session_activity.go
// and session_activity_events.go.
func dropSessionActivityIndexCache(stateDir, rootID string) {
	key := stateDir + "\x00" + rootID
	sessionActivityIndexes.Lock()
	if cached := sessionActivityIndexes.entries[key]; cached != nil {
		delete(sessionActivityIndexes.entries, key)
		sessionActivityIndexes.order.Remove(cached.element)
	}
	sessionActivityIndexes.Unlock()
}

func liveAndRetainedDelegatePages(t *testing.T, s *Session) []appwire.SessionDelegatesResponse {
	t.Helper()
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())}
	live, err := s.ListActivityDelegates(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	// Drop only this test's disposable index to prove a fresh journal replay.
	dropSessionActivityIndexCache(s.stateDir, s.ID())
	retained, err := LoadSessionActivityDelegates(t.Context(), s.stateDir, s.ID(), params)
	if err != nil {
		t.Fatal(err)
	}
	return []appwire.SessionDelegatesResponse{live, retained}
}

func newSessionActivityChildJournal(t *testing.T, s *Session, delegateID string, at time.Time) (string, *jobstore.Store) {
	t.Helper()
	return newSessionActivityNestedJournal(t, s, delegateID, "", at)
}

// newSessionActivityNestedJournal admits delegateID under parentID, or under the
// root when parentID is empty, and opens its session's job journal.
func newSessionActivityNestedJournal(t *testing.T, s *Session, delegateID, parentID string, at time.Time) (string, *jobstore.Store) {
	t.Helper()
	descriptor := stableToolDescriptor(s, delegateID, parentID)
	controller := s.delegateController
	controller.mu.Lock()
	_, err := controller.appendLocked(delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: delegateID, TS: at, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}})
	controller.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	dir := jobsDir(s.stateDir, descriptor.ChildSessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.Open(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return descriptor.ChildSessionID, store
}

// realDelegateTree is a root session whose one delegate (parent) spawned one
// delegate of its own (grandchild), both run to completion: three sessions
// deep, built by the real delegate runtime. descendantEvents, when set, sees
// every event the tree's subagent sessions emit, as the daemon's AppWire
// bridge does.
type realDelegateTree struct {
	s                   *Session
	c                   *delegateTreeController
	parent              delegateResult
	parentRuntime       *Session
	grandchildID        string
	grandchildSessionID string
	grandchildRuntime   *Session
}

func newRealDelegateTree(t *testing.T, descendantEvents func(events.SessionEvent)) realDelegateTree {
	t.Helper()
	workspace := t.TempDir()
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 2, ForceRealIO: true, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true}}), withSteps(
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "spawn-grandchild", Name: "delegate", Arguments: json.RawMessage(`{"prompt":"grandchild activity task"}`), Type: "function"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("grandchild done") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("parent done") },
	))
	if descendantEvents != nil {
		s.SetDescendantEventFunc(descendantEvents)
	}
	one := 1
	parent := s.createDelegate(t.Context(), delegateArgs{Task: "spawn one grandchild", DelegationAllowance: &one})
	if parent.Err != nil {
		t.Fatal(parent.Err)
	}
	sub := s.subagents.get(parent.ChildSessionID)
	if sub == nil {
		t.Fatal("parent runtime not created")
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	testwait.Receive(t, "the scripted parent to finish", done)
	c := s.delegateController
	c.mu.Lock()
	parentRuntime := c.live[parent.DelegateID].runtime
	var grandchildID, grandchildSessionID string
	for id, aggregate := range c.durable {
		if aggregate.Descriptor.ParentDelegateID == parent.DelegateID {
			grandchildID = id
			grandchildSessionID = aggregate.Descriptor.ChildSessionID
		}
	}
	grandchildRuntime := c.live[grandchildID].runtime
	c.mu.Unlock()
	if grandchildID == "" || parentRuntime == nil || grandchildRuntime == nil {
		t.Fatal("script did not create a real two-level delegate graph")
	}
	childSub := parentRuntime.subagents.get(grandchildSessionID)
	childSub.mu.Lock()
	childDone := childSub.done
	childSub.mu.Unlock()
	testwait.Receive(t, "the scripted grandchild to finish", childDone)
	return realDelegateTree{s: s, c: c, parent: parent, parentRuntime: parentRuntime, grandchildID: grandchildID, grandchildSessionID: grandchildSessionID, grandchildRuntime: grandchildRuntime}
}

// releaseMiddle releases the settled middle subagent's runtime, and its
// grandchild's with it, through the real idle-release path.
func (tree realDelegateTree) releaseMiddle(t *testing.T) {
	t.Helper()
	claim := claimSettledIdleSubtree(t, tree.c, tree.parent.DelegateID, tree.parentRuntime, tree.grandchildRuntime)
	if err := tree.c.AbortRuntimeReclamation(claim); err != nil {
		t.Fatal(err)
	}
	if !tree.parentRuntime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("real idle subtree release refused")
	}
}
