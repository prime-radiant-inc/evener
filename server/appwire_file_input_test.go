package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestAppWireFileInputInitializeAdvertises pins the Introduce-time
// advertisement: a daemon that accepts file items and serves
// evener/mutation/status says so in Initialize.
func TestAppWireFileInputInitializeAdvertises(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	client := dialServerAppWire(t, srv)
	features := client.Features()
	if !features.FileInput {
		t.Error("Initialize features do not advertise FileInput")
	}
	if !features.MutationStatusV1 {
		t.Error("Initialize features do not advertise MutationStatusV1")
	}
}

// TestAppWireFileInputCapabilityFollowsWiring pins the thread capability gate:
// FileInput is advertised exactly when every input-bearing retry-safe seam is
// wired, mirroring SkillInput, so a daemon that cannot consume an upload never
// offers one.
func TestAppWireFileInputCapabilityFollowsWiring(t *testing.T) {
	bare := NewServer(ServerConfig{})
	setAppIdentity(t, bare, "local", "th_1")
	if caps := bare.appCapabilities("idle", false); caps.FileInput {
		t.Fatal("a server with no turn seams advertises FileInput")
	}
	wired := NewServer(ServerConfig{})
	setAppIdentity(t, wired, "local", "th_1")
	wired.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Start: func(appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			return appwire.TurnStartResponse{}, nil
		},
		Steer: func(appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
			return appwire.TurnSteerResponse{}, nil
		},
		Queue: func(appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
			return appwire.TurnQueueResponse{}, nil
		},
		Drain: func(appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
			return appwire.TurnDrainAsSteerResponse{}, nil
		},
	})
	if caps := wired.appCapabilities("idle", false); !caps.FileInput {
		t.Fatal("a fully wired server does not advertise FileInput")
	}
}

// fileItem is one composer upload as it arrives on the wire.
func fileItem() appwire.InputItem {
	return appwire.InputItem{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: []byte("a,b\n"), Metadata: map[string]string{"marker": "1"}}
}

// TestAppWireFileInputRejectsUnwiredTurnMutations pins the per-endpoint gate:
// every input-bearing turn mutation refuses a file item when its own seam is
// unwired, with the typed unsupported-input error and no dispatch.
func TestAppWireFileInputRejectsUnwiredTurnMutations(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	input := []appwire.InputItem{{Type: "text", Text: "see this"}, fileItem()}

	t.Run("turn/start", func(t *testing.T) {
		_, err := srv.handleAppTurnStart(context.Background(), appwire.TurnStartParams{
			Ref:                "local:th_1",
			ClientMutationID:   "file-start",
			ExpectedInstanceID: "th_1",
			Input:              input,
		})
		if got := wireErrorOf(t, err).Code; got != appwire.CodeInvalidParams {
			t.Fatalf("turn/start file input error code = %v, want %v", got, appwire.CodeInvalidParams)
		}
	})
	t.Run("turn/steer", func(t *testing.T) {
		_, err := srv.handleAppTurnSteer(context.Background(), appwire.TurnSteerParams{
			Ref:                "local:th_1",
			ClientMutationID:   "file-steer",
			ExpectedInstanceID: "th_1",
			Input:              input,
		})
		if got := wireErrorOf(t, err).Code; got != appwire.CodeInvalidParams {
			t.Fatalf("turn/steer file input error code = %v, want %v", got, appwire.CodeInvalidParams)
		}
	})
	t.Run("turn/queue", func(t *testing.T) {
		_, err := srv.handleAppTurnQueue(context.Background(), appwire.TurnQueueParams{
			Ref:                "local:th_1",
			ClientMutationID:   "file-queue",
			ExpectedInstanceID: "th_1",
			Input:              input,
		})
		if got := wireErrorOf(t, err).Code; got != appwire.CodeInvalidParams {
			t.Fatalf("turn/queue file input error code = %v, want %v", got, appwire.CodeInvalidParams)
		}
	})
	t.Run("turn/drainAsSteer", func(t *testing.T) {
		_, err := srv.handleAppTurnDrainAsSteer(context.Background(), appwire.TurnDrainAsSteerParams{
			Ref:                "local:th_1",
			ClientMutationID:   "file-drain",
			ExpectedInstanceID: "th_1",
			Input:              input,
		})
		if got := wireErrorOf(t, err).Code; got != appwire.CodeInvalidParams {
			t.Fatalf("turn/drainAsSteer file input error code = %v, want %v", got, appwire.CodeInvalidParams)
		}
	})
}

// TestAppWireFileInputReachesWiredTurnStart pins the other half: when the
// endpoint is wired, the same file item reaches the seam instead of being
// refused.
func TestAppWireFileInputReachesWiredTurnStart(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	reached := false
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Start: func(appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			reached = true
			return appwire.TurnStartResponse{}, nil
		},
	})
	if _, err := srv.handleAppTurnStart(context.Background(), appwire.TurnStartParams{
		Ref:                "local:th_1",
		ClientMutationID:   "file-start-wired",
		ExpectedInstanceID: "th_1",
		Input:              []appwire.InputItem{fileItem()},
	}); err != nil {
		t.Fatalf("turn/start with file input on a wired server: %v", err)
	}
	if !reached {
		t.Fatal("the wired start seam never ran for a file-only input")
	}
}

// TestAppWireMutationStatusReturnsReceipts pins evener/mutation/status over
// the wire: the named mutations settle from the target's own answer, and the
// 64-id cap is enforced.
func TestAppWireMutationStatusReturnsReceipts(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetClientMutationStatusFunc(func(ids []string) []appwire.MutationReceipt {
		var out []appwire.MutationReceipt
		for _, id := range ids {
			if id != "cm-known" {
				continue
			}
			out = append(out, appwire.MutationReceipt{
				ClientMutationID: id,
				ThreadID:         "th_1",
				Disposition:      appwire.MutationDispositionApplied,
			})
		}
		return out
	})
	client := dialServerAppWire(t, srv)

	var response appwire.MutationStatusResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{
		Ref:               "local:th_1",
		ThreadID:          "th_1",
		ClientMutationIDs: []string{"cm-known", "cm-unknown"},
	}, &response); err != nil {
		t.Fatalf("evener/mutation/status: %v", err)
	}
	if len(response.Receipts) != 1 || response.Receipts[0].ClientMutationID != "cm-known" {
		t.Fatalf("receipts = %+v, want only the known mutation", response.Receipts)
	}
	if response.Receipts[0].Disposition != appwire.MutationDispositionApplied {
		t.Errorf("disposition = %q, want applied", response.Receipts[0].Disposition)
	}

	over := make([]string, appwire.MaxMutationStatusClientIDs+1)
	for i := range over {
		over[i] = "cm"
	}
	err := client.Request(context.Background(), appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{
		Ref:               "local:th_1",
		ClientMutationIDs: over,
	}, &response)
	if got := wireErrorOf(t, err).Code; got != appwire.CodeInvalidParams {
		t.Fatalf("over-cap status error code = %v, want %v", got, appwire.CodeInvalidParams)
	}
}

// TestAppWireMutationStatusEmptyReceiptsSerializesAsArray pins the answer a
// reconnect settles against when the session knows none of the named
// mutations: receipts serializes as [] and never null.
func TestAppWireMutationStatusEmptyReceiptsSerializesAsArray(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetClientMutationStatusFunc(func([]string) []appwire.MutationReceipt { return nil })

	response, err := srv.handleAppMutationStatus(context.Background(), appwire.MutationStatusParams{
		Ref:               "local:th_1",
		ThreadID:          "th_1",
		ClientMutationIDs: []string{"cm-unknown"},
	})
	if err != nil {
		t.Fatalf("handleAppMutationStatus: %v", err)
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal mutation status response: %v", err)
	}
	if got, want := string(encoded), `{"receipts":[]}`; got != want {
		t.Fatalf("mutation status response = %s, want %s", got, want)
	}
}

// TestAppWireQueueFileCountsPassThrough pins the queue projection: the
// daemon publishes the session's per-entry file counts verbatim, and omits the
// key entirely when every queued entry has no files.
func TestAppWireQueueFileCountsPassThrough(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")

	srv.mu.Lock()
	srv.appEnvelope.Queue = appwire.QueueState{Revision: 2, Preview: []string{"a", "b"}, FileCounts: []int{1, 0}}
	srv.mu.Unlock()
	if got := srv.appThread().Evener.Queue.FileCounts; len(got) != 2 || got[0] != 1 || got[1] != 0 {
		t.Fatalf("thread queue file counts = %v, want [1 0]", got)
	}

	srv.mu.Lock()
	srv.appEnvelope.Queue = appwire.QueueState{Revision: 3, Preview: []string{"a"}}
	srv.mu.Unlock()
	encoded, err := json.Marshal(srv.appThread())
	if err != nil {
		t.Fatalf("marshal thread: %v", err)
	}
	if strings.Contains(string(encoded), "fileCounts") {
		t.Fatalf("a queue with no files still carries fileCounts: %s", encoded)
	}
}
