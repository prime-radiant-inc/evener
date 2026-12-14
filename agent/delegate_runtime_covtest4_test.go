package agent

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/sandbox"
)

// TestCovDelegatePermanentStartFailurePacket pins the direct packet-construction
// contract used by committed delegate start failure paths.
func TestCovDelegatePermanentStartFailurePacket(t *testing.T) {
	t.Parallel()
	finish := delegatePermanentStartFailure(nil, "test_reason")
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v, want %v", finish.outcome, delegatestore.OutcomeFailed)
	}
	if finish.reason != "test_reason" {
		t.Fatalf("reason = %q, want test_reason", finish.reason)
	}
	if finish.packet == nil || finish.packet.Kind != delegatestore.PacketTerminalError {
		t.Fatal("packet should be TerminalError")
	}

	// With error.
	finish = delegatePermanentStartFailure(errors.New("boom"), "construction_failed")
	if finish.reason != "construction_failed" {
		t.Fatalf("reason = %q", finish.reason)
	}
	// Verify message is the error text.
	var msg string
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal message: %v", err)
	}
	if msg != "boom" {
		t.Fatalf("message = %q, want boom", msg)
	}

	// Long error gets truncated.
	longErr := strings.Repeat("x", 600)
	finish = delegatePermanentStartFailure(errors.New(longErr), "too_long")
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg != strings.Repeat("x", 512) {
		t.Fatalf("truncated message = %q, want exactly 512 x characters", msg)
	}
}

// TestCovSandboxPolicyFromStableSnapshot covers sandboxPolicyFromStableSnapshot: nil snapshot, invalid mode, valid
// with/without network.
func TestCovSandboxPolicyFromStableSnapshot(t *testing.T) {
	t.Parallel()
	// nil snapshot — nil.
	if sandboxPolicyFromStableSnapshot(nil) != nil {
		t.Fatal("nil snapshot should return nil")
	}

	// Invalid mode — nil.
	policy := sandboxPolicyFromStableSnapshot(&delegatestore.SandboxSnapshot{Mode: "invalid_mode"})
	if policy != nil {
		t.Fatal("invalid mode should return nil")
	}

	for _, tc := range []struct {
		name string
		want sandbox.Mode
	}{
		{name: "off", want: sandbox.ModeOff},
		{name: "read-only", want: sandbox.ModeReadOnly},
		{name: "workspace-write", want: sandbox.ModeWorkspaceWrite},
		{name: "restricted", want: sandbox.ModeRestricted},
	} {
		policy = sandboxPolicyFromStableSnapshot(&delegatestore.SandboxSnapshot{Mode: tc.name})
		if policy == nil {
			t.Fatalf("mode %q returned nil", tc.name)
		}
		if policy.Mode != tc.want {
			t.Fatalf("mode %q restored as %v, want %v", tc.name, policy.Mode, tc.want)
		}
		if policy.Network != nil {
			t.Fatalf("mode %q supplied an unset network value: %v", tc.name, *policy.Network)
		}
	}

	// Valid mode with network=true.
	network := true
	policy = sandboxPolicyFromStableSnapshot(&delegatestore.SandboxSnapshot{Mode: "read-only", Network: &network})
	if policy == nil {
		t.Fatal("valid with network should return non-nil")
	}
	if policy.Mode != sandbox.ModeReadOnly {
		t.Fatalf("mode = %v, want %v", policy.Mode, sandbox.ModeReadOnly)
	}
	if policy.Network == nil || !*policy.Network {
		t.Fatal("network should be true")
	}

	// Valid mode with network=false.
	network = false
	policy = sandboxPolicyFromStableSnapshot(&delegatestore.SandboxSnapshot{Mode: "off", Network: &network})
	if policy == nil {
		t.Fatal("valid with network=false should return non-nil")
	}
	if policy.Network == nil || *policy.Network {
		t.Fatal("network should be false")
	}

	// All collection fields and the network pointer are copied rather than
	// sharing mutable snapshot storage.
	network = true
	snapshot := &delegatestore.SandboxSnapshot{
		Mode:               "workspace-write",
		Network:            &network,
		DenylistAdd:        []string{"/bin"},
		DenylistRemove:     []string{"/usr/bin/git"},
		ExtraWritableRoots: []string{"/tmp/write"},
		ExtraReadRoots:     []string{"/tmp/read"},
	}
	policy = sandboxPolicyFromStableSnapshot(snapshot)
	if policy == nil {
		t.Fatal("should return non-nil")
	}
	if policy.Mode != sandbox.ModeWorkspaceWrite {
		t.Fatalf("mode = %v, want %v", policy.Mode, sandbox.ModeWorkspaceWrite)
	}
	if len(policy.DenylistAdd) != 1 || policy.DenylistAdd[0] != "/bin" {
		t.Fatalf("denylist add: %+v", policy.DenylistAdd)
	}
	if len(policy.DenylistRemove) != 1 || policy.DenylistRemove[0] != "/usr/bin/git" {
		t.Fatalf("denylist remove: %+v", policy.DenylistRemove)
	}
	if len(policy.ExtraWritableRoots) != 1 || policy.ExtraWritableRoots[0] != "/tmp/write" {
		t.Fatalf("writable roots: %+v", policy.ExtraWritableRoots)
	}
	if len(policy.ExtraReadRoots) != 1 || policy.ExtraReadRoots[0] != "/tmp/read" {
		t.Fatalf("read roots: %+v", policy.ExtraReadRoots)
	}
	policy.DenylistAdd[0] = "/mutated"
	policy.DenylistRemove[0] = "/mutated"
	policy.ExtraWritableRoots[0] = "/mutated"
	policy.ExtraReadRoots[0] = "/mutated"
	*policy.Network = false
	if snapshot.DenylistAdd[0] != "/bin" || snapshot.DenylistRemove[0] != "/usr/bin/git" || snapshot.ExtraWritableRoots[0] != "/tmp/write" || snapshot.ExtraReadRoots[0] != "/tmp/read" || !*snapshot.Network {
		t.Fatalf("restored policy shares mutable storage with snapshot: snapshot=%+v", snapshot)
	}
}

// TestCovRestoreColdDelegateOwnerRuntime covers restoreColdDelegateOwnerRuntime: empty parentID path.
func TestCovRestoreColdDelegateOwnerRuntime_EmptyParentID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Empty parentID — returns s itself.
	got, err := s.restoreColdDelegateOwnerRuntime("")
	if err != nil {
		t.Fatalf("empty parentID: %v", err)
	}
	if got != s {
		t.Fatal("empty parentID should return the same session")
	}
}

// TestCovDescriptorProvenance covers descriptorProvenance.
func TestCovDescriptorProvenance(t *testing.T) {
	t.Parallel()
	// nil provenance — returns nil (Clone nil-safety).
	desc := delegatestore.Descriptor{}
	if descriptorProvenance(desc) != nil {
		t.Fatal("nil provenance should return nil")
	}

	// Non-nil provenance — returns a deep clone of every mutable field.
	desc.Provenance = &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_original", WatchGeneration: "generation_original"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_original"}},
		ChainTruncated: true,
	}
	got := descriptorProvenance(desc)
	if got == nil || !reflect.DeepEqual(got, desc.Provenance) {
		t.Fatalf("cloned provenance = %#v, want %#v", got, desc.Provenance)
	}
	got.WatchKeys[0].WatchID = "watch_mutated"
	got.Chain[0].DeliveryID = "delivery_mutated"
	got.ChainTruncated = false
	if desc.Provenance.WatchKeys[0].WatchID != "watch_original" || desc.Provenance.Chain[0].DeliveryID != "delivery_original" || !desc.Provenance.ChainTruncated {
		t.Fatalf("mutating cloned provenance changed descriptor: %#v", desc.Provenance)
	}
}

// TestCovResolveStableSharedTaskStore covers resolveStableSharedTaskStore: nil/empty guards.
func TestCovResolveStableSharedTaskStore(t *testing.T) {
	t.Parallel()
	// nil session — error.
	_, err := (*Session)(nil).resolveStableSharedTaskStore("owner_1")
	if err == nil {
		t.Fatal("nil session should return error")
	}

	// nil controller — error.
	s := &Session{}
	_, err = s.resolveStableSharedTaskStore("owner_1")
	if err == nil {
		t.Fatal("nil controller should return error")
	}

	// Empty ownerSessionID — error.
	s.delegateController = &delegateTreeController{}
	_, err = s.resolveStableSharedTaskStore("")
	if err == nil {
		t.Fatal("empty owner should return error")
	}
	_, err = s.resolveStableSharedTaskStore("  ")
	if err == nil {
		t.Fatal("whitespace owner should return error")
	}

	// Controller with no matching owner — error.
	_, err = s.resolveStableSharedTaskStore("owner_nonexistent")
	if err == nil || !strings.Contains(err.Error(), "not resident") {
		t.Fatalf("non-existent owner: %v", err)
	}
}

// TestCovDriveDelegateAttention_NilSession covers
// driveDelegateAttention nil guard.
func TestCovDriveDelegateAttention_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.driveDelegateAttention(nil) {
		t.Fatal("nil session should return false")
	}
}

// TestCovDriveDelegateAttention_NilSub covers with nil sub.
func TestCovDriveDelegateAttention_NilSub(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.driveDelegateAttention(nil) {
		t.Fatal("nil sub should return false")
	}
}

// TestCovDriveDelegateAttention_NilSubSession covers with sub having nil sess.
func TestCovDriveDelegateAttention_NilSubSession(t *testing.T) {
	t.Parallel()
	s := &Session{}
	sub := &subagent{}
	if s.driveDelegateAttention(sub) {
		t.Fatal("nil sub.sess should return false")
	}
}

// TestCovRestoreColdDelegateAttentionRuntime_NilSession covers
// restoreColdDelegateAttentionRuntime
// nil/empty guards.
func TestCovRestoreColdDelegateAttentionRuntime_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	_, _, err := s.restoreColdDelegateAttentionRuntime("dlg_1")
	if err == nil {
		t.Fatal("nil session should return error")
	}
}

// TestCovRestoreColdDelegateAttentionRuntime_EmptyDelegateID covers
// the empty delegateID guard.
func TestCovRestoreColdDelegateAttentionRuntime_EmptyDelegateID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	_, _, err := s.restoreColdDelegateAttentionRuntime("")
	if err == nil {
		t.Fatal("empty delegateID should return error")
	}
}

// TestCovEmitDelegateUpdate_WithRows covers forwarding a stable update
// to the root callback when the delegate owner runtime is not resident.
func TestCovEmitDelegateUpdate_WithRows(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 24, 20, 30, 0, 0, time.UTC)
	var forwarded []events.SessionEvent
	s := &Session{
		clock:              agenttest.NewFakeClockAt(now),
		delegateController: &delegateTreeController{rootSessionID: "root-session"},
		cfg: SessionConfig{spawn: spawnConfig{
			descendantEvent: func(event events.SessionEvent) { forwarded = append(forwarded, event) },
		}},
	}
	originalProvenance := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "watch_1", WatchGeneration: "wg_1"}},
		Chain:     []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_1"}},
	}
	s.emitDelegateUpdate(delegateUpdatePlan{
		rows: []delegateSnapshot{
			{
				id:        "dlg_remote",
				lifecycle: delegateLifecycleIdle,
				phase:     delegatestore.PhaseClosed,
				resumable: true,
				revision:  9,
				lastOutcome: &delegatestore.Outcome{
					Status: delegatestore.OutcomeCompleted,
					Reason: "reported_result",
				},
				descriptor: delegatestore.Descriptor{
					OwnerSessionID:    "owner-remote",
					ChildSessionID:    "child-remote",
					TranscriptRef:     "local:child-remote",
					Task:              "inspect remote state",
					Description:       "remote delegate",
					AgentType:         "reviewer",
					ResolvedProfileID: "openai",
					ResolvedModel:     "gpt-5",
					Provenance:        originalProvenance,
				},
			},
		},
	})
	if len(forwarded) != 1 {
		t.Fatalf("forwarded events = %d, want 1", len(forwarded))
	}
	event := forwarded[0]
	if event.Kind != events.EventDelegateUpdated || event.SessionID != "owner-remote" || !event.Timestamp.Equal(now) {
		t.Fatalf("forwarded envelope = kind:%q session:%q timestamp:%v", event.Kind, event.SessionID, event.Timestamp)
	}
	wantData := events.DelegateUpdatedData{
		DelegateID: "dlg_remote", OwnerSessionID: "owner-remote", RootSessionID: "root-session",
		ChildSessionID: "child-remote", ChildRef: "local:child-remote", TranscriptRef: "local:child-remote", Type: "delegate",
		Lifecycle: "idle", Phase: "closed", Status: "idle", Outcome: "completed", Reason: "reported_result",
		Terminal: true, Resumable: true, ProjectionRevision: 9, Task: "inspect remote state",
		Description: "remote delegate", AgentType: "reviewer", ResolvedProfileID: "openai", ResolvedModel: "gpt-5", Model: "gpt-5",
	}
	gotData, ok := event.Data.(events.DelegateUpdatedData)
	if !ok || !reflect.DeepEqual(gotData, wantData) {
		t.Fatalf("forwarded data = %#v (%T), want %#v", event.Data, event.Data, wantData)
	}
	if event.Provenance == originalProvenance || !reflect.DeepEqual(event.Provenance, originalProvenance) {
		t.Fatalf("forwarded provenance = %#v, want independent clone of %#v", event.Provenance, originalProvenance)
	}
	event.Provenance.WatchKeys[0].WatchID = "mutated"
	event.Provenance.Chain[0].DeliveryID = "mutated"
	if originalProvenance.WatchKeys[0].WatchID != "watch_1" || originalProvenance.Chain[0].DeliveryID != "delivery_1" {
		t.Fatalf("forwarded provenance shares storage with descriptor: %#v", originalProvenance)
	}
}

// TestCovDelegateRestoreStat covers delegateRestoreStat: a method on Session.
func TestCovDelegateRestoreStat(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Non-existent file — error.
	_, err := s.delegateRestoreStat(t.TempDir() + "/nonexistent")
	if err == nil {
		t.Fatal("non-existent file should return error")
	}
}

// TestCovDelegateRestoreReadFile covers delegateRestoreReadFile: a method on Session.
func TestCovDelegateRestoreReadFile(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Non-existent file — error.
	_, err := s.delegateRestoreReadFile(t.TempDir() + "/nonexistent")
	if err == nil {
		t.Fatal("non-existent file should return error")
	}
}
