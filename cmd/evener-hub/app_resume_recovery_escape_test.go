package hub

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

// The Medium RoboRev reported against resumeThreadLockedLaunch's ResumeRequired
// && !ExitConfirmed refusal: a hub that died between PersistForceStop and
// ConfirmForceStop left the requirement set with no way out — Resume (the only
// action that clears ResumeRequired) refused, force stop had no entry left to
// verify, and ConfirmForceStop was the only ExitConfirmed writer. These tests
// pin the discovery-based escape: with no live or unverified claim on any
// recovery alias the exit is proven, so Resume confirms it and proceeds; a
// live or unverifiable claim keeps the refusal.

// persistedUnconfirmedRecovery returns resume locks holding the authority a
// force stop persisted before the hub died — ResumeRequired set, exit never
// confirmed — plus the state root the authority is durable in.
func persistedUnconfirmedRecovery(t *testing.T, sessionID string) (*hubcore.ResumeLocks, string, daemonprocess.Target) {
	t.Helper()
	stateRoot := t.TempDir()
	locks, err := hubcore.NewPersistentResumeLocks(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	owner := daemonprocess.Target{PID: 4242, SessionID: sessionID, StateDir: t.TempDir(), StartedAt: time.Now().Round(0)}
	if _, err := locks.PersistForceStop([]string{sessionID}, sessionID, owner); err != nil {
		t.Fatal(err)
	}
	state := locks.RecoveryState(sessionID)
	if !state.ResumeRequired || state.ExitConfirmed {
		t.Fatalf("setup did not stage the persisted-unconfirmed state: %+v", state)
	}
	return locks, stateRoot, owner
}

// reloadedRecovery recreates the locks from disk — the escape's production
// scenario is a hub restart — and asserts the owner identity round-tripped:
// a broken Owner* tag or reload mapping would silently keep the refusal
// forever (the bug this series fixes) with every other assertion green.
func reloadedRecovery(t *testing.T, stateRoot string, sessionID string, want daemonprocess.Target) *hubcore.ResumeLocks {
	t.Helper()
	locks, err := hubcore.NewPersistentResumeLocks(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	owner, ok := locks.RecoveryOwner(sessionID)
	if !ok {
		t.Fatal("owner identity did not survive the restart")
	}
	if owner.PID != want.PID || owner.StateDir != want.StateDir || !owner.StartedAt.Equal(want.StartedAt) || owner.SessionID != want.SessionID {
		t.Fatalf("owner identity round-tripped incorrectly: got %+v, want %+v", owner, want)
	}
	return locks
}

func TestResumeConfirmsExitWhenRecoveryHasNoClaim(t *testing.T) {
	runDir := t.TempDir()
	roster := liveClaimRoster(runDir, &fakeProber{})
	sessionID := "stuck-owner"
	_, stateRoot, owner := persistedUnconfirmedRecovery(t, sessionID)
	locks := reloadedRecovery(t, stateRoot, sessionID, owner)
	spawned := false
	sentinel := errors.New("spawn sentinel")
	cfg := hubcore.WebConfig{
		Roster:      roster,
		ResumeLocks: locks,
		DaemonProcesses: forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
			// The persisted owner is verified gone — the Stop route's own
			// proof class — so the escape may confirm and proceed.
			return nil, daemonprocess.ErrExited
		}),
		Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			spawned = true
			return rendezvous.Entry{}, sentinel
		}},
	}
	_, err := hubThreadResume(context.Background(), cfg, nil, appwire.ThreadResumeParams{Session: sessionID})
	if !spawned {
		t.Fatalf("resume refused a replacement launch though discovery proves the owner exited: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), sentinel.Error()) {
		t.Fatalf("resume did not reach the spawner: %v", err)
	}
	if errors.Is(err, errResumeOwnerExitUnconfirmed) {
		t.Fatalf("claimless recovery still refused: %v", err)
	}
	if !cfg.ResumeLocks.RecoveryState(sessionID).ExitConfirmed {
		t.Fatal("claimless recovery exit was not confirmed")
	}
	restored, err := hubcore.NewPersistentResumeLocks(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !restored.RecoveryState(sessionID).ExitConfirmed {
		t.Fatal("exit confirmation did not reach durable storage")
	}
}

func TestResumeStillRefusesUnconfirmedExitWithLiveClaim(t *testing.T) {
	runDir := t.TempDir()
	sessionID := "claimed-owner"
	// A live but protocol-mismatched owner still claims the session: it cannot
	// be reused, and Resume must not spawn past it while its exit is
	// unconfirmed.
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 1001, SessionID: sessionID, ThreadID: sessionID, Protocol: "evener-appwire-v3", Endpoint: "ws://127.0.0.1:1/rpc"})
	roster := liveClaimRoster(runDir, &fakeProber{sessionID: sessionID, status: "active"})
	spawned := false
	cfg := hubcore.WebConfig{
		Roster:      roster,
		ResumeLocks: func() *hubcore.ResumeLocks { locks, _, _ := persistedUnconfirmedRecovery(t, sessionID); return locks }(),
		Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			spawned = true
			return rendezvous.Entry{}, errors.New("spawn sentinel")
		}},
	}
	_, err := hubThreadResume(context.Background(), cfg, nil, appwire.ThreadResumeParams{Session: sessionID})
	if spawned {
		t.Fatal("resume launched a replacement while a live claim held the session")
	}
	if !errors.Is(err, errResumeOwnerExitUnconfirmed) {
		t.Fatalf("live-claimed recovery did not refuse: %v", err)
	}
	if cfg.ResumeLocks.RecoveryState(sessionID).ExitConfirmed {
		t.Fatal("live claim was treated as proof of exit")
	}
}

func TestResumeStillRefusesUnconfirmedExitWithUnverifiedClaim(t *testing.T) {
	runDir := t.TempDir()
	sessionID := "unverified-owner"
	forkAlias := "unverified-fork"
	// A live process whose daemon identity cannot be established claims the
	// recovery group's OTHER alias: the resumed session's own protocol check
	// passes, so the refusal is the escape site's to keep — a claim whose
	// ownership cannot be verified is not proof of exit.
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 1002, SessionID: forkAlias, ThreadID: forkAlias, Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:1/rpc"})
	roster := liveClaimRoster(runDir, &fakeProber{shouldFail: true})
	roster.Refresh()
	if len(roster.UnconfirmedEntries()) != 1 {
		t.Fatal("setup did not stage an unconfirmed claim")
	}
	// Keep the owner proof and make the controller verify the old owner gone,
	// so the unconfirmed claim is the ONLY thing keeping the refusal — a
	// proofless record would refuse at the earlier no-proof check and leave
	// the claim branch unexercised.
	locks, _, owner := persistedUnconfirmedRecovery(t, sessionID)
	if _, err := locks.PersistForceStop([]string{forkAlias, sessionID}, sessionID, owner); err != nil {
		t.Fatal(err)
	}
	spawned := false
	cfg := hubcore.WebConfig{
		Roster:      roster,
		ResumeLocks: locks,
		DaemonProcesses: forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
			return nil, daemonprocess.ErrExited
		}),
		Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			spawned = true
			return rendezvous.Entry{}, errors.New("spawn sentinel")
		}},
	}
	_, err := hubThreadResume(context.Background(), cfg, nil, appwire.ThreadResumeParams{Session: sessionID})
	if spawned {
		t.Fatal("resume launched a replacement while an unverified process claimed the session group")
	}
	if !errors.Is(err, errResumeOwnerExitUnconfirmed) {
		t.Fatalf("unverified-claim recovery did not refuse: %v", err)
	}
	if cfg.ResumeLocks.RecoveryState(sessionID).ExitConfirmed {
		t.Fatal("unverified claim was treated as proof of exit")
	}
}

// A markerless owner is not a dead owner: with no rendezvous claim anywhere
// but the process controller still reporting the persisted identity alive
// (the signal-denied / failed-wait class), the refusal must stand.
func TestResumeRefusesClaimlessRecoveryWhileOwnerProcessLives(t *testing.T) {
	runDir := t.TempDir()
	roster := liveClaimRoster(runDir, &fakeProber{})
	sessionID := "markerless-live-owner"
	locks, _, _ := persistedUnconfirmedRecovery(t, sessionID)
	spawned := false
	cfg := hubcore.WebConfig{
		Roster:      roster,
		ResumeLocks: locks,
		DaemonProcesses: forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
			return &durableRecoveryProcess{}, nil
		}),
		Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			spawned = true
			return rendezvous.Entry{}, errors.New("spawn sentinel")
		}},
	}
	_, err := hubThreadResume(context.Background(), cfg, nil, appwire.ThreadResumeParams{Session: sessionID})
	if spawned {
		t.Fatal("resume launched a replacement while the persisted owner process still lives")
	}
	if !errors.Is(err, errResumeOwnerExitUnconfirmed) {
		t.Fatalf("live markerless owner did not refuse: %v", err)
	}
	if cfg.ResumeLocks.RecoveryState(sessionID).ExitConfirmed {
		t.Fatal("a live process was treated as proof of exit")
	}
}

// Authority persisted without an owner identity (a record from before the
// identity was carried, or a zero-owner PersistForceStop) has no exit proof to
// verify: the refusal stands until the Stop route establishes one.
func TestResumeRefusesClaimlessRecoveryWithoutOwnerProof(t *testing.T) {
	runDir := t.TempDir()
	roster := liveClaimRoster(runDir, &fakeProber{})
	sessionID := "proofless-owner"
	locks, err := hubcore.NewPersistentResumeLocks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := locks.PersistForceStop([]string{sessionID}, sessionID, daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	spawned := false
	cfg := hubcore.WebConfig{
		Roster:      roster,
		ResumeLocks: locks,
		DaemonProcesses: forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
			return nil, daemonprocess.ErrExited
		}),
		Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			spawned = true
			return rendezvous.Entry{}, errors.New("spawn sentinel")
		}},
	}
	_, err = hubThreadResume(context.Background(), cfg, nil, appwire.ThreadResumeParams{Session: sessionID})
	if spawned {
		t.Fatal("resume launched a replacement with no owner exit proof on record")
	}
	if !errors.Is(err, errResumeOwnerExitUnconfirmed) {
		t.Fatalf("proofless recovery did not refuse: %v", err)
	}
}

type resumeRecoveryExitCase struct {
	name          string
	sessionID     string
	claim         rendezvous.Entry
	forkAlias     string
	unconfirmed   int
	prober        *fakeProber
	ownerProof    bool
	reload        bool
	controller    func(daemonprocess.Target) (daemonprocess.Process, error)
	closeTracking bool
	wantSpawn     bool
	wantRefusal   bool
	checkExit     bool
	wantExit      bool
	durableExit   bool
}

func TestResumeRecoveryExitConfirmation(t *testing.T) {
	for _, tc := range []resumeRecoveryExitCase{
		{
			name:       "claimless recovery confirms exit",
			sessionID:  "stuck-owner",
			prober:     &fakeProber{},
			ownerProof: true,
			reload:     true,
			controller: func(daemonprocess.Target) (daemonprocess.Process, error) {
				// The persisted owner is verified gone — the Stop route's own
				// proof class — so the escape may confirm and proceed.
				return nil, daemonprocess.ErrExited
			},
			wantSpawn:   true,
			checkExit:   true,
			wantExit:    true,
			durableExit: true,
		},
		{
			// A live but protocol-mismatched owner still claims the session: it
			// cannot be reused, and Resume must not spawn past it while its exit
			// is unconfirmed.
			name:      "live claim refuses unconfirmed exit",
			sessionID: "claimed-owner",
			claim: rendezvous.Entry{
				PID: 1001, SessionID: "claimed-owner", ThreadID: "claimed-owner",
				Protocol: "evener-appwire-v3", Endpoint: "ws://127.0.0.1:1/rpc",
			},
			prober:      &fakeProber{sessionID: "claimed-owner", status: "active"},
			ownerProof:  true,
			wantRefusal: true,
			checkExit:   true,
		},
		{
			// A live process whose daemon identity cannot be established claims
			// the recovery group's OTHER alias: the resumed session's own
			// protocol check passes, so the refusal is the escape site's to
			// keep — a claim whose ownership cannot be verified is not proof of
			// exit.
			name:      "unverified claim refuses unconfirmed exit",
			sessionID: "unverified-owner",
			claim: rendezvous.Entry{
				PID: 1002, SessionID: "unverified-fork", ThreadID: "unverified-fork",
				Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:1/rpc",
			},
			forkAlias:   "unverified-fork",
			unconfirmed: 1,
			prober:      &fakeProber{shouldFail: true},
			ownerProof:  true,
			// Keep the owner proof and make the controller verify the old
			// owner gone, so the unconfirmed claim is the ONLY thing keeping
			// the refusal — a proofless record would refuse at the earlier
			// no-proof check and leave the claim branch unexercised.
			controller: func(daemonprocess.Target) (daemonprocess.Process, error) {
				return nil, daemonprocess.ErrExited
			},
			wantRefusal: true,
			checkExit:   true,
		},
		{
			// A markerless owner is not a dead owner: with no rendezvous claim
			// anywhere but the process controller still reporting the
			// persisted identity alive (the signal-denied / failed-wait class),
			// the refusal must stand.
			name:       "live markerless owner refuses exit",
			sessionID:  "markerless-live-owner",
			prober:     &fakeProber{},
			ownerProof: true,
			controller: func(daemonprocess.Target) (daemonprocess.Process, error) {
				return &durableRecoveryProcess{}, nil
			},
			wantRefusal: true,
			checkExit:   true,
		},
		{
			// Authority persisted without an owner identity (a record from
			// before the identity was carried, or a zero-owner PersistForceStop)
			// has no exit proof to verify: the refusal stands until the Stop
			// route establishes one.
			name:      "proofless recovery refuses exit",
			sessionID: "proofless-owner",
			prober:    &fakeProber{},
			controller: func(daemonprocess.Target) (daemonprocess.Process, error) {
				return nil, daemonprocess.ErrExited
			},
			wantRefusal: true,
		},
		{
			// The refusal path opens a live process handle (a pidfd on Linux)
			// when the persisted owner is still alive and must close it.
			name:          "refusal closes opened owner process",
			sessionID:     "leaky-owner",
			prober:        &fakeProber{},
			ownerProof:    true,
			closeTracking: true,
			wantRefusal:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runDir := t.TempDir()
			if tc.claim.PID != 0 {
				writeRendezvous(t, runDir, tc.claim)
			}
			roster := liveClaimRoster(runDir, tc.prober)
			if tc.unconfirmed > 0 {
				roster.Refresh()
				if len(roster.UnconfirmedEntries()) != tc.unconfirmed {
					t.Fatalf("setup did not stage %d unconfirmed claim(s)", tc.unconfirmed)
				}
			}
			var locks *hubcore.ResumeLocks
			var stateRoot string
			if tc.ownerProof {
				var owner daemonprocess.Target
				locks, stateRoot, owner = persistedUnconfirmedRecovery(t, tc.sessionID)
				if tc.forkAlias != "" {
					if _, err := locks.PersistForceStop([]string{tc.forkAlias, tc.sessionID}, tc.sessionID, owner); err != nil {
						t.Fatal(err)
					}
				}
				if tc.reload {
					locks = reloadedRecovery(t, stateRoot, tc.sessionID, owner)
				}
			} else {
				stateRoot = t.TempDir()
				var err error
				locks, err = hubcore.NewPersistentResumeLocks(stateRoot)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := locks.PersistForceStop([]string{tc.sessionID}, tc.sessionID, daemonprocess.Target{}); err != nil {
					t.Fatal(err)
				}
			}
			spawned := false
			sentinel := errors.New("spawn sentinel")
			closed := &atomic.Bool{}
			cfg := hubcore.WebConfig{
				Roster:      roster,
				ResumeLocks: locks,
				Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
					spawned = true
					return rendezvous.Entry{}, sentinel
				}},
			}
			if tc.closeTracking {
				cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
					return &closeTrackingProcess{closed: closed}, nil
				})
			} else if tc.controller != nil {
				cfg.DaemonProcesses = forceStopControllerFunc(tc.controller)
			}
			_, err := hubThreadResume(context.Background(), cfg, nil, appwire.ThreadResumeParams{Session: tc.sessionID})
			if tc.wantSpawn {
				if !spawned {
					t.Fatalf("resume refused a replacement launch though discovery proves the owner exited: %v", err)
				}
				if err == nil || !strings.Contains(err.Error(), sentinel.Error()) {
					t.Fatalf("resume did not reach the spawner: %v", err)
				}
				if errors.Is(err, errResumeOwnerExitUnconfirmed) {
					t.Fatalf("claimless recovery still refused: %v", err)
				}
			}
			if tc.wantRefusal {
				if spawned {
					t.Fatal("resume launched a replacement despite an unconfirmed owner exit")
				}
				if !errors.Is(err, errResumeOwnerExitUnconfirmed) {
					t.Fatalf("recovery did not refuse: %v", err)
				}
			}
			if tc.checkExit && cfg.ResumeLocks.RecoveryState(tc.sessionID).ExitConfirmed != tc.wantExit {
				t.Fatalf("exit confirmed = %v, want %v", !tc.wantExit, tc.wantExit)
			}
			if tc.durableExit {
				restored, err := hubcore.NewPersistentResumeLocks(stateRoot)
				if err != nil {
					t.Fatal(err)
				}
				if !restored.RecoveryState(tc.sessionID).ExitConfirmed {
					t.Fatal("exit confirmation did not reach durable storage")
				}
			}
			if tc.closeTracking && !closed.Load() {
				t.Fatal("refusal path leaked the opened owner process handle")
			}
		})
	}
}

// closeTrackingProcess is a live-process fixture that records its Close, so
// the refusal path's handle discipline is observable.
type closeTrackingProcess struct {
	closed *atomic.Bool
}

func (p *closeTrackingProcess) Kill() error                { return nil }
func (p *closeTrackingProcess) Wait(context.Context) error { return nil }
func (p *closeTrackingProcess) Close() error {
	p.closed.Store(true)
	return nil
}

// The Medium RoboRev reported against the escape's refusal path:
// controller.Open returns a live process handle (a pidfd on Linux) when the
// persisted owner is still alive — the refusal case — and discarding it
// leaked one fd per Resume attempt. The refusal must close what it opens.
func TestResumeRefusalClosesTheOpenedOwnerProcess(t *testing.T) {
	runDir := t.TempDir()
	roster := liveClaimRoster(runDir, &fakeProber{})
	sessionID := "leaky-owner"
	locks, _, _ := persistedUnconfirmedRecovery(t, sessionID)
	closed := &atomic.Bool{}
	cfg := hubcore.WebConfig{
		Roster:      roster,
		ResumeLocks: locks,
		DaemonProcesses: forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
			return &closeTrackingProcess{closed: closed}, nil
		}),
		Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			return rendezvous.Entry{}, errors.New("spawn sentinel")
		}},
	}
	_, err := hubThreadResume(context.Background(), cfg, nil, appwire.ThreadResumeParams{Session: sessionID})
	if !errors.Is(err, errResumeOwnerExitUnconfirmed) {
		t.Fatalf("live owner did not refuse: %v", err)
	}
	if !closed.Load() {
		t.Fatal("refusal path leaked the opened owner process handle")
	}
}
