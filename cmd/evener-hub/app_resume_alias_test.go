package hub

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/httpguard"
	"primeradiant.com/evener/rendezvous"
)

func TestResumeUsesRetainedCurrentSessionAndReservesAliases(t *testing.T) {
	for _, recreated := range []bool{false, true} {
		t.Run(map[bool]string{false: "same hub", true: "recreated hub"}[recreated], func(t *testing.T) {
			root := t.TempDir()
			locks, err := hubcore.NewPersistentResumeLocks(root)
			if err != nil {
				t.Fatal(err)
			}
			aliases := []string{"a-stable", "z-current"}
			finish := locks.BeginForceStop(aliases)
			if _, err := locks.PersistForceStop(aliases, "z-current", daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			if err := locks.ConfirmForceStop("z-current"); err != nil {
				t.Fatal(err)
			}
			finish.Finish(true)
			if recreated {
				locks, err = hubcore.NewPersistentResumeLocks(root)
				if err != nil {
					t.Fatal(err)
				}
			}
			cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks}
			writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 4242, SessionID: "z-current", ThreadID: "z-current", WorkspaceRef: "local:a-stable"})
			reached := errors.New("launcher observed")
			var launches atomic.Int32
			cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
				launches.Add(1)
				if req.SessionID != "z-current" {
					t.Errorf("launched superseded alias %q", req.SessionID)
				}
				for _, id := range aliases {
					lock := locks.For(id)
					if lock.TryLock() {
						lock.Unlock()
						t.Errorf("resume did not reserve alias %s", id)
					}
				}
				return rendezvous.Entry{}, reached
			}}
			// Both real lifecycle calls exercise their shared ownership reservation.
			var wg sync.WaitGroup
			for _, id := range aliases {
				wg.Go(func() {
					_, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:" + id})
					if err == nil {
						t.Error("launcher failure lost")
					}
				})
			}
			wg.Wait()
			if launches.Load() != 2 {
				t.Fatalf("launcher calls=%d", launches.Load())
			}
		})
	}
}

// TestModelSetFoldsThePickAcrossAliasResolution pins the cold fold's pick
// threading through ownership resolution: the pick enters the hub on the
// workspace alias, while the session the resume settles on is the alias's
// current target, so the launch must name that target and carry the pick — a
// resume that started the target on its saved model would silently drop the
// pick. The fixture rides the rendezvous workspace alias, the durable
// evidence a hub resolves without any lock-store state. The recovery-fenced
// alias shape stays in TestResumeUsesRetainedCurrentSessionAndReservesAliases,
// where the explicit resume re-admits it; the fold's automatic resume must
// refuse that fence.
func TestModelSetFoldsThePickAcrossAliasResolution(t *testing.T) {
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: hubcore.NewResumeLocks()}
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 4242, SessionID: "z-current", ThreadID: "z-current", WorkspaceRef: "local:a-stable"})
	launched := make(chan hubcore.ResumeRequest, 1)
	cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		launched <- req
		return rendezvous.Entry{}, errors.New("launcher observed")
	}}
	if _, err := hubThreadAutoResumeWithModel(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:a-stable"}, "work/house-model"); err == nil {
		t.Fatal("resume succeeded, want the launcher's refusal")
	}
	var req hubcore.ResumeRequest
	select {
	case req = <-launched:
	default:
		t.Fatal("the resume never launched")
	}
	if req.SessionID != "z-current" {
		t.Errorf("launch session=%q, want the alias-resolved current session z-current", req.SessionID)
	}
	if req.Provider != "work" || req.ModelOverride != "work/house-model" || req.Resolved.Effective.Model != "work/house-model" {
		t.Errorf("alias resume lost the model pick: provider=%q override=%q effective=%q", req.Provider, req.ModelOverride, req.Resolved.Effective.Model)
	}
}

func TestResumeMissingMarkerUsesDurableRecoveryTarget(t *testing.T) {
	for _, recreated := range []bool{false, true} {
		for _, multiple := range []bool{false, true} {
			t.Run(map[bool]string{false: "same", true: "recreated"}[recreated]+map[bool]string{false: " single", true: " aliases"}[multiple], func(t *testing.T) {
				root := t.TempDir()
				locks, err := hubcore.NewPersistentResumeLocks(root)
				if err != nil {
					t.Fatal(err)
				}
				aliases := []string{"a-stable"}
				if multiple {
					aliases = append(aliases, "z-current")
				}
				target := "a-stable"
				if multiple {
					target = "z-current"
				}
				finish := locks.BeginForceStop(aliases)
				if _, err := locks.PersistForceStop(aliases, target, daemonprocess.Target{}); err != nil {
					t.Fatal(err)
				}
				if err := locks.ConfirmForceStop(target); err != nil {
					t.Fatal(err)
				}
				finish.Finish(true)
				if recreated {
					locks, err = hubcore.NewPersistentResumeLocks(root)
					if err != nil {
						t.Fatal(err)
					}
				}
				called := false
				cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks, Spawner: &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
					called = true
					want := "a-stable"
					if multiple {
						want = "z-current"
					}
					if req.SessionID != want {
						t.Errorf("resume target=%s want=%s", req.SessionID, want)
					}
					return rendezvous.Entry{}, errors.New("launcher observed")
				}}}
				for _, alias := range aliases {
					called = false
					_, err = hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:" + alias})
					if err == nil {
						t.Fatal("expected launcher error")
					}
					if !called {
						t.Fatalf("alias %s did not launch: %v", alias, err)
					}
				}

				if !locks.RecoveryState("a-stable").ResumeRequired {
					t.Fatal("failed resume cleared recovery")
				}
			})
		}
	}
}

func TestConcurrentAliasResumeSpawnsOneCurrentDaemon(t *testing.T) {
	var current string
	cfg, id, calls := parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadList, func(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
			return appwire.ThreadListResponse{Data: []appwire.Thread{{ID: current, SessionID: current, Source: "local", Status: appwire.ThreadStatus{Type: "idle"}, Evener: appwire.EvenerThread{Ref: "local:" + current, InstanceID: current}}}}, nil
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: current, SessionID: current, Source: "local", Status: appwire.ThreadStatus{Type: "idle"}, Evener: appwire.EvenerThread{Ref: params.Ref, InstanceID: current}}}, nil
		})
	})
	current = id
	cfg.Roster = hubcore.NewRoster(cfg.RunDir, &hubcore.StatusProber{}).SetProcessAlive(func(int) bool { return false })
	stable := "stable-workspace"
	root := t.TempDir()
	locks, err := hubcore.NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ResumeLocks = locks
	cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) { return nil, daemonprocess.ErrExited })
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 106, StartedAt: time.Now().Add(-365 * 24 * time.Hour), SessionID: current, ThreadID: current, WorkspaceRef: "local:" + stable})
	if err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + stable}, nil); err != nil {
		t.Fatal(err)
	}
	entries, err := rendezvous.ListStrict(cfg.RunDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expired crash marker retained: %v %v", entries, err)
	}
	// Recreate authority after force stop's refresh removed the expired marker.
	cfg.ResumeLocks, err = hubcore.NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}

	original := cfg.Spawner
	entered := make(chan struct{})
	var enterOnce sync.Once
	release := make(chan struct{})
	cfg.Spawner = &fakeRPCSpawner{resume: func(ctx context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		for _, alias := range []string{stable, current} {
			lock := cfg.ResumeLocks.For(alias)
			if lock.TryLock() {
				lock.Unlock()
				t.Errorf("launcher did not reserve %s", alias)
			}
		}
		enterOnce.Do(func() { close(entered) })
		<-release
		entry, err := original.Resume(ctx, req)
		if err == nil {
			entry.WorkspaceRef = "local:" + stable
			writeRendezvous(t, cfg.RunDir, entry)
		}
		return entry, err
	}}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	first := dialHubRPC(t, hub)
	defer first.Close()
	second := dialHubRPC(t, hub)
	defer second.Close()
	if _, err := first.Initialize(t.Context(), appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Initialize(t.Context(), appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() {
		_, err := appwiretest.ThreadResume(t.Context(), first, appwire.ThreadResumeParams{Ref: "local:" + stable})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("first resume did not launch: %v", err)
	}
	go func() {
		_, err := appwiretest.ThreadResume(t.Context(), second, appwire.ThreadResumeParams{Ref: "local:" + current})
		done <- err
	}()
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 1 {
		t.Fatalf("resume launches=%d", *calls)
	}
	for _, alias := range []string{stable, current} {
		if cfg.ResumeLocks.RecoveryState(alias).ResumeRequired {
			t.Fatalf("successful resume retained recovery for %s", alias)
		}
	}
	// Normal daemon shutdown removes its marker after recovery completed. Both
	// identities must remain resumable without recreating the hub's lock registry.
	for _, alias := range []string{stable, current} {
		if err := rendezvous.Remove(cfg.RunDir, 106); err != nil {
			t.Fatal(err)
		}
		if _, err := appwiretest.ThreadResume(t.Context(), first, appwire.ThreadResumeParams{Ref: "local:" + alias}); err != nil {
			t.Fatalf("resume after marker removal through %s: %v", alias, err)
		}
	}
	if *calls != 3 {
		t.Fatalf("repeated markerless launches=%d", *calls)
	}

}

func TestResumeRejectsConflictingRetainedTranscriptIdentities(t *testing.T) {
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: hubcore.NewResumeLocks()}
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 101, SessionID: "first-current", ThreadID: "first-current", WorkspaceRef: "local:stable"})
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 102, SessionID: "second-current", ThreadID: "second-current", WorkspaceRef: "local:stable"})
	cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
		t.Error("ambiguous transcript reached launcher")
		return rendezvous.Entry{}, errors.New("launcher observed")
	}}
	if _, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:stable"}); err == nil {
		t.Fatal("ambiguous retained transcripts accepted")
	}
}

func TestResumeIgnoresOnlyVerifiedExitedTranscriptClaims(t *testing.T) {
	for _, oldState := range []string{"exited", "unverified", "live"} {
		t.Run(oldState+" old and live current", func(t *testing.T) {
			cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: hubcore.NewResumeLocks()}
			// A previous force-stop and Resume obligation is already cleared. A later
			// daemon clear keeps the workspace alias but advances its current transcript.
			finish := cfg.ResumeLocks.BeginForceStop([]string{"stable", "old"})
			if _, err := cfg.ResumeLocks.PersistForceStop([]string{"stable", "old"}, "old", daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			finish.Finish(true)
			if err := cfg.ResumeLocks.ExplicitResumeCompleted("stable", cfg.ResumeLocks.RecoveryState("stable").Epoch); err != nil {
				t.Fatal(err)
			}
			cfg.ResumeLocks.RecordResolvedSession("stable", "old", cfg.ResumeLocks.RecoveryState("stable").Epoch)
			writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 101, SessionID: "old", ThreadID: "old", WorkspaceRef: "local:stable"})
			writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 102, SessionID: "current", ThreadID: "current", WorkspaceRef: "local:stable"})
			cfg.DaemonProcesses = forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
				if target.PID == 101 {
					if oldState == "unverified" {
						return nil, errors.New("unverified identity")
					}
					if oldState == "exited" {
						return nil, daemonprocess.ErrExited
					}
				}
				return &forceStopProcess{events: new([]string)}, nil
			})
			called := false
			cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
				called = true
				if req.SessionID != "current" {
					t.Errorf("launched %q", req.SessionID)
				}
				return rendezvous.Entry{}, errors.New("launcher observed")
			}}
			if _, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:stable"}); err == nil {
				t.Fatal("expected launcher error or refusal")
			}
			if called != (oldState == "exited") {
				t.Fatalf("launch=%v old state=%s", called, oldState)
			}
		})
	}
}

func TestResumeRejectsTargetRedirectedByNewerRecovery(t *testing.T) {
	root := t.TempDir()
	locks, err := hubcore.NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	finish := locks.BeginForceStop([]string{"A", "B"})
	if _, err := locks.PersistForceStop([]string{"A", "B"}, "A", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	finish = locks.BeginForceStop([]string{"A", "C"})
	if _, err := locks.PersistForceStop([]string{"A", "C"}, "C", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	locks, err = hubcore.NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks, Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
		t.Error("superseded recovery target reached launcher")
		return rendezvous.Entry{}, errors.New("launcher observed")
	}}}
	if _, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:B"}); err == nil {
		t.Fatal("redirected old target accepted")
	}
	for _, alias := range []string{"A", "B", "C"} {
		if !locks.RecoveryState(alias).ResumeRequired {
			t.Fatalf("failed resume cleared %s", alias)
		}
	}
}

func TestResumeUsesDurableTargetWhenAllRetainedClaimsExited(t *testing.T) {
	root := t.TempDir()
	locks, err := hubcore.NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	finish := locks.BeginForceStop([]string{"stable", "current"})
	if _, err := locks.PersistForceStop([]string{"stable", "current"}, "current", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	if err := locks.ConfirmForceStop("current"); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	locks, err = hubcore.NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks, DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) { return nil, daemonprocess.ErrExited })}
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 101, SessionID: "old", ThreadID: "old", WorkspaceRef: "local:stable"})
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 102, SessionID: "current", ThreadID: "current", WorkspaceRef: "local:stable"})
	called := false
	cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		called = true
		if req.SessionID != "current" {
			t.Errorf("launched %q", req.SessionID)
		}
		return rendezvous.Entry{}, errors.New("launcher observed")
	}}
	if _, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:stable"}); err == nil {
		t.Fatal("expected launcher error")
	}
	if !called {
		t.Fatal("persisted current target did not reach launcher")
	}
}

func TestAliasResumeHonorsRequestedAndResolvedDeletionFences(t *testing.T) {
	for _, deletedTarget := range []bool{false, true} {
		t.Run(map[bool]string{false: "requested alias", true: "resolved target"}[deletedTarget], func(t *testing.T) {
			stable, current := hubtest.SessionID(t), hubtest.SessionID(t)
			store, err := hubcore.NewDeletionStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			deleted := stable
			if deletedTarget {
				deleted = current
			}
			if _, err := store.Begin(filepath.Base(hubtest.ProjectDir(t, t.TempDir(), "deleted")), []hubcore.DeletionTarget{{Ref: "local:" + deleted, ThreadID: deleted}}); err != nil {
				t.Fatal(err)
			}
			cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: hubcore.NewResumeLocks(), DeletionStore: store}
			writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 101, SessionID: current, ThreadID: current, WorkspaceRef: "local:" + stable})
			launches := 0
			cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
				launches++
				return rendezvous.Entry{}, errors.New("deleted session reached launcher")
			}}
			_, err = hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:" + stable})
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("deletion fence error=%v", err)
			}
			data, ok := wire.Data.(appwire.ErrorData)
			if !ok || data.MutationOutcome != appwire.MutationOutcomeTargetDeleted {
				t.Errorf("deletion outcome=%#v", wire.Data)
			}
			if launches != 0 {
				t.Fatalf("deleted target launch count=%d", launches)
			}
		})
	}
}

// TestExplicitResumeSiblingAliasDeletionFencesOwnershipGroup is the group half
// of TestAliasResumeHonorsRequestedAndResolvedDeletionFences: the fence names
// a THIRD alias in the resolved ownership group, neither the requested ref nor
// the resolved target. A fence check covering only those two lets the resume
// launch into a deleted group, so once every resolved alias is locked the
// whole group must be validated before live-owner reuse or launching.
func TestExplicitResumeSiblingAliasDeletionFencesOwnershipGroup(t *testing.T) {
	stable, current, sibling := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Begin(filepath.Base(hubtest.ProjectDir(t, t.TempDir(), "deleted")), []hubcore.DeletionTarget{{Ref: "local:" + sibling, ThreadID: sibling}}); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: hubcore.NewResumeLocks(), DeletionStore: store}
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 101, SessionID: current, ThreadID: sibling, WorkspaceRef: "local:" + stable})
	launches := 0
	cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
		launches++
		return rendezvous.Entry{}, errors.New("sibling-deleted group reached launcher")
	}}
	_, err = hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:" + stable})
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("sibling deletion fence error=%v", err)
	}
	data, ok := wire.Data.(appwire.ErrorData)
	if !ok || data.MutationOutcome != appwire.MutationOutcomeTargetDeleted {
		t.Errorf("deletion outcome=%#v", wire.Data)
	}
	if launches != 0 {
		t.Fatalf("sibling-deleted group launch count=%d", launches)
	}
}

func TestCompletedResumeMappingDefersToCurrentIdentity(t *testing.T) {
	for _, newerRecovery := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh marker", true: "newer recovery"}[newerRecovery], func(t *testing.T) {
			locks := hubcore.NewResumeLocks()
			finish := locks.BeginForceStop([]string{"stable", "B"})
			if _, err := locks.PersistForceStop([]string{"stable", "B"}, "B", daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			finish.Finish(true)
			epoch := locks.RecoveryState("stable").Epoch
			if err := locks.ExplicitResumeCompleted("stable", epoch); err != nil {
				t.Fatal(err)
			}
			locks.RecordResolvedSession("stable", "B", epoch)
			cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks}
			if newerRecovery {
				finish := locks.BeginForceStop([]string{"B", "C"})
				if _, err := locks.PersistForceStop([]string{"B", "C"}, "C", daemonprocess.Target{}); err != nil {
					t.Fatal(err)
				}
				finish.Finish(true)
			} else {
				writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 101, ThreadID: "B", SessionID: "C"})
			}
			launches := 0
			cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
				launches++
				if req.SessionID != "C" {
					t.Errorf("remembered B overrode current target: %s", req.SessionID)
				}
				return rendezvous.Entry{}, errors.New("launcher observed")
			}}
			if _, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:stable"}); err == nil {
				t.Fatal("expected launcher error or newer recovery refusal")
			}
			want := 1
			if newerRecovery {
				want = 0
			}
			if launches != want {
				t.Fatalf("launches=%d want=%d", launches, want)
			}
		})
	}
}

func TestResumeConflictingRefSessionChecksDeletionIdentities(t *testing.T) {
	for _, distinctTarget := range []bool{false, true} {
		for _, deletedIdentity := range []string{"ref", "session", "target"} {
			t.Run(map[bool]string{false: "direct ", true: "redirected "}[distinctTarget]+deletedIdentity, func(t *testing.T) {
				refID, sessionID := hubtest.SessionID(t), hubtest.SessionID(t)
				targetID := sessionID
				if distinctTarget {
					targetID = hubtest.SessionID(t)
				}
				deleted := map[string]string{"ref": refID, "session": sessionID, "target": targetID}[deletedIdentity]
				store, err := hubcore.NewDeletionStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.Begin(filepath.Base(hubtest.ProjectDir(t, t.TempDir(), "deleted")), []hubcore.DeletionTarget{{Ref: "local:" + deleted, ThreadID: deleted}}); err != nil {
					t.Fatal(err)
				}
				cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: hubcore.NewResumeLocks(), DeletionStore: store}
				writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 101, ThreadID: sessionID, SessionID: targetID, WorkspaceRef: "local:" + refID})
				launches := 0
				cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
					launches++
					return rendezvous.Entry{}, errors.New("deleted session reached launcher")
				}}
				_, err = hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:" + refID, Session: sessionID})
				var wire appwire.WireError
				if !errors.As(err, &wire) {
					t.Fatalf("deletion error=%v", err)
				}
				data, ok := wire.Data.(appwire.ErrorData)
				if !ok || data.MutationOutcome != appwire.MutationOutcomeTargetDeleted {
					t.Errorf("deletion outcome=%#v", wire.Data)
				}
				if launches != 0 {
					t.Fatalf("deleted identity reached launcher %d times", launches)
				}
			})
		}
	}
}

func completedRecoveryForTest(t *testing.T, locks *hubcore.ResumeLocks, aliases []string, requestedID, persistedTarget, resolvedTarget string) {
	t.Helper()
	finish := beginForceStopRecoveryForTest(t, locks, aliases, persistedTarget)
	finish.Finish(true)
	epoch := locks.RecoveryState(requestedID).Epoch
	if err := locks.ExplicitResumeCompleted(requestedID, epoch); err != nil {
		t.Fatal(err)
	}
	locks.RecordResolvedSession(requestedID, resolvedTarget, epoch)
}

type resumeDeletionFenceCase struct {
	name    string
	entry   rendezvous.Entry
	deleted string
	params  appwire.ThreadResumeParams
}

// A deletion fence naming the requested alias, the resolved target, or a
// sibling alias in the resolved ownership group must refuse the resume before
// live-owner reuse or launching. A fence check covering only the requested ref
// and resolved target lets the resume launch into a deleted group, so once
// every resolved alias is locked the whole group is validated.
func TestResumeDeletionFenceRefusals(t *testing.T) {
	stable, current, sibling := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	rows := []resumeDeletionFenceCase{
		{
			name:    "requested alias",
			entry:   rendezvous.Entry{PID: 101, SessionID: current, ThreadID: current, WorkspaceRef: "local:" + stable},
			deleted: stable,
			params:  appwire.ThreadResumeParams{Ref: "local:" + stable},
		},
		{
			name:    "resolved target",
			entry:   rendezvous.Entry{PID: 101, SessionID: current, ThreadID: current, WorkspaceRef: "local:" + stable},
			deleted: current,
			params:  appwire.ThreadResumeParams{Ref: "local:" + stable},
		},
		{
			name:    "ownership group sibling alias",
			entry:   rendezvous.Entry{PID: 101, SessionID: current, ThreadID: sibling, WorkspaceRef: "local:" + stable},
			deleted: sibling,
			params:  appwire.ThreadResumeParams{Ref: "local:" + stable},
		},
	}
	for _, distinctTarget := range []bool{false, true} {
		for _, deletedIdentity := range []string{"ref", "session", "target"} {
			refID, sessionID := hubtest.SessionID(t), hubtest.SessionID(t)
			targetID := sessionID
			if distinctTarget {
				targetID = hubtest.SessionID(t)
			}
			rows = append(rows, resumeDeletionFenceCase{
				name:    map[bool]string{false: "direct ", true: "redirected "}[distinctTarget] + deletedIdentity,
				entry:   rendezvous.Entry{PID: 101, ThreadID: sessionID, SessionID: targetID, WorkspaceRef: "local:" + refID},
				deleted: map[string]string{"ref": refID, "session": sessionID, "target": targetID}[deletedIdentity],
				params:  appwire.ThreadResumeParams{Ref: "local:" + refID, Session: sessionID},
			})
		}
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			store, err := hubcore.NewDeletionStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Begin(filepath.Base(hubtest.ProjectDir(t, t.TempDir(), "deleted")), []hubcore.DeletionTarget{{Ref: "local:" + tc.deleted, ThreadID: tc.deleted}}); err != nil {
				t.Fatal(err)
			}
			cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: hubcore.NewResumeLocks(), DeletionStore: store}
			writeRendezvous(t, cfg.RunDir, tc.entry)
			launches := 0
			cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
				launches++
				return rendezvous.Entry{}, errors.New("deleted session reached launcher")
			}}
			_, err = hubThreadResume(t.Context(), cfg, nil, tc.params)
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("deletion fence error=%v", err)
			}
			data, ok := wire.Data.(appwire.ErrorData)
			if !ok || data.MutationOutcome != appwire.MutationOutcomeTargetDeleted {
				t.Errorf("deletion outcome=%#v", wire.Data)
			}
			if launches != 0 {
				t.Fatalf("deleted target launch count=%d", launches)
			}
		})
	}
}

type resumeCompletedStep struct {
	aliases         []string
	requested       string
	persistedTarget string
	resolvedTarget  string
}

type resumePendingStep struct {
	aliases     []string
	target      string
	deferFinish bool
}

type resumeCompletedRecoveryCase struct {
	name           string
	persistent     bool
	completed      []resumeCompletedStep
	pending        []resumePendingStep
	entries        []rendezvous.Entry
	controller     func(daemonprocess.Target) (daemonprocess.Process, error)
	checkUnchanged []string
	verify         func(t *testing.T, locks *hubcore.ResumeLocks)
	ref            string
}

func TestResumeCompletedRecoveryRefusals(t *testing.T) {
	for _, tc := range []resumeCompletedRecoveryCase{
		{
			name:       "target redirected by newer recovery",
			persistent: true,
			pending: []resumePendingStep{
				{aliases: []string{"A", "B"}, target: "A"},
				{aliases: []string{"A", "C"}, target: "C"},
			},
			ref: "local:B",
			verify: func(t *testing.T, locks *hubcore.ResumeLocks) {
				for _, alias := range []string{"A", "B", "C"} {
					if !locks.RecoveryState(alias).ResumeRequired {
						t.Fatalf("failed resume cleared %s", alias)
					}
				}
			},
		},
		{
			name: "completed redirect cycle",
			completed: []resumeCompletedStep{
				{aliases: []string{"A"}, requested: "A", persistedTarget: "A", resolvedTarget: "B"},
				{aliases: []string{"B"}, requested: "B", persistedTarget: "B", resolvedTarget: "C"},
				{aliases: []string{"C"}, requested: "C", persistedTarget: "C", resolvedTarget: "A"},
			},
			ref: "local:A",
		},
		{
			name: "completed chain refuses stopped newer recovery",
			completed: []resumeCompletedStep{
				{aliases: []string{"A", "B"}, requested: "A", persistedTarget: "B", resolvedTarget: "B"},
				{aliases: []string{"B", "C"}, requested: "B", persistedTarget: "C", resolvedTarget: "C"},
			},
			pending:        []resumePendingStep{{aliases: []string{"C", "D"}, target: "D"}},
			ref:            "local:A",
			checkUnchanged: []string{"C"},
		},
		{
			name: "completed chain refuses stopping newer recovery",
			completed: []resumeCompletedStep{
				{aliases: []string{"A", "B"}, requested: "A", persistedTarget: "B", resolvedTarget: "B"},
				{aliases: []string{"B", "C"}, requested: "B", persistedTarget: "C", resolvedTarget: "C"},
			},
			pending:        []resumePendingStep{{aliases: []string{"C", "D"}, target: "D", deferFinish: true}},
			ref:            "local:A",
			checkUnchanged: []string{"C"},
		},
		{
			name: "completed self target does not override unresolved exited successor",
			completed: []resumeCompletedStep{
				{aliases: []string{"A", "B"}, requested: "A", persistedTarget: "B", resolvedTarget: "B"},
			},
			entries: []rendezvous.Entry{
				{PID: 101, SessionID: "B", ThreadID: "B", WorkspaceRef: "local:A"},
				{PID: 102, SessionID: "C", ThreadID: "C", WorkspaceRef: "local:B"},
			},
			controller: func(daemonprocess.Target) (daemonprocess.Process, error) {
				return nil, daemonprocess.ErrExited
			},
			ref: "local:A",
		},
		{
			name: "conflicting retained transcript identities",
			entries: []rendezvous.Entry{
				{PID: 101, SessionID: "first-current", ThreadID: "first-current", WorkspaceRef: "local:stable"},
				{PID: 102, SessionID: "second-current", ThreadID: "second-current", WorkspaceRef: "local:stable"},
			},
			ref: "local:stable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var locks *hubcore.ResumeLocks
			var err error
			if tc.persistent {
				locks, err = hubcore.NewPersistentResumeLocks(root)
			} else {
				locks = hubcore.NewResumeLocks()
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range tc.completed {
				completedRecoveryForTest(t, locks, step.aliases, step.requested, step.persistedTarget, step.resolvedTarget)
			}
			for _, step := range tc.pending {
				finish := beginForceStopRecoveryForTest(t, locks, step.aliases, step.target)
				if step.deferFinish {
					t.Cleanup(func() { finish.Finish(true) })
				} else {
					finish.Finish(true)
				}
			}
			if tc.persistent {
				locks, err = hubcore.NewPersistentResumeLocks(root)
				if err != nil {
					t.Fatal(err)
				}
			}
			cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks}
			if tc.controller != nil {
				cfg.DaemonProcesses = forceStopControllerFunc(tc.controller)
			}
			for _, entry := range tc.entries {
				writeRendezvous(t, cfg.RunDir, entry)
			}
			before := make(map[string]hubcore.SessionRecoveryState, len(tc.checkUnchanged))
			for _, alias := range tc.checkUnchanged {
				before[alias] = locks.RecoveryState(alias)
			}
			launches := 0
			cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
				launches++
				return rendezvous.Entry{}, errors.New("recovery refusal reached launcher")
			}}
			if _, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: tc.ref}); err == nil {
				t.Fatal("recovery refusal accepted")
			}
			if launches != 0 {
				t.Fatalf("recovery refusal reached launcher %d times", launches)
			}
			for _, alias := range tc.checkUnchanged {
				after := locks.RecoveryState(alias)
				if !after.ResumeRequired || after.Epoch != before[alias].Epoch || after.Stopping != before[alias].Stopping {
					t.Fatalf("old chain changed newer recovery for %s: before=%+v after=%+v", alias, before[alias], after)
				}
			}
			if tc.verify != nil {
				tc.verify(t, locks)
			}
		})
	}
}

func TestResumeTraversesTwoCompletedRecoveryCycles(t *testing.T) {
	a, b, c := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	endpoints := make(map[string]string)
	for _, id := range []string{b, c} {
		daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
		thread := appwire.Thread{ID: id, SessionID: id, Source: "local", Status: appwire.ThreadStatus{Type: "idle"}, Evener: appwire.EvenerThread{Ref: "local:" + id, InstanceID: id}}
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadList, func(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
			return appwire.ThreadListResponse{Data: []appwire.Thread{thread}}, nil
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: thread}, nil
		})
		server := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
		t.Cleanup(server.Close)
		endpoints[id] = "ws" + strings.TrimPrefix(server.URL, "http")
	}
	locks, err := hubcore.NewPersistentResumeLocks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks}
	cfg.Roster = hubcore.NewRoster(cfg.RunDir, &hubcore.StatusProber{})
	cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
		return &forceStopProcess{events: new([]string)}, nil
	})
	launches := 0
	cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		launches++
		want := c
		if launches == 1 {
			want = b
		}
		if req.SessionID != want {
			return rendezvous.Entry{}, fmt.Errorf("launched superseded transcript %s, want %s", req.SessionID, want)
		}
		if launches == 3 {
			for _, alias := range []string{a, b, c} {
				lock := locks.For(alias)
				if lock.TryLock() {
					lock.Unlock()
					t.Errorf("traversed alias %s was not reserved", alias)
				}
			}
		}
		entry := rendezvous.Entry{PID: 103, SessionID: req.SessionID, ThreadID: req.SessionID, Protocol: appwire.ProtocolVersion, Endpoint: endpoints[req.SessionID], SourceID: "local", StartedAt: time.Now()}
		writeRendezvous(t, cfg.RunDir, entry)
		return entry, nil
	}}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	for _, pair := range [][2]string{{a, b}, {b, c}} {
		// Clear advances the daemon's transcript and stable workspace identity.
		writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 101, SessionID: pair[1], ThreadID: pair[1], WorkspaceRef: "local:" + pair[0], StartedAt: time.Now()})
		if err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + pair[0]}, nil); err != nil {
			t.Fatal(err)
		}
		if err := rendezvous.Remove(cfg.RunDir, 101); err != nil {
			t.Fatal(err)
		}
		client := dialHubRPC(t, hub)
		if _, err := client.Initialize(t.Context(), appwire.InitializeParams{}); err != nil {
			t.Fatal(err)
		}
		_, err := appwiretest.ThreadResume(t.Context(), client, appwire.ThreadResumeParams{Ref: "local:" + pair[0]})
		client.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := rendezvous.Remove(cfg.RunDir, 103); err != nil {
			t.Fatal(err)
		}
	}
	client := dialHubRPC(t, hub)
	defer client.Close()
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := appwiretest.ThreadResume(t.Context(), client, appwire.ThreadResumeParams{Ref: "local:" + a}); err != nil {
		t.Fatal(err)
	}
	if launches != 3 {
		t.Fatalf("resume launches=%d", launches)
	}
}

func TestResumeRejectsCompletedRedirectCycle(t *testing.T) {
	locks := hubcore.NewResumeLocks()
	for _, pair := range [][2]string{{"A", "B"}, {"B", "C"}, {"C", "A"}} {
		finish := locks.BeginForceStop([]string{pair[0]})
		if _, err := locks.PersistForceStop([]string{pair[0]}, pair[0], daemonprocess.Target{}); err != nil {
			t.Fatal(err)
		}
		finish.Finish(true)
		epoch := locks.RecoveryState(pair[0]).Epoch
		if err := locks.ExplicitResumeCompleted(pair[0], epoch); err != nil {
			t.Fatal(err)
		}
		locks.RecordResolvedSession(pair[0], pair[1], epoch)
	}
	launches := 0
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks, Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
		launches++
		return rendezvous.Entry{}, errors.New("cyclic target reached launcher")
	}}}
	if _, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:A"}); err == nil {
		t.Fatal("completed redirect cycle accepted")
	}
	if launches != 0 {
		t.Fatalf("cycle reached launcher %d times", launches)
	}
}

func TestResumeCompletedChainRefusesNewPendingRecovery(t *testing.T) {
	for _, stopping := range []bool{false, true} {
		t.Run(map[bool]string{false: "stopped", true: "stopping"}[stopping], func(t *testing.T) {
			locks := hubcore.NewResumeLocks()
			for _, pair := range [][2]string{{"A", "B"}, {"B", "C"}} {
				finish := locks.BeginForceStop([]string{pair[0], pair[1]})
				if _, err := locks.PersistForceStop([]string{pair[0], pair[1]}, pair[1], daemonprocess.Target{}); err != nil {
					t.Fatal(err)
				}
				finish.Finish(true)
				epoch := locks.RecoveryState(pair[0]).Epoch
				if err := locks.ExplicitResumeCompleted(pair[0], epoch); err != nil {
					t.Fatal(err)
				}
				locks.RecordResolvedSession(pair[0], pair[1], epoch)
			}
			finish := locks.BeginForceStop([]string{"C", "D"})
			if _, err := locks.PersistForceStop([]string{"C", "D"}, "D", daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			if stopping {
				defer finish.Finish(true)
			} else {
				finish.Finish(true)
			}
			before := locks.RecoveryState("C")
			launches := 0
			cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks, Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
				launches++
				return rendezvous.Entry{}, errors.New("pending chained recovery reached launcher")
			}}}
			if _, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:A"}); err == nil {
				t.Fatal("new pending recovery accepted through old chain")
			}
			if launches != 0 {
				t.Fatalf("pending recovery reached launcher %d times", launches)
			}
			after := locks.RecoveryState("C")
			if !after.ResumeRequired || after.Epoch != before.Epoch || after.Stopping != before.Stopping {
				t.Fatalf("old chain changed newer recovery: before=%+v after=%+v", before, after)
			}
		})
	}
}

func TestResumeCompletedChainPreservesConnectionAdmission(t *testing.T) {
	locks := hubcore.NewResumeLocks()
	for _, pair := range [][2]string{{"A", "B"}, {"B", "C"}} {
		finish := locks.BeginForceStop([]string{pair[0], pair[1]})
		if _, err := locks.PersistForceStop([]string{pair[0], pair[1]}, pair[1], daemonprocess.Target{}); err != nil {
			t.Fatal(err)
		}
		finish.Finish(true)
		epoch := locks.RecoveryState(pair[0]).Epoch
		if err := locks.ExplicitResumeCompleted(pair[0], epoch); err != nil {
			t.Fatal(err)
		}
		locks.RecordResolvedSession(pair[0], pair[1], epoch)
	}
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks}
	stale := admitSessionConnection(t.Context(), cfg)
	finish := locks.BeginForceStop([]string{"C"})
	if _, err := locks.PersistForceStop([]string{"C"}, "C", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	epoch := locks.RecoveryState("C").Epoch
	if err := locks.ExplicitResumeCompleted("C", epoch); err != nil {
		t.Fatal(err)
	}
	locks.RecordResolvedSession("C", "C", epoch)
	launches := 0
	cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		launches++
		if req.SessionID != "C" {
			t.Errorf("target=%s", req.SessionID)
		}
		return rendezvous.Entry{}, errors.New("launcher observed")
	}}
	if _, err := hubThreadResume(stale, cfg, nil, appwire.ThreadResumeParams{Ref: "local:A"}); err == nil {
		t.Fatal("stale connection admitted through completed chain")
	}
	if launches != 0 {
		t.Fatalf("stale connection launches=%d", launches)
	}
	if _, err := hubThreadResume(admitSessionConnection(t.Context(), cfg), cfg, nil, appwire.ThreadResumeParams{Ref: "local:A"}); err == nil {
		t.Fatal("expected launcher error")
	}
	if launches != 1 {
		t.Fatalf("fresh connection launches=%d", launches)
	}
}

type aliasRecoveryDaemon struct {
	*fixtureExitProcess
	server  *httptest.Server
	session atomic.Value
	entry   rendezvous.Entry

	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
}

func (d *aliasRecoveryDaemon) Kill() error {
	d.CloseEndpoint()
	return d.fixtureExitProcess.Kill()
}

// CloseEndpoint closes the listener and every served connection, so the
// daemon's endpoint stops answering the way a crashed daemon's does —
// httptest.Server.Close alone leaves hijacked connections open.
func (d *aliasRecoveryDaemon) CloseEndpoint() {
	d.connsMu.Lock()
	for conn := range d.conns {
		_ = conn.Close()
	}
	d.connsMu.Unlock()
	d.server.Close()
}

// startAliasRecoveryDaemon
func startAliasRecoveryDaemon(t *testing.T, sessionID, workspaceID string) *aliasRecoveryDaemon {
	t.Helper()
	command := exec.CommandContext(t.Context(), "cat")
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	fixture := &aliasRecoveryDaemon{fixtureExitProcess: &fixtureExitProcess{input: input, command: command}}
	fixture.session.Store(sessionID)
	t.Cleanup(func() {
		_ = input.Close()
		if command.ProcessState == nil {
			_ = command.Wait()
		}
	})
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	thread := func() appwire.Thread {
		id := fixture.session.Load().(string)
		return appwire.Thread{ID: id, SessionID: id, Source: "local", Status: appwire.ThreadStatus{Type: "idle"}, Evener: appwire.EvenerThread{Ref: "local:" + id, InstanceID: id}}
	}
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadList, func(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		return appwire.ThreadListResponse{Data: []appwire.Thread{thread()}}, nil
	})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: thread()}, nil
	})
	// A real daemon refuses requests without its own token. Without that check,
	// a replacement given a dead daemon's port would answer for its entry.
	token := rand.Text()
	fixture.conns = make(map[net.Conn]struct{})
	// The server records its hijacked connections (ConnState sees every
	// hijack) so Kill and CloseEndpoint can close them the way a real
	// daemon's death does — httptest.Server.Close leaves hijacked
	// connections open.
	fixture.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !httpguard.HubTokenAuthorized(token, r.Header.Get("Authorization")) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		daemon.ServeWebSocket(w, r)
	}))
	fixture.server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			fixture.connsMu.Lock()
			fixture.conns[conn] = struct{}{}
			fixture.connsMu.Unlock()
		}
	}
	fixture.server.Start()
	t.Cleanup(fixture.server.Close)
	// Close the fixture's served connections at cleanup even when the test
	// never kills the daemon: httptest.Server.Close leaves hijacked
	// connections open, so without this the upgraded sockets outlive the
	// test.
	t.Cleanup(fixture.CloseEndpoint)
	fixture.entry = rendezvous.Entry{PID: command.Process.Pid, SessionID: sessionID, ThreadID: sessionID, WorkspaceRef: "local:" + workspaceID, Protocol: appwire.ProtocolVersion, Endpoint: "ws" + strings.TrimPrefix(fixture.server.URL, "http"), SourceID: "local", HubToken: token, StartedAt: time.Now()}
	return fixture
}

func TestRepeatedRecoveryReclaimsSupersededMarkersAndRetainsPendingGroups(t *testing.T) {
	for _, clearTranscript := range []bool{true, false} {
		t.Run(map[bool]string{true: "clear to a new transcript", false: "stop the same transcript"}[clearTranscript], func(t *testing.T) {
			a, b, c := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
			cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: hubcore.NewResumeLocks()}
			cfg.Roster = hubcore.NewRoster(cfg.RunDir, &hubcore.StatusProber{})
			initial := startAliasRecoveryDaemon(t, b, a)
			writeRendezvous(t, cfg.RunDir, initial.entry)
			var mu sync.Mutex
			daemons := map[int]*aliasRecoveryDaemon{initial.entry.PID: initial}
			current := initial
			cfg.DaemonProcesses = forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
				mu.Lock()
				defer mu.Unlock()
				daemon := daemons[target.PID]
				if daemon == nil {
					return nil, errors.New("unknown fixture process")
				}
				if daemon.command.ProcessState != nil {
					return nil, daemonprocess.ErrExited
				}
				return daemon, nil
			})
			launches := 0
			cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
				daemon := startAliasRecoveryDaemon(t, req.SessionID, req.SessionID)
				mu.Lock()
				launches++
				current = daemon
				daemons[daemon.entry.PID] = daemon
				mu.Unlock()
				writeRendezvous(t, cfg.RunDir, daemon.entry)
				return daemon.entry, nil
			}}
			hub := newHubRPCTestServer(t, cfg)
			defer hub.Close()
			connect := func() *appwire.Client {
				client := dialHubRPC(t, hub)
				t.Cleanup(func() { _ = client.Close() })
				if _, err := client.Initialize(t.Context(), appwire.InitializeParams{}); err != nil {
					t.Fatal(err)
				}
				return client
			}
			client := connect()
			if err := client.Request(t.Context(), appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: "local:" + a}, nil); err != nil {
				t.Fatal(err)
			}
			client = connect()
			if _, err := appwiretest.ThreadResume(t.Context(), client, appwire.ThreadResumeParams{Ref: "local:" + a}); err != nil {
				t.Fatal(err)
			}
			if clearTranscript {
				mu.Lock()
				current.session.Store(c)
				current.entry.SessionID = c
				current.entry.ThreadID = c
				current.entry.WorkspaceRef = "local:" + b
				entry := current.entry
				mu.Unlock()
				writeRendezvous(t, cfg.RunDir, entry)
			}
			if err := client.Request(t.Context(), appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: "local:" + b}, nil); err != nil {
				t.Fatal(err)
			}
			before := cfg.ResumeLocks.RecoveryState(b)
			if !clearTranscript {
				if _, err := appwiretest.ThreadResume(t.Context(), client, appwire.ThreadResumeParams{Ref: "local:" + a}); err == nil {
					t.Fatal("stale connection crossed newer stop")
				}
				client = connect()
				if _, err := appwiretest.ThreadResume(t.Context(), client, appwire.ThreadResumeParams{Ref: "local:" + a}); err == nil {
					t.Error("older alias acknowledged a different pending group")
				}
				mu.Lock()
				got := launches
				mu.Unlock()
				if got != 1 {
					t.Errorf("older alias spawned through newer group: launches=%d", got)
				}
				after := cfg.ResumeLocks.RecoveryState(b)
				if !after.ResumeRequired || before.Epoch != after.Epoch {
					t.Fatalf("older alias changed pending recovery: before=%+v after=%+v", before, after)
				}
			}
			client = connect()
			if _, err := appwiretest.ThreadResume(t.Context(), client, appwire.ThreadResumeParams{Ref: "local:" + b}); err != nil {
				t.Fatal(err)
			}
			if _, err := appwiretest.ThreadResume(t.Context(), client, appwire.ThreadResumeParams{Ref: "local:" + a}); err != nil {
				t.Fatalf("retained crash markers blocked completed alias: %v", err)
			}
			mu.Lock()
			got := launches
			target := current.entry.SessionID
			livePID := current.entry.PID
			mu.Unlock()
			want := b
			if clearTranscript {
				want = c
			}
			if got != 2 || target != want {
				t.Fatalf("launches=%d target=%s want=%s", got, target, want)
			}
			entries, err := rendezvous.ListStrict(cfg.RunDir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("superseded crash markers were not reclaimed: entries=%v err=%v", entries, err)
			}
			if entries[0].PID != livePID {
				t.Fatalf("reclaimed marker list kept PID %d, want the live daemon %d", entries[0].PID, livePID)
			}
			if cfg.ResumeLocks.RecoveryState(want).ResumeRequired {
				t.Fatal("successful owning-session recovery left target fenced")
			}
		})
	}
}

func TestCompletedSelfTargetDoesNotOverrideUnresolvedExitedSuccessor(t *testing.T) {
	locks := hubcore.NewResumeLocks()
	finish := locks.BeginForceStop([]string{"A", "B"})
	if _, err := locks.PersistForceStop([]string{"A", "B"}, "B", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	epoch := locks.RecoveryState("A").Epoch
	if err := locks.ExplicitResumeCompleted("A", epoch); err != nil {
		t.Fatal(err)
	}
	locks.RecordResolvedSession("A", "B", epoch)
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks, DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) { return nil, daemonprocess.ErrExited })}
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 101, SessionID: "B", ThreadID: "B", WorkspaceRef: "local:A"})
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: 102, SessionID: "C", ThreadID: "C", WorkspaceRef: "local:B"})
	launches := 0
	cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
		launches++
		return rendezvous.Entry{}, errors.New("superseded transcript reached launcher")
	}}
	if _, err := hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:A"}); err == nil {
		t.Fatal("unresolved exited successor accepted")
	}
	if launches != 0 {
		t.Fatalf("completed self-target launched superseded B %d times", launches)
	}
}

func TestFailedForceStopPreservesCompletedRoutingAfterMarkerRemoval(t *testing.T) {
	locks := hubcore.NewResumeLocks()
	finish := locks.BeginForceStop([]string{"stable", "current"})
	if _, err := locks.PersistForceStop([]string{"stable", "current"}, "current", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	epoch := locks.RecoveryState("stable").Epoch
	if err := locks.ExplicitResumeCompleted("stable", epoch); err != nil {
		t.Fatal(err)
	}
	locks.RecordResolvedSession("stable", "current", epoch)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks, DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
		cancel()
		return nil, daemonprocess.ErrExited
	})}
	entry := rendezvous.Entry{PID: 101, SessionID: "current", ThreadID: "current", WorkspaceRef: "local:stable"}
	writeRendezvous(t, cfg.RunDir, entry)
	if err := forceStopThread(ctx, cfg, appwire.ThreadForceStopParams{Ref: "local:stable"}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop error=%v", err)
	}
	if err := rendezvous.Remove(cfg.RunDir, entry.PID); err != nil {
		t.Fatal(err)
	}
	launches := 0
	cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		launches++
		if req.SessionID != "current" {
			t.Errorf("launched superseded target %q", req.SessionID)
		}
		return rendezvous.Entry{}, errors.New("launcher observed")
	}}
	for _, alias := range []string{"stable", "current"} {
		_, _ = hubThreadResume(t.Context(), cfg, nil, appwire.ThreadResumeParams{Ref: "local:" + alias})
	}
	if launches != 2 {
		t.Fatalf("failed stop lost completed routing: launches=%d", launches)
	}
}
